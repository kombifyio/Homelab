package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

const (
	// jobRecoveryRedactionMarkerKey records which payload keys were stripped
	// before the durable write, so a later pass knows what the stored payload
	// lacks (restoreRedactedPayload).
	jobRecoveryRedactionMarkerKey = jobs.RecoveryRedactedKeysPayloadKey

	// pendingJobTenantPage bounds one directory page.
	pendingJobTenantPage = 100

	// pendingJobPage bounds the per-tenant pending read.
	pendingJobPage = 50

	// maxPendingJobRequeuesPerBoot bounds one boot pass so a pathological
	// directory cannot flood the queue.
	maxPendingJobRequeuesPerBoot = 200

	// pendingJobRecoveryWindow bounds how long a pending job may have been
	// without a process to be re-enqueued. A crash is followed by a restart
	// within seconds; a job left alone for longer was almost certainly
	// superseded by a later dispatch and must not be resurrected behind the
	// user's back, unless it waited and changes nothing (pendingJobKeeps).
	pendingJobRecoveryWindow = time.Hour

	// emptyPayloadPendingGrace bounds how long an unstarted pending row with an
	// empty payload (from a process crash between row creation and payload write
	// on an older revision) may remain open before the reclaimer closes it so it
	// cannot hold a home busy for an hour.
	emptyPayloadPendingGrace = 2 * time.Minute
)

// jobRecoveryRedactedPayloadKeys are the handler-input keys that never reach
// the durable jobs row:
//   - owner_spec_bootstrap carries a one-time owner-spec capability token,
//   - prepared_managed_lease is sealed at-most-once provider authority,
//   - intent_raw is imported user configuration that may embed secrets.
//
// After a restart restoreRedactedPayload reads the sealed request and the
// configuration from where they are kept, and a job goes on without the token.
var jobRecoveryRedactedPayloadKeys = []string{
	"owner_spec_bootstrap",
	"prepared_managed_lease",
	"intent_raw",
}

// redactedJobPayloadForRecovery projects a handler payload onto the durable
// recovery shape. Every call must pass through here before a payload reaches
// the jobs row.
func redactedJobPayloadForRecovery(payload map[string]any) map[string]any {
	if len(payload) == 0 {
		return nil
	}
	out := make(map[string]any, len(payload))
	// A job that is queued again lacks what its first payload carried.
	redacted := append(make([]string, 0, len(jobRecoveryRedactedPayloadKeys)), jobRecoveryRedactedKeys(payload)...)
	for key, value := range payload {
		if isJobRecoveryRedactedKey(key) {
			// An absent credential takes nothing from the job: it resumes.
			if !absentPayloadValue(value) && !slices.Contains(redacted, key) {
				redacted = append(redacted, key)
			}
			continue
		}
		out[key] = value
	}
	if payload[jobs.ScheduledRestoreCheckKey] == true && !slices.Contains(redacted, jobs.ScheduledRestoreCheckKey) {
		// Nothing is stripped here. The mark keeps every boot pass from taking the
		// test up again: also that of an earlier revision, which would run it
		// without the check for room and without telling the schedule. Each
		// revision skips a marked job, whenever it boots, and the schedule itself
		// closes a test that never began (backupjobs.RestoreChecker).
		redacted = append(redacted, jobs.ScheduledRestoreCheckKey)
	}
	if len(redacted) > 0 {
		sort.Strings(redacted)
		out[jobRecoveryRedactionMarkerKey] = redacted
	}
	return out
}

func absentPayloadValue(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	return reflected.Kind() == reflect.Pointer && reflected.IsNil()
}

func isJobRecoveryRedactedKey(key string) bool {
	for _, candidate := range jobRecoveryRedactedPayloadKeys {
		if key == candidate {
			return true
		}
	}
	return false
}

func jobRecoveryRedactedKeys(payload map[string]any) []string {
	raw, ok := payload[jobRecoveryRedactionMarkerKey]
	if !ok {
		return nil
	}
	switch typed := raw.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if value, ok := item.(string); ok {
				out = append(out, value)
			}
		}
		return out
	default:
		return []string{"unknown"}
	}
}

// pendingJobMaxAttempts mirrors the dispatch defaults so a recovered job keeps
// the retry budget its origin gave it.
func pendingJobMaxAttempts(jobType jobs.JobType) int {
	if jobType == jobs.JobTypeProvision {
		return 3
	}
	return 1
}

// RequeuePendingJobs re-submits durable pending jobs that were admitted before
// a restart but never entered this process's queue. A job is only re-enqueued
// when all of the following hold:
//
//   - its payload is complete, or what was stripped lies elsewhere,
//   - a handler is registered for its type, so the queue cannot terminalize
//     it as unknown,
//   - it is the stack's newest job and is inside the recovery window, so a
//     later dispatch supersedes it instead of racing it. A job that waited is
//     superseded only by a later setup or removal or a later finished change,
//     and it has no window when it only reads or copies the home,
//   - it does not wait for something with a recovery of its own,
//   - no process holds it any more, and this one won the claim on it.
//
// A job past the recovery window is ended instead when it would change or stop
// something, or when nothing can continue it: the owner starts it again.
// The pass runs at startup and again with every reclaim pass: at a rolling
// release the previous process still holds its jobs when the new one starts.
func (o *Orchestrator) RequeuePendingJobs(ctx context.Context) (int, error) {
	if o == nil || o.jobStore == nil || o.queue == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = o.ctx
	}
	now := time.Now().UTC()
	requeued := 0
	skipped := 0
	afterTenant := ""
	for {
		tenantIDs, err := o.jobStore.ListPendingJobTenants(ctx, afterTenant, pendingJobTenantPage)
		if err != nil {
			return requeued, fmt.Errorf("list pending job tenants: %w", err)
		}
		if len(tenantIDs) == 0 {
			break
		}
		for _, tenantID := range tenantIDs {
			afterTenant = tenantID
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if !releasechannel.OwnsTenant(tenantID) {
				continue
			}
			count, skipCount := o.requeueTenantPendingJobs(ctx, tenantID, now)
			requeued += count
			skipped += skipCount
			if requeued >= maxPendingJobRequeuesPerBoot {
				o.log.Info("pending_jobs_requeue_bounded", "requeued", requeued, "skipped", skipped)
				return requeued, nil
			}
			if err := o.jobStore.CompactPendingJobTenant(ctx, tenantID); err != nil {
				o.log.Warn("pending_job_directory_compact_failed", "tenant_id", tenantID, "error", err)
			}
		}
		if len(tenantIDs) < pendingJobTenantPage {
			break
		}
	}
	if requeued > 0 {
		o.log.Info("pending_jobs_requeued", "requeued", requeued, "skipped", skipped)
	}
	return requeued, nil
}

func (o *Orchestrator) requeueTenantPendingJobs(ctx context.Context, tenantID string, now time.Time) (int, int) {
	var rows []controlplane.Job
	var err error
	reader, scoped := o.jobStore.(interface {
		ListPendingNonBackupJobs(context.Context, string, int) ([]controlplane.Job, error)
	})
	if !o.ownsJobType(jobs.JobTypeBackup) && scoped {
		rows, err = reader.ListPendingNonBackupJobs(ctx, tenantID, pendingJobPage)
	} else {
		rows, err = o.jobStore.ListPendingJobs(ctx, tenantID, pendingJobPage)
	}
	if err != nil {
		o.log.Warn("pending_jobs_list_failed", "tenant_id", tenantID, "error", err)
		return 0, 0
	}
	return o.requeuePendingJobRows(ctx, tenantID, now, rows, true)
}

func (o *Orchestrator) requeuePendingJobRows(ctx context.Context, tenantID string, now time.Time, rows []controlplane.Job, checkRecoveryWindow bool) (int, int) {
	requeued := 0
	skipped := 0
	for index := range rows {
		row := rows[index]
		if !o.ownsJobType(jobs.JobType(row.Type)) {
			continue
		}
		automatic := row.Type == string(jobs.JobTypeStackKitLifecycle) && row.Payload["automatic_policy_authorized"] == true
		if automatic && checkRecoveryWindow {
			// The periodic reclaimer runs at startup too. Only its locked
			// claim check can readmit an automatic application job.
			continue
		}
		if existing, queued := o.queue.Get(row.ID); queued && !existing.Snapshot().PersistenceSuppressed {
			continue
		}
		if pendingJobHasOwnRecovery(row) {
			skipped++
			continue
		}
		// The process that holds a job keeps writing its row, so the last write
		// and not the age says how long the job has been alone.
		stale := checkRecoveryWindow && row.UpdatedAt.Before(now.Add(-pendingJobRecoveryWindow))
		if stale && !pendingJobKeeps(row) {
			skipped++
			o.endStalePendingJob(ctx, tenantID, row)
			continue
		}
		row, verdict := o.pendingJobRunnable(ctx, tenantID, row)
		if verdict != pendingJobRuns {
			skipped++
			emptyUnstarted := verdict == pendingJobOver && len(row.Payload) == 0 && row.StartedAt == nil &&
				checkRecoveryWindow && row.UpdatedAt.Before(now.Add(-emptyPayloadPendingGrace))
			if (stale && verdict == pendingJobOver) || emptyUnstarted {
				o.endStalePendingJob(ctx, tenantID, row)
			}
			continue
		}
		if !automatic {
			claimErr := o.jobStore.ClaimPendingJob(ctx, pendingJobClaim(tenantID, row))
			if errors.Is(claimErr, controlplane.ErrConflict) {
				// Another process holds the job. A later pass looks again.
				skipped++
				continue
			}
			if claimErr != nil {
				o.log.Warn("pending_job_claim_failed", "job_id", row.ID, "stack_id", row.StackID, "error", claimErr)
				continue
			}
		}
		if err := o.requeuePendingJob(ctx, tenantID, row, automatic); err != nil {
			o.log.Warn("pending_job_requeue_failed", "job_id", row.ID, "stack_id", row.StackID, "error", err)
			continue
		}
		requeued++
		o.log.Info("pending_job_requeued", "job_id", row.ID, "stack_id", row.StackID, "type", row.Type)
	}
	return requeued, skipped
}

func pendingJobClaim(tenantID string, row controlplane.Job) controlplane.PendingJobClaim {
	return controlplane.PendingJobClaim{TenantID: tenantID, JobID: row.ID, StackID: row.StackID, StartedAt: row.StartedAt}
}

// pendingJobHasOwnRecovery reports a job that waits for a provider, a server or
// its Guard. The recovery of exactly that wait continues it from its durable
// checkpoint; the plain payload here would start it over.
func pendingJobHasOwnRecovery(row controlplane.Job) bool {
	if isManagedProviderDecommissionRecovery(row) {
		return true
	}
	if !pendingJobWaits(row) {
		return false
	}
	if isManagedProviderProvisionRecovery(row) {
		return true
	}
	_, err := managedRolloutResumeKind(row)
	return err == nil
}

func pendingJobWaits(row controlplane.Job) bool {
	wait, waiting := row.Result["job_wait"].(map[string]any)
	return waiting && stringFromAny(wait["state"]) == string(jobs.JobStateWaiting)
}

// pendingJobKeeps reports a job that runs however long no process held it: it
// waited and only reads or copies the home, or it replays a provider wait from
// its own checkpoint. Everything else belongs to a moment that is over. The
// owner has used the home since, and a restore, a stop or an app change would
// come without a new request.
func pendingJobKeeps(row controlplane.Job) bool {
	return isManagedProviderProvisionRecovery(row) ||
		(pendingJobWaits(row) && jobs.ChangesNothingOnHome(jobs.JobType(row.Type), row.Payload, row.Result))
}

type pendingJobVerdict int

const (
	// pendingJobLater: something is missing that a later pass can find.
	pendingJobLater pendingJobVerdict = iota
	pendingJobRuns
	// pendingJobOver: no later pass can run the row either. Its credential was
	// never stored, it has no payload, or a later job took its place.
	pendingJobOver
)

// pendingJobRunnable reports whether the durable row is enough to run the job
// again, and returns the row it runs from. A job that is not stays as it is
// until the recovery window ends it: until then the person can repeat the
// request that carries what the row lacks.
func (o *Orchestrator) pendingJobRunnable(ctx context.Context, tenantID string, row controlplane.Job) (controlplane.Job, pendingJobVerdict) {
	refuse := func(verdict pendingJobVerdict, reason string, err error) (controlplane.Job, pendingJobVerdict) {
		// Every pass sees the row again; one line per process is enough.
		if _, noted := o.pendingRefusals.LoadOrStore(row.ID+"\x00"+reason, struct{}{}); !noted {
			o.log.Warn("pending_job_requeue_skipped", "reason", reason, "job_id", row.ID, "stack_id", row.StackID, "type", row.Type, "error", err)
		}
		return row, verdict
	}
	if !o.queue.HasHandler(jobs.JobType(strings.TrimSpace(row.Type))) {
		return refuse(pendingJobLater, "unknown_type", nil)
	}
	if isManagedProviderProvisionRecovery(row) {
		// The replay reads the lease and the operation from the checkpoint and
		// the setup from the home, never from the payload.
		return row, pendingJobRuns
	}
	hydrated, err := o.hydratePendingOriginalRestore(ctx, row)
	if err != nil {
		return refuse(pendingJobLater, "original_restore_proof_unavailable", err)
	}
	row = hydrated
	row, lost, err := o.restoreRedactedPayload(ctx, tenantID, row)
	if err != nil {
		return refuse(pendingJobLater, "stored_configuration_unavailable", err)
	}
	if len(lost) > 0 {
		return refuse(pendingJobOver, "redacted", fmt.Errorf("redacted keys: %s", strings.Join(lost, ",")))
	}
	if len(row.Payload) == 0 {
		return refuse(pendingJobOver, "no_payload", nil)
	}
	if !interruptedJob(row) {
		// An interrupted retry was bound to its source when it started.
		if err = o.validatePendingPartialInitRetry(ctx, row); err != nil {
			return refuse(pendingJobLater, "native_retry_binding", err)
		}
	}
	superseded, err := o.pendingJobIsSuperseded(ctx, tenantID, row)
	if err != nil {
		o.log.Warn("pending_job_supersede_check_failed", "job_id", row.ID, "stack_id", row.StackID, "error", err)
		return row, pendingJobLater
	}
	if superseded {
		return row, pendingJobOver
	}
	return row, pendingJobRuns
}

func (o *Orchestrator) requeuePendingJob(ctx context.Context, tenantID string, row controlplane.Job, automatic bool) error {
	if isManagedProviderProvisionRecovery(row) {
		// The process ended while it replayed a provider wait.
		return o.rehydrateProviderProvisionWait(ctx, tenantID, row)
	}
	jobType := jobs.JobType(strings.TrimSpace(row.Type))
	payload := make(map[string]any, len(row.Payload))
	for key, value := range row.Payload {
		payload[key] = value
	}
	result := make(map[string]any, len(row.Result))
	for key, value := range row.Result {
		if key != jobRestartResultKey {
			result[key] = value
		}
	}
	job := &jobs.Job{
		ID:         row.ID,
		Type:       jobType,
		TargetType: targetTypeStack,
		TargetID:   row.StackID,
		Priority:   row.Priority,
		Payload:    payload,
		Result:     result,
		Step:       row.Step,
		Progress:   row.Progress,
		Message:    row.Message,
		Logs:       rehydratedJobLogs(row.Logs),
		// The store accepts progress only from the execution the row names.
		StartedAt:   row.StartedAt,
		Interrupted: row.StartedAt != nil,
		Restart:     jobRestartFromResult(row.Result),
		MaxAttempts: pendingJobMaxAttempts(jobType),
	}
	if automatic {
		if err := job.BindTenantID(tenantID); err != nil {
			return err
		}
		return o.enqueueReservedJob(job, tenantID)
	}
	return o.enqueueWithSync(job, tenantID)
}

// endStalePendingJob ends a job that will not run any more. Nothing else ever
// would: while the row stays pending the home or the service counts as busy and
// every later change is refused. The store refuses a job that a process still
// holds, and releases the home only when this is the home's newest setup or
// removal.
func (o *Orchestrator) endStalePendingJob(ctx context.Context, tenantID string, row controlplane.Job) {
	emptyUnstarted := len(row.Payload) == 0 && row.StartedAt == nil
	switch jobs.JobType(row.Type) {
	case jobs.JobTypeBackup:
		// The backup schedule settles what was left.
		return
	case jobs.JobTypeDriftCheck, jobs.JobTypeModernLinkRenew:
		// Their schedules start the next one and settle what was left, except
		// when a row was never written with a payload at all.
		if !emptyUnstarted {
			return
		}
	}
	if !o.queue.HasHandler(jobs.JobType(strings.TrimSpace(row.Type))) {
		// No queue runs this type. Its row waits for the request that wrote it,
		// like the order of one more managed server, which the owner's next try
		// continues under the same key. Ended, it would refuse that try for good.
		return
	}
	request := controlplane.EndPendingJobRequest{
		PendingJobClaim: pendingJobClaim(tenantID, row),
		Error:           "Not started before Homelab restarted",
		ErrorDetails:    "The action waited when Homelab stopped, and more than an hour passed before Homelab could go on with it. Nothing was changed. Start it again if you still want it.",
	}
	if emptyUnstarted {
		request.ErrorDetails = "The action was not written completely before Homelab restarted. Nothing was changed. Start it again if you still want it."
	}
	_, admitted := row.Result[controlplane.RestoreActivationAdmissionResultKey]
	if row.StartedAt != nil || admitted {
		request.Error = "Interrupted when Homelab restarted"
		request.ErrorDetails = "The action had started and waited when Homelab stopped, and more than an hour passed before Homelab could go on with it. Check the server, then start it again if you still want it."
	}
	err := o.jobStore.EndPendingJob(ctx, request)
	switch {
	case err == nil:
		o.log.Warn("stale_pending_job_ended", "job_id", row.ID, "stack_id", row.StackID, "type", row.Type, "created_at", row.CreatedAt.UTC().Format(time.RFC3339))
	case !errors.Is(err, controlplane.ErrConflict):
		o.log.Warn("stale_pending_job_end_failed", "job_id", row.ID, "stack_id", row.StackID, "error", err)
	}
}

// releaseInterruptedProvisioning marks a home whose setup a restart ended as
// failed. Its status still says "provisioning", which refuses every new try.
func (o *Orchestrator) releaseInterruptedProvisioning(ctx context.Context, tenantID string, job jobs.JobSnapshot) {
	if o.jobStore == nil || job.State != jobs.JobStateCancelled || (job.Type != jobs.JobTypeDeploy && job.Type != jobs.JobTypeProvision) {
		return
	}
	if err := o.jobStore.ReleaseInterruptedStack(ctx, tenantID, job.TargetID, job.ID); err != nil {
		o.log.Warn("interrupted_provisioning_release_failed", "job_id", job.ID, "stack_id", job.TargetID, "error", err)
	}
}

// Hydrate only a copied admission from its exact original row. The stored
// legacy checkpoint remains immutable; neither current defaults nor a job
// history page supplies the original workspace directory.
func (o *Orchestrator) hydratePendingOriginalRestore(ctx context.Context, row controlplane.Job) (controlplane.Job, error) {
	if row.Type != string(jobs.JobTypeStackKitLifecycle) {
		return row, nil
	}
	var operationID string
	switch row.Payload["operation"] {
	case jobs.StackKitLifecycleBackupRestoreActivate:
		operationID = "restore-" + row.ID
	case jobs.StackKitLifecycleBackupRestoreRecover:
		operationID = stringFromAny(row.Payload["activation_operation_id"])
	default:
		return row, nil
	}
	retained, exists := row.Result[jobs.RestoreActivationCheckpointResultKey]
	if !exists {
		return row, nil // An activation not yet admitted has no original effects.
	}
	admission, valid := retained.(map[string]any)
	if !valid || len(admission) == 0 || admission["activation_operation_id"] != operationID {
		return row, ErrStackKitLifecycleUnavailable
	}
	req := jobs.StackKitLifecycleRequest{
		TenantID: row.TenantID, StackID: row.StackID, OwnerID: stringFromAny(row.Payload["owner_id"]),
		AgentID: stringFromAny(row.Payload["agent_id"]), NodeID: stringFromAny(row.Payload["node_id"]), NodeRef: stringFromAny(row.Payload["node_ref"]),
		StackKitInstanceID: stringFromAny(row.Payload["stackkit_instance_id"]), SpecPath: stringFromAny(row.Payload["spec_path"]),
		RestoreResultID: stringFromAny(row.Payload["restore_result_id"]), ActivationOperationID: operationID,
		RestorePlanHash: stringFromAny(admission["plan_hash"]),
	}
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil || stack == nil || stack.tenantID != req.TenantID || stack.ownerID != req.OwnerID || stack.stackKitInstanceID == "" || stack.stackKitInstanceID != req.StackKitInstanceID {
		return row, ErrStackKitLifecycleUnavailable
	}
	binding, err := o.admitStackKitLifecycleAgent(ctx, stack, req.AgentID)
	if err != nil || binding.NodeID != req.NodeID || binding.NodeRef != req.NodeRef || row.Payload["owner_approved"] != true {
		return row, ErrStackKitLifecycleUnavailable
	}
	proved, checkpoint, err := o.originalRestoreActivationAdmission(ctx, req)
	if err != nil || row.Payload["working_directory"] != proved.WorkingDirectory {
		return row, ErrStackKitLifecycleUnavailable
	}
	result := make(map[string]any, len(row.Result))
	for key, value := range row.Result {
		result[key] = value
	}
	result[jobs.RestoreActivationCheckpointResultKey] = checkpoint
	row.Result = result
	return row, nil
}

// pendingJobIsSuperseded reports whether a newer dispatch exists for the same
// stack. The check is order-independent: the list contract's ordering must not
// decide recovery, and a same-instant sibling is left to the per-stack
// execution claim instead of being judged here. A job that waited would have
// run after its later siblings too, so one that still waits, or that only reads
// or copies the home, does not replace it. A later setup or removal does, and so
// does a later change that is finished: the home is no longer the one the older
// job was meant for. A job that a restart interrupted has begun its work on the
// server and gives way only to a later removal. An automatic update gives way to
// any later job.
func (o *Orchestrator) pendingJobIsSuperseded(ctx context.Context, tenantID string, row controlplane.Job) (bool, error) {
	if strings.TrimSpace(row.StackID) == "" {
		return false, nil
	}
	recent, err := o.jobStore.ListJobsByStack(ctx, tenantID, row.StackID, pendingJobPage)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	if len(recent) == 0 {
		return true, nil
	}
	_, restoring := row.Result[jobs.RestoreActivationCheckpointResultKey]
	keepsItsPlace := (restoring || pendingJobWaits(row)) && row.Payload["automatic_policy_authorized"] != true
	interrupted := interruptedJob(row) && row.Payload["automatic_policy_authorized"] != true
	onlyReads := jobs.ChangesNothingOnHome(jobs.JobType(row.Type), row.Payload, row.Result)
	listed := false
	for index := range recent {
		candidate := recent[index]
		if candidate.ID == row.ID {
			listed = true
			continue
		}
		if !candidate.CreatedAt.After(row.CreatedAt) {
			continue
		}
		if interrupted {
			if jobs.JobType(candidate.Type) == jobs.JobTypeDestroy {
				return true, nil
			}
			continue
		}
		if !keepsItsPlace || replacesHomeSetup(candidate) {
			return true, nil
		}
		if onlyReads {
			continue
		}
		changed, err := o.finishedHomeChange(ctx, tenantID, candidate)
		if err != nil || changed {
			return changed, err
		}
	}
	// So much happened since that the page no longer reaches back to the row: a
	// later change may be behind it, so a change does not run.
	return keepsItsPlace && !onlyReads && !listed && len(recent) >= pendingJobPage, nil
}

func replacesHomeSetup(job controlplane.Job) bool {
	switch jobs.JobType(job.Type) {
	case jobs.JobTypeProvision, jobs.JobTypeDeploy, jobs.JobTypeDestroy:
		return true
	default:
		return false
	}
}

// finishedHomeChange reports a completed job that changed the home. The list of
// a stack's jobs leaves the operation out, so a lifecycle job is read in full.
func (o *Orchestrator) finishedHomeChange(ctx context.Context, tenantID string, job controlplane.Job) (bool, error) {
	if !strings.EqualFold(strings.TrimSpace(job.State), string(jobs.JobStateCompleted)) {
		return false, nil
	}
	if jobs.JobType(job.Type) == jobs.JobTypeStackKitLifecycle {
		full, err := o.jobWithPayload(ctx, tenantID, job.ID)
		if err != nil {
			return false, err
		}
		job = *full
	}
	// Without the result: it says what is left to do, and this job is done.
	return !jobs.ChangesNothingOnHome(jobs.JobType(job.Type), job.Payload, nil), nil
}
