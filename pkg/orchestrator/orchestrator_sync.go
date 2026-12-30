package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/walletsync"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// enqueueWithSync enqueues a job and sets up progress synchronization.
func (o *Orchestrator) enqueueWithSync(job *jobs.Job, tenantID string) error {
	if !o.ownsJobType(job.Type) {
		return fmt.Errorf("job belongs to another runtime process")
	}
	tenantID = strings.TrimSpace(tenantID)
	if err := job.BindTenantID(tenantID); err != nil {
		return fmt.Errorf("bind durable job tenant: %w", err)
	}
	if err := o.ensureDurablePendingJob(job, tenantID); err != nil {
		return err
	}
	return o.enqueueReservedJob(job, tenantID)
}

// enqueueReservedJob wakes an already durable job. It never writes a
// second reservation or overwrites the payload of a racing worker.
func (o *Orchestrator) enqueueReservedJob(job *jobs.Job, tenantID string) error {
	// The job's persist guard exists before a worker can run it, so a
	// handler's own save right after Enqueue is ordered with the progress
	// loop's writes.
	guard, undo := o.registerJobPersistGuard(job.Snapshot().ID)
	// Enqueue first to ensure job exists before sync starts
	if err := o.queue.Enqueue(job); err != nil {
		undo()
		return err
	}

	// Start progress sync goroutine with proper tracking
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		o.syncJobProgress(job, strings.TrimSpace(tenantID), guard)
	}()

	return nil
}

func (o *Orchestrator) ensureDurablePendingJob(job *jobs.Job, tenantID string) error {
	if o.jobStore == nil || tenantID == "" || job == nil {
		return nil
	}
	snapshot := job.Snapshot()
	if snapshot.ID == "" || strings.TrimSpace(snapshot.TargetID) == "" || strings.TrimSpace(string(snapshot.Type)) == "" {
		return fmt.Errorf("durable job identity requires id, stack, and type")
	}
	recoveryPayload := redactedJobPayloadForRecovery(snapshot.Payload)
	if existing, err := o.jobStore.GetJob(o.ctx, tenantID, snapshot.ID); err == nil {
		if validateErr := validateDurablePendingJob(existing, snapshot); validateErr != nil {
			return validateErr
		}
		return o.persistJobRecoveryPayload(o.ctx, tenantID, snapshot.ID, recoveryPayload)
	} else if !errors.Is(err, controlplane.ErrNotFound) {
		return fmt.Errorf("load durable pending job: %w", err)
	}
	// Establish the stack projection once before creating a missing durable job.
	// Existing durable jobs already passed that authority boundary, so progress
	// heartbeats never need a second stack-read transaction every 500ms.
	o.ensureControlPlaneStackForJob(o.ctx, snapshot, tenantID)
	request := controlplane.UpsertJobRequest{
		ID: snapshot.ID, TenantID: tenantID, StackID: snapshot.TargetID, Type: string(snapshot.Type),
		State: persistentStatePending, Priority: snapshot.Priority, Progress: snapshot.Progress,
		Step: snapshot.Step, Message: snapshot.Message, Error: snapshot.Error, ErrorDetails: snapshot.ErrorDetails,
		Logs: controlPlaneJobLogs(snapshot.Logs), Result: projectedLegacyJobResult(snapshot),
		Payload: recoveryPayload, ScheduledFor: time.Now().UTC(),
	}
	if _, err := o.jobStore.CreateJob(o.ctx, request); err == nil {
		return nil
	} else if !errors.Is(err, controlplane.ErrConflict) {
		return fmt.Errorf("create durable pending job: %w", err)
	}
	existing, err := o.jobStore.GetJob(o.ctx, tenantID, snapshot.ID)
	if err != nil {
		return fmt.Errorf("load existing durable job: %w", err)
	}
	if validateErr := validateDurablePendingJob(existing, snapshot); validateErr != nil {
		return validateErr
	}
	return o.persistJobRecoveryPayload(o.ctx, tenantID, snapshot.ID, recoveryPayload)
}

// persistJobRecoveryPayload writes the redacted handler input to an already
// pending durable row so a restart can re-enqueue it. A conflict (missing or
// non-pending row) is not an error: the execution claim owns the row then.
func (o *Orchestrator) persistJobRecoveryPayload(ctx context.Context, tenantID, jobID string, payload map[string]any) error {
	if len(payload) == 0 {
		return nil
	}
	if err := o.jobStore.SetJobPayload(ctx, tenantID, jobID, payload); err != nil && !errors.Is(err, controlplane.ErrConflict) {
		return fmt.Errorf("persist job recovery payload: %w", err)
	}
	return nil
}

func validateDurablePendingJob(existing *controlplane.Job, snapshot jobs.JobSnapshot) error {
	if existing == nil {
		return fmt.Errorf("durable job is missing")
	}
	if existing.StackID != snapshot.TargetID || !strings.EqualFold(strings.TrimSpace(existing.Type), strings.TrimSpace(string(snapshot.Type))) ||
		canonicalEnrollmentJobState(existing.State) != persistentStatePending {
		return fmt.Errorf("%w: durable job %s belongs to another or active dispatch", controlplane.ErrConflict, snapshot.ID)
	}
	return nil
}

const (
	jobProgressSyncInterval     = 500 * time.Millisecond
	unchangedJobHeartbeatPeriod = time.Second
)

// syncJobProgress periodically syncs job progress to the canonical job store.
// It binds to the exact queued *jobs.Job instance so a fast replacement of a
// PersistenceSuppressed entry never leaves two sync goroutines racing on one ID.
func (o *Orchestrator) syncJobProgress(tracked *jobs.Job, tenantID string, guard *jobPersistGuard) {
	if tracked == nil {
		return
	}
	jobID := tracked.Snapshot().ID
	ticker := time.NewTicker(jobProgressSyncInterval)
	defer ticker.Stop()
	// The guard of this job instance lives as long as its projection; a
	// later instance of the same id registered its own, which this loop never
	// removes.
	defer o.releaseJobPersistGuard(jobID, guard)
	// New always sets a lifecycle context, so a nil o.ctx means a partially
	// constructed Orchestrator with no shutdown signal for this loop.
	// Dereferencing it in the select below panics in this goroutine (surfacing
	// under -race, where the goroutine is scheduled before the caller returns);
	// a detached progress loop must not run without that lifecycle.
	if o.ctx == nil {
		return
	}
	var lastPersisted jobs.JobSnapshot
	var lastPersistedAt time.Time
	hasPersisted := false
	terminalProjectionApplied := false

	for {
		select {
		case <-o.ctx.Done():
			// Shutdown cancels this loop and the job's own context at the same
			// instant. The queue reacts by marking the job cancelled in memory
			// (queue.go cancelJobInternal), but that state only ever reaches the
			// database through this loop -- which would otherwise be gone. The
			// row would then stay "running" forever, holding the per-stack
			// execution claim and stranding the stack with no error to show for
			// it. Take one last detached write on the way out.
			o.flushTerminalJobStateAfterShutdown(tracked, tenantID)
			return
		case <-ticker.C:
			job, ok := o.queue.Get(jobID)
			if !ok || job != tracked {
				return
			}
			snapshot := job.ProgressSnapshot()
			if snapshot.PersistenceSuppressed {
				o.log.Info("job_sync_detached_from_local_runtime", "job_id", snapshot.ID)
				return
			}
			// Local state becomes running just before the durable compare-and-set.
			// Do not let the periodic projector race that in-flight claim and
			// mistake its expected pending row for ownership by another process.
			if snapshot.ExecutionClaimPending {
				continue
			}

			controlPlaneSynced := true
			if tenantID != "" && o.jobStore != nil {
				// Keep the 500ms observation cadence so state changes still land
				// promptly, but do not rewrite the same JSON payload and logs on
				// every observation. The one-second floor still renews a live job
				// three times within the managed-decommission stale-running grace.
				unchanged := hasPersisted && sameJobSnapshot(lastPersisted, snapshot)
				if unchanged && time.Since(lastPersistedAt) < unchangedJobHeartbeatPeriod {
					continue
				}
				if err := o.persistControlPlaneJobSnapshotContext(o.ctx, snapshot, tenantID); errors.Is(err, controlplane.ErrConflict) {
					if current, ok := o.queue.Get(jobID); ok && jobSnapshotFenceAdvanced(snapshot, current.Snapshot()) {
						o.log.Debug("stale_job_snapshot_fenced_retrying_current_state", "job_id", snapshot.ID, "tenant_id", tenantID)
						continue
					}
					// The durable row belongs to another executor now. Returning
					// here used to stop only the reporting: the handler kept
					// running and kept driving real providers, so two processes
					// could act on one job - the thing the fence exists to
					// prevent - and updated_at froze on a job that was very much
					// alive, which is the one false positive the stale-job
					// abandon in abandon_stale_job.go could act on.
					detached := o.queue.DetachFencedExecutionIfUnchanged(
						snapshot.ID,
						snapshot,
						"Durable job execution was claimed by another process",
					)
					if !detached {
						if current, ok := o.queue.Get(jobID); ok && jobSnapshotFenceAdvanced(snapshot, current.Snapshot()) {
							o.log.Debug("stale_job_snapshot_fenced_retrying_current_state", "job_id", snapshot.ID, "tenant_id", tenantID)
							continue
						}
					}
					o.log.Warn(
						"job_sync_fenced_by_durable_state",
						"job_id", snapshot.ID,
						"tenant_id", tenantID,
						"local_execution_detached", detached,
					)
					return
				} else if err != nil {
					controlPlaneSynced = false
				} else {
					lastPersisted = snapshot
					lastPersistedAt = time.Now()
					hasPersisted = true
				}
			}

			// Check if job is done. The canonical status projection is applied once;
			// an idempotent terminal observer can then retry independently until its
			// own durable handoff succeeds.
			if controlPlaneSynced && (snapshot.State == jobs.JobStateCompleted || snapshot.State == jobs.JobStateFailed || snapshot.State == jobs.JobStateCancelled) {
				if !terminalProjectionApplied {
					o.updateStackStatusSnapshot(snapshot)
					if o.queue.ShuttingDown() {
						o.releaseInterruptedProvisioning(o.ctx, tenantID, snapshot)
					}
					terminalProjectionApplied = true
				}
				if err := o.observeTerminalJob(o.ctx, snapshot); err != nil {
					o.log.Warn("terminal_job_observer_failed", "job_id", snapshot.ID, "tenant_id", tenantID, "error", err)
					continue
				}
				return
			}
		}
	}
}

// sameJobSnapshot compares two snapshots without their sequence numbers.
func sameJobSnapshot(left, right jobs.JobSnapshot) bool {
	left.Seq, right.Seq = 0, 0
	return reflect.DeepEqual(left, right)
}

func jobSnapshotFenceAdvanced(observed, current jobs.JobSnapshot) bool {
	if observed.Type != current.Type || observed.State != current.State {
		return true
	}
	if observed.StartedAt == nil || current.StartedAt == nil {
		return observed.StartedAt != nil || current.StartedAt != nil
	}
	return !observed.StartedAt.Equal(*current.StartedAt)
}

// terminalFlushTimeout bounds the shutdown write. Stop() already waits on the
// sync waitgroup for five seconds, so this stays well inside that budget: a
// write that cannot land in this window would be cut off by the process exiting
// anyway, and blocking longer would only delay the shutdown it is racing.
const terminalFlushTimeout = 3 * time.Second

// flushTerminalJobStateAfterShutdown makes one detached attempt to persist a
// job that reached a terminal state as the process was going down.
//
// It deliberately does not use o.ctx: that context is already cancelled, which
// is the whole reason this function exists. A job left mid-flight is not
// terminal and is left alone -- reclaiming genuinely unknown work is a separate
// decision with provider-side-effect safety attached to it.
func (o *Orchestrator) flushTerminalJobStateAfterShutdown(tracked *jobs.Job, tenantID string) {
	if o.queue == nil || o.jobStore == nil || tracked == nil || strings.TrimSpace(tenantID) == "" {
		return
	}
	jobID := tracked.Snapshot().ID
	job, ok := o.queue.Get(jobID)
	if !ok || job != tracked {
		return
	}
	snapshot := job.ProgressSnapshot()
	if snapshot.PersistenceSuppressed || !terminalJobSnapshot(snapshot) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(o.ctx), terminalFlushTimeout)
	defer cancel()
	if err := o.syncControlPlaneJobSnapshotContext(ctx, snapshot, tenantID); err != nil {
		// Loud on purpose. A terminal state that never lands is exactly the
		// silence that made stranded rollouts look like hangs for hours.
		o.log.Error("terminal_job_state_not_persisted_on_shutdown",
			"job_id", snapshot.ID, "tenant_id", tenantID,
			"state", string(snapshot.State), "step", snapshot.Step, "error", err)
		return
	}
	if snapshot.Type == jobs.JobTypeWorkloadRelocation {
		// No later sync of this process projects the move's stack status; a
		// move that holds the source must not leave its stack running.
		if status := stackStatusForJob(snapshot); status != "" {
			o.updateControlPlaneStackStatusContext(ctx, snapshot, status)
		}
	}
	o.releaseInterruptedProvisioning(ctx, tenantID, snapshot)
	if err := o.observeTerminalJob(ctx, snapshot); err != nil {
		o.log.Error("terminal_job_observer_failed_on_shutdown",
			"job_id", snapshot.ID, "tenant_id", tenantID, "error", err)
	}
	o.log.Warn("terminal_job_state_persisted_on_shutdown",
		"job_id", snapshot.ID, "tenant_id", tenantID, "state", string(snapshot.State), "step", snapshot.Step)
}

func terminalJobSnapshot(snapshot jobs.JobSnapshot) bool {
	switch snapshot.State {
	case jobs.JobStateCompleted, jobs.JobStateFailed, jobs.JobStateCancelled:
		return true
	default:
		return false
	}
}

func (o *Orchestrator) syncDurableJobExecutionSnapshot(ctx context.Context, job jobs.JobSnapshot) error {
	tenantID := firstNonEmptyJobString(job, "tenant_id")
	if job.ConsentDecision && (tenantID == "" || o.jobStore == nil) {
		return jobs.ErrExecutionSnapshotFenced
	}
	if tenantID == "" {
		return nil
	}
	err := o.syncControlPlaneJobSnapshotContext(ctx, job, tenantID)
	if errors.Is(err, controlplane.ErrConflict) {
		return jobs.ErrExecutionSnapshotFenced
	}
	return err
}

func (o *Orchestrator) syncControlPlaneJobSnapshotContext(ctx context.Context, job jobs.JobSnapshot, tenantID string) error {
	if ctx == nil {
		ctx = o.ctx
	}
	if !job.ConsentDecision {
		o.ensureControlPlaneStackForJob(ctx, job, tenantID)
	}
	return o.persistControlPlaneJobSnapshotContext(ctx, job, tenantID)
}

// jobPersistGuard serializes this process's durable writes of one job and
// remembers the newest snapshot it wrote. Each enqueued instance of a job gets
// its own, registered before Enqueue and removed by its own progress loop (or
// at a failed Enqueue), so no guard outlives its instance and a replaced
// instance never removes its successor's. The progress loop and a handler's
// own save (the execution snapshot syncer) both write the job: without it, a
// snapshot the loop took before the handler's save could land after it and
// erase what the handler recorded (a Modern rollout or teardown record).
type jobPersistGuard struct {
	mu      sync.Mutex
	written uint64
}

// registerJobPersistGuard stores a fresh guard for the job instance about to
// be enqueued, in place of an earlier instance's. undo puts the earlier one
// back when the Enqueue fails (that instance may still be live).
func (o *Orchestrator) registerJobPersistGuard(jobID string) (guard *jobPersistGuard, undo func()) {
	guard = &jobPersistGuard{}
	previous, replaced := o.jobPersistGuards.Swap(jobID, guard)
	return guard, func() {
		if replaced {
			o.jobPersistGuards.CompareAndSwap(jobID, guard, previous)
			return
		}
		o.jobPersistGuards.CompareAndDelete(jobID, guard)
	}
}

// releaseJobPersistGuard removes guard if it is still the job's current one.
func (o *Orchestrator) releaseJobPersistGuard(jobID string, guard *jobPersistGuard) {
	if guard != nil {
		o.jobPersistGuards.CompareAndDelete(jobID, guard)
	}
}

// persistControlPlaneJobSnapshotContext writes one snapshot of the job. A
// snapshot taken before the newest one this process already wrote is dropped:
// the durable row holds everything it holds. Only a successful write moves the
// mark, so a failed newer write never hides an older one that can still land.
// The lock is per job and taken without any queue or job lock held, so it
// orders only the writers of the same job.
func (o *Orchestrator) persistControlPlaneJobSnapshotContext(ctx context.Context, job jobs.JobSnapshot, tenantID string) error {
	registered, tracked := o.jobPersistGuards.Load(job.ID)
	if job.Seq == 0 || !tracked {
		// No progress loop projects this job (yet or any more): its writer
		// is the only one.
		return o.writeControlPlaneJobSnapshotContext(ctx, job, tenantID)
	}
	guard := registered.(*jobPersistGuard)
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if job.Seq <= guard.written {
		if job.ConsentDecision {
			return controlplane.ErrConflict
		}
		return nil
	}
	if err := o.writeControlPlaneJobSnapshotContext(ctx, job, tenantID); err != nil {
		return err
	}
	guard.written = job.Seq
	return nil
}

func (o *Orchestrator) writeControlPlaneJobSnapshotContext(ctx context.Context, job jobs.JobSnapshot, tenantID string) error {
	message := job.Message
	if message == "" && len(job.Logs) > 0 {
		message = job.Logs[len(job.Logs)-1].Message
	}
	var repairPlaybook string
	if job.Type == jobs.JobTypeStackKitLifecycle && job.Payload["operation"] == jobs.StackKitLifecyclePublicTLSRepair {
		repairPlaybook = "tls-cert-expiring"
	}
	occurrence := failureOccurrenceForJob(job)
	result := projectedLegacyJobResult(job)
	if occurrence != nil {
		if result == nil {
			result = make(map[string]any)
		}
		result["signature_id"] = occurrence.Signature
		if repairPlaybook != "" {
			result["playbook_ref"] = "playbooks.cue#" + repairPlaybook
		}
	}
	_, err := o.jobStore.SyncJobSnapshot(ctx, controlplane.SyncJobSnapshotRequest{
		Job: controlplane.UpsertJobRequest{
			ID:           job.ID,
			TenantID:     tenantID,
			StackID:      job.TargetID,
			Type:         string(job.Type),
			State:        projectedControlPlaneJobState(job),
			Progress:     job.Progress,
			Step:         job.Step,
			Message:      message,
			Error:        job.Error,
			ErrorDetails: job.ErrorDetails,
			Logs:         controlPlaneJobLogs(job.Logs),
			Result:       result,
			ScheduledFor: projectedLegacyJobSchedule(job),
		},
		ObservedState:     string(job.State),
		AttemptStartedAt:  job.StartedAt,
		CompletedAt:       job.CompletedAt,
		FailureOccurrence: occurrence,
		RepairPlaybook:    repairPlaybook,
		StackKitVersion:   firstNonEmptyJobString(job, "stackkit_version"),
		HandOver:          job.HandedOver,
		ReleaseStack:      withdrawnFirstSetup(string(job.Type), string(job.State), job.Result),
	})
	if err != nil {
		if !errors.Is(err, controlplane.ErrConflict) {
			o.log.Error("failed_to_sync_controlplane_job", "job_id", job.ID, "tenant_id", tenantID, "error", err)
		}
		return err
	}
	return nil
}

func projectedLegacyJobState(job jobs.JobSnapshot) string {
	if job.State == jobs.JobStateWaiting {
		// Both legacy schemas currently constrain state to pending/running/
		// terminal values. The API reconstructs waiting from result.job_wait.
		return string(jobs.JobStatePending)
	}
	return string(job.State)
}

func projectedControlPlaneJobState(job jobs.JobSnapshot) string {
	state := projectedLegacyJobState(job)
	if state == string(jobs.JobStateCancelled) {
		// The PostgreSQL jobs constraint predates the public API and uses the
		// British spelling. Keep the storage adapter responsible for that legacy
		// detail so queue/API callers consistently use `canceled`.
		return "cancelled"
	}
	return state
}

func projectedLegacyJobSchedule(job jobs.JobSnapshot) time.Time {
	if job.State == jobs.JobStateWaiting && job.NextResumeAt != nil {
		return job.NextResumeAt.UTC()
	}
	return job.CreatedAt
}

func projectedLegacyJobResult(job jobs.JobSnapshot) map[string]interface{} {
	restarted := (job.Restart != nil || job.HandedOver) && !terminalJobSnapshot(job)
	if job.Result == nil && job.State != jobs.JobStateWaiting && !restarted {
		return nil
	}
	result := make(map[string]interface{}, len(job.Result)+1)
	for key, value := range job.Result {
		result[key] = value
	}
	if restarted {
		result[jobRestartResultKey] = projectedJobRestart(job)
	}
	if job.State != jobs.JobStateWaiting {
		delete(result, "job_wait")
		return result
	}
	wait := map[string]interface{}{
		"state":   string(jobs.JobStateWaiting),
		"reason":  job.WaitReason,
		"message": job.Message,
	}
	if job.NextResumeAt != nil {
		wait["next_resume_at"] = job.NextResumeAt.UTC().Format(time.RFC3339Nano)
	}
	result["job_wait"] = wait
	return result
}

func (o *Orchestrator) ensureControlPlaneStackForJob(ctx context.Context, job jobs.JobSnapshot, tenantID string) {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(job.TargetID) == "" {
		return
	}
	if noWorkspaceDestroyProjectionReconciled(job) {
		// A completed reconciliation intentionally made the projection invisible.
		// Never recreate it just to persist this terminal destroy receipt.
		return
	}
	store := o.effectiveStackStore()
	if store == nil {
		return
	}
	if _, err := store.GetStack(ctx, tenantID, job.TargetID); err == nil {
		return
	}
	ownerID := firstNonEmptyString(
		stringFromAny(job.Payload["owner_id"]),
		stringFromAny(job.Result["owner_id"]),
	)
	stackName := firstNonEmptyString(
		job.TargetName,
		stringFromAny(job.Payload["stack_name"]),
		stringFromAny(job.Result["stack_name"]),
		job.TargetID,
	)
	config := map[string]any{}
	if spec, ok := job.Payload["spec"].(map[string]interface{}); ok {
		// The stack record stores only the redacted configuration, exactly
		// like the create route; the job keeps the spec it executes.
		config["user_config"] = secrets.RedactConfigForStorage(spec)
	}
	for _, key := range []string{
		runtimeFieldLane,
		runtimeFieldProvisionMode,
		runtimeFieldConnectionMode,
		runtimeFieldStackKitRef,
		runtimeFieldLeaseProvider,
		runtimeFieldProviderRegion,
		runtimeFieldIONOSDatacenter,
		runtimeFieldSimProviderID,
	} {
		if value := firstNonNil(job.Result[key], job.Payload[key]); value != nil {
			config[key] = value
		}
	}
	_, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
		ID:             job.TargetID,
		TenantID:       tenantID,
		OwnerSubjectID: ownerID,
		Name:           stackName,
		Mode:           stackModeEasy,
		Status:         persistentStateProvisioning,
		Config:         config,
	})
	if err != nil && !errors.Is(err, controlplane.ErrConflict) {
		o.log.Error("failed_to_project_stack_for_controlplane_job", "stack_id", job.TargetID, "tenant_id", tenantID, "error", err)
	}
}

func controlPlaneJobLogs(logs []jobs.LogEntry) []map[string]any {
	out := make([]map[string]any, 0, len(logs))
	for _, entry := range logs {
		out = append(out, map[string]any{
			"timestamp": entry.Timestamp.UTC().Format(time.RFC3339),
			"level":     entry.Level,
			"message":   entry.Message,
		})
	}
	return out
}

func (o *Orchestrator) updateStackStatusSnapshot(job jobs.JobSnapshot) {
	if noWorkspaceDestroyProjectionReconciled(job) {
		// The handler has already archived this exact control-plane projection
		// through the durable reconciliation callback. Do not revive its state
		// while handling the terminal snapshot.
		return
	}
	// A typed Apply updates document custody without asserting that an
	// earlier full rollout's restore or simulation checks completed.
	if job.Type == jobs.JobTypeStackKitLifecycle && job.State == jobs.JobStateCompleted && job.Result != nil {
		if tenantID := firstNonEmptyJobString(job, stackTenantIDField); tenantID != "" {
			o.persistStackKitRolloutBinding(tenantID, job)
		}
	}
	if tenantID := firstNonEmptyJobString(job, stackTenantIDField); tenantID != "" {
		o.projectHomeTakeover(tenantID, job)
		o.projectAppliedPlan(tenantID, job)
		o.projectPublicTLSRepair(tenantID, job)
	}
	if terminalJobSnapshot(job) {
		if err := o.reconcileWizardExtendOutcome(o.ctx, job); err != nil {
			o.log.Warn("wizard_extend_outcome_not_reconciled", "stack_id", job.TargetID, "job_id", job.ID, "error", err)
		}
	}
	newStatus := stackStatusForJob(job)
	if newStatus == "" {
		o.projectApplicationSetup(job)
		return
	}

	tenantID := firstNonEmptyJobString(job, stackTenantIDField)
	if tenantID == "" || o.effectiveStackStore() == nil {
		o.log.Error("canonical_stack_status_projection_unavailable", "stack_id", job.TargetID, "job_id", job.ID)
		return
	}
	o.updateControlPlaneStackStatus(job, newStatus)
	if job.State != jobs.JobStateCompleted || job.Result == nil {
		return
	}
	go o.repairDegradedPublicTLS(tenantID, job)
	o.persistStackKitRolloutBinding(tenantID, job)
	if syncErr := o.syncStackKitRuntimeInventoryFromJobSnapshot(tenantID, job); syncErr != nil {
		o.log.Warn("stackkit_inventory_projection_failed", "stack_id", job.TargetID, "error", syncErr)
	}
	o.syncStackKitOutputsToWallet(tenantID, job)
}

// projectApplicationSetup records what a job that leaves the stack's status
// alone, such as a direct Apply or a change set, set up in its applications.
func (o *Orchestrator) projectApplicationSetup(job jobs.JobSnapshot) {
	reported, provided := job.Result[jobs.ApplicationSetupResultField]
	tenantID, store := firstNonEmptyJobString(job, stackTenantIDField), o.effectiveStackStore()
	if !provided || tenantID == "" || store == nil || !terminalJobSnapshot(job) || boolResult(job.Payload["dry_run"]) {
		return
	}
	current, err := store.GetStack(o.ctx, tenantID, job.TargetID)
	if err != nil {
		o.log.Warn("application_setup_not_projected", "stack_id", job.TargetID, "job_id", job.ID, "error", err)
		return
	}
	summary := cloneProvisionSpec(current.RuntimeSummary)
	if summary == nil {
		summary = map[string]any{}
	}
	merged := jobs.MergeApplicationSetup(summary[jobs.ApplicationSetupResultField], reported)
	delete(summary, jobs.ApplicationSetupResultField)
	if len(merged) > 0 {
		summary[jobs.ApplicationSetupResultField] = merged
	}
	if _, err := store.UpdateStackRuntime(o.ctx, tenantID, job.TargetID, controlplane.RuntimeUpdate{
		RuntimeSummary: summary, DriftStatus: current.DriftStatus, DriftCheckedAt: current.DriftCheckedAt,
	}); err != nil {
		o.log.Warn("application_setup_not_projected", "stack_id", job.TargetID, "job_id", job.ID, "error", err)
	}
}

// syncStackKitOutputsToWallet saves the StackKit outputs of a completed job in
// the wallet the deployment uses. With the kombify Wallet as the source the
// outputs go there and the legacy store is never written, even when the
// Wallet fails; the failure is logged and the next completed job retries.
func (o *Orchestrator) syncStackKitOutputsToWallet(tenantID string, job jobs.JobSnapshot) {
	request := walletsync.SyncRequest{
		TenantID: tenantID, OwnerID: firstNonEmptyJobString(job, stackOwnerIDField),
		StackID: job.TargetID, StackName: job.TargetName, Result: job.Result,
	}
	var count int
	var syncErr error
	switch {
	case o.kombifyWallet != nil:
		count, syncErr = walletsync.SyncStackKitOutputsToKombifyWallet(o.ctx, o.kombifyWallet, request)
	case o.walletStore != nil:
		count, syncErr = walletsync.SyncStackKitOutputsToStore(o.ctx, o.walletStore, request)
	default:
		return
	}
	if syncErr != nil {
		o.log.Warn("stackkit_wallet_sync_failed", "stack_id", job.TargetID, "error", syncErr)
	} else if count > 0 {
		o.log.Info("stackkit_wallet_sync_completed", "stack_id", job.TargetID, "items", count)
	}
}

func noWorkspaceDestroyProjectionReconciled(job jobs.JobSnapshot) bool {
	return job.Type == jobs.JobTypeDestroy &&
		job.State == jobs.JobStateCompleted &&
		jobs.DestroyWorkspaceStateRetiresProjection(stringResult(job.Result[jobs.DestroyWorkspaceStateResultField])) &&
		boolResult(job.Result[jobs.DestroyProjectionReconciledResultField])
}

func stackStatusForJob(job jobs.JobSnapshot) string {
	if isHomeTakeover(job) {
		// The stack of a confirmed home runs once the takeover applied and
		// checked it. Until then nothing manages the home, so every other end
		// of the job shows as an error the owner can confirm again.
		switch {
		case completedHomeTakeover(job):
			return persistentStateRunning
		case job.State == jobs.JobStateFailed, job.State == jobs.JobStateCancelled, job.State == jobs.JobStateCompleted:
			return persistentStateError
		default:
			return ""
		}
	}
	switch job.State {
	case jobs.JobStateCompleted:
		if job.Type == jobs.JobTypeWorkloadRelocationUnwind {
			// Only an unwind that resumed the source runs the stack again; a
			// superseded unwind completes without touching anything.
			if stringResult(job.Result[jobs.WorkloadRelocationUnwindStateField]) == "done" {
				return persistentStateRunning
			}
			return ""
		}
		return completedStackStatusForJobType(job.Type)
	case jobs.JobStateFailed:
		// A failed observation (a drift check, a verify) says the check could
		// not answer, not that the stack broke, and a StackKits refusal before
		// any change leaves the deployment as it was. Projecting "error" from
		// either took a healthy stack out of the drift schedule, which checks
		// only running stacks, so one transient release-download 502 kept it
		// in error (platform-j0ap6). The job and its drift result carry the
		// failure.
		if jobLeftStackUnchanged(job) {
			return ""
		}
		return "error"
	case jobs.JobStateCancelled:
		// Cancellation stops a job, not the stack. In particular an enrollment
		// source superseded by an exact replacement and a deploy canceled for a
		// queued destroy must not overwrite the newer lifecycle status.
		// A move stopped or cancelled after it held the source is the
		// exception: the source application is stopped, as after a failed move
		// (APPLICATION-MOVE-UNWIND.md, Appendix A item 34).
		if cancelledMoveHoldsSource(job) {
			return "error"
		}
		return ""
	default:
		return ""
	}
}

// cancelledMoveHoldsSource reports a cancelled native move whose outcome
// holds the source application stopped: any recorded outcome state except one
// that leaves the source running (refused before the export, or unwound).
func cancelledMoveHoldsSource(job jobs.JobSnapshot) bool {
	if job.Type != jobs.JobTypeWorkloadRelocation {
		return false
	}
	outcome, _ := job.Result[jobs.WorkloadRelocationResultField].(map[string]any)
	if stringResult(outcome["engine"]) != jobs.RelocationEngineNative {
		return false
	}
	state := stringResult(outcome["state"])
	// A cancellation that raced the end of a completed move leaves a move
	// that ran to its end: the source was retired, not held.
	return state != "" && state != jobs.RelocationStateMoved && !jobLeftStackUnchanged(job)
}

// jobLeftStackUnchanged reports a failed job that did not change the
// deployment: a drift check, a backup, a read-only or dry-run StackKits lifecycle
// operation, or a lifecycle operation StackKits refused before it changed the
// node (the reason code the failed job's outcome recorded).
func jobLeftStackUnchanged(job jobs.JobSnapshot) bool {
	switch job.Type {
	case jobs.JobTypeDriftCheck:
		return true
	case jobs.JobTypeBackup:
		// A backup copies the home and changes nothing on it. Its row and the
		// backup page carry the failure. A later copy does not set the status
		// back, so "error" closed the home to every change of its apps for good.
		return true
	case jobs.JobTypeModernLinkRenew:
		// A renewal never changes what runs on the stack; its row carries
		// the outcome (S7).
		return true
	case jobs.JobTypeHomelabIdentityJoin:
		// A join installs sign-in trust and never stops an application. The
		// usual failure is an approval the person did not give, and a later
		// join would not set the status back.
		return true
	case jobs.JobTypeWorkloadRelocationUnwind:
		// A failed unwind leaves the interrupted move's fence and the paused
		// source as they were; the move row carries the outcome.
		return true
	case jobs.JobTypeWorkloadRelocation:
		// A move refused before its export, or one that unwound itself in the
		// run, leaves the source running as before (APPLICATION-MOVE-UNWIND.md,
		// section 5.3).
		outcome, _ := job.Result[jobs.WorkloadRelocationResultField].(map[string]any)
		state := stringResult(outcome["state"])
		return state == jobs.RelocationStatePreflightFailed || state == jobs.RelocationStateAborted
	case jobs.JobTypeStackKitLifecycle:
		return jobs.IsStackKitObservationOperation(stringResult(job.Payload["operation"])) ||
			// The review or trial of an own application that found something wrong.
			jobs.OwnApplicationKeepsNothing(stringResult(job.Payload["operation"]), job.Payload) ||
			strings.EqualFold(stringResult(job.Payload["operation"]), jobs.StackKitLifecyclePaperworkMove) ||
			// A setup that did not finish leaves the application running; its
			// page says so and offers it again.
			strings.EqualFold(stringResult(job.Payload["operation"]), jobs.StackKitLifecycleApplicationSetup) ||
			strings.EqualFold(stringResult(job.Payload["operation"]), jobs.StackKitLifecycleServicePilotLogSeed) ||
			boolResult(job.Payload["dry_run"]) ||
			// The home's own page carries what became of its address and offers to
			// try again or go back. No later job sets the status back.
			strings.EqualFold(stringResult(job.Payload["operation"]), jobs.StackKitLifecycleHomeReach) ||
			jobs.StackKitRefusedBeforeChange(stringResult(job.Result["reason_code"])) ||
			// The next approved update continues it; the job says so.
			stringResult(job.Result["reason_code"]) == jobs.StackKitReasonUpgradeUnfinished
	default:
		return false
	}
}

func completedStackStatusForJobType(jobType jobs.JobType) string {
	switch jobType {
	case jobs.JobTypeProvision:
		// Provision is preparation only (intent + requirements). Rollout happens in deploy.
		return persistentStatePending
	case jobs.JobTypeDeploy:
		return persistentStateRunning
	case jobs.JobTypeDestroy:
		return "stopped"
	default:
		return ""
	}
}

func (o *Orchestrator) updateControlPlaneStackStatus(job jobs.JobSnapshot, newStatus string) {
	o.updateControlPlaneStackStatusContext(o.ctx, job, newStatus)
}

func (o *Orchestrator) updateControlPlaneStackStatusContext(ctx context.Context, job jobs.JobSnapshot, newStatus string) {
	store := o.effectiveStackStore()
	if store == nil {
		return
	}
	tenantID := firstNonEmptyJobString(job, "tenant_id")
	if tenantID == "" {
		return
	}
	runtimeSummary := map[string]any{}
	for key, value := range job.Result {
		runtimeSummary[key] = value
	}
	if plan := appliedPlanOf(job); plan != "" {
		runtimeSummary[jobs.AppliedPlanHashResultField] = plan
	}
	_, signInProvided := job.Result[jobs.JoinedAppSignInResultField]
	_, bindingProvided := job.Result[jobs.StackKitRolloutBindingResultField]
	setup, setupProvided := job.Result[jobs.ApplicationSetupResultField]
	var current *controlplane.Stack
	if !signInProvided || !bindingProvided || setupProvided {
		var err error
		if current, err = store.GetStack(ctx, tenantID, job.TargetID); err != nil && !bindingProvided {
			o.log.Error("failed_to_read_current_stack_runtime_binding", "stack_id", job.TargetID, "error", err)
			return
		}
	}
	if !signInProvided && current != nil {
		// The sign-in a joined server bound stays recorded until a rollout
		// reports it again: the next rollout compares against it, and a lost
		// record only asks the Owner once more.
		if recorded, ok := current.RuntimeSummary[jobs.JoinedAppSignInResultField]; ok {
			runtimeSummary[jobs.JoinedAppSignInResultField] = recorded
		}
	}
	// What an Apply set up in its applications stays recorded until an Apply
	// reports the same application again.
	var recordedSetup any
	if current != nil {
		recordedSetup = current.RuntimeSummary[jobs.ApplicationSetupResultField]
	}
	delete(runtimeSummary, jobs.ApplicationSetupResultField)
	if merged := jobs.MergeApplicationSetup(recordedSetup, setup); len(merged) > 0 && newStatus != "stopped" {
		runtimeSummary[jobs.ApplicationSetupResultField] = merged
	}
	if !bindingProvided {
		// Generate, plan and service jobs replace the transient summary but
		// do not replace the document the last successful Apply owns.
		if binding, ok := jobs.DecodeStackKitRolloutBinding(current.RuntimeSummary[jobs.StackKitRolloutBindingResultField]); ok {
			runtimeSummary[jobs.StackKitRolloutBindingResultField] = binding.Map()
		}
		// Degraded components stay visible until a rollout or repair
		// reports them again.
		if components, ok := current.RuntimeSummary[jobs.DegradedComponentsResultField]; ok {
			if _, provided := job.Result[jobs.DegradedComponentsResultField]; !provided {
				runtimeSummary[jobs.DegradedComponentsResultField] = components
			}
		}
		// So do the plan of the reserved ports, the applied plan, and the bound
		// kombify.me address: a job that failed or only ran an observation left
		// the node's bound address as it was.
		for _, key := range []string{
			jobs.RuntimeListenerPlanHashResultField,
			jobs.AppliedPlanHashResultField,
			"kombify_me_address_zone",
			"kombify_me_address_prefix",
		} {
			plan, ok := current.RuntimeSummary[key]
			if _, provided := runtimeSummary[key]; ok && !provided && newStatus != "stopped" {
				runtimeSummary[key] = plan
			}
		}
	}
	if _, err := store.UpdateStackRuntime(ctx, tenantID, job.TargetID, controlplane.RuntimeUpdate{
		Status:         newStatus,
		RuntimeSummary: runtimeSummary,
	}); err != nil {
		o.log.Error("failed_to_update_controlplane_stack_status", "stack_id", job.TargetID, "tenant_id", tenantID, "error", err)
	}
}

func firstNonEmptyJobString(job jobs.JobSnapshot, key string) string {
	for _, values := range []map[string]interface{}{job.Result, job.Payload} {
		if values == nil {
			continue
		}
		if value, ok := values[key].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func stringResult(value interface{}) string {
	switch v := value.(type) {
	case string:
		return v
	default:
		return ""
	}
}

func boolResult(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		default:
			return false
		}
	default:
		return false
	}
}
