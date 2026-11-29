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
// data checkpoint of an own-application tag update. Both actions are
// owner-scoped like every service action, run as owner-approved lifecycle
// jobs on the service's node (no approval card: they are reversible changes
// inside the person's own office, D-2026-11-20-06), and are admitted only
// while the stack's pinned StackKits release catalog dispatches them.
const (
	serviceActionRollbackUpdate = "rollback_update"
	serviceActionAcceptUpdate   = "accept_update"

	reasonApplicationReleaseOperationInvalid = "application_release_operation_invalid"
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
// service. The node refuses an operation of another use case.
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
	if sources := serviceGroupLockSources(*service); len(sources) != 0 {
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
	useCase := applicationUpdateUseCase(stringFromAnyMap(service.Metadata, "image"))
	if useCase == "" {
		return applicationUpdateRefusal(e, reasonApplicationUseCaseUnresolved)
	}
	if !h.catalogDispatches(e.Request.Context(), tenantID, stack.ID, stackkitcommand.ApplicationReleaseCatalogOperation(step)) {
		return applicationUpdateRefusal(e, reasonApplicationUpdateReleaseTooOld)
	}
	lifecycleRequest.AgentID = target.server.WorkerID
	lifecycleRequest.StackKit = target.stackKit
	lifecycleRequest.UseCase = useCase
	return h.enqueueServiceAction(e, tenantID, stack.ID, service, request.Action, lifecycleRequest)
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
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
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
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	return idempotencyKeyReused(e)
}

func idempotencyKeyReused(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
}
