package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
)

const (
	reasonExpectedEffectUnknown = "expected_effect_unknown"
	reasonExpectedEffectChanged = "expected_effect_changed"
	reasonReadOnlyUnavailable   = "read_only_connection_unavailable"
)

// AdoptedEffectReader reads over the existing read-only connection what an
// adopted Home Assistant shows right now. The reason is empty when it was read.
type AdoptedEffectReader interface {
	ReadAdoptedEffects(ctx context.Context, target rilactionexecution.AdoptedApplicationTarget) (inventory homeassistant.EffectInventory, reason string)
}

type expectedEffectOffer struct {
	Target     jobs.EffectTarget `json:"target"`
	ObservedAt time.Time         `json:"observed_at"`
}

func effectTarget(e homeassistant.ObservedEffect) jobs.EffectTarget {
	out := jobs.EffectTarget{Trigger: jobs.NamedEntity(e.Trigger), Automation: jobs.NamedEntity(e.Automation), Device: jobs.NamedEntity(e.Device), State: e.State}
	if e.Value != nil {
		out.Value = &jobs.EffectValue{Kind: e.Value.Kind, Amount: e.Value.Amount}
	}
	return out
}

func (h *serviceRuntimeHandlers) readEffects(ctx context.Context, t adoptionTarget) (homeassistant.EffectInventory, string) {
	if h.effects == nil {
		return homeassistant.EffectInventory{}, reasonReadOnlyUnavailable
	}
	return h.effects.ReadAdoptedEffects(ctx, rilactionexecution.AdoptedApplicationTarget{
		TenantID: t.tenant, OwnerID: t.owner, StackID: t.service.StackID, ServerID: t.service.ServerID,
		ServiceID: t.service.ID, ServiceKey: t.service.ServiceKey, ContainerID: jobs.ApplicationContainerIdentity(t.service), WorkerID: t.server.WorkerID,
	})
}

// expectedEffectOwner admits the household owner in person to an adopted
// application whose rights they approved.
func (h *serviceRuntimeHandlers) expectedEffectOwner(e *httpx.Event) (adoptionTarget, error) {
	t, err := h.adoptedConsentTarget(e)
	if err != nil {
		return t, err
	}
	if err = requireHouseholdOwnerFor(e, t.tenant, t.owner); err != nil {
		return t, err
	}
	if !jobs.ApplicationConsentAllows(t.service, t.tenant, t.owner, "verify") {
		return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Nothing is approved for this application", map[string]any{inventoryReasonCodeField: reasonConsentMissing})
	}
	return t, nil
}

// readExpectedEffect shows the target in force and the runs that could become
// one. It triggers nothing: what is not shown has to happen as usual first.
func (h *serviceRuntimeHandlers) readExpectedEffect(e *httpx.Event) error {
	t, err := h.expectedEffectOwner(e)
	if err != nil {
		return err
	}
	inventory, reason := h.readEffects(e.Request.Context(), t)
	offers := make([]expectedEffectOffer, 0, len(inventory.Observed))
	for _, effect := range inventory.Observed {
		offers = append(offers, expectedEffectOffer{Target: effectTarget(effect), ObservedAt: effect.RanAt})
	}
	answer := expectedEffectAnswer(t, jobs.ServiceExpectedEffect(t.service, t.tenant, t.owner))
	answer["offers"] = offers
	if reason != "" {
		answer[inventoryReasonCodeField] = reason
	}
	return httpx.Success(e, http.StatusOK, answer)
}

func expectedEffectAnswer(t adoptionTarget, effect *jobs.ApplicationExpectedEffect) map[string]any {
	answer := map[string]any{serviceInventoryIDKey: t.service.ID, preCheckStatusField: adoptedIncidentNone}
	if effect != nil {
		answer[preCheckStatusField], answer["target"], answer["confirmed_at"] = "set", effect.Target, effect.ConfirmedAt
	}
	return answer
}

type expectedEffectRequest struct {
	TriggerEntityID    string            `json:"trigger_entity_id"`
	AutomationEntityID string            `json:"automation_entity_id"`
	DeviceEntityID     string            `json:"device_entity_id"`
	State              string            `json:"state"`
	Value              *jobs.EffectValue `json:"value"`
}

// confirmExpectedEffect records what the owner chose, under the names their
// Home Assistant uses now. From here on only a new effect counts.
func (h *serviceRuntimeHandlers) confirmExpectedEffect(e *httpx.Event) error {
	t, err := h.expectedEffectOwner(e)
	if err != nil {
		return err
	}
	var r expectedEffectRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4097))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil {
		return httpx.BadRequest(e, "One offered effect is required", nil)
	}
	inventory, reason := h.readEffects(e.Request.Context(), t)
	if reason != "" {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Home Assistant could not be read; nothing was changed", map[string]any{inventoryReasonCodeField: reason, managedRuntimeDetailsRetryableKey: true})
	}
	var value *homeassistant.EffectValue
	if r.Value != nil {
		value = &homeassistant.EffectValue{Kind: r.Value.Kind, Amount: r.Value.Amount}
	}
	named, known := inventory.Confirm(r.TriggerEntityID, r.AutomationEntityID, r.DeviceEntityID, r.State, value)
	if !known {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Home Assistant no longer shows this automation or device; read it again", map[string]any{inventoryReasonCodeField: reasonExpectedEffectUnknown})
	}
	effect := jobs.ConfirmExpectedEffect(t.service, t.tenant, t.owner, effectTarget(named), h.now())
	return h.recordExpectedEffect(e, t, effect, "expected_effect_confirmed")
}

func (h *serviceRuntimeHandlers) removeExpectedEffect(e *httpx.Event) error {
	t, err := h.expectedEffectOwner(e)
	if err != nil {
		return err
	}
	if t.service.Metadata[controlplane.ServiceExpectedEffectKey] == nil {
		return httpx.Success(e, http.StatusOK, expectedEffectAnswer(t, nil))
	}
	return h.recordExpectedEffect(e, t, nil, "expected_effect_removed")
}

// recordExpectedEffect writes the target, or its removal, on the exact revision
// that was read. The trail keeps its digest, not what the household owns.
func (h *serviceRuntimeHandlers) recordExpectedEffect(e *httpx.Event, t adoptionTarget, effect *jobs.ApplicationExpectedEffect, reason string) error {
	if effect != nil {
		if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
	}
	events, ok := h.store.(controlplane.ServiceEventWriter)
	if !ok {
		return adoptionUnavailable(e, errors.New("service event writer is unavailable"))
	}
	metadata, evidence := maps.Clone(t.service.Metadata), map[string]any{}
	// Empty, not absent: during a migration the store merges, and an absent key
	// would keep the removed target.
	metadata[controlplane.ServiceExpectedEffectKey] = nil
	if effect != nil {
		metadata[controlplane.ServiceExpectedEffectKey] = jobs.ExpectedEffectMap(effect)
		evidence["expected_effect_digest"] = effect.Digest
	}
	revision := t.head.Revision
	_, err := events.ApplyServiceEvent(e.Request.Context(), controlplane.ServiceEvent{
		TenantID: t.tenant, ServiceID: t.service.ID, ExpectedRevision: &revision, KeepsIntent: true,
		Authority: controlplane.ServiceEventAuthorityControlPlane, Source: "application-expected-effect", ReasonCode: reason, EnforceIdentityBinding: true,
		Runtime:  controlplane.ServiceRuntime{ManagementState: t.service.ManagementState, Metadata: metadata},
		Evidence: evidence,
	})
	if errors.Is(err, controlplane.ErrConflict) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The application changed meanwhile; read it again", map[string]any{inventoryReasonCodeField: reasonExpectedEffectChanged})
	}
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	return httpx.Success(e, http.StatusOK, expectedEffectAnswer(t, effect))
}

// functionalCheckReasons are the results of a check that a person can act on.
var functionalCheckReasons = []string{
	reasonReadOnlyUnavailable, reasonExpectedEffectChanged, "home_assistant_unreachable", "home_assistant_starting", "home_assistant_auth_refused",
	"home_assistant_version_missing", homeassistant.ReasonVersionUnsupported,
	"home_assistant_recovery_mode", "home_assistant_safe_mode", "home_assistant_no_expected_effect", "home_assistant_clock_differs",
	"home_assistant_effect_start_recorded", "home_assistant_expected_entity_missing",
	"home_assistant_expected_automation_inactive", "home_assistant_no_effect_since_failure",
	"home_assistant_effect_not_attributable", "home_assistant_effect_differs",
	reasonLocalReadConfirm, reasonLocalReadPaused, reasonLocalReadUnproven,
	homeAssistantInstanceChanged, homeAssistantIdentityUnproven,
}

// shownCheckReason passes on known codes only, never stored free text.
func shownCheckReason(code string) string {
	if slices.Contains(functionalCheckReasons, code) {
		return code
	}
	return ""
}
