package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
)

// Causes of an interrupted run (section 5.2) as the move records them in
// result.workload_relocation.interruption.
const (
	relocationInterruptedShutdown         = "shutdown"
	relocationInterruptedCancelled        = "cancelled"
	relocationInterruptedCheckpointFailed = "checkpoint_failed"
)

// Move outcome states a refused or self-unwound move ends in; neither leaves
// the source stack changed.
const (
	RelocationStatePreflightFailed = "preflight_failed"
	RelocationStateAborted         = "aborted"
	RelocationStateMoved           = "moved"
)

// unwindJobIDField is unwind.job_id, the job that owns the current attempt.
const unwindJobIDField = "job_id"

// inRunUnwindWindow is epoch 0's attempt deadline (section 5.3): a direct
// serve or an in-process push still running ends within its share window.
const inRunUnwindWindow = 30 * time.Minute

// interruptedBy decides the first three causes of section 5.2 for a failure
// after the transferring commit. It returns false for a command's own
// failure in a live job (cause 4).
func (m *nativeRelocation) interruptedBy(err error) (string, bool) {
	switch {
	case errors.Is(err, agentcontrol.ErrExecutionFenced) || errors.Is(err, ErrExecutionSnapshotFenced) || m.job.Snapshot().PersistenceSuppressed:
		return "fence", true
	case m.q.ShuttingDown():
		return relocationInterruptedShutdown, true
	}
	if requested, _ := m.job.CancellationInfo(); requested {
		return relocationInterruptedCancelled, true
	}
	return "", false
}

// interrupt ends the run without an unwind ending. A fence writes and
// releases nothing; a shutdown or a cancellation records its cause and keeps
// the slot; a failed checkpoint records checkpoint_failed. Nothing is sent.
func (m *nativeRelocation) interrupt(cause string, err error) error {
	if cause == "fence" {
		m.fenced, m.keepSlot = true, true
		// Nothing of this process reaches the row again, its terminal state
		// least of all: the reclaim owns that write and the withdrawal of the
		// move's queued commands.
		detachLostExecution(m.q, m.job)
		return fmt.Errorf("the move lost its execution; nothing more was sent: %w", err)
	}
	if cause != relocationInterruptedCheckpointFailed {
		m.keepSlot = true
	}
	m.outcome["interruption"] = map[string]interface{}{"cause": cause, "step": m.job.Snapshot().Step}
	m.job.replaceResult(m.summary)
	return fmt.Errorf("the move was interrupted (%s); the source stays stopped with its data: %w", cause, err)
}

// transferringCommitFailed ends a move whose transferring checkpoint did not
// commit (section 5.3): no unwind, nothing sent.
func (m *nativeRelocation) transferringCommitFailed(err error) error {
	cause, interrupted := m.interruptedBy(err)
	if cause != "fence" {
		if interrupted {
			m.keepSlot = true
		}
		cause = relocationInterruptedCheckpointFailed
	}
	return m.finish(m.interrupt(cause, err), false)
}

// unwindInRun handles a failure after the transferring commit and before the
// destination is verified: a fence, a shutdown or a cancellation interrupts
// the run; a command's own failure runs epoch 0 of the unwind (section 5.3),
// which replaces the earlier in-run abort and sends only through records the
// move's checkpoint committed first.
func (m *nativeRelocation) unwindInRun(ctx context.Context, cause error) error {
	if interruption, interrupted := m.interruptedBy(cause); interrupted {
		return m.interrupt(interruption, cause)
	}
	commands, ok := m.cfg.Sender.(unwindCommandStore)
	if !ok {
		return fmt.Errorf("%w; the unwind cannot read its commands back, the source stays stopped with its data", cause)
	}
	now := m.clock.Now().UTC()
	deadline := now.Add(inRunUnwindWindow)
	m.outcome["unwind"] = map[string]interface{}{
		"epoch": 0, unwindJobIDField: m.job.ID, "first_attempt_at": now.Format(time.RFC3339), "attempt_deadline": deadline.Format(time.RFC3339),
	}
	m.q.UpdateProgress(m.job.ID, 90, "Stopping the move; the source keeps its data")
	// The move's deferred release governs its slot, so the attempt releases none.
	cfg := m.cfg
	cfg.TransferRelay = nil
	attempt := &unwindAttempt{cfg: cfg, commands: commands, clock: m.clock, req: m.req, release: m.release, moveID: m.job.ID, host: m.job.ID,
		deadline: deadline, outcome: m.outcome, touched: map[string]bool{"unwind": true}}
	attempt.commit = func(ctx context.Context, _ map[string]any) error { return m.checkpoint(ctx) }
	state, err := attempt.run(ctx)
	if err != nil {
		return m.interruptedUnwind(err, cause)
	}
	reason, _ := attempt.unwind()["reason_code"].(string)
	switch state {
	case unwindStateDone:
		return fmt.Errorf("%w; the move was stopped and the source runs again with its data", cause)
	case unwindStateRetryable:
		m.keepSlot = true
		return fmt.Errorf("%w; the destination stop or the source resume did not run yet (%s), the source stays stopped with its data", cause, reason)
	default:
		return fmt.Errorf("%w; the move could not be unwound (%s %s), the source stays stopped with its data", cause, state, reason)
	}
}

// interruptedUnwind ends an epoch 0 that stopped without an ending. Its
// records and a recorded stopped outcome stay; the move is
// source_resume_required once the destination's stop is recorded, otherwise
// transferring (section 5.3).
func (m *nativeRelocation) interruptedUnwind(err, cause error) error {
	interruption, interrupted := m.interruptedBy(err)
	if !interrupted {
		interruption = relocationInterruptedCheckpointFailed
	}
	if interruption != "fence" {
		// The move stays unwindable, so a later attempt needs the same slot
		// (5.3), whatever interrupted this one.
		m.keepSlot = true
		unwind, _ := m.outcome["unwind"].(map[string]interface{})
		state, inProgress := "transferring", unwindStateStopping
		if stopped, _ := m.outcome["destination_outcome"].(string); stopped != "" {
			state, inProgress = "source_resume_required", unwindStateResuming
		}
		m.outcome["state"] = state
		// An ending whose commit did not land is not the move's ending: its
		// state, reason, error and the resumed source state go with it.
		if current, _ := unwind["state"].(string); current != unwindStateStopping && current != unwindStateResuming && unwind != nil {
			unwind["state"] = inProgress
			delete(unwind, "reason_code")
			delete(unwind, "last_error")
			m.outcome["source_state"] = "held"
		}
	}
	return m.interrupt(interruption, errors.Join(cause, err))
}
