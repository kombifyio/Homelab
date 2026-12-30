package orchestrator

import (
	"context"
	"fmt"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// StartRestoreCheck starts the restore test of one server that Homelab repeats by
// itself, or that requestedBy asked for, as the job with the id its claim chose. A
// backup that is proven to
// come back is part of every home (D-2026-12-21-17): the test changes nothing on
// the server and removes its own copy, so it needs no approval of its own.
// agentID is the server the schedule judged: when the home has another one by
// now, nothing starts.
//
// Each server of a Modern Homelab proves its own backup, named by nodeRef. The
// test of the Cloud server also needs Home, which approves it.
func (o *Orchestrator) StartRestoreCheck(ctx context.Context, tenantID, ownerID, stackID, nodeRef, agentID, jobID, requestedBy string) error {
	request, err := o.resolveBackupNode(ctx, tenantID, ownerID, stackID, nodeRef)
	if err != nil {
		return err
	}
	if jobID == "" {
		return fmt.Errorf("the restore test of stack %s has no job id", stackID)
	}
	if agentID == "" || request.AgentID != agentID {
		return fmt.Errorf("stack %s has another server than the one judged for its restore test", stackID)
	}
	request.Operation, request.OwnerApproved, request.ScheduledRestoreCheck = jobs.StackKitLifecycleRestoreDrill, true, true
	request.SelfStartedJobID, request.RestoreCheckRequestedBy = jobID, requestedBy
	_, err = o.EnqueueStackKitLifecycle(ctx, request)
	return err
}

// CloseRestoreDrill closes the restore operation that a restore test or the
// failed copy of a server restore left open on the server with this agent. Who
// asked for either approved closing it as well.
func (o *Orchestrator) CloseRestoreDrill(ctx context.Context, tenantID, ownerID, stackID, nodeRef, agentID, jobID, operationID string) error {
	request, err := o.resolveBackupNode(ctx, tenantID, ownerID, stackID, nodeRef)
	if err != nil {
		return err
	}
	if jobID == "" || operationID == "" {
		return fmt.Errorf("closing a restore of stack %s needs its job and the operation", stackID)
	}
	if agentID == "" || request.AgentID != agentID {
		return fmt.Errorf("stack %s has another server than the one with the open restore", stackID)
	}
	request.Operation, request.OwnerApproved, request.SelfStartedJobID = jobs.StackKitLifecycleBackupRestoreAbandon, true, jobID
	request.RestoreOperationID = operationID
	_, err = o.EnqueueStackKitLifecycle(ctx, request)
	return err
}

// reserveSelfStartedJob puts a job Homelab starts by itself on record in one
// write. A scheduled restore test gets the id its claim knows, its input and the
// mark that keeps every boot from taking it up. So there is never a job of a test
// that its schedule cannot find and close, however this process ends.
func (o *Orchestrator) reserveSelfStartedJob(ctx context.Context, stack *orchestratorStack, request jobs.StackKitLifecycleRequest, result map[string]any) (string, bool, error) {
	if o.jobStore == nil || stack.tenantID == "" || request.SelfStartedJobID == "" {
		return "", false, fmt.Errorf("%w: a job Homelab starts by itself needs its id and a durable job store", ErrStackKitLifecycleUnavailable)
	}
	prepared := &jobs.Job{ID: request.SelfStartedJobID, Type: jobs.JobTypeStackKitLifecycle, TargetID: stack.id, Payload: jobs.StackKitLifecyclePayload(request)}
	jobs.CaptureJobAuthorization(ctx, prepared, stack.tenantID, stack.ownerID)
	queued := "Queued the scheduled restore test"
	if request.RestoreCheckRequestedBy != "" {
		queued = "Queued the requested restore test"
	}
	if request.UndoneChangeID != "" {
		queued = "Queued undoing the last change of the server"
	} else {
		// A restore test gives account of itself once it ran.
		result = nil
	}
	if request.Operation == jobs.StackKitLifecycleBackupRestoreAbandon {
		queued = "Queued closing an earlier restore"
	}
	created, err := o.jobStore.CreateJob(ctx, controlplane.UpsertJobRequest{
		ID: prepared.ID, TenantID: stack.tenantID, StackID: stack.id, Type: string(prepared.Type), State: persistentStatePending,
		Step: queued, Message: queued, Payload: redactedJobPayloadForRecovery(prepared.Payload), Result: result,
	})
	if err != nil {
		return "", false, fmt.Errorf("put a job Homelab starts by itself on record: %w", err)
	}
	return created.ID, false, nil
}
