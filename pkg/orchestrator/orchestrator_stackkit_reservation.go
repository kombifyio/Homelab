package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

type RestoreActivationRequestConflict struct{ JobID, StackID string }

func (e *RestoreActivationRequestConflict) Error() string {
	return "Idempotency-Key belongs to another restore activation request"
}
func (e *RestoreActivationRequestConflict) Unwrap() error { return controlplane.ErrConflict }

// Replay reads an exact accepted intent before mutable runtime qualification.
// It never dispatches: RequeuePendingJobs alone takes up a pending row that a
// restart left without a process, from its stored payload and with a claim.
func (o *Orchestrator) ReplayRestoreActivationRequest(ctx context.Context, request jobs.StackKitLifecycleRequest) (string, bool, error) {
	if strings.ToLower(strings.TrimSpace(request.Operation)) != jobs.StackKitLifecycleBackupRestoreActivate || request.RestoreIdempotencyKeySHA256 == "" {
		return "", false, nil
	}
	if o == nil || o.jobStore == nil || request.DurableJobID != jobs.RestoreActivationJobIDForKeyHash(request.TenantID, request.OwnerID, request.RestoreIdempotencyKeySHA256) {
		return "", false, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, request.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: request.TenantID, OwnerID: request.OwnerID})
	if err != nil {
		return "", false, err
	}
	if stack.tenantID != request.TenantID || stack.ownerID != request.OwnerID {
		return "", false, controlplane.ErrNotFound
	}
	existing, err := o.jobStore.GetJob(ctx, request.TenantID, request.DurableJobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if existing.StackID != request.StackID || existing.Type != string(jobs.JobTypeStackKitLifecycle) || !jobs.MatchesRestoreActivationRequestReceipt(existing.Result, request) {
		conflict := &RestoreActivationRequestConflict{}
		if owned, ownedErr := o.findStackForJob(ctx, existing.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: request.TenantID, OwnerID: request.OwnerID}); ownedErr == nil && owned.ownerID == request.OwnerID {
			conflict.JobID = existing.ID
			conflict.StackID = existing.StackID
		}
		return "", false, conflict
	}
	return existing.ID, true, nil
}

// A fresh recovery job inherits the original admitted release and node from
// the existing durable activation job, not from caller-supplied pin metadata.
func (o *Orchestrator) originalRestoreActivationAdmission(ctx context.Context, req jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, map[string]interface{}, error) {
	if o.jobStore == nil || !strings.HasPrefix(req.ActivationOperationID, "restore-") {
		return req, nil, fmt.Errorf("%w: original durable restore activation is required", ErrStackKitLifecycleUnavailable)
	}
	originalID := strings.TrimPrefix(req.ActivationOperationID, "restore-")
	store, supported := o.jobStore.(controlplane.OriginalRestoreActivationStore)
	if !supported {
		return req, nil, fmt.Errorf("%w: exact original restore directory authority is unavailable", ErrStackKitLifecycleUnavailable)
	}
	original, err := store.GetOriginalRestoreActivation(ctx, req.TenantID, req.StackID, originalID)
	if err != nil || original == nil {
		return req, nil, fmt.Errorf("%w: original restore admission and directory are unavailable", ErrStackKitLifecycleUnavailable)
	}
	admission := original.Admission
	for key, expected := range map[string]string{
		"tenant_id": req.TenantID, "owner_id": req.OwnerID, "stack_id": req.StackID, "stackkit_instance_id": req.StackKitInstanceID,
		"agent_id": req.AgentID, "node_id": req.NodeID, "node_ref": req.NodeRef, "spec_path": req.SpecPath,
		"restore_result_id": req.RestoreResultID, "activation_operation_id": req.ActivationOperationID, "plan_hash": req.RestorePlanHash,
	} {
		if stringFromAny(admission[key]) != expected {
			return req, nil, fmt.Errorf("%w: original restore admission differs from current owner, node or selected result", ErrStackKitLifecycleUnavailable)
		}
	}
	bound := make(map[string]interface{}, len(admission))
	for key, value := range admission {
		bound[key] = value
	}
	// Legacy admissions are hydrated only in memory from this exact durable
	// original row. Current defaults never choose an original node journal.
	req.WorkingDirectory = original.WorkingDirectory
	bound["working_directory"] = original.WorkingDirectory
	return req, bound, nil
}

// StackKitLifecycleJobQueued reports whether this process's queue still holds
// the job. A durable pending job it does not hold was lost to a restart.
func (o *Orchestrator) StackKitLifecycleJobQueued(jobID string) bool {
	if o == nil || o.queue == nil {
		return false
	}
	_, queued := o.queue.Get(jobID)
	return queued
}

// selfStarted reports whether the job has the id its starter chose
// (SelfStartedJobID) and exists once.
func selfStarted(request jobs.StackKitLifecycleRequest) bool {
	return request.ScheduledRestoreCheck || request.UndoneChangeID != "" || request.Operation == jobs.StackKitLifecycleBackupRestoreAbandon
}

func (o *Orchestrator) reserveStackKitLifecycleJob(
	ctx context.Context,
	stack *orchestratorStack,
	request jobs.StackKitLifecycleRequest,
	prepared *jobs.Job,
) (string, bool, error) {
	if selfStarted(request) {
		return o.reserveSelfStartedJob(ctx, stack, request, prepared.Result)
	}
	if request.DurableJobID == "" {
		jobID, err := o.createJobRecordForStack(
			ctx, stack, prepared.ID, string(jobs.JobTypeStackKitLifecycle), "Queued typed StackKits "+request.Operation,
			prepared.Payload, prepared.Result,
		)
		return jobID, false, err
	}
	if o.jobStore == nil || strings.TrimSpace(stack.tenantID) == "" {
		return "", false, fmt.Errorf("%w: durable job store is required for service action idempotency", ErrStackKitLifecycleUnavailable)
	}
	reservation := controlplane.UpsertJobRequest{
		ID: request.DurableJobID, TenantID: stack.tenantID, StackID: stack.id,
		Type: string(jobs.JobTypeStackKitLifecycle), State: persistentStatePending,
		Step:         "Queued typed StackKits " + request.Operation,
		Message:      "Queued typed StackKits " + request.Operation,
		Result:       prepared.Result,
		Payload:      redactedJobPayloadForRecovery(prepared.Payload),
		ScheduledFor: time.Now().UTC(),
	}
	var created *controlplane.Job
	var err error
	if request.ServiceID != "" {
		serviceJobs, ok := o.jobStore.(controlplane.ServiceOperationJobStore)
		if !ok {
			return "", false, ErrStackKitLifecycleUnavailable
		}
		created, err = serviceJobs.CreateServiceOperationJob(ctx, reservation, request.ServiceID)
	} else {
		created, err = o.jobStore.CreateJob(ctx, reservation)
	}
	if errors.Is(err, controlplane.ErrServiceOperationBusy) {
		return "", false, fmt.Errorf("%w: %w", controlplane.ErrConflict, err)
	}

	if err == nil {
		return created.ID, false, nil
	}
	if !errors.Is(err, controlplane.ErrConflict) {
		return "", false, fmt.Errorf("reserve durable StackKits service action: %w", err)
	}
	existing, loadErr := o.jobStore.GetJob(ctx, stack.tenantID, request.DurableJobID)
	if controlplane.IsServiceActionReservationID(request.DurableJobID) && errors.Is(loadErr, controlplane.ErrNotFound) {
		return "", false, fmt.Errorf("%w: service action idempotency key belongs to another request", controlplane.ErrConflict)
	}
	if loadErr != nil {
		return "", false, fmt.Errorf("load durable StackKits service action: %w", loadErr)
	}
	matches := jobs.MatchesStackKitServiceActionReceipt(existing.Result, request)
	if request.Operation == jobs.StackKitLifecycleBackupRestoreActivate {
		matches = jobs.MatchesRestoreActivationRequestReceipt(existing.Result, request)
	}
	if request.RILOperation != nil {
		matches = jobs.MatchesRILStackKitOperationReceipt(existing.Result, request)
	}
	if request.WizardExtend != nil {
		matches = jobs.MatchesWizardExtendReceipt(existing.Result, request)
	}
	if existing.StackID != stack.id || !strings.EqualFold(existing.Type, string(jobs.JobTypeStackKitLifecycle)) || !matches {
		return "", false, fmt.Errorf("%w: service action idempotency key belongs to another request", controlplane.ErrConflict)
	}
	if request.Operation == jobs.StackKitLifecycleBackupRestoreActivate {
		id, replayed, replayErr := o.ReplayRestoreActivationRequest(ctx, request)
		return id, replayed, replayErr
	}
	if request.WizardExtend != nil {
		return o.replayWizardExtend(ctx, request)
	}
	// A row that was started before may have sent commands. RequeuePendingJobs
	// alone goes on with it, as an interrupted job with its own limits.
	if strings.EqualFold(existing.State, persistentStatePending) && existing.StartedAt == nil {
		if _, queued := o.queue.Get(existing.ID); !queued {
			// The durable receipt may have committed immediately before a process
			// crash. Rebuild the same in-memory job; StartJob's durable execution
			// claim prevents a second process from executing it concurrently.
			return existing.ID, false, nil
		}
	}
	return existing.ID, true, nil
}
