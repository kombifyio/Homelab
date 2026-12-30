package routes

import (
	"errors"
	"net/http"
	"strconv"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Closing an application update (platform-bw2gnw). A successful update keeps
// the data its checkpoint retained, so the person can return to the prior
// release and data, until one of three things closes the release operation:
//
//   - accept_update {operation_id} finalizes it (StackKits
//     application-release.finalize: the retained copy is removed);
//   - rollback_update {operation_id} returns the application to the prior
//     release and its checkpoint data, applies, verifies and finalizes that
//     (application-release.rollback; data written since the checkpoint is
//     discarded);
//   - the next update of the same application accepts the applied update it
//     moves from on the node itself.
//
// Homelab has no acceptance deadline for a managed application update, so
// nothing is finalized on a timer: the retained copy stays until the person,
// an agent acting for them or the next update closes it, exactly like the
// data checkpoint of an own-application tag update. A guided database move
// closes the same way on the database component. Both actions are
// owner-scoped like every service action, run as owner-approved lifecycle
// jobs on the service's node (no approval card: they are reversible changes
// inside the person's own office, D-2026-11-20-06), and are admitted only
// while the stack's pinned StackKits release catalog dispatches them.
const (
	serviceActionRollbackUpdate = "rollback_update"
	serviceActionAcceptUpdate   = "accept_update"

	reasonApplicationReleaseOperationInvalid = "application_release_operation_invalid"

	// applicationReleaseOwnerScan bounds the stack's job history read for the
	// update a release operation belongs to. An update waits for its owner
	// without a deadline, so the read reaches far back.
	applicationReleaseOwnerScan = 1000
)

// applicationReleaseCloseStep maps the two closing actions to their release
// step; any other action maps to "".
func applicationReleaseCloseStep(action string) string {
	switch action {
	case serviceActionRollbackUpdate:
		return stackkitcommand.ApplicationReleaseStepRollback
	case serviceActionAcceptUpdate:
		return stackkitcommand.ApplicationReleaseStepFinalize
	}
	return ""
}

// applicationReleaseClose enqueues one rollback or finalize of a release
// operation an update of this service returned, along the managed job path
// of applicationUpdate: replay from the durable receipt, the owner
// guardrails, a fresh target, maintenance, the catalog, one active action per
// service. Components of one application share its use case, so an operation
// recorded for another service is refused here; the node refuses an operation
// of another use case.
func (h *serviceRuntimeHandlers) applicationReleaseClose(e *httpx.Event, tenantID, ownerID, idempotencyKey string, service *controlplane.ServiceRuntime, stack *controlplane.Stack, request serviceActionRequest) error {
	step := applicationReleaseCloseStep(request.Action)
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged || adoptedApplication(service) {
		return applicationUpdateRefusal(e, "service_update_unavailable")
	}
	if !stackkitcommand.ValidApplicationReleaseOperationID(request.OperationID) {
		return applicationUpdateRefusal(e, reasonApplicationReleaseOperationInvalid)
	}
	digest := serviceActionDigest(request.expectedServerID, []string{
		tenantID, service.ID, request.Action, strconv.FormatInt(request.ExpectedInventoryRevision, 10), request.OperationID,
	})
	lifecycleRequest := jobs.StackKitLifecycleRequest{
		StackID: stack.ID, StackKitInstanceID: stack.StackKitInstanceID, TenantID: tenantID, OwnerID: ownerID,
		Operation: jobs.StackKitLifecycleApplicationUpdate, OwnerApproved: true, ServiceKey: serviceActionControlKey(service), ServiceID: service.ID,
		DurableJobID: jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey), ServiceActionDigest: digest,
		ApplicationReleaseStep: step, ApplicationOperationID: request.OperationID,
	}
	if err := h.refuseKeyHeldByServiceActionCard(e, tenantID, ownerID, idempotencyKey); err != nil {
		return err
	}
	if replayed, replayErr := h.replayServiceAction(e, tenantID, service, request.Action, lifecycleRequest); replayed || replayErr != nil {
		return replayErr
	}
	if service.MutationLock.Locked() {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{
			"reason": "service_locked", "mutation_lock": serviceMutationLockResponse(service.MutationLock), "unlock_required_action": serviceActionUnfreeze,
		})
	}
	sources := serviceGroupLockSources(*service)
	if len(sources) == 0 {
		// Closing changes the application's data on the node, so a lock on any
		// of its components refuses it. An unreadable lock state refuses too.
		rows, rowsErr := h.store.ListServiceRuntimes(e.Request.Context(), tenantID, stack.ID, "")
		if rowsErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read service lock state", nil)
		}
		components := applicationComponents(*service, rows)
		for i := range components {
			if components[i].MutationLock.Locked() {
				sources = append(sources, components[i].ID)
			}
		}
	}
	if len(sources) != 0 {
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
	if step == stackkitcommand.ApplicationReleaseStepRollback {
		// A rollback regenerates and applies the node's plan, like the update
		// it reverses, so an owner guardrail on any service of the stack
		// refuses it.
		if lockedErr := h.refuseLockedStackServices(e, tenantID, stack.ID); lockedErr != nil {
			return lockedErr
		}
	}
	useCase := h.closingUseCase(e.Request.Context(), *service, applicationNaming(e.Request.Context(), tenantID, target.server.WorkerID))
	if useCase == "" {
		return applicationUpdateRefusal(e, reasonApplicationUseCaseUnresolved)
	}
	if !h.catalogDispatches(e.Request.Context(), tenantID, stack.ID, stackkitcommand.ApplicationReleaseCatalogOperation(step)) {
		return applicationUpdateRefusal(e, reasonApplicationUpdateReleaseTooOld)
	}
	history, historyErr := h.jobs.ListJobsByStack(e.Request.Context(), tenantID, stack.ID, applicationReleaseOwnerScan)
	if historyErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect the release operation", nil)
	}
	if owner := applicationReleaseOwner(history, request.OperationID); owner != "" && owner != service.ID {
		return applicationUpdateRefusal(e, reasonApplicationReleaseOperationInvalid)
	}
	lifecycleRequest.AgentID = target.server.WorkerID
	lifecycleRequest.StackKit = target.stackKit
	lifecycleRequest.UseCase = useCase
	return h.enqueueServiceAction(e, tenantID, stack.ID, service, request.Action, lifecycleRequest)
}

// applicationReleaseOwner is the service whose recorded update or database move
// returned a release operation, or "" when no recorded job names it. A job
// that closes an operation, or was refused by an open one, does not own it.
func applicationReleaseOwner(history []controlplane.Job, operationID string) string {
	for i := range history {
		receipt, _ := history[i].Result["service_action_receipt"].(map[string]any)
		outcome, _ := history[i].Result[jobs.ApplicationUpdateResultField].(map[string]any)
		if stringFromAnyMap(receipt, "action") != jobs.StackKitLifecycleApplicationUpdate || stringFromAnyMap(receipt, "release_step") != "" ||
			stringFromAnyMap(outcome, "operation_id") != operationID {
			continue
		}
		if owner := stringFromAnyMap(receipt, "service_id"); owner != "" {
			return owner
		}
	}
	return ""
}

// One Idempotency-Key names one operation (platform-po08g7). A service action
// reserves one of two durable records under the same derived identity: the
// lifecycle job of an application update, rollback or finalize, or the
// governed action card of every other change (the unversioned stack update
// included). Each path refuses a key the other record already holds, so a
// retry with a reused key never starts a second, different operation.

// refuseKeyHeldByServiceActionCard refuses a job-path action whose
// Idempotency-Key already reserved a governed action card.
func (h *serviceRuntimeHandlers) refuseKeyHeldByServiceActionCard(e *httpx.Event, tenantID, ownerID, idempotencyKey string) error {
	if h.actionCards == nil || h.actionCards.Authority == nil {
		// No card can have been reserved without the card authority.
		return nil
	}
	_, err := h.actionCards.Authority.Get(e.Request.Context(), tenantID, ownerID, serviceActionCardIdentityFor(tenantID, ownerID, idempotencyKey).card)
	if errors.Is(err, actions.ErrCardNotFound) {
		return nil
	}
	if err != nil {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	return idempotencyKeyReused(e)
}

// refuseKeyHeldByServiceActionJob refuses a card-path action whose
// Idempotency-Key already reserved a lifecycle job.
func (h *serviceRuntimeHandlers) refuseKeyHeldByServiceActionJob(e *httpx.Event, tenantID, ownerID, idempotencyKey string) error {
	_, err := h.jobs.GetJob(e.Request.Context(), tenantID, jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey))
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err != nil {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	return idempotencyKeyReused(e)
}

func idempotencyKeyReused(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
}
