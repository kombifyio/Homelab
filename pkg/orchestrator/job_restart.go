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

const (
	// jobRestartResultKey keeps in the durable row how the job came through
	// earlier ends of its process (jobs.JobRestart).
	jobRestartResultKey = "job_restart"

	// interruptedJobWindow bounds how long after its first start an interrupted
	// job goes on. The commands it sent are kept for a day; after that a replay
	// could not tell what ran.
	interruptedJobWindow = 20 * time.Hour

	// maxJobCrashes is how many crashes of its process one job goes on after: a
	// job that ends every process it runs in must stop.
	maxJobCrashes = 3
)

func projectedJobRestart(job jobs.JobSnapshot) map[string]any {
	restart := jobs.JobRestart{}
	if job.Restart != nil {
		restart = *job.Restart
	}
	if restart.Since.IsZero() && job.StartedAt != nil {
		restart.Since = job.StartedAt.UTC()
	}
	return jobRestartRecord(restart, job.HandedOver)
}

func jobRestartRecord(restart jobs.JobRestart, handedOver bool) map[string]any {
	return map[string]any{
		"since":       restart.Since.UTC().Format(time.RFC3339Nano),
		"crashes":     restart.Crashes,
		"handed_over": handedOver,
	}
}

func jobRestartFromResult(result map[string]any) *jobs.JobRestart {
	record, ok := result[jobRestartResultKey].(map[string]any)
	if !ok {
		return nil
	}
	since, err := time.Parse(time.RFC3339Nano, stringFromAny(record["since"]))
	if err != nil {
		return nil
	}
	return &jobs.JobRestart{Since: since, Crashes: intFromAny(record["crashes"]), HandedOver: record["handed_over"] == true}
}

// interruptedJob reports a job whose handler ran when its process ended. One
// that had started and yielded waits instead.
func interruptedJob(row controlplane.Job) bool {
	return row.StartedAt != nil && !pendingJobWaits(row)
}

// resumeInterruptedJob goes on with a running job whose process is gone: the
// row returns to pending and the queue of this process replays it under the
// same ID. What the Guard did or still does is read from the durable commands
// (pkg/jobs/restart.go). It reports false for a job that must end instead.
func (r *JobExecutionReclaimer) resumeInterruptedJob(ctx context.Context, lease controlplane.JobExecutionLease, now time.Time) (reclaimOutcome, bool, error) {
	o := r.orch
	jobType := jobs.JobType(strings.ToLower(strings.TrimSpace(lease.Type)))
	if o.queue == nil || o.jobStore == nil || lease.StartedAt == nil {
		return reclaimOutcomeNone, false, nil
	}
	if o.queue.ShuttingDown() {
		return reclaimOutcomeLeftToResume, true, nil
	}
	restart := jobs.JobRestart{Since: lease.StartedAt.UTC()}
	if earlier := jobRestartFromResult(lease.Result); earlier != nil {
		restart = *earlier
	}
	if !restart.HandedOver {
		restart.Crashes++
	}
	if restart.Crashes > maxJobCrashes || now.Sub(restart.Since) > interruptedJobWindow ||
		now.Sub(lease.UpdatedAt) > pendingJobRecoveryWindow {
		return reclaimOutcomeNone, false, nil
	}
	if local, queued := o.queue.Get(lease.JobID); queued {
		if snapshot := local.Snapshot(); !snapshot.PersistenceSuppressed && snapshot.State == jobs.JobStateRunning {
			// The worker is alive and only could not write. It renews the lease
			// with its next write.
			return reclaimOutcomeLeftToResume, true, nil
		}
	}
	row, err := o.jobWithPayload(ctx, lease.TenantID, lease.JobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return reclaimOutcomeNone, false, nil
	}
	if err != nil {
		return reclaimOutcomeNone, true, fmt.Errorf("read interrupted job %s: %w", lease.JobID, err)
	}
	if !jobs.ResumesAfterRestart(jobType, lease.StackID, row.Payload) || len(row.Payload) == 0 {
		return reclaimOutcomeNone, false, nil
	}
	resumed := *row
	owned := o.ownsJobType(jobType)
	if owned {
		var verdict pendingJobVerdict
		if resumed, verdict = o.pendingJobRunnable(ctx, lease.TenantID, resumed); verdict == pendingJobOver {
			return reclaimOutcomeNone, false, nil
		} else if verdict == pendingJobLater {
			return reclaimOutcomeLeftToResume, true, nil
		}
	}
	record := jobRestartRecord(restart, false)
	persisted, err := r.store.ResumeExpiredJobExecution(ctx, controlplane.ResumeExpiredJobExecutionRequest{
		TenantID: lease.TenantID, JobID: lease.JobID, StackID: lease.StackID,
		ExpectedOwnerID: strings.TrimSpace(lease.OwnerID), LeaseExpiredBefore: now, ResumedAt: now,
		ResultPatch: map[string]any{jobRestartResultKey: record},
	})
	if errors.Is(err, controlplane.ErrConflict) {
		return reclaimOutcomeConflict, true, nil
	}
	if err != nil {
		return reclaimOutcomeNone, true, fmt.Errorf("resume interrupted job %s: %w", lease.JobID, err)
	}
	o.log.Info("interrupted_job_resumed", "job_id", lease.JobID, "stack_id", lease.StackID, "tenant_id", lease.TenantID,
		"type", lease.Type, "step", lease.Step, "handed_over", restart.HandedOver, "crashes", restart.Crashes)
	if !owned {
		// The process of this job type finds the pending row by itself.
		return reclaimOutcomeLeftToResume, true, nil
	}
	resumed.State, resumed.StartedAt = persisted.State, persisted.StartedAt
	resumed.Result = make(map[string]any, len(row.Result)+1)
	for key, value := range row.Result {
		resumed.Result[key] = value
	}
	resumed.Result[jobRestartResultKey] = record
	if err := o.requeuePendingJob(ctx, lease.TenantID, resumed, false); err != nil {
		// The pending row stays, and a later pass takes it up.
		return reclaimOutcomeLeftToResume, true, fmt.Errorf("requeue interrupted job %s: %w", lease.JobID, err)
	}
	return reclaimOutcomeLeftToResume, true, nil
}

// restoreRedactedPayload puts back what was taken out of the stored payload and
// lies elsewhere, and names what is lost. The one-time access to the owner's
// data (owner_spec_bootstrap) is not lost: the rollout needs to know only that
// there was one, and the mark in the payload says so.
func (o *Orchestrator) restoreRedactedPayload(ctx context.Context, tenantID string, row controlplane.Job) (controlplane.Job, []string, error) {
	redacted := jobRecoveryRedactedKeys(row.Payload)
	if len(redacted) == 0 {
		return row, nil, nil
	}
	payload := make(map[string]any, len(row.Payload)+1)
	for key, value := range row.Payload {
		payload[key] = value
	}
	// A rollout works from the stored spec files and the bound server.
	rollout := jobs.JobType(strings.TrimSpace(row.Type)) == jobs.JobTypeDeploy
	var lost []string
	for _, key := range redacted {
		switch key {
		case "owner_spec_bootstrap":
		case "intent_raw":
			if rollout {
				continue
			}
			stack, err := o.findControlPlaneStackForJob(ctx, row.StackID, ProvisionStackOptions{TenantID: tenantID})
			if err != nil {
				return row, nil, err
			}
			raw := strings.TrimSpace(stringFromAny(stack.config["user_config_raw"]))
			if raw == "" {
				lost = append(lost, key)
				continue
			}
			payload[key] = raw
		default:
			lost = append(lost, key)
		}
	}
	row.Payload = payload
	return row, lost, nil
}
