package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	servicePilotLogActionSeed  = "seed"
	servicePilotLogActionClear = "clear"
)

type servicePilotLogRequest struct {
	Action                    string `json:"action"`
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	SeedID                    string `json:"seed_id,omitempty"`
}

// pilotLog queues a typed StackKits seed or clear job for one managed
// service's log on a test fixture (platform-txr5og). Reachable only when the
// caller holds a Gateway-signed, request-bound positive decision for the
// homelab.pilot.log.seed feature flag (never gated by staff or admin roles).
func (h *serviceRuntimeHandlers) pilotLog(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.pilot_log")
	if tenantErr != nil {
		return tenantErr
	}
	if !features.PilotLogSeedEnabled(e.Request.Context(), ownerID, tenantID) {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Pilot log seeding is not enabled for this identity", map[string]any{
			"reason_code": "pilot_log_seed_disabled",
		})
	}
	if h.orch == nil || h.jobs == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed service control is unavailable", nil)
	}
	serviceID, idempotencyKey, body, decodeErr := decodeServicePilotLogRequest(e)
	if decodeErr != nil {
		return decodeErr
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load service", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && !isInstanceOwner && stack.OwnerSubjectID != ownerID) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to authorize service", nil)
	}
	if refusal := tenantguard.RequireChangePlan(e.Request.Context(), tenantID, ownerID); refusal != nil {
		return refusal
	}
	expectedServerID := strings.TrimSpace(e.Request.URL.Query().Get("expected_server_id"))
	if expectedServerID != "" {
		placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
		if placement.TargetKind != serviceregistry.TargetKindServer || service.ServerID != expectedServerID {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service placement changed", map[string]any{"reason_code": "service_server_changed"})
		}
	}

	operation := jobs.StackKitLifecycleServicePilotLogSeed
	actionName := "pilot_log_seed"
	if body.Action == servicePilotLogActionClear {
		operation = jobs.StackKitLifecycleServicePilotLogClear
		actionName = "pilot_log_clear"
	}
	digest := serviceActionDigest(expectedServerID, []string{
		tenantID, serviceID, actionName, strconv.FormatInt(body.ExpectedInventoryRevision, 10), body.SeedID,
	})
	lifecycleRequest := jobs.StackKitLifecycleRequest{
		StackID:             stack.ID,
		StackKitInstanceID:  stack.StackKitInstanceID,
		TenantID:            tenantID,
		OwnerID:             ownerID,
		Operation:           operation,
		OwnerApproved:       true,
		ServiceKey:          serviceActionControlKey(service),
		PilotSeedID:         body.SeedID,
		ServiceID:           service.ID,
		DurableJobID:        jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey),
		ServiceActionDigest: digest,
	}
	if replayed, replayErr := h.replayServiceAction(e, tenantID, service, actionName, lifecycleRequest); replayed || replayErr != nil {
		return replayErr
	}
	if service.MutationLock.Locked() {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{
			"reason":                 "service_locked",
			"mutation_lock":          serviceMutationLockResponse(service.MutationLock),
			"unlock_required_action": serviceActionUnfreeze,
		})
	}
	if sources := serviceGroupLockSources(*service); len(sources) != 0 {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application control is locked", map[string]any{
			"reason_code": "application_control_locked", "unlock_required_action": serviceActionUnfreeze, "unlock_service_ids": sources,
		})
	}
	// Validate target freshness, connection, inventory revision, and that the
	// managed service declares `logs` (and `restart` for clear, which recreates
	// the component container) in its allowed actions.
	target, targetErr := h.validateServiceActionTarget(e, tenantID, service, stack, serviceActionRequest{
		Action:                    serviceActionLogs,
		ExpectedInventoryRevision: body.ExpectedInventoryRevision,
	})
	if targetErr != nil {
		return targetErr
	}
	if body.Action == servicePilotLogActionClear && !containsString(serviceRuntimeAllowedActions(service.Capabilities, service.MutationLock.Locked()), serviceActionRestart) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", nil)
	}
	if maintenanceErr := refuseDuringServerMaintenance(e, h.servers, tenantID, controlplane.ServerMaintenanceScope{
		ServerID: target.server.ID, AgentID: target.server.WorkerID,
	}); maintenanceErr != nil {
		return maintenanceErr
	}
	lifecycleRequest.AgentID = target.server.WorkerID
	lifecycleRequest.StackKit = target.stackKit
	return h.enqueueServiceAction(e, tenantID, stack.ID, service, actionName, lifecycleRequest)
}

func decodeServicePilotLogRequest(e *httpx.Event) (string, string, servicePilotLogRequest, error) {
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if serviceID == "" || idempotencyKey == "" || len(idempotencyKey) > 128 {
		return "", "", servicePilotLogRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Service ID and a bounded Idempotency-Key are required", nil)
	}
	var body servicePilotLogRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		return "", "", servicePilotLogRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", "", servicePilotLogRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Request body must contain one JSON document", nil)
	}
	body.Action = strings.ToLower(strings.TrimSpace(body.Action))
	if body.Action != servicePilotLogActionSeed && body.Action != servicePilotLogActionClear {
		return "", "", servicePilotLogRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Action must be seed or clear", nil)
	}
	if body.Action == servicePilotLogActionSeed {
		if !stackkitcommand.ValidPilotSeedID(body.SeedID) {
			return "", "", servicePilotLogRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "seed_id must be 8..64 characters of A-Z, a-z, 0-9, _ or -", nil)
		}
	} else if body.SeedID != "" {
		return "", "", servicePilotLogRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "seed_id is only valid for seed", nil)
	}
	return serviceID, idempotencyKey, body, nil
}
