package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type adoptionRequest struct {
	ExpectedInventoryRevision int64    `json:"expected_inventory_revision"`
	Mode                      string   `json:"mode,omitempty"`
	PlanDigest                string   `json:"plan_digest,omitempty"`
	OwnerApproved             bool     `json:"owner_approved,omitempty"`
	OwnApplicationName        string   `json:"own_application_name,omitempty"`
	HTTPPort                  *int     `json:"http_port,omitempty"`
	NoOutbound                bool     `json:"no_outbound,omitempty"`
	MemoryMiB                 *int     `json:"memory_mib,omitempty"`
	CPUs                      *float64 `json:"cpus,omitempty"`
	AdoptComposeProject       bool     `json:"adopt_compose_project,omitempty"`
	HTTPService               string   `json:"http_service,omitempty"`
	SecurityObservability     bool     `json:"security_observability,omitempty"`
	MonitoringIntegration     bool     `json:"monitoring_integration,omitempty"`
	// DraftDigest identifies the inventory for inspection or the reviewed draft for execution.
	DraftDigest string            `json:"draft_digest,omitempty"`
	Decisions   map[string]string `json:"decisions,omitempty"`
	// ConsentDigest names the offered consent document the owner approves.
	ConsentDigest string `json:"consent_digest,omitempty"`
}

type applicationReleaseRequest struct {
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	ExpectedAdoptionID        string `json:"expected_adoption_id"`
	OwnerApproved             bool   `json:"owner_approved"`
}

func (r adoptionRequest) hasDraftDecisions() bool {
	return r.DraftDigest != "" || len(r.Decisions) > 0 || r.ConsentDigest != ""
}

func (r adoptionRequest) hasStackItOverrides() bool {
	return strings.TrimSpace(r.OwnApplicationName) != "" || r.HTTPPort != nil || r.NoOutbound || r.MemoryMiB != nil || r.CPUs != nil || r.AdoptComposeProject || strings.TrimSpace(r.HTTPService) != "" || r.SecurityObservability || r.MonitoringIntegration
}

type adoptionTarget struct {
	tenant, owner string
	service       *controlplane.ServiceRuntime
	stack         *controlplane.Stack
	server        *controlplane.ServerRuntime
	head          *controlplane.ServiceEventResult
}

var applicationContainerPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func adoptionUnavailable(e *httpx.Event, err error) error {
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Application adoption requires a published capable StackKits release and connected Guard", map[string]any{"reason_code": "application_adoption_unavailable", "guidance": "Activate the published application lifecycle release on this Guard before preparing adoption."})
}
func (h *serviceRuntimeHandlers) applicationHead(ctx context.Context, tenant, id string) (*controlplane.ServiceEventResult, error) {
	reader, ok := h.store.(controlplane.ServiceEventReader)
	if !ok {
		return nil, controlplane.ErrNotFound
	}
	return reader.ReadServiceEventHead(ctx, tenant, id)
}
func (h *serviceRuntimeHandlers) adoptionTarget(e *httpx.Event, mutate bool) (adoptionTarget, error) {
	var t adoptionTarget
	owner, _, ok := authenticatedUser(e)
	if !ok {
		return t, httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.services.adoption")
	if err != nil {
		return t, err
	}
	if err := checkCreationScope(e, tenant, owner); err != nil {
		return t, err
	}
	service, err := h.store.GetServiceRuntime(e.Request.Context(), tenant, e.Request.PathValue("serviceId"))
	if err != nil {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenant, service.StackID)
	if err != nil || stack.OwnerSubjectID != owner {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	head, err := h.applicationHead(e.Request.Context(), tenant, service.ID)
	if err != nil {
		return t, adoptionUnavailable(e, err)
	}
	// Use a single revision for the source and its binding. A move to a
	// different stack between the lookup and the aggregate read loses scope.
	if head == nil || head.Service == nil || head.Service.ID != service.ID ||
		head.Service.StackID != service.StackID || head.Service.ServerID != service.ServerID {
		return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application source changed", nil)
	}
	service = head.Service
	server, err := h.servers.GetServerRuntime(e.Request.Context(), tenant, service.ServerID)
	if err != nil {
		return t, adoptionUnavailable(e, err)
	}
	if !serverRuntimeOwnedBy(*server, owner) {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	if mutate && service.MutationLock.Locked() {
		return t, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{"reason_code": "service_locked"})
	}
	return adoptionTarget{tenant: tenant, owner: owner, service: service, stack: stack, server: server, head: head}, nil
}
func decodeAdoptionRequest(e *httpx.Event) (adoptionRequest, string, error) {
	var r adoptionRequest
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "A bounded Idempotency-Key is required", nil)
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4097))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid adoption request", nil)
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "One adoption request document is required", nil)
	}
	if r.ExpectedInventoryRevision <= 0 {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Expected inventory revision is required", nil)
	}
	return r, key, nil
}
func decodeReleaseRequest(e *httpx.Event) (applicationReleaseRequest, string, error) {
	var r applicationReleaseRequest
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "A bounded Idempotency-Key is required", nil)
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4097))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid release request", nil)
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "One release request document is required", nil)
	}
	if r.ExpectedInventoryRevision <= 0 {
		return r, key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Expected inventory revision is required", nil)
	}
	return r, key, nil
}
func (h *serviceRuntimeHandlers) validateAdoptionSource(e *httpx.Event, t adoptionTarget, r adoptionRequest) error {
	if r.ExpectedInventoryRevision != t.server.InventoryRevision || metadataInt64(t.service.Metadata, "inventory_revision") != r.ExpectedInventoryRevision {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Inventory revision is stale", nil)
	}
	if !applicationContainerPattern.MatchString(jobs.ApplicationContainerIdentity(t.service)) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Adoption requires the exact full container identity", map[string]any{"reason_code": "application_source_identity_unavailable"})
	}
	// Use the same sighting as the draft. An unchanged inventory advances
	// the server's observation time without rewriting each service.
	if t.service.ManagementState == "observed" && inPlaceAdoptionProfile(*t.service) && r.Mode != adoptionModeStackIt {
		if detectedAppSource(*t.server, *t.service, h.now()).State != detectedStateCurrent {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The installation is no longer current", map[string]any{"reason_code": "server_not_current"})
		}
	} else if t.service.ObservedAt == nil || h.now().Sub(*t.service.ObservedAt) > runtimehealth.FreshHeartbeatWindow || !serverConnected(*t.server) {
		return adoptionUnavailable(e, nil)
	}
	if t.stack.StackKitInstanceID == "" {
		return adoptionUnavailable(e, nil)
	}
	return refuseDuringServerMaintenance(e, h.servers, t.tenant, controlplane.ServerMaintenanceScope{ServerID: t.server.ID, AgentID: t.server.WorkerID})
}
func (h *serviceRuntimeHandlers) prepareAdoption(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	r, key, err := decodeAdoptionRequest(e)
	if err != nil {
		return err
	}
	if len(r.Decisions) != 0 || r.ConsentDigest != "" || (r.Mode != adoptionModeInPlace && r.DraftDigest != "") {
		return httpx.BadRequest(e, "Draft decisions belong to the execution of an in-place plan", nil)
	}
	if r.Mode == adoptionModeStackIt {
		return h.prepareStackIt(e, t, r, key)
	}
	if r.Mode != adoptionModeInPlace || r.OwnerApproved || r.PlanDigest != "" || r.hasStackItOverrides() {
		return httpx.BadRequest(e, "Only a read-only adopt_in_place or stack_it assessment is supported", nil)
	}
	if !inPlaceAdoptionProfile(*t.service) {
		return inPlaceProfileUnsupported(e)
	}
	if t.service.ManagementState != "observed" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service already has a lifecycle binding", nil)
	}
	draft, err := h.adoptionDraftFor(e.Request.Context(), t, nil)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if draft.State != detectedStateCurrent {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The installation is no longer current", map[string]any{"reason_code": draft.ReasonCode})
	}
	if !draft.Readable {
		reason, msg := routeTypeNotProven, "The installation type is not proven, so its configuration is not read"
		if route, routeErr := h.currentAdoptionRoute(e.Request.Context(), t); routeErr == nil && route.ReasonCode == routeProfileMissing {
			reason, msg = routeProfileMissing, "This container image does not match a supported adoption profile, so its configuration is not read"
		}
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, msg, map[string]any{"reason_code": reason})
	}
	if !h.hasAdoptionReleaseAdmission() {
		return adoptionUnavailable(e, nil)
	}
	pin, err := h.adoptionReleaseForStack(e.Request.Context(), t.tenant, t.stack.ID)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if r.DraftDigest != inspectionDigest(t, draft, pin) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Review the current installation before reading it", map[string]any{"reason_code": "adoption_draft_changed"})
	}
	binding := retainedApplicationBinding(t)
	binding.ReleasePin = pin
	// A retry with the same key and still-matching draft digest returns the
	// existing read even after an unrelated inventory revision tick.
	if h.jobs != nil {
		req := adoptionLifecycleRequest(t, r, key, jobs.StackKitLifecycleApplicationInspect, binding)
		if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, jobs.StackKitLifecycleApplicationInspect, req); replayed || replayErr != nil {
			return replayErr
		}
	}
	if err = h.validateAdoptionSource(e, t, r); err != nil {
		return err
	}
	return h.enqueueAdoption(e, t, r, key, jobs.StackKitLifecycleApplicationInspect, binding)
}

// inspectionDigest names what a person asked us to read. A Guard refresh
// that only restamps this service must not invalidate an identical handoff.
func inspectionDigest(t adoptionTarget, draft *adoptionDraft, pin *agentpb.StackKitReleasePin) string {
	source := retainedApplicationBinding(t)
	source.ExpectedServiceRevision = source.ExpectedMaterialRevision
	source.ReleasePin = pin
	raw, _ := json.Marshal([]any{draft.Digest, t.tenant, t.owner, t.stack.ID, t.stack.StackKitInstanceID, t.server.WorkerID, source})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (h *serviceRuntimeHandlers) readAdoption(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	plan, err := h.loadAdoptionPlan(e, t)
	if err != nil {
		return err
	}
	receipt, _ := plan.Result["service_action_receipt"].(map[string]any)
	if receipt["action"] == jobs.StackKitLifecycleApplicationStackPlan {
		return httpx.Success(e, http.StatusOK, map[string]any{
			"plan_id":          plan.ID,
			"service_id":       t.service.ID,
			"mode":             adoptionModeStackIt,
			"status":           serviceActionJobStatus(plan.State),
			"stack_plan":       plan.Result["application_stack"],
			"catalog_proposal": h.enrichService(e.Request.Context(), *t.service, false),
			"error":            plan.Error,
		})
	}
	draft, err := h.adoptionDraftFor(e.Request.Context(), t, plan)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	consent, err := h.offeredAdoptionConsent(e.Request.Context(), t, plan, draft)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	answer := map[string]any{"plan_id": plan.ID, "service_id": t.service.ID, "mode": adoptionModeInPlace, "draft": draft, "status": serviceActionJobStatus(plan.State), "assessment": plan.Result["application_evidence"], "source_binding": plan.Result["application_binding"], "error": plan.Error}
	if consent != nil {
		answer[consentField] = consent
	}
	return httpx.Success(e, http.StatusOK, answer)
}
func (h *serviceRuntimeHandlers) loadAdoptionPlan(e *httpx.Event, t adoptionTarget) (*controlplane.Job, error) {
	if h.jobs == nil {
		return nil, adoptionUnavailable(e, nil)
	}
	plan, err := h.jobWithPayload(e.Request.Context(), t.tenant, e.Request.PathValue("planId"))
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return nil, adoptionUnavailable(e, err)
	}
	if err != nil || plan.StackID != t.stack.ID {
		return nil, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Adoption plan not found", nil)
	}
	receipt, _ := plan.Result["service_action_receipt"].(map[string]any)
	if receipt["service_id"] != t.service.ID || (receipt["action"] != jobs.StackKitLifecycleApplicationInspect && receipt["action"] != jobs.StackKitLifecycleApplicationStackPlan) || plan.Payload["owner_id"] != t.owner {
		return nil, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Adoption plan not found", nil)
	}
	return plan, nil
}
func (h *serviceRuntimeHandlers) executeAdoption(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, true)
	if err != nil {
		return err
	}
	if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	r, key, err := decodeAdoptionRequest(e)
	if err != nil {
		return err
	}
	plan, err := h.loadAdoptionPlan(e, t)
	if err != nil {
		return err
	}
	receipt, _ := plan.Result["service_action_receipt"].(map[string]any)
	if stackPlan := receipt["action"] == jobs.StackKitLifecycleApplicationStackPlan; stackPlan != (r.Mode == adoptionModeStackIt) {
		return httpx.BadRequest(e, "Execute uses the mode of its plan", nil)
	} else if stackPlan && r.hasDraftDecisions() {
		return httpx.BadRequest(e, "Draft decisions belong to an in-place plan", nil)
	} else if stackPlan {
		return h.executeStackIt(e, t, r, key, plan)
	}
	if !r.OwnerApproved || r.Mode != adoptionModeInPlace || r.PlanDigest == "" || r.hasStackItOverrides() {
		return httpx.BadRequest(e, "Execute requires the reviewed in-place plan digest and Owner approval", nil)
	}
	if err = requireHouseholdOwnerFor(e, t.tenant, t.owner); err != nil {
		return err
	}
	if !inPlaceAdoptionProfile(*t.service) {
		return inPlaceProfileUnsupported(e)
	}
	key = adoptionExecutionKey(plan.ID)
	if err = h.refuseSpentAdoption(e, t, plan.ID); err != nil {
		return err
	}
	if plan.State != "completed" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Adoption assessment is not complete", nil)
	}
	var binding jobs.ApplicationLifecycleBinding
	encoded, _ := json.Marshal(plan.Result["application_binding"])
	if json.Unmarshal(encoded, &binding) != nil {
		return adoptionUnavailable(e, nil)
	}
	var evidence stackkitcommand.ApplicationEvidence
	encoded, _ = json.Marshal(plan.Result["application_evidence"])
	if json.Unmarshal(encoded, &evidence) != nil || evidence.PlanDigest != r.PlanDigest {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Reviewed adoption digest differs from retained plan", nil)
	}
	if evidence.ProfileRef != stackkitcommand.HomeAssistantAdoptionProfile || evidence.Mode != adoptionModeInPlace {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This assessment only read the installation; kombify cannot operate it", map[string]any{"reason_code": "installation_type_not_operable"})
	}
	binding.PlanJobID = plan.ID
	binding.ReviewedPlan = &evidence
	binding.DraftDigest, binding.DraftDecisions = r.DraftDigest, r.Decisions
	if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, jobs.StackKitLifecycleApplicationAdopt, adoptionLifecycleRequest(t, r, key, jobs.StackKitLifecycleApplicationAdopt, &binding)); replayed || replayErr != nil {
		return replayErr
	}
	if !jobs.ApplicationSourceRevisionMatches(t.head, &binding) || binding.ContainerID != jobs.ApplicationContainerIdentity(t.service) || binding.ServerID != t.service.ServerID || t.service.ManagementState != "observed" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Retained application source changed; prepare a new plan", nil)
	}
	if err = h.validateAdoptionSource(e, t, r); err != nil {
		return err
	}
	// The plan was assessed under one profile; another one needs a new plan.
	route, err := h.currentAdoptionRoute(e.Request.Context(), t)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if evidence.ProfileRef != route.ProfileRef {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The adoption profile of this installation changed; prepare a new plan", map[string]any{"reason_code": "adoption_profile_changed"})
	}
	draft, err := h.adoptionDraftFor(e.Request.Context(), t, plan)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if err = refuseUndecidedDraft(e, draft, r.DraftDigest, r.Decisions); err != nil {
		return err
	}
	offered, err := adoptionConsentFor(t, plan, draft)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if binding.Consent, err = h.approveConsent(e, offered, r.ConsentDigest); err != nil {
		return err
	}
	// Guard may have restamped the row since inspection. We just checked
	// the current route, profile, draft and consent. From this point even
	// another inventory stamp requires a new admission before first dispatch.
	binding.ExpectedServiceRevision = t.head.Revision
	return h.enqueueAdoption(e, t, r, key, jobs.StackKitLifecycleApplicationAdopt, &binding)
}
func (h *serviceRuntimeHandlers) releaseAdoption(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, true)
	if err != nil {
		return err
	}
	if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	rel, key, err := decodeReleaseRequest(e)
	if err != nil {
		return err
	}
	if !rel.OwnerApproved {
		return httpx.BadRequest(e, "Release requires Owner approval", nil)
	}
	expectedAdoptionID := strings.TrimSpace(rel.ExpectedAdoptionID)
	if !stackkitcommand.ValidApplicationAdoptionID(expectedAdoptionID) {
		return httpx.BadRequest(e, "Release requires the exact expected adoption identity", map[string]any{"reason_code": "expected_adoption_id_required"})
	}
	currentGrant := jobs.ApplicationAdoptionGrant(t.service)
	currentPlanDigest := jobs.ApplicationPlanDigest(t.service)
	if currentGrant == "" || currentPlanDigest == "" {
		if !adoptedApplication(t.service) && !releasedApplication(t.service) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service has no supported adoption binding", nil)
		}
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service has no verified adoption grant identity", map[string]any{"reason_code": "application_adoption_id_missing"})
	}
	if expectedAdoptionID != currentGrant {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application adoption changed; review the current installation before releasing", map[string]any{"reason_code": "application_adoption_changed"})
	}
	r := adoptionRequest{
		ExpectedInventoryRevision: rel.ExpectedInventoryRevision,
		OwnerApproved:             rel.OwnerApproved,
	}
	if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, jobs.StackKitLifecycleApplicationRelease, adoptionLifecycleRequest(t, r, key, jobs.StackKitLifecycleApplicationRelease, &jobs.ApplicationLifecycleBinding{
		ContainerID:           jobs.ApplicationContainerIdentity(t.service),
		ExpectedAdoptionGrant: expectedAdoptionID,
		ExpectedPlanDigest:    currentPlanDigest,
	})); replayed || replayErr != nil {
		return replayErr
	}
	if !adoptedApplication(t.service) {
		if resp, ok := h.alreadyReleasedAdoptionResponse(e.Request.Context(), t, r, expectedAdoptionID); ok {
			return httpx.Success(e, http.StatusAccepted, resp)
		}
		if releasedApplication(t.service) &&
			(r.ExpectedInventoryRevision != t.server.InventoryRevision || metadataInt64(t.service.Metadata, "inventory_revision") != r.ExpectedInventoryRevision) {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Inventory revision is stale", nil)
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service has no supported adoption binding", nil)
	}
	if err = h.validateAdoptionSource(e, t, r); err != nil {
		return err
	}
	pin, err := h.adoptionReleaseForStack(e.Request.Context(), t.tenant, t.stack.ID)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	// Revoke power rights before queueing the release so waiting control cards
	// fail consent checks immediately and an interrupted release leaves no
	// stale control behind.
	t, err = h.revokeAdoptedPowerRightsForRelease(e, t, expectedAdoptionID)
	if err != nil {
		return err
	}
	if !adoptedApplication(t.service) {
		if resp, ok := h.alreadyReleasedAdoptionResponse(e.Request.Context(), t, r, expectedAdoptionID); ok {
			return httpx.Success(e, http.StatusAccepted, resp)
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service has no supported adoption binding", nil)
	}
	binding := retainedApplicationBinding(t)
	if binding.ExpectedAdoptionGrant != expectedAdoptionID || binding.ExpectedPlanDigest != currentPlanDigest {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application adoption changed; review the current installation before releasing", map[string]any{"reason_code": "application_adoption_changed"})
	}
	binding.ReleasePin = pin
	return h.enqueueAdoption(e, t, r, key, jobs.StackKitLifecycleApplicationRelease, binding)
}

func retainedApplicationBinding(t adoptionTarget) *jobs.ApplicationLifecycleBinding {
	return jobs.RetainedApplicationBinding(t.head)
}
func adoptedApplication(service *controlplane.ServiceRuntime) bool {
	data, _ := json.Marshal(service.Metadata["application_adoption"])
	var e stackkitcommand.ApplicationEvidence
	return json.Unmarshal(data, &e) == nil && e.ProfileRef == stackkitcommand.HomeAssistantAdoptionProfile && e.Status == "verified" && service.ManagementState == "managed"
}
func releasedApplication(service *controlplane.ServiceRuntime) bool {
	if service == nil || service.ManagementState != "observed" || jobs.ServiceApplicationConsent(service) != nil {
		return false
	}
	containerID := jobs.ApplicationContainerIdentity(service)
	if !applicationContainerPattern.MatchString(containerID) {
		return false
	}
	data, _ := json.Marshal(service.Metadata["application_adoption"])
	var e stackkitcommand.ApplicationEvidence
	return json.Unmarshal(data, &e) == nil &&
		e.ProfileRef == stackkitcommand.HomeAssistantAdoptionProfile &&
		e.Status == "released" &&
		e.Source.ContainerID == containerID
}
func (h *serviceRuntimeHandlers) alreadyReleasedAdoptionResponse(ctx context.Context, t adoptionTarget, r adoptionRequest, expectedAdoptionID string) (serviceActionResponse, bool) {
	if !releasedApplication(t.service) || h.jobs == nil {
		return serviceActionResponse{}, false
	}
	grant := jobs.ApplicationAdoptionGrant(t.service)
	if grant == "" || grant != expectedAdoptionID || jobs.ApplicationPlanDigest(t.service) == "" {
		return serviceActionResponse{}, false
	}
	if r.ExpectedInventoryRevision != t.server.InventoryRevision || metadataInt64(t.service.Metadata, "inventory_revision") != r.ExpectedInventoryRevision {
		return serviceActionResponse{}, false
	}
	jobID, _ := t.service.Metadata["application_adoption_job_id"].(string)
	if jobID == "" {
		return serviceActionResponse{}, false
	}
	job, err := h.jobs.GetJob(ctx, t.tenant, jobID)
	if err != nil || job == nil || job.StackID != t.stack.ID ||
		job.Payload["owner_id"] != t.owner ||
		job.Payload["operation"] != jobs.StackKitLifecycleApplicationRelease {
		return serviceActionResponse{}, false
	}
	return serviceActionResponse{
		JobID:     jobID,
		ServiceID: t.service.ID,
		Action:    jobs.StackKitLifecycleApplicationRelease,
		Status:    "completed",
	}, true
}
func (h *serviceRuntimeHandlers) enqueueAdoption(e *httpx.Event, t adoptionTarget, r adoptionRequest, key, op string, binding *jobs.ApplicationLifecycleBinding) error {
	if h.orch == nil || h.jobs == nil {
		return adoptionUnavailable(e, nil)
	}
	req := adoptionLifecycleRequest(t, r, key, op, binding)
	if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, op, req); replayed || replayErr != nil {
		return replayErr
	}
	return h.enqueueServiceAction(e, t.tenant, t.stack.ID, t.service, op, req)
}
func adoptionLifecycleRequest(t adoptionTarget, r adoptionRequest, key, op string, binding *jobs.ApplicationLifecycleBinding) jobs.StackKitLifecycleRequest {
	// Map keys are encoded in order, so the same decisions repeat one request.
	var decisions []byte
	if len(binding.DraftDecisions) > 0 {
		decisions, _ = json.Marshal(binding.DraftDecisions)
	}
	revision := strconv.FormatInt(r.ExpectedInventoryRevision, 10)
	if op == jobs.StackKitLifecycleApplicationInspect {
		// The freshly checked digest covers the entire installation and pin.
		// Another service's inventory tick must not create another read.
		revision = r.DraftDigest
	}
	fingerprintFields := []string{
		t.tenant, t.service.ID, op, revision,
		r.PlanDigest, binding.PlanJobID, binding.ContainerID,
		binding.OwnApplicationName, strconv.Itoa(binding.HTTPPort), strconv.FormatBool(binding.NoOutbound),
		strconv.Itoa(binding.MemoryMiB), binding.CPUs,
		strconv.FormatBool(binding.AdoptComposeProject), binding.HTTPService,
		strconv.FormatBool(binding.SecurityObservability), strconv.FormatBool(binding.MonitoringIntegration),
		binding.DraftDigest, string(decisions), r.ConsentDigest,
	}
	if op == jobs.StackKitLifecycleApplicationRelease {
		fingerprintFields = append(fingerprintFields, binding.ExpectedAdoptionGrant, binding.ExpectedPlanDigest)
	}
	fingerprint := sha256.Sum256([]byte(strings.Join(fingerprintFields, "\x00")))
	return jobs.StackKitLifecycleRequest{StackID: t.stack.ID, StackKitInstanceID: t.stack.StackKitInstanceID, TenantID: t.tenant, OwnerID: t.owner, AgentID: t.server.WorkerID, Operation: op, OwnerApproved: r.OwnerApproved, ServiceID: t.service.ID, ServiceKey: adoptionServiceKey(binding), DurableJobID: jobs.StackKitServiceActionJobID(t.tenant, t.owner, key), ServiceActionDigest: hex.EncodeToString(fingerprint[:]), Application: binding}
}

// adoptionServiceKey is the workload the in-place profile is bound to; a
// Stack it request names its container and own application instead.
func adoptionServiceKey(binding *jobs.ApplicationLifecycleBinding) string {
	if binding != nil && binding.Profile != "" {
		return ""
	}
	return "smart-home"
}

type serviceAdoptionAvailability struct {
	// Route is the way an unmanaged installation can come under kombify.
	Route *adoptionRoute `json:"route,omitempty"`
	// StackIt is the own-application adoption of an unmanaged container.
	StackIt            *stackItAvailability `json:"stack_it,omitempty"`
	PreviewAvailable   bool                 `json:"preview_available"`
	ExecutionAvailable bool                 `json:"execution_available"`
	ReleaseAvailable   bool                 `json:"release_available"`
	// AdoptionID is the exact opaque adoption grant identity of this adopted
	// installation, projected only to the authenticated owner of its server so
	// release requests bind to one exact adoption grant.
	AdoptionID string `json:"adoption_id,omitempty"`
	// ConsentRequired is an adopted application nobody approved the rights for.
	ConsentRequired bool `json:"consent_required,omitempty"`
	// ConsentGiven is an approval on record. It can be looked at and narrowed
	// while the application is locked or no release is admitted.
	ConsentGiven bool `json:"consent_given,omitempty"`
	// WithheldRights are the power actions kombify may not carry out on it.
	WithheldRights []string `json:"withheld_rights,omitempty"`
	ProfileRef     string   `json:"profile_ref,omitempty"`
	ReasonCode     string   `json:"reason_code,omitempty"`
}

func (h *serviceRuntimeHandlers) adoptionAvailability(ctx context.Context, s controlplane.ServiceRuntime, server *controlplane.ServerRuntime, admission func() (*agentpb.StackKitReleasePin, error)) serviceAdoptionAvailability {
	a := serviceAdoptionAvailability{ReasonCode: "application_adoption_unavailable"}
	var route adoptionRoute
	if s.ManagementState == "observed" {
		rows := h.resolverFor(ctx).listed(ctx, s.TenantID, s.StackID)
		if inPlaceAdoptionProfile(s) && !listedAdoptionSource(server, s, rows, h.now()) {
			a.ReasonCode = "server_not_current"
			return a
		}
		route = h.serviceAdoptionRoute(ctx, s, server, rows)
		a.StackIt = h.stackItAvailabilityFor(ctx, s, route)
		if ownApplicationNameOf(s) == "" {
			a.Route = &route
		}
	}
	if s.ManagementState == "observed" && !inPlaceAdoptionProfile(s) {
		a.ReasonCode = route.ReasonCode
		return a
	}
	if s.ManagementState != "observed" && !adoptedApplication(&s) {
		return a
	}
	if !applicationContainerPattern.MatchString(jobs.ApplicationContainerIdentity(&s)) {
		a.ReasonCode = "application_source_identity_unavailable"
		return a
	}
	if adoptedApplication(&s) {
		a.ConsentRequired = h.adoptedWithoutConsent(ctx, &s)
		a.ConsentGiven = !a.ConsentRequired
		a.WithheldRights = withheldRights(&s, a.ConsentGiven)
		if grant := jobs.ApplicationAdoptionGrant(&s); grant != "" && jobs.ApplicationPlanDigest(&s) != "" && h.adoptionOwnerMatches(ctx, s, server) {
			a.AdoptionID = grant
		}
	}
	if admission == nil {
		return a
	}
	if _, err := admission(); err != nil {
		return a
	}
	a.ProfileRef = stackkitcommand.HomeAssistantAdoptionProfile
	if s.ManagementState == "observed" {
		a.ProfileRef = route.ProfileRef
		a.ExecutionAvailable = route.Mode == adoptionModeInPlace
		a.PreviewAvailable = a.ExecutionAvailable || route.InstallationType == detectedProfileHAOS || route.InstallationType == detectedProfileSupervised
		a.ReasonCode = route.ReasonCode
	}
	if adoptedApplication(&s) && !s.MutationLock.Locked() {
		if jobs.ApplicationAdoptionGrant(&s) == "" || jobs.ApplicationPlanDigest(&s) == "" {
			a.ReasonCode = "application_adoption_id_missing"
		} else if a.AdoptionID != "" {
			a.ReleaseAvailable = true
			a.ReasonCode = ""
		}
	}
	return a
}

func (h *serviceRuntimeHandlers) adoptionOwnerMatches(ctx context.Context, s controlplane.ServiceRuntime, server *controlplane.ServerRuntime) bool {
	if h == nil || h.stacks == nil {
		return false
	}
	subject := identity.FromContext(ctx)
	if subject == nil || !subject.IsAuthenticated() || strings.TrimSpace(subject.UserID) == "" {
		return false
	}
	ownerID := strings.TrimSpace(subject.UserID)
	tenantID, err := tenantguard.TenantScope(strings.TrimSpace(subject.OrgID), ownerID, "homelab.services.adoption")
	if err != nil || tenantID == "" {
		return false
	}
	if server == nil || strings.TrimSpace(s.TenantID) == "" || strings.TrimSpace(s.StackID) == "" ||
		s.TenantID != tenantID || server.TenantID != tenantID ||
		server.StackID != s.StackID ||
		!serviceOnOwnedServer(s, server, ownerID) {
		return false
	}
	stack, err := h.stacks.GetStack(ctx, tenantID, s.StackID)
	if err != nil || stack == nil || stack.DeletedAt != nil ||
		stack.ID != s.StackID || stack.TenantID != tenantID ||
		strings.TrimSpace(stack.OwnerSubjectID) != ownerID {
		return false
	}
	return true
}
