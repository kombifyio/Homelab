package jobs

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/releasechannel"
)

// Enqueue adds a new job to the queue.
func (q *Queue) Enqueue(job *Job) error {
	if !queueAdmitsJob(job) {
		return releasechannel.ErrTenantNotOwned
	}
	if job.ID == "" {
		job.ID = NewID()
	}
	if job.MaxAttempts == 0 {
		job.MaxAttempts = 3
	}
	job.State = JobStatePending
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.CreatedAt = time.Now()
	// Progress is left as given: a rehydrated durable job carries its
	// persisted progress, and a new job starts at zero anyway.

	q.jobsMu.Lock()
	if existing, exists := q.jobs[job.ID]; exists && !existing.Snapshot().PersistenceSuppressed {
		q.jobsMu.Unlock()
		return fmt.Errorf("job already enqueued: %s", job.ID)
	}
	q.jobs[job.ID] = job
	q.jobsMu.Unlock()

	q.addLog(job, "info", "Job queued")

	select {
	case q.pending <- job:
		q.log.Info("job_enqueued", "id", job.ID, "type", job.Type)
		return nil
	default:
		// Admission failed, so this job is not process-local work. Remove only
		// the exact pointer we inserted; a concurrent replacement under the same
		// deterministic ID must not be deleted. Durable callers can then rebuild
		// and retry the same job ID instead of replaying a dead pending entry.
		q.jobsMu.Lock()
		if q.jobs[job.ID] == job {
			delete(q.jobs, job.ID)
		}
		q.jobsMu.Unlock()
		return fmt.Errorf("job queue full")
	}
}

// ErrSupportReplacementConflict marks an idempotency or single-flight conflict
// when enqueueing a support replacement job.
var ErrSupportReplacementConflict = errors.New("jobs: support replacement job conflict")

// EnqueueSupportReplacement atomically enforces in-memory idempotency and
// per-(tenant_id, replacement_id) single-flight for support replacement jobs.
func (q *Queue) EnqueueSupportReplacement(job *Job, tenantID, replacementID, intentDigest string) (string, bool, error) {
	if !queueAdmitsJob(job) {
		return "", false, releasechannel.ErrTenantNotOwned
	}
	tenantID = strings.TrimSpace(tenantID)
	replacementID = strings.TrimSpace(replacementID)
	if job.ID == "" {
		job.ID = NewID()
	}
	if job.MaxAttempts == 0 {
		job.MaxAttempts = 1
	}
	job.State = JobStatePending
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.CreatedAt = time.Now()

	q.jobsMu.Lock()
	if existing, exists := q.jobs[job.ID]; exists && !existing.Snapshot().PersistenceSuppressed {
		snap := existing.Snapshot()
		existingDigest, _ := snap.Result["support_replacement_request_sha256"].(string)
		q.jobsMu.Unlock()
		if snap.Type == JobTypeSupportIONOSMemoryReplacement && snap.TargetID == job.TargetID && existingDigest == intentDigest {
			return snap.ID, true, nil
		}
		return "", false, fmt.Errorf("%w: idempotency key already used with different support replacement run intent", ErrSupportReplacementConflict)
	}
	for _, existing := range q.jobs {
		snap := existing.Snapshot()
		if snap.PersistenceSuppressed || snap.Type != JobTypeSupportIONOSMemoryReplacement {
			continue
		}
		if snap.State != JobStatePending && snap.State != JobStateWaiting && snap.State != JobStateRunning {
			continue
		}
		existingTenant, _ := snap.Payload["tenant_id"].(string)
		existingReplacement, _ := snap.Payload["replacement_id"].(string)
		if strings.TrimSpace(existingTenant) == tenantID && strings.TrimSpace(existingReplacement) == replacementID {
			q.jobsMu.Unlock()
			return "", false, fmt.Errorf("%w: active support replacement job %q already in flight", ErrSupportReplacementConflict, snap.ID)
		}
	}
	q.jobs[job.ID] = job
	q.jobsMu.Unlock()

	q.addLog(job, "info", "Job queued")

	select {
	case q.pending <- job:
		q.log.Info("job_enqueued", "id", job.ID, "type", job.Type)
		return job.ID, false, nil
	default:
		q.jobsMu.Lock()
		if q.jobs[job.ID] == job {
			delete(q.jobs, job.ID)
		}
		q.jobsMu.Unlock()
		return "", false, fmt.Errorf("job queue full")
	}
}

// The same ownership decision gates both initial enqueue state and direct
// durable execution. A foreign tenant never changes attempts or wins a claim.
func queueAdmitsJob(job *Job) bool {
	return job != nil
}

// Get returns a job by ID.
func (q *Queue) Get(id string) (*Job, bool) {
	q.jobsMu.RLock()
	defer q.jobsMu.RUnlock()
	job, ok := q.jobs[id]
	return job, ok
}

// CancelStackOffers atomically cancels process-local rollout work and older
// pending destroy offers before a replacement destroy is admitted. Running
// destroy handlers keep their execution claim as the serialization barrier.
func (q *Queue) CancelStackOffers(stackID string) []string {
	stackID = strings.TrimSpace(stackID)
	if stackID == "" {
		return nil
	}
	q.jobsMu.RLock()
	candidates := make([]*Job, 0)
	for _, job := range q.jobs {
		job.mu.RLock()
		rollout := (job.Type == JobTypeProvision || job.Type == JobTypeDeploy) &&
			(job.State == JobStatePending || job.State == JobStateWaiting || job.State == JobStateRunning)
		destroyOffer := (job.Type == JobTypeDestroy || job.Type == JobTypeModernLinkRenew) &&
			(job.State == JobStatePending || job.State == JobStateWaiting)
		matches := strings.TrimSpace(job.TargetID) == stackID && (rollout || destroyOffer)
		job.mu.RUnlock()
		if matches {
			candidates = append(candidates, job)
		}
	}
	q.jobsMu.RUnlock()

	canceled := make([]string, 0, len(candidates))
	for _, job := range candidates {
		if err := q.Cancel(job.ID); err == nil {
			canceled = append(canceled, job.ID)
		}
	}
	return canceled
}

// SupersedeWaitingEnrollment performs the process-local half of the durable
// enrollment handover. Receipt merge, durable compare-and-set, and terminal
// transition happen while holding job.mu, so the periodic synchronizer cannot
// publish a stale pre-receipt snapshot between those steps.
func (q *Queue) SupersedeWaitingEnrollment(
	jobID string,
	receipt map[string]any,
	persist func() error,
) (WaitingHandoverResult, error) {
	return q.SupersedeWaitingJob(jobID, JobTypeDeploy, WaitReasonManagedRuntimeEnrollment, receipt, persist)
}

// SupersedeWaitingJob performs the process-local half of a deterministic
// managed-rollout handover. The caller supplies the exact job type and wait
// reason that its durable compare-and-set will claim. This keeps provider
// provisioning and enrollment recovery on one fencing primitive instead of
// growing a second queue mutation path.
func (q *Queue) SupersedeWaitingJob(
	jobID string,
	expectedType JobType,
	expectedReason string,
	receipt map[string]any,
	persist func() error,
) (WaitingHandoverResult, error) {
	expectedReason = strings.TrimSpace(expectedReason)
	if expectedType == "" || expectedReason == "" {
		return "", fmt.Errorf("managed rollout handover requires an exact job type and wait reason")
	}

	q.jobsMu.RLock()
	job, ok := q.jobs[jobID]
	q.jobsMu.RUnlock()
	if !ok {
		return WaitingHandoverAbsent, nil
	}

	job.mu.Lock()
	if isTerminalJobState(job.State) {
		job.mu.Unlock()
		return WaitingHandoverTerminal, nil
	}
	if job.Type != expectedType {
		actual := job.Type
		job.mu.Unlock()
		return "", fmt.Errorf("cannot resume job type %q; want %q", actual, expectedType)
	}
	if job.State != JobStateWaiting {
		state := job.State
		job.mu.Unlock()
		return "", fmt.Errorf("cannot resume job in state %q; want %q", state, JobStateWaiting)
	}
	if job.WaitReason != expectedReason {
		actual := job.WaitReason
		job.mu.Unlock()
		return "", fmt.Errorf("job wait reason is %q, want %q", actual, expectedReason)
	}

	if persist == nil {
		job.mu.Unlock()
		return "", fmt.Errorf("durable waiting handover callback is required")
	}
	previousResult := cloneJobMap(job.Result)
	mergeJobResultValues(job, receipt)
	if err := persist(); err != nil {
		job.Result = previousResult
		job.mu.Unlock()
		return "", err
	}
	completed := time.Now()
	job.State = JobStateCancelled
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.CompletedAt = &completed
	job.Message = "Superseded by deterministic managed rollout recovery"
	job.Error = "Job superseded by exact managed rollout recovery"
	job.ErrorDetails = ""
	job.cancelFunc = nil
	job.Logs = append(job.Logs, LogEntry{
		Timestamp: time.Now(),
		Level:     "info",
		Message:   "Managed rollout wait handed over to its deterministic exact-target replacement.",
	})
	job.mu.Unlock()

	q.cancelResume(jobID)
	q.log.Info("job_managed_rollout_handover_claimed", "id", jobID, "reason", expectedReason)
	return WaitingHandoverClaimed, nil
}

func mergeJobResultValues(job *Job, values map[string]any) {
	if job.Result == nil {
		job.Result = make(map[string]interface{}, len(values))
	}
	for key, value := range values {
		job.Result[key] = value
	}
}

// List returns all jobs, optionally filtered by state.
func (q *Queue) List(state JobState) []*Job {
	q.jobsMu.RLock()
	defer q.jobsMu.RUnlock()

	jobs := make([]*Job, 0)
	for _, job := range q.jobs {
		// Job fields are guarded by job.mu, not jobsMu (H8) - reading State
		// without it races with processJob's field writes.
		job.mu.Lock()
		jobState := job.State
		job.mu.Unlock()
		if state == "" || jobState == state {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

// UpdateProgress updates a job's progress.
func (q *Queue) UpdateProgress(jobID string, progress int, message string) {
	q.jobsMu.RLock()
	job, ok := q.jobs[jobID]
	q.jobsMu.RUnlock()

	if ok {
		job.mu.Lock()
		job.Progress = progress
		if message != "" {
			job.Message = message
		}
		job.mu.Unlock()
		if message != "" {
			q.addLogUnlessRecent(job, "info", message)
		}
	}
}

// Cancel cancels a pending or running job.
// H5: Now supports cancellation of running jobs via context.
func (q *Queue) Cancel(jobID string) error {
	q.jobsMu.RLock()
	job, ok := q.jobs[jobID]
	q.jobsMu.RUnlock()
	if !ok {
		return fmt.Errorf("job not found: %s", jobID)
	}

	// The state decision and terminal transition share the same lock as the
	// worker claim. This makes cancel linearizable with a queued resume.
	job.mu.Lock()
	state := job.State
	cancelFunc := job.cancelFunc
	if state != JobStatePending && state != JobStateWaiting && state != JobStateRunning {
		job.mu.Unlock()
		return fmt.Errorf("cannot cancel job in state: %s", state)
	}
	if job.handOver != nil {
		job.mu.Unlock()
		return ErrRestarting
	}
	if job.Type == JobTypeSupportIONOSMemoryReplacement {
		// Its home may be stopped between two steps. Support takes the move back.
		job.mu.Unlock()
		return errors.New("a move to another server cannot be canceled, it can only be taken back")
	}
	if state != JobStateRunning {
		now := time.Now()
		job.State = JobStateCancelled
		job.CompletedAt = &now
		job.WaitReason = ""
		job.NextResumeAt = nil
		job.Error = "Job canceled by user request"
		job.cancelFunc = nil
	} else {
		job.cancellationRequested = true
		job.cancellationReason = "Job canceled by user request"
	}
	job.mu.Unlock()

	// A timer that already enqueued this pointer is harmless: processJob's
	// atomic claim rejects the canceled state. Cancel the tracked timer too so
	// no unnecessary delayed wakeup remains.
	q.cancelResume(jobID)
	if cancelFunc != nil {
		cancelFunc()
	}
	if state == JobStateRunning {
		q.addLog(job, "warn", "Job cancellation requested; waiting for the handler to stop")
		q.log.Info("job_cancellation_requested", "id", jobID, "previous_state", state)
	} else {
		q.addLog(job, "warn", "Job canceled")
		q.log.Info("job_canceled", "id", jobID, "previous_state", state)
	}

	return nil
}

// cancelJobInternal is called when a job is canceled via context.
func (q *Queue) cancelJobInternal(job *Job, reason string) {
	q.cancelResume(job.ID)

	now := time.Now()
	job.mu.Lock()
	if isTerminalJobState(job.State) {
		job.mu.Unlock()
		return
	}
	job.State = JobStateCancelled
	job.CompletedAt = &now
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.Error = reason
	job.cancelFunc = nil
	job.mu.Unlock()
	q.addLog(job, "warn", reason)
	q.log.Info("job_canceled", "id", job.ID, "reason", reason)
}

// Stats returns queue statistics.
func (q *Queue) Stats() map[string]int {
	q.jobsMu.RLock()
	defer q.jobsMu.RUnlock()

	stats := map[string]int{
		"total":     len(q.jobs),
		"pending":   0,
		"waiting":   0,
		"running":   0,
		"completed": 0,
		"failed":    0,
		"canceled":  0,
	}

	for _, job := range q.jobs {
		// H8: Read job state with lock
		job.mu.RLock()
		state := job.State
		job.mu.RUnlock()

		switch state {
		case JobStatePending:
			stats["pending"]++
		case JobStateWaiting:
			stats["waiting"]++
		case JobStateRunning:
			stats["running"]++
		case JobStateCompleted:
			stats["completed"]++
		case JobStateFailed:
			stats["failed"]++
		case JobStateCancelled:
			stats["canceled"]++
		}
	}

	return stats
}
