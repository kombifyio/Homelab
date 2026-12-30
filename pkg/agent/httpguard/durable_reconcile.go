package httpguard

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/agent/procfence"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// clearPreviousExecutors proves that no executor from an earlier Guard process
// is still running before conflicting work is admitted. Service control-group
// kill semantics normally make this a no-op; this is the defense for hosts where
// the Guard is not under that unit.
func (d *durableOps) clearPreviousExecutors(store *journal.Store) error {
	entries := store.Entries(func(e journal.Entry) bool {
		return e.Executor != nil && (e.State == journal.StateDispatched || e.State == journal.StateOutcomeUnknown)
	})
	for _, e := range entries {
		if err := d.excludeExecutor(e); err != nil {
			return err
		}
	}
	return nil
}

func (d *durableOps) excludeExecutor(e journal.Entry) error {
	if e.Executor == nil {
		return nil
	}
	d.mu.Lock()
	done := d.cleared[e.Intent.CommandID]
	d.mu.Unlock()
	if done {
		return nil
	}
	if err := procfence.EnsureGone(e.Executor.PID, e.Executor.PGID, e.Executor.StartTicks, exclusionTimeout); err != nil {
		return fmt.Errorf("previous executor of %s is not proven gone: %w", e.Intent.CommandID, err)
	}
	d.mu.Lock()
	d.cleared[e.Intent.CommandID] = true
	d.mu.Unlock()
	return nil
}

// recoverInterrupted runs once per opened journal. A command with a dispatched
// marker and no result is an outcome_unknown: it is reported as such and
// reconciled, never executed again. An intent whose authority lapsed is refused.
func (d *durableOps) recoverInterrupted() {
	store, _ := d.writable()
	d.mu.Lock()
	already := store == nil || d.recoveredFor == store
	d.mu.Unlock()
	if already {
		d.reconcileUnknown(context.Background())
		return
	}
	if err := d.clearPreviousExecutors(store); err != nil {
		d.c.log.Warn("guard_executor_exclusion_pending", "error", err.Error())
	}
	for _, e := range store.Entries(func(e journal.Entry) bool { return e.State == journal.StateDispatched }) {
		report := guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportOutcomeUnknown, Reason: "interrupted_before_result"}
		digest, _ := report.ComputeDigest(e.Intent.CommandID, nil)
		if err := store.RecordResult(e.Intent.CommandID, journal.ResultRecord{Revision: 1, State: journal.ReportOutcomeUnknown, Digest: digest, Reason: report.Reason}); err != nil {
			d.c.log.Error("guard_unknown_outcome_not_recorded", "command_id", e.Intent.CommandID, "error", err.Error())
			return
		}
		d.c.log.Warn("guard_outcome_unknown", "command_id", e.Intent.CommandID, "operation", e.Intent.Operation)
	}
	for _, e := range store.Entries(func(e journal.Entry) bool { return e.State == journal.StateIntent }) {
		if !d.opts.Now().Before(e.Intent.AuthorityExpiresAt) {
			d.finishRejected(context.Background(), store, e.Intent.CommandID, guardbinding.Denyf(guardbinding.CodeAuthorityExpired, "command authority expired before it started"))
		}
	}
	d.mu.Lock()
	d.recoveredFor = store
	d.mu.Unlock()
	d.kick()
	d.reconcileUnknown(context.Background())
}

// reconcileUnknown settles outcome_unknown commands by observation. Commands
// that only observe are resolved as not applied; a mutating command is
// resolved only when the oracle observes the desired state, and is otherwise
// escalated to an operator while it keeps fencing conflicting work.
func (d *durableOps) reconcileUnknown(ctx context.Context) {
	store, _ := d.writable()
	if store == nil {
		return
	}
	for _, e := range store.Entries(func(e journal.Entry) bool { return e.State == journal.StateOutcomeUnknown }) {
		latest, _ := e.Latest()
		id := e.Intent.CommandID
		d.mu.Lock()
		next, tried := d.reconciled[id]
		d.mu.Unlock()
		if tried && time.Now().Before(next) {
			continue
		}
		// A command whose process may still run has no outcome to observe yet.
		if err := d.excludeExecutor(e); err != nil {
			d.c.log.Warn("guard_executor_exclusion_pending", "command_id", id, "error", err.Error())
			d.mu.Lock()
			d.reconciled[id] = time.Now().Add(exclusionTimeout)
			d.mu.Unlock()
			continue
		}
		outcome := d.reconcile(ctx, e)
		if outcome.RetryAfter <= 0 {
			outcome.RetryAfter = reconcileRetryEvery
		}
		d.mu.Lock()
		d.reconciled[id] = time.Now().Add(outcome.RetryAfter)
		d.mu.Unlock()
		if outcome.Resolution == guardbinding.ResolutionEscalated && latest.State == journal.ReportResolved && latest.Resolution == guardbinding.ResolutionEscalated {
			continue
		}
		if err := d.recordResolution(store, id, latest, outcome); err != nil {
			d.c.log.Error("guard_resolution_not_recorded", "command_id", id, "error", err.Error())
			return
		}
	}
}

func (d *durableOps) recordResolution(store *journal.Store, id string, latest journal.ResultRecord, outcome ReconcileOutcome) error {
	report := guardbinding.ResultReport{
		Revision: latest.Revision + 1, State: guardbinding.ReportResolved, PriorDigest: latest.Digest,
		Reason: outcome.Reason, Resolution: outcome.Resolution,
	}
	report.Digest, _ = report.ComputeDigest(id, nil)
	if err := store.RecordResult(id, journal.ResultRecord{
		Revision: report.Revision, State: journal.ReportResolved, Digest: report.Digest,
		PriorDigest: report.PriorDigest, Reason: report.Reason, Resolution: report.Resolution,
	}); err != nil {
		return err
	}
	d.c.log.Warn("guard_outcome_reconciled", "command_id", id, "resolution", outcome.Resolution)
	d.kick()
	return nil
}

// applyOperatorResolutions records operator resolution revisions the control
// plane committed, releasing the local fence of the commands they settle. A
// notice is accepted only for a command this journal holds as unsettled, as the
// next revision, superseding exactly the evidence the journal holds, with a
// digest the Guard recomputes itself and a disposition only an operator can
// commit. Anything else is ignored and logged; it never changes the journal.
func (d *durableOps) applyOperatorResolutions(notices []guardbinding.OperatorResolutionNotice) {
	store, _ := d.writable()
	if store == nil {
		return
	}
	for _, notice := range notices {
		entry, ok := store.Entry(notice.CommandID)
		if !ok {
			continue
		}
		latest, has := entry.Latest()
		report := guardbinding.ResultReport{
			Revision: notice.Revision, State: guardbinding.ReportResolved, PriorDigest: notice.PriorDigest,
			Reason: notice.Reason, Resolution: notice.Resolution,
		}
		digest, _ := report.ComputeDigest(notice.CommandID, nil)
		if !has || !latest.Open() || notice.Revision != latest.Revision+1 || notice.PriorDigest != latest.Digest ||
			!guardbinding.OperatorDisposition(notice.Resolution) || digest != notice.Digest {
			d.c.log.Warn("guard_operator_resolution_ignored", "command_id", notice.CommandID, "revision", notice.Revision)
			continue
		}
		if err := store.RecordResult(notice.CommandID, journal.ResultRecord{
			Revision: notice.Revision, State: journal.ReportResolved, Digest: digest,
			PriorDigest: notice.PriorDigest, Reason: notice.Reason, Resolution: notice.Resolution,
		}); err != nil {
			d.c.log.Error("guard_operator_resolution_not_recorded", "command_id", notice.CommandID, "error", err.Error())
			return
		}
		// The control plane committed this revision itself; there is nothing to
		// deliver back.
		if err := store.Ack(notice.CommandID, notice.Revision, false); err != nil {
			d.c.log.Error("guard_operator_resolution_not_acknowledged", "command_id", notice.CommandID, "error", err.Error())
			return
		}
		d.c.log.Warn("guard_outcome_operator_resolved", "command_id", notice.CommandID, "resolution", notice.Resolution)
	}
}

func (d *durableOps) reconcile(ctx context.Context, e journal.Entry) ReconcileOutcome {
	if !e.Intent.Mutating {
		return ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "read_only_command_interrupted_safe_to_reissue"}
	}
	if d.opts.Reconciler == nil {
		return ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
	}
	var hint ReconcileHint
	_ = json.Unmarshal(e.Intent.Hint, &hint)
	now := d.opts.Monotonic()
	d.mu.Lock()
	since, seen := d.openSince[e.Intent.CommandID]
	if !seen {
		since = now
		d.openSince[e.Intent.CommandID] = now
	}
	d.mu.Unlock()
	outcome := d.opts.Reconciler.Reconcile(ctx, ReconcileRequest{CommandID: e.Intent.CommandID, Operation: e.Intent.Operation, Hint: hint, DispatchedAt: e.DispatchedAt, OpenFor: now - since})
	switch outcome.Resolution {
	case guardbinding.ResolutionObservedConverged, guardbinding.ResolutionNotApplied:
		return outcome
	}
	if outcome.Reason == "" {
		outcome.Reason = "outcome_not_observable"
	}
	outcome.Resolution = guardbinding.ResolutionEscalated
	return outcome
}
