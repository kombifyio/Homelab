package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
)

const (
	reasonLocalReadConfirm  = "home_assistant_confirm_again"
	reasonLocalReadPaused   = "home_assistant_read_paused"
	reasonLocalReadUnproven = "home_assistant_answer_unproven"
)

// localReadOwner admits whom expectedEffectOwner admits: the household owner in
// person, for an adopted application with the right to verify.
func (h *serviceRuntimeHandlers) localReadOwner(e *httpx.Event) (adoptionTarget, homeassistant.AdoptedTarget, error) {
	t, err := h.expectedEffectOwner(e)
	if err != nil {
		return t, homeassistant.AdoptedTarget{}, err
	}
	if h.localReads == nil {
		return t, homeassistant.AdoptedTarget{}, localReadUnavailable(e)
	}
	installation := ""
	if consent := jobs.ServiceApplicationConsent(t.service); consent != nil {
		installation = strings.TrimSpace(consent.InstallationIdentity)
	}
	workerID := ""
	if t.server != nil {
		workerID = strings.TrimSpace(t.server.WorkerID)
	}
	return t, homeassistant.AdoptedTarget{
		TenantID: t.tenant, OwnerID: t.owner, StackID: t.service.StackID, ServerID: t.service.ServerID,
		ServiceID: t.service.ID, ContainerID: jobs.ApplicationContainerIdentity(t.service),
		InstallationIdentity: installation, WorkerID: workerID,
	}, nil
}

func localReadUnavailable(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Home Assistant can only be read from the home itself", map[string]any{inventoryReasonCodeField: reasonReadOnlyUnavailable})
}

func (h *serviceRuntimeHandlers) readLocalRead(e *httpx.Event) error {
	t, target, err := h.localReadOwner(e)
	if err != nil {
		return err
	}
	state, err := h.localReads.ReadLocalReadState(e.Request.Context(), target)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	answer := map[string]any{serviceInventoryIDKey: t.service.ID, preCheckStatusField: adoptedIncidentNone}
	switch {
	case state.Grant != nil:
		answer[preCheckStatusField], answer["url"], answer["target"] = "connected", state.Endpoint, grantedTarget(*state.Grant)
	case state.Expired:
		answer[preCheckStatusField] = "expired"
	case state.Offered:
		answer[preCheckStatusField] = "offered"
	}
	return httpx.Success(e, http.StatusOK, answer)
}

// offerLocalRead answers the code the owner takes to Home Assistant. It holds a
// public key only and is shown once.
func (h *serviceRuntimeHandlers) offerLocalRead(e *httpx.Event) error {
	t, target, err := h.localReadOwner(e)
	if err != nil {
		return err
	}
	if err = authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	code, until, err := h.localReads.OfferLocalRead(e.Request.Context(), target, h.now())
	if err != nil {
		return localReadRefused(e, err)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{serviceInventoryIDKey: t.service.ID, preCheckStatusField: "offered", "code": code, "expires_at": until})
}

// connectLocalRead takes the code of Home Assistant and its address. What the
// owner confirmed there becomes the expected effect here: both are one decision.
func (h *serviceRuntimeHandlers) connectLocalRead(e *httpx.Event) error {
	t, target, err := h.localReadOwner(e)
	if err != nil {
		return err
	}
	if err = authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	var r struct {
		URL  string `json:"url"`
		Code string `json:"code"`
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 8193))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil || r.URL == "" || r.Code == "" {
		return httpx.BadRequest(e, "The address and the code of Home Assistant are required", nil)
	}
	if _, err = homeassistant.ValidateLocalEndpoint(e.Request.Context(), r.URL); err != nil {
		return httpx.BadRequest(e, err.Error(), nil)
	}
	grant, err := h.localReads.AcceptLocalRead(e.Request.Context(), target, target.InstallationIdentity, r.URL, r.Code)
	if err != nil {
		return localReadRefused(e, err)
	}
	effect := jobs.ConfirmExpectedEffect(t.service, t.tenant, t.owner, grantedTarget(*grant), h.now())
	return h.recordExpectedEffect(e, t, effect, "expected_effect_confirmed")
}

// removeLocalRead ends the read on this side. The owner can always do that, also
// after the approval or the adoption has ended. No stored access token
// takes its place; only a new local read checks this application again.
func (h *serviceRuntimeHandlers) removeLocalRead(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwnerFor(e, t.tenant, t.owner); err != nil {
		return err
	}
	if h.localReads == nil {
		return localReadUnavailable(e)
	}
	if err = h.localReads.RemoveLocalRead(e.Request.Context(), t.tenant, t.service.ID); err != nil {
		return adoptionUnavailable(e, err)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{serviceInventoryIDKey: t.service.ID, preCheckStatusField: adoptedIncidentNone})
}

// grantedTarget shows the entities by their IDs: the code carries no names.
func grantedTarget(g homeassistant.LocalReadGrant) jobs.EffectTarget {
	named := func(id string) homeassistant.EffectEntity { return homeassistant.EffectEntity{EntityID: id, Name: id} }
	return effectTarget(homeassistant.ObservedEffect{Trigger: named(g.TriggerEntityID), Automation: named(g.AutomationEntityID), Device: named(g.DeviceEntityID), State: g.State, Value: g.Value()})
}

func localReadRefused(e *httpx.Event, err error) error {
	conflict := func(message, reason string) error {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{inventoryReasonCodeField: reason})
	}
	switch {
	case errors.Is(err, homeassistant.ErrLocalReadCode):
		return conflict("This code is not complete or belongs to another connection", "local_read_code_invalid")
	case errors.Is(err, homeassistant.ErrLocalReadIdentity):
		return conflict("The server has not reported which Home Assistant this is", homeAssistantIdentityUnproven)
	case errors.Is(err, homeassistant.ErrLocalReadOtherHome):
		return conflict("This code comes from another Home Assistant", homeAssistantInstanceChanged)
	case errors.Is(err, homeassistant.ErrLocalReadNoOffer):
		return conflict("Begin again with a new code from Homelab", "local_read_not_offered")
	case errors.Is(err, homeassistant.ErrLocalReadExpired):
		return conflict("This code has expired. Get a new code from Homelab", "local_read_offer_expired")
	case errors.Is(err, homeassistant.ErrLocalReadConnected):
		return conflict("Remove the existing read first", "local_read_connected")
	case errors.Is(err, homeassistant.ErrLocalReadElsewhere):
		return conflict("This Home Assistant is connected to another application", "local_read_other_application")
	case errors.Is(err, homeassistant.ErrLocalReadConfirm):
		return conflict("Confirm the read in Home Assistant again", reasonLocalReadConfirm)
	case errors.Is(err, homeassistant.ErrLocalReadUnproven):
		return conflict("The Home Assistant that made this code does not answer at this address", reasonLocalReadUnproven)
	case errors.Is(err, homeassistant.ErrLocalReadLater):
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Home Assistant answers in a moment", map[string]any{inventoryReasonCodeField: reasonLocalReadPaused, managedRuntimeDetailsRetryableKey: true})
	case errors.Is(err, homeassistant.ErrUnavailable):
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Home Assistant could not be reached", map[string]any{inventoryReasonCodeField: "home_assistant_unreachable", managedRuntimeDetailsRetryableKey: true})
	default:
		return adoptionUnavailable(e, err)
	}
}
