package jobs

import (
	"context"
	"sort"
	"time"
)

func (q *Queue) cancelJobsForShutdown() {
	q.jobsMu.RLock()
	queued := make([]*Job, 0, len(q.jobs))
	for _, job := range q.jobs {
		queued = append(queued, job)
	}
	q.jobsMu.RUnlock()

	for _, job := range queued {
		var cancel context.CancelFunc
		job.mu.Lock()
		switch job.State {
		case JobStatePending, JobStateWaiting:
			// Unclaimed durable work belongs to the control plane, not this
			// process. Detach the local projection without turning a restart into
			// a user cancellation or erasing enrollment recovery evidence.
			job.suppressPersistence = true
			job.cancelFunc = nil
		case JobStateRunning:
			// The handler ends first. The queue's own end cancels its context;
			// a job the next process goes on with is handed over then, and only
			// the others are canceled here.
			if q.executionSnapshotSyncer() != nil && ResumesAfterRestart(job.Type, job.TargetID, job.Payload) {
				break
			}
			job.cancellationRequested = true
			job.cancellationReason = "Job canceled during orchestrator shutdown"
			cancel = job.cancelFunc
		}
		job.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
}

// DetachFencedExecution stops this process from executing a job whose durable
// row has been claimed by someone else.
//
// A durable fence means another executor owns the row, so this process is a
// zombie: continuing would let two processes drive the same job against real
// providers, which is exactly what the fence exists to prevent. Previously the
// progress-sync goroutine simply returned on a fence, which stopped the
// reporting but left the handler running.
//
// The semantics are the shutdown ones, not Cancel's. Cancel writes a terminal
// cancellation, which would corrupt a row this process no longer owns. Here the
// local context is cancelled, persistence is suppressed so the unwinding
// handler cannot write over the new owner, and the durable row is left entirely
// to whoever holds it.
//
// Returns true when a running execution was detached.
func (q *Queue) DetachFencedExecution(jobID, reason string) bool {
	return q.DetachFencedExecutionIfUnchanged(jobID, JobSnapshot{ID: jobID}, reason)
}

// DetachFencedExecutionIfUnchanged atomically verifies that the local
// execution still matches the snapshot whose durable sync was fenced before
// suppressing or cancelling it. A waiting job can be claimed by this same
// process between a caller's conflict check and the detach; detaching that new
// execution would strand a valid durable claim with no executor.
func (q *Queue) DetachFencedExecutionIfUnchanged(jobID string, observed JobSnapshot, reason string) bool {
	q.jobsMu.RLock()
	job, ok := q.jobs[jobID]
	q.jobsMu.RUnlock()
	if !ok {
		return false
	}
	if reason == "" {
		reason = "Durable job execution was claimed by another process"
	}
	var cancel context.CancelFunc
	job.mu.Lock()
	if observed.ID != "" && observed.State != "" && !jobSnapshotMatchesFenceLocked(observed, job) {
		job.mu.Unlock()
		return false
	}
	detached := job.State == JobStateRunning
	if detached {
		// The handler owns its own unwinding; only its context is cancelled.
		job.cancellationRequested = true
		job.cancellationReason = reason
		cancel = job.cancelFunc
	}
	// Suppress in every non-terminal state: a fenced projection must never write
	// over the executor that now owns the row.
	switch job.State {
	case JobStatePending, JobStateWaiting, JobStateRunning:
		job.suppressPersistence = true
	}
	job.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return detached
}

func jobSnapshotMatchesFenceLocked(observed JobSnapshot, job *Job) bool {
	if observed.Type != job.Type || observed.State != job.State {
		return false
	}
	if observed.StartedAt == nil || job.StartedAt == nil {
		return observed.StartedAt == nil && job.StartedAt == nil
	}
	return observed.StartedAt.Equal(*job.StartedAt)
}

// cleanupWorker periodically removes old completed jobs to prevent memory leaks.
func (q *Queue) cleanupWorker() {
	defer q.wg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-q.ctx.Done():
			return
		case <-ticker.C:
			q.cleanupOldJobs()
		}
	}
}

// cleanupOldJobs removes completed/failed/canceled jobs older than TTL.
func (q *Queue) cleanupOldJobs() {
	q.jobsMu.Lock()
	defer q.jobsMu.Unlock()

	now := time.Now()
	toDelete := make([]string, 0)
	completedCount := 0

	// Count completed jobs and mark old ones for deletion
	for id, job := range q.jobs {
		job.mu.RLock()
		state := job.State
		completedAt := job.CompletedAt
		job.mu.RUnlock()
		if isTerminalJobState(state) {
			completedCount++
			if completedAt != nil && now.Sub(*completedAt) > q.completedJobTTL {
				toDelete = append(toDelete, id)
			}
		}
	}

	// Delete old jobs
	for _, id := range toDelete {
		delete(q.jobs, id)
		q.clearExecutionDefer(id)
	}

	// If still over limit, delete oldest completed jobs
	if completedCount-len(toDelete) > q.maxCompletedJobs {
		// Find and delete excess completed jobs (oldest first)
		type jobAge struct {
			id  string
			age time.Time
		}
		completed := make([]jobAge, 0)
		for id, job := range q.jobs {
			job.mu.RLock()
			state := job.State
			createdAt := job.CreatedAt
			completedAt := job.CompletedAt
			job.mu.RUnlock()
			if isTerminalJobState(state) {
				// Use CompletedAt if available, otherwise fall back to CreatedAt
				age := createdAt
				if completedAt != nil {
					age = *completedAt
				}
				completed = append(completed, jobAge{id: id, age: age})
			}
		}
		// Sort by age (oldest first) using optimized sort
		sort.Slice(completed, func(i, j int) bool {
			return completed[i].age.Before(completed[j].age)
		})
		// Delete excess
		excess := len(completed) - q.maxCompletedJobs
		for i := 0; i < excess && i < len(completed); i++ {
			delete(q.jobs, completed[i].id)
		}
	}

	if len(toDelete) > 0 {
		q.log.Debug("cleaned_up_old_jobs", "count", len(toDelete))
	}
}
