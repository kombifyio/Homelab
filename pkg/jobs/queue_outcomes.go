package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/providererrors"
)

func (q *Queue) handleJobExecutionError(ctx context.Context, job *Job, err error) {
	if waitErr, waiting := asJobWaitError(err); waiting {
		waitReason := strings.TrimSpace(waitErr.Reason)
		if waitReason == "" {
			waitReason = "waiting_dependency"
		}
		q.recordJobOutcome(job, jobPendingOutcome(job, waitReason, map[string]any{
			"wait_reason": waitReason,
		}))
		q.waitJob(ctx, job, waitErr)
		return
	}
	// A wrapped ProvisionError still names its failed step. An explicit
	// JobError classification keeps its own retry decision.
	var provisionErr *ProvisionError
	var classified *JobError
	if !errors.As(err, &classified) && errors.As(err, &provisionErr) && provisionErr != nil {
		job.mu.Lock()
		if job.State == JobStateRunning {
			job.Step = provisionErr.Step
		}
		job.mu.Unlock()
		q.recordJobOutcome(job, provisionFailureOutcome(job, provisionErr))
		q.failJobWithDetails(job, provisionErr.Message, provisionErr.Details)
		return
	}
	category := ClassifyError(err)
	retryable := IsRetryable(err)
	job.mu.RLock()
	currentAttempts := job.Attempts
	maxAttempts := job.MaxAttempts
	job.mu.RUnlock()
	q.log.Warn("job_error", "id", job.ID, "error", err, "category", category.String(), "retryable", retryable)
	if retryable && currentAttempts < maxAttempts {
		q.recordJobOutcome(job, jobPendingOutcome(job, WaitReasonRetryBackoff, map[string]any{
			"error_category": category.String(), "attempt": currentAttempts,
		}))
		q.deferJobRetry(ctx, job, err, category, currentAttempts)
		return
	}
	reason := fmt.Sprintf("max attempts reached (%d/%d): %s", currentAttempts, maxAttempts, err)
	if !retryable {
		reason = fmt.Sprintf("non-retryable error (%s): %s", category.String(), err)
	}
	reasonCode, extra := "job_"+category.String(), map[string]any{
		"error_category": category.String(), "attempts": currentAttempts,
	}
	if advancedReason, advancedOperation, ok := advancedFailureReason(err); ok {
		// A StackKits Advanced denial or unavailable operation keeps its own
		// machine-readable reason instead of the generic job category.
		reasonCode, extra["stackkit_operation"] = advancedReason, advancedOperation
	}
	decision := jobFailedOutcome(job, reasonCode, false, extra)
	var lifecycleFailed *StackKitLifecycleFailedError
	if errors.As(err, &lifecycleFailed) {
		decision, reason = stackKitLifecycleFailureOutcome(job, lifecycleFailed, extra), lifecycleFailed.Error()
	}
	q.recordJobOutcome(job, decision)
	q.failJob(job, reason)
}

func (q *Queue) deferJobRetry(ctx context.Context, job *Job, err error, category ErrorCategory, currentAttempts int) {
	delay := DefaultRetryPolicy().CalculateDelay(currentAttempts)
	nextResumeAt := time.Now().UTC().Add(delay)
	q.addLog(job, "warn", fmt.Sprintf("Attempt %d failed (%s): %s. Retrying in %v...", currentAttempts, category.String(), err, delay))
	job.mu.Lock()
	if job.State != JobStateRunning {
		job.mu.Unlock()
		return
	}
	job.State = JobStateWaiting
	job.WaitReason = WaitReasonRetryBackoff
	job.NextResumeAt = &nextResumeAt
	job.Message = fmt.Sprintf("Retrying after a %s error", category.String())
	job.cancelFunc = nil
	job.mu.Unlock()
	q.log.Info("job_retry_waiting", "id", job.ID, "attempt", currentAttempts+1, "resume_at", nextResumeAt)
	q.scheduleResume(ctx, job, delay)
}

func (q *Queue) completeJob(job *Job) {
	completed := time.Now()
	job.mu.Lock()
	if job.State != JobStateRunning {
		job.mu.Unlock()
		return
	}
	job.State = JobStateCompleted
	job.CompletedAt = &completed
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.Progress = 100
	job.cancelFunc = nil
	startedAt := cloneTimePointer(job.StartedAt)
	job.mu.Unlock()
	if !jobCompletionOutcomeIsActionable(job) {
		q.recordJobOutcome(job, jobAvailableOutcome(job))
	}
	q.addLog(job, "info", "Job completed successfully")
	if startedAt != nil {
		q.log.Info("job_completed", "id", job.ID, "duration", completed.Sub(*startedAt))
	} else {
		q.log.Info("job_completed", "id", job.ID)
	}
}

func (q *Queue) deferBusyExecutionClaim(
	ctx context.Context,
	job *Job,
	cleanup func(),
	previousStartedAt *time.Time,
) {
	q.deferExecutionClaim(
		ctx,
		job,
		cleanup,
		previousStartedAt,
		WaitReasonStackExecution,
		"Another operation for this stack is still running",
		"Waiting for the active stack operation to finish",
	)
}

func (q *Queue) deferUnavailableExecutionClaim(
	ctx context.Context,
	job *Job,
	cleanup func(),
	previousStartedAt *time.Time,
	claimErr error,
) {
	q.deferExecutionClaim(
		ctx,
		job,
		cleanup,
		previousStartedAt,
		WaitReasonExecutionClaim,
		"Durable execution coordination is temporarily unavailable",
		fmt.Sprintf("Waiting for durable execution coordination: %v", claimErr),
	)
}

func (q *Queue) deferExecutionClaim(
	ctx context.Context,
	job *Job,
	cleanup func(),
	previousStartedAt *time.Time,
	waitReason string,
	message string,
	logMessage string,
) {
	// The retry is bounded rather than a flat 1/s hot loop, and a wait that
	// outlives ExecutionDeferAlertAfter is reported instead of staying silent:
	// a stack whose claim is held by a job nothing can reclaim used to defer
	// once per second forever with nothing above info level to show for it.
	now := time.Now().UTC()
	retryAfter, alert := q.noteExecutionDefer(job.ID, waitReason, now)
	nextResumeAt := now.Add(retryAfter)
	job.State = JobStateWaiting
	// The durable claim leaves the record pending. Preserve its previous
	// execution generation so a waiting snapshot can still pass the store's
	// compare-and-swap fence after an earlier waiting attempt.
	job.StartedAt = cloneTimePointer(previousStartedAt)
	if job.Attempts > 0 {
		job.Attempts--
	}
	job.WaitReason = waitReason
	job.NextResumeAt = &nextResumeAt
	job.Message = message
	job.Error = ""
	job.ErrorDetails = ""
	jobType := job.Type
	targetType := job.TargetType
	targetID := job.TargetID
	job.cancelFunc = nil
	job.mu.Unlock()
	cleanup()
	q.addLog(job, "info", logMessage)
	q.log.Info("job_execution_deferred", "id", job.ID, "target", targetID, "reason", waitReason,
		"resume_at", nextResumeAt, "retry_in", retryAfter.String())
	if alert != nil {
		alert.JobType = jobType
		alert.TargetType = targetType
		alert.TargetID = targetID
		q.log.Warn("job_execution_defer_stalled",
			"id", alert.JobID, "type", string(alert.JobType), "target", alert.TargetID,
			"reason", alert.WaitReason, "waiting_for", alert.WaitingFor.String(),
			"attempts", alert.Attempts, "retry_in", alert.NextRetryIn.String())
		if observer := q.executionDeferObserver(); observer != nil {
			observer(*alert)
		}
	}
	q.scheduleResume(ctx, job, retryAfter)
}

func (q *Queue) waitJob(ctx context.Context, job *Job, waitErr *JobWaitError) {
	delay := waitErr.ResumeAfter
	if delay <= 0 {
		delay = defaultJobWaitResumeDelay
	}
	nextResumeAt := time.Now().UTC().Add(delay)
	reason := waitErr.Reason
	if reason == "" {
		reason = "waiting_dependency"
	}
	message := waitErr.Error()
	waitLog := fmt.Sprintf("%s Next resume at %s.", message, nextResumeAt.Format(time.RFC3339))

	job.mu.Lock()
	if job.State != JobStateRunning {
		job.mu.Unlock()
		return
	}
	if job.Attempts > 0 {
		job.Attempts--
	}
	job.State = JobStateWaiting
	job.CompletedAt = nil
	job.WaitReason = reason
	job.NextResumeAt = &nextResumeAt
	job.Message = message
	job.Error = ""
	job.ErrorDetails = ""
	job.cancelFunc = nil
	if !recentJobLogHasPrefix(job.Logs, "info", message+" Next resume at ") {
		job.Logs = append(job.Logs, LogEntry{
			Timestamp: time.Now(),
			Level:     "info",
			Message:   waitLog,
		})
	}
	job.mu.Unlock()

	q.log.Info("job_waiting", "id", job.ID, "reason", reason, "resume_at", nextResumeAt)
	schedule := q.scheduleResume(ctx, job, delay)
	if schedule == nil {
		return
	}
	job.mu.RLock()
	stillWaiting := job.State == JobStateWaiting
	job.mu.RUnlock()
	if !stillWaiting {
		q.cancelResumeSchedule(job.ID, schedule)
	}
}

func (q *Queue) failJob(job *Job, errMsg string) {
	q.cancelResume(job.ID)
	now := time.Now()
	job.mu.Lock()
	if isTerminalJobState(job.State) {
		job.mu.Unlock()
		return
	}
	job.State = JobStateFailed
	job.CompletedAt = &now
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.Error = errMsg
	job.cancelFunc = nil
	job.mu.Unlock()
	q.addLog(job, "error", errMsg)

	q.log.Error("job_failed", providerErrorLogAttrs(errMsg, "id", job.ID, "error", errMsg)...)
}

// failJobWithDetails sets detailed error information for troubleshooting.
func (q *Queue) failJobWithDetails(job *Job, errMsg, details string) {
	q.cancelResume(job.ID)
	now := time.Now()
	job.mu.Lock()
	if isTerminalJobState(job.State) {
		job.mu.Unlock()
		return
	}
	job.State = JobStateFailed
	job.CompletedAt = &now
	job.WaitReason = ""
	job.NextResumeAt = nil
	job.Error = errMsg
	job.ErrorDetails = details
	job.cancelFunc = nil
	job.mu.Unlock()
	q.addLog(job, "error", errMsg)

	q.log.Error("job_failed", providerErrorLogAttrs(errMsg+"\n"+details,
		"id", job.ID,
		"error", errMsg,
		"details", details,
	)...)
}

func isTerminalJobState(state JobState) bool {
	return state == JobStateCompleted || state == JobStateFailed || state == JobStateCancelled
}

func providerErrorLogAttrs(message string, attrs ...any) []any {
	info := providererrors.ClassifyMessage(message)
	if !info.HasSignal() {
		return attrs
	}
	out := make([]any, 0, len(attrs)+10)
	out = append(out, attrs...)
	if info.Provider != "" {
		out = append(out, "provider_id", info.Provider)
	}
	if info.Code != "" {
		out = append(out, "provider_error_code", info.Code)
	}
	if info.Category != "" {
		out = append(out, "provider_error_category", info.Category)
	}
	if info.RetryHint != "" {
		out = append(out, "provider_retry_hint", info.RetryHint)
	}
	if info.Summary != "" {
		out = append(out, "provider_error_summary", info.Summary)
	}
	out = append(out, "terminal_for_attempt", info.Terminal)
	return out
}

// H8: addLog uses job mutex to safely append to Logs slice
func (q *Queue) addLog(job *Job, level, message string) {
	job.mu.Lock()
	defer job.mu.Unlock()
	job.Logs = append(job.Logs, LogEntry{
		Timestamp: time.Now(),
		Level:     level,
		Message:   message,
	})
}

// recentJobLogWindow bounds replay-noise suppression. A waiting job replays its
// handler every few seconds and would otherwise append the same progress lines
// on every cycle for the whole wait.
const recentJobLogWindow = 32

func recentJobLogHasPrefix(logs []LogEntry, level, prefix string) bool {
	start := len(logs) - recentJobLogWindow
	if start < 0 {
		start = 0
	}
	for _, entry := range logs[start:] {
		if entry.Level == level && strings.HasPrefix(entry.Message, prefix) {
			return true
		}
	}
	return false
}

// addLogUnlessRecent appends a log line unless the same line is already among
// the most recent entries, so replayed progress is not logged again.
func (q *Queue) addLogUnlessRecent(job *Job, level, message string) {
	job.mu.Lock()
	defer job.mu.Unlock()
	start := len(job.Logs) - recentJobLogWindow
	if start < 0 {
		start = 0
	}
	for _, entry := range job.Logs[start:] {
		if entry.Level == level && entry.Message == message {
			return
		}
	}
	job.Logs = append(job.Logs, LogEntry{Timestamp: time.Now(), Level: level, Message: message})
}
