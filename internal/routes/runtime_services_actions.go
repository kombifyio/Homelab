package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
)

type serviceActionRequest struct {
	expectedServerID          string
	Action                    string `json:"action"`
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	Limit                     int32  `json:"limit,omitempty"`
	Cursor                    string `json:"cursor,omitempty"`
	// Version and Digest select the application release of an `update` whose
	// fact is `application_update` (one application, not the stack) or the
	// database version of one whose fact is `database_upgrade`;
	// AcknowledgeUntested accepts an untested release on the owner's own
	// responsibility, and AdvisoryID names the high advisory a security fix
	// closes (offered in every update setting).
	Version             string `json:"version,omitempty"`
	Digest              string `json:"digest,omitempty"`
	AcknowledgeUntested bool   `json:"acknowledge_untested,omitempty"`
	AdvisoryID          string `json:"advisory_id,omitempty"`
	// TestFault (verify | rollback) forces the failure of an application
	// update after it started, for a fixture journey: only a named test
	// identity in its test tenant may set it (applicationUpdate), and the
	// issued capability carries it signed. It is deliberately not part of the
	// published contract or any tool schema.
	TestFault string `json:"test_fault,omitempty"`
	// OperationID names the release operation an application update
	// returned (application_update_outcome.operation_id) that
	// rollback_update returns from or accept_update finalizes.
	OperationID string `json:"operation_id,omitempty"`
}

type serviceActionResponse struct {
	JobID string `json:"job_id"`
	// ActionCardID is set when the action runs as a governed action card;
	// JobID is then that card's execution identity.
	ActionCardID string `json:"action_card_id,omitempty"`
	ServiceID    string `json:"service_id"`
	Action       string `json:"action"`
	Status       string `json:"status"`
}

// action changes one managed service. A log read is not an action: it has
// its own read operation, requestLogs.
func (h *serviceRuntimeHandlers) action(e *httpx.Event) error {
	return h.serviceRequest(e, "homelab.services.actions", decodeServiceActionRequest)
}

func (h *serviceRuntimeHandlers) serviceRequest(
	e *httpx.Event,
	scope string,
	decode func(*httpx.Event) (string, string, serviceActionRequest, bool, error),
) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, scope)
	if tenantErr != nil {
		return tenantErr
	}
	serviceID, idempotencyKey, request, lockAction, requestErr := decode(e)
	if requestErr != nil {
		return requestErr
	}
	// The owner's lock is only a record: it can be set and lifted without any
	// connection to the server.
	if !lockAction && (h.orch == nil || h.jobs == nil) {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed service control is unavailable", nil)
	}
	approvedUnlock, _ := e.Request.Context().Value(ownerApprovedUnlockKey{}).(bool)
	if approvedUnlock && request.Action != serviceActionUnfreeze {
		return httpx.Forbidden(e, "Only unlocking a service is available on this route")
	}
	if faultErr := refuseApplicationTestFault(e, request, ownerID, tenantID); faultErr != nil {
		return faultErr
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
	// The Gateway pins an action and a log request of a server-bound caller to
	// the server it verified (`expected_server_id`, see
	// inventoryMCPServerBoundOperations); a service placed elsewhere is refused
	// before anything is queued.
	request.expectedServerID = e.Request.URL.Query().Get("expected_server_id")
	if err := rejectServiceOffPinnedServer(e, service, request.expectedServerID); err != nil {
		return err
	}
	if lockAction {
		// An instance administrator can inspect another person's service, but
		// only its owner can remove the lock, directly or by approving this call.
		if request.Action == serviceActionUnfreeze && (ownerID != stack.OwnerSubjectID || (!approvedUnlock && !inventoryOwnerInPerson(e))) {
			return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can lift the lock of this service", map[string]any{"reason_code": "owner_confirmation_required"})
		}
		return h.applyMutationLock(e, tenantID, ownerID, service, request.Action, request.expectedServerID)
	}
	if request.Action == serviceActionUpdate && request.Version != "" {
		return h.applicationUpdate(e, tenantID, ownerID, idempotencyKey, service, stack, request)
	}
	if applicationReleaseCloseStep(request.Action) != "" {
		return h.applicationReleaseClose(e, tenantID, ownerID, idempotencyKey, service, stack, request)
	}
	digest := serviceActionDigest(request.expectedServerID, []string{
		tenantID, serviceID, request.Action, strconv.FormatInt(request.ExpectedInventoryRevision, 10),
		strconv.FormatInt(int64(request.Limit), 10), request.Cursor,
	})
	// Every agent-executed mutation is one governed action card; `logs` is
	// the only action that stays a (read) job.
	useCard := serviceActionUsesCard(request.Action)
	var lifecycleRequest jobs.StackKitLifecycleRequest
	if useCard {
		if err := h.authorizeServiceAction(e, tenantID, ownerID, service, request.Action); err != nil {
			return err
		}
		if keyErr := h.refuseKeyHeldByServiceActionJob(e, tenantID, ownerID, idempotencyKey); keyErr != nil {
			return keyErr
		}
		// Replay before validating the target: a lost-response retry must
		// return the existing card even though the first attempt already
		// moved the inventory revision, locked the service or lost its agent
		// connection.
		if replayed, replayErr := h.replayServiceActionCard(e, tenantID, ownerID, idempotencyKey, digest, service, request.Action); replayed || replayErr != nil {
			return replayErr
		}
	} else {
		if keyErr := h.refuseKeyHeldByServiceActionCard(e, tenantID, ownerID, idempotencyKey); keyErr != nil {
			return keyErr
		}
		lifecycleRequest = jobs.StackKitLifecycleRequest{
			StackID: stack.ID, StackKitInstanceID: stack.StackKitInstanceID, TenantID: tenantID, OwnerID: ownerID,
			Operation: jobs.StackKitLifecycleServiceLogs, ServiceKey: serviceActionControlKey(service),
			LogTail: request.Limit, LogCursor: request.Cursor, ServiceID: service.ID,
			DurableJobID: jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey), ServiceActionDigest: digest,
		}
		if replayed, replayErr := h.replayServiceAction(e, tenantID, service, request.Action, lifecycleRequest); replayed || replayErr != nil {
			return replayErr
		}
	}
	// Fail-closed: an owner guardrail refuses every agent-executed mutation.
	// Reads stay open, so `logs` is still how an owner inspects a frozen service.
	if service.MutationLock.Locked() && serviceMutatingActions[request.Action] {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{
			"reason":                 "service_locked",
			"mutation_lock":          serviceMutationLockResponse(service.MutationLock),
			"unlock_required_action": serviceActionUnfreeze,
		})
	}
	if sources := serviceGroupLockSources(*service); len(sources) != 0 && serviceMutatingActions[request.Action] {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application control is locked", map[string]any{
			"reason_code": "application_control_locked", "unlock_required_action": serviceActionUnfreeze, "unlock_service_ids": sources,
		})
	}
	target, targetErr := h.validateServiceActionTarget(e, tenantID, service, stack, request)
	if targetErr != nil {
		return targetErr
	}
	if maintenanceErr := refuseDuringServerMaintenance(e, h.servers, tenantID, controlplane.ServerMaintenanceScope{
		ServerID: target.server.ID, AgentID: target.server.WorkerID,
	}); maintenanceErr != nil {
		return maintenanceErr
	}
	if request.Action == serviceActionUpdate {
		// An update is the stack upgrade to the pinned StackKits release. It
		// rewrites every service of the stack, so a locked sibling refuses it.
		if lockedErr := h.refuseLockedStackServices(e, tenantID, stack.ID); lockedErr != nil {
			return lockedErr
		}
	}
	if useCard {
		return h.executeServiceActionCard(e, tenantID, ownerID, idempotencyKey, digest, service, stack, target.server, request.Action, request.ExpectedInventoryRevision)
	}
	lifecycleRequest.AgentID = target.server.WorkerID
	lifecycleRequest.StackKit = target.stackKit
	return h.enqueueServiceAction(e, tenantID, stack.ID, service, request.Action, lifecycleRequest)
}

// authorizeServiceAction is the plan gate of one governed service action. A
// backup is part of no plan, and neither is an update of the home that brings a
// security fix for this server.
func (h *serviceRuntimeHandlers) authorizeServiceAction(e *httpx.Event, tenantID, ownerID string, service *controlplane.ServiceRuntime, action string) error {
	ctx := e.Request.Context()
	switch {
	case action == serviceActionBackup:
		return nil
	case action != serviceActionUpdate && adoptedApplication(service):
		// An adopted application's power action operates the owner's server.
		if err := authorizeOwnerServerOperate(ctx, h.policy, h.servers, inventoryScope{tenantID: tenantID, ownerID: ownerID}, service.ServerID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
		return refuseWithoutConsent(e, service, tenantID, ownerID, action)
	}
	refusal := tenantguard.RequireChangePlan(ctx, tenantID, ownerID)
	if refusal != nil && action == serviceActionUpdate {
		if updates, ok := h.orch.(homeUpdatesWithoutPlan); ok && homeUpdateWithoutPlan(ctx, updates, h.servers, tenantID, ownerID, service.ServerID) {
			return nil
		}
	}
	return refusal
}

// homeUpdatesWithoutPlan knows whether a server's pending StackKits release is a
// security update of the home, which needs no plan.
type homeUpdatesWithoutPlan interface {
	StackKitsUpdateWithoutPlan(ctx context.Context, tenantID, ownerID, workerID, targetRelease string) bool
}

func homeUpdateWithoutPlan(ctx context.Context, updates homeUpdatesWithoutPlan, servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}, tenantID, ownerID, serverID string) bool {
	if updates == nil || servers == nil {
		return false
	}
	server, err := servers.GetServerRuntime(ctx, tenantID, strings.TrimSpace(serverID))
	return err == nil && server != nil && updates.StackKitsUpdateWithoutPlan(ctx, tenantID, ownerID, strings.TrimSpace(server.WorkerID), "")
}

func decodeServiceActionRequest(e *httpx.Event) (string, string, serviceActionRequest, bool, error) {
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if serviceID == "" || idempotencyKey == "" || len(idempotencyKey) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Service ID and a bounded Idempotency-Key are required", nil)
	}
	var request serviceActionRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Request body must contain one JSON document", nil)
	}
	request.Action = strings.ToLower(strings.TrimSpace(request.Action))
	if request.Action == serviceActionLogs {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Logs are a read: request them with POST /api/v1/registry/services/{serviceId}/logs", nil)
	}
	if !serviceActionVocabulary[request.Action] {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Action must be start, stop, restart, update, rollback_update, accept_update, backup, freeze, or unfreeze", nil)
	}
	lockAction := request.Action == serviceActionFreeze || request.Action == serviceActionUnfreeze
	// The guardrail is a control-plane fact, not an observation of the runtime.
	// Binding it to an inventory revision would imply a runtime guarantee we do
	// not make - and would make a service unlockable exactly when its agent is
	// unreachable, which is when an owner most wants to freeze it.
	if lockAction && request.ExpectedInventoryRevision != 0 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "expected_inventory_revision is not applicable to freeze and unfreeze", nil)
	}
	if request.Limit != 0 || strings.TrimSpace(request.Cursor) != "" {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "limit and cursor belong to the logs request", nil)
	}
	request.Version, request.Digest, request.AdvisoryID = strings.TrimSpace(request.Version), strings.TrimSpace(request.Digest), strings.TrimSpace(request.AdvisoryID)
	request.TestFault = strings.TrimSpace(request.TestFault)
	request.OperationID = strings.TrimSpace(request.OperationID)
	// The request digest joins its parts with NUL, so no part may carry one.
	for _, part := range []string{request.Version, request.Digest, request.AdvisoryID, request.TestFault, request.OperationID} {
		if strings.ContainsRune(part, 0) {
			return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
		}
	}
	if request.TestFault != "" && (request.Action != serviceActionUpdate || request.Version == "" || !jobs.ValidApplicationTestFault(request.TestFault)) {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "test_fault is verify or rollback and only valid for an application update", nil)
	}
	if request.Action != serviceActionUpdate && (request.Version != "" || request.Digest != "" || request.AcknowledgeUntested || request.AdvisoryID != "") {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "version, digest, acknowledge_untested and advisory_id are only valid for update", nil)
	}
	if (applicationReleaseCloseStep(request.Action) != "") != (request.OperationID != "") || len(request.OperationID) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "rollback_update and accept_update name exactly the operation_id the application update returned", nil)
	}
	if (request.Version == "") != (request.Digest == "") || (request.Version == "" && (request.AcknowledgeUntested || request.AdvisoryID != "")) ||
		len(request.Version) > 128 || len(request.Digest) > 80 || len(request.AdvisoryID) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "An application update names one version with its digest", nil)
	}
	return serviceID, idempotencyKey, request, lockAction, nil
}
