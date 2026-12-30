package jobs

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/kombifyio/homelab/pkg/releasechannel"
)

func (q *Queue) worker(ctx context.Context, id int) {
	defer q.wg.Done()
	q.log.Debug("worker_started", "worker_id", id)

	for {
		select {
		case <-ctx.Done():
			return
		case <-q.ctx.Done():
			return
		case job, ok := <-q.pending:
			if !ok {
				return // Channel closed
			}
			q.processJob(ctx, job)
		}
	}
}

type jobExecutionAttempt struct {
	ctx                  context.Context
	cleanup              func()
	attempts             int
	maxAttempts          int
	previousState        JobState
	previousStartedAt    *time.Time
	previousWaitReason   string
	previousNextResumeAt *time.Time
	previousAttempts     int
}

func (q *Queue) processJob(ctx context.Context, job *Job) {
	if !queueAdmitsJob(job) {
		q.log.Warn("job_execution_not_owned", "reason", releasechannel.ErrTenantNotOwned)
		return
	}
	releaseTarget, acquired := q.acquireTargetExecution(ctx, job)
	if !acquired {
		return
	}
	defer releaseTarget()

	attempt, started := q.beginJobExecution(ctx, job)
	if !started {
		return
	}
	defer attempt.cleanup()

	snapshot := job.Snapshot()
	handler, ok := q.getHandler(snapshot.Type)
	if !ok {
		q.failJob(job, fmt.Sprintf("no handler for job type: %s", snapshot.Type))
		return
	}
	if admit := q.executionAdmission(); admit != nil {
		if err := admit(attempt.ctx, snapshot); err != nil {
			q.finishJobExecution(ctx, attempt.ctx, job, err)
			return
		}
	}
	q.addLogUnlessRecent(job, "info", fmt.Sprintf("Job started (attempt %d/%d)", attempt.attempts, attempt.maxAttempts))
	q.log.Info("job_started", "id", snapshot.ID, "type", snapshot.Type, "target", snapshot.TargetID, "attempt", attempt.attempts)

	handlerCtx, finishSentry := withJobSentryScope(attempt.ctx, job)
	var handlerErr error
	func() {
		defer func() {
			// A handler panic is reported to Sentry before the process goes down:
			// recover() works only here, in the deferred function itself.
			if rec := recover(); rec != nil {
				finishSentry(&jobPanicError{value: rec, stack: debug.Stack()})
				panic(rec)
			}
			if isJobWaitError(handlerErr) {
				finishSentry(nil)
				return
			}
			finishSentry(handlerErr)
		}()
		handlerErr = handler(handlerCtx, job, q)
	}()
	q.finishJobExecution(ctx, handlerCtx, job, handlerErr)
}

func (q *Queue) beginJobExecution(ctx context.Context, job *Job) (*jobExecutionAttempt, bool) {
	if !queueAdmitsJob(job) {
		q.log.Warn("job_execution_not_owned", "reason", releasechannel.ErrTenantNotOwned)
		return nil, false
	}
	jobCtx, cancelJob := context.WithCancelCause(ctx)
	jobCancel := func() { cancelJob(nil) }
	stopQueueCancellation := context.AfterFunc(q.ctx, func() {
		if q.goesOnAfterRestart(job) {
			cancelJob(errInterruptedByRestart)
			return
		}
		jobCancel()
	})
	cleanup := func() {
		stopQueueCancellation()
		jobCancel()
	}
	jobCtx = contextWithInterruptedRun(contextWithJobAuthorization(jobCtx, job), job)
	if jobCtx.Err() != nil {
		cleanup()
		return nil, false
	}

	claimer := q.executionClaimer()
	job.mu.Lock()
	if job.suppressPersistence || (job.State != JobStatePending && job.State != JobStateWaiting) {
		job.mu.Unlock()
		cleanup()
		return nil, false
	}
	if _, withdrawn := ApplicationConsentJobMarks(job.Result); withdrawn {
		// The process ended before it could end this job. The owner was told
		// that nothing is sent, so it ends here, before it claims anything.
		job.mu.Unlock()
		cleanup()
		q.clearExecutionDefer(job.ID)
		q.cancelJobInternal(job, errApplicationConsentWithdrawn.Error())
		return nil, false
	}
	attempt := &jobExecutionAttempt{
		ctx: jobCtx, cleanup: cleanup, previousState: job.State,
		previousStartedAt: cloneTimePointer(job.StartedAt), previousWaitReason: job.WaitReason,
		previousNextResumeAt: cloneTimePointer(job.NextResumeAt), previousAttempts: job.Attempts,
	}
	job.cancelFunc = jobCancel
	job.cancellationRequested = false
	job.cancellationReason = ""
	now := time.Now().UTC().Truncate(time.Microsecond)
	job.State = JobStateRunning
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.StartedAt = &now
	job.Attempts++
	job.executionClaimPending = claimer != nil
	attempt.attempts = job.Attempts
	attempt.maxAttempts = job.MaxAttempts
	claim := ExecutionClaim{
		JobID: job.ID, TenantID: firstJobString(job.Payload, job.Result, "tenant_id"),
		JobType: job.Type, TargetType: job.TargetType, TargetID: job.TargetID, StartedAt: now,
		PreviousStartedAt: attempt.previousStartedAt,
	}
	job.mu.Unlock()

	if claimer != nil {
		if claim.TenantID == "" {
			q.handleExecutionClaimError(ctx, job, attempt, fmt.Errorf("%w: missing tenant identity", ErrExecutionClaimFenced))
			return nil, false
		}
		claimCtx, cancelClaim := context.WithTimeout(jobCtx, durableExecutionClaimTimeout)
		claimErr := claimer(claimCtx, claim)
		cancelClaim()
		if claimErr != nil {
			q.handleExecutionClaimError(ctx, job, attempt, claimErr)
			return nil, false
		}
		job.mu.Lock()
		job.executionClaimPending = false
		job.mu.Unlock()
	}
	if requested, reason := q.jobCancellation(job, jobCtx); requested {
		attempt.cleanup()
		q.clearExecutionDefer(job.ID)
		if q.ShuttingDown() && q.goesOnAfterRestart(job) {
			q.handOverJob(job)
			return nil, false
		}
		q.cancelJobInternal(job, reason)
		return nil, false
	}
	// The claim was won, so any defer streak this job had accumulated is over
	// and the next block must start from the base interval again.
	q.clearExecutionDefer(job.ID)
	return attempt, true
}

func (q *Queue) handleExecutionClaimError(ctx context.Context, job *Job, attempt *jobExecutionAttempt, claimErr error) {
	job.mu.Lock()
	job.executionClaimPending = false
	requested := job.cancellationRequested || attempt.ctx.Err() != nil
	reason := job.cancellationReason
	if requested {
		q.restoreUnclaimedExecutionLocked(job, attempt)
		shutdown := q.ctx.Err() != nil || reason == "Job canceled during orchestrator shutdown"
		if shutdown {
			job.suppressPersistence = true
			job.mu.Unlock()
			attempt.cleanup()
			return
		}
		job.mu.Unlock()
		attempt.cleanup()
		if reason == "" {
			reason = "Job canceled by user request"
		}
		q.cancelJobInternal(job, reason)
		return
	}
	if errors.Is(claimErr, ErrExecutionNodeMaintenance) {
		q.deferExecutionClaim(ctx, job, attempt.cleanup, attempt.previousStartedAt, WaitReasonNodeMaintenance,
			"The server is being rebooted or updated", "Waiting for the server maintenance to finish")
		return
	}
	if errors.Is(claimErr, ErrExecutionTargetBusy) {
		q.deferBusyExecutionClaim(ctx, job, attempt.cleanup, attempt.previousStartedAt)
		return
	}
	if errors.Is(claimErr, ErrExecutionClaimFenced) {
		q.restoreUnclaimedExecutionLocked(job, attempt)
		job.suppressPersistence = true
		job.mu.Unlock()
		attempt.cleanup()
		q.clearExecutionDefer(job.ID)
		q.log.Warn("job_execution_claim_fenced", "id", job.ID, "type", job.Type, "target", job.TargetID, "error", claimErr)
		return
	}
	q.deferUnavailableExecutionClaim(ctx, job, attempt.cleanup, attempt.previousStartedAt, claimErr)
}

func (q *Queue) restoreUnclaimedExecutionLocked(job *Job, attempt *jobExecutionAttempt) {
	job.executionClaimPending = false
	job.State = attempt.previousState
	job.StartedAt = cloneTimePointer(attempt.previousStartedAt)
	job.WaitReason = attempt.previousWaitReason
	job.NextResumeAt = cloneTimePointer(attempt.previousNextResumeAt)
	job.Attempts = attempt.previousAttempts
	job.cancelFunc = nil
}

func (q *Queue) jobCancellation(job *Job, jobCtx context.Context) (bool, string) {
	job.mu.RLock()
	requested := job.cancellationRequested
	reason := job.cancellationReason
	job.mu.RUnlock()
	if !requested && jobCtx.Err() != context.Canceled {
		return false, ""
	}
	if reason == "" {
		if q.ctx.Err() != nil {
			reason = "Job canceled during orchestrator shutdown"
		} else {
			reason = "Job canceled by user request"
		}
	}
	return true, reason
}

func (q *Queue) finishJobExecution(ctx, jobCtx context.Context, job *Job, handlerErr error) {
	if q.ShuttingDown() && q.goesOnAfterRestart(job) {
		// Also after a handler that ended without an error: it may have left
		// out what its canceled context did not allow any more.
		q.handOverJob(job)
		return
	}
	if requested, reason := q.jobCancellation(job, jobCtx); requested {
		q.cancelJobInternal(job, reason)
		return
	}
	if handlerErr != nil {
		q.handleJobExecutionError(ctx, job, handlerErr)
		return
	}
	q.completeJob(job)
}
