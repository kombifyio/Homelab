package httpguard

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// execute crosses the effect boundary: fence, process exclusion, the
// pre-effect authority check, the dispatched marker, the executor, then the
// durable result.
func (d *durableOps) execute(ctx context.Context, store *journal.Store, entry journal.Entry, command *agentpb.StackKitCommand) {
	id := entry.Intent.CommandID
	if command.GetUpdateInspection() != nil {
		if fenced := unsettledMutations(store, id); len(fenced) > 0 {
			d.finishRejected(ctx, store, id, guardbinding.Denyf(guardbinding.CodeResourceFenced, "command %s on this server has no settled outcome", fenced[0].Intent.CommandID))
			return
		}
	}
	if entry.Intent.Mutating {
		if fenced := unsettledMutations(store, id); len(fenced) > 0 {
			d.finishRejected(ctx, store, id, guardbinding.Denyf(guardbinding.CodeResourceFenced, "command %s on this server has no settled outcome", fenced[0].Intent.CommandID))
			return
		}
		if err := d.clearPreviousExecutors(store); err != nil {
			d.finishRejected(ctx, store, id, guardbinding.Denyf(guardbinding.CodeResourceFenced, "%v", err))
			return
		}
	}
	previous, denial := d.connectorPredecessor(ctx, store, command)
	if denial != nil {
		d.finishRejected(ctx, store, id, denial)
		return
	}
	// Everything admitted at dispatch is checked again here, as close to the
	// effect as the journal allows: a revocation observed or authority spent
	// since admission denies this effect.
	if denial := d.checkBeforeEffect(ctx, store, entry); denial != nil {
		d.finishRejected(ctx, store, id, denial)
		return
	}
	if err := store.MarkDispatched(id); err != nil {
		d.finishRejected(ctx, store, id, guardbinding.Denyf(guardbinding.CodeJournalUnavailable, "cannot record the dispatched marker: %v", err))
		return
	}
	// From here until a result is durable the outcome is uncertain.
	execCtx := ctx
	if d.opts.ObserveProcess != nil {
		execCtx = d.opts.ObserveProcess(ctx, func(p ProcessRecord) {
			_ = store.RecordExecutor(id, journal.ExecutorRef{PID: p.PID, PGID: p.PGID, StartTicks: p.StartTicks})
		})
	}
	result := d.c.executeTypedCommand(execCtx, command)
	if ctx.Err() != nil {
		// Shutdown interrupted the executor. The dispatched marker stays: the
		// next start reports outcome_unknown instead of a guessed failure.
		return
	}
	if reason, unknown := guardbinding.IsUnknownOutcome(result); unknown {
		// The privileged side was lost after the effect may have started: that is
		// an unknown outcome to reconcile, not a failure to report.
		d.recordUnknownOutcome(store, id, reason)
		return
	}
	if err := d.settleConnector(store, previous, command, result); err != nil {
		d.c.log.Error("guard_connector_resolution_unconfirmed", "command_id", previous, "error", err.Error())
		d.recordUnknownOutcome(store, id, "connector_resolution_unconfirmed")
		return
	}
	d.recordOutcome(ctx, store, entry, result)
}

func (d *durableOps) recordUnknownOutcome(store *journal.Store, id, reason string) {
	if reason == "" {
		reason = "executor_lost_after_start"
	}
	report := guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportOutcomeUnknown, Reason: reason}
	digest, _ := report.ComputeDigest(id, nil)
	if err := store.RecordResult(id, journal.ResultRecord{Revision: 1, State: journal.ReportOutcomeUnknown, Digest: digest, Reason: reason}); err != nil {
		d.c.log.Error("guard_outcome_not_durable", "command_id", id, "error", err.Error())
		return
	}
	d.c.log.Warn("guard_outcome_unknown", "command_id", id, "reason", reason)
	d.kick()
}

func (d *durableOps) recordOutcome(ctx context.Context, store *journal.Store, entry journal.Entry, result *agentpb.StackKitResult) {
	id := entry.Intent.CommandID
	payload, truncated, sensitiveOmitted, err := journal.BoundResult(result, store.MaxResultBytes())
	if err != nil {
		reason := "result_encoding_failed"
		if errors.Is(err, journal.ErrResultTooLarge) {
			reason = "result_exceeds_journal_bound"
		}
		report := guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportOutcomeUnknown, Reason: reason, Truncated: truncated}
		digest, _ := report.ComputeDigest(id, nil)
		if recordErr := store.RecordResult(id, journal.ResultRecord{Revision: 1, State: journal.ReportOutcomeUnknown, Digest: digest, Reason: reason, Truncated: truncated}); recordErr != nil {
			d.c.log.Error("guard_outcome_not_durable", "command_id", id, "error", recordErr.Error())
		}
		d.kick()
		return
	}
	digest, _ := guardbinding.CanonicalDigest(payload)
	if sensitiveOmitted && len(result.SensitiveResultJson) != 0 {
		d.mu.Lock()
		d.sensitive[id] = append([]byte(nil), result.SensitiveResultJson...)
		d.mu.Unlock()
	}
	record := journal.ResultRecord{Revision: 1, State: journal.ReportTerminal, Digest: digest, Truncated: truncated, SensitiveOmitted: sensitiveOmitted, Payload: payload}
	if err := store.RecordResult(id, record); err != nil {
		// The journal failed after the effect. The dispatched marker already
		// makes the next start report outcome_unknown; deliver this result now
		// with bounded retries so the control plane usually learns the truth.
		d.c.log.Error("guard_result_not_durable", "command_id", id, "error", err.Error())
		bounded := &agentpb.StackKitResult{}
		if json.Unmarshal(payload, bounded) == nil {
			bounded.SensitiveResultJson = result.SensitiveResultJson
			d.deliverEphemeral(ctx, id, guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportTerminal, Digest: digest, Truncated: truncated}, bounded)
		}
		return
	}
	d.kick()
}

// finishRejected records a no-effect refusal durably so it is delivered until
// acknowledged, falling back to a direct attempt when the journal is failing.
func (d *durableOps) finishRejected(ctx context.Context, store *journal.Store, id string, denial *guardbinding.Denial) {
	d.c.log.Warn("guard_command_rejected", "command_id", id, "code", denial.Code, "reason", denial.Message)
	report := guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportRejected, Reason: denial.Code + ": " + denial.Message}
	digest, _ := report.ComputeDigest(id, nil)
	if err := store.RecordResult(id, journal.ResultRecord{Revision: 1, State: journal.ReportRejected, Digest: digest, Reason: report.Reason}); err != nil {
		report.Digest = digest
		d.deliverEphemeral(ctx, id, report, nil)
		return
	}
	d.kick()
}

// rejectUnjournaled refuses a command that was never admitted. Nothing is
// durable for it: if delivery fails, the control plane offers it again.
func (d *durableOps) rejectUnjournaled(ctx context.Context, id string, denial *guardbinding.Denial) {
	report := guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportRejected, Reason: denial.Code + ": " + denial.Message}
	report.Digest, _ = report.ComputeDigest(id, nil)
	d.deliverEphemeral(ctx, id, report, nil)
}

// runUnjournaled runs an observation-only command while the journal is
// unavailable and delivers its result directly.
func (d *durableOps) runUnjournaled(ctx context.Context, command *agentpb.StackKitCommand, id string) {
	result := d.c.executeTypedCommand(ctx, command)
	if ctx.Err() != nil {
		return
	}
	payload, truncated, _, err := journal.BoundResult(result, 24<<20)
	if err != nil {
		return
	}
	digest, _ := guardbinding.CanonicalDigest(payload)
	bounded := &agentpb.StackKitResult{}
	if json.Unmarshal(payload, bounded) != nil {
		return
	}
	d.deliverEphemeral(ctx, id, guardbinding.ResultReport{Revision: 1, State: guardbinding.ReportTerminal, Digest: digest, Truncated: truncated}, bounded)
}

// executeTypedCommand runs the executor, streaming runtime logs when it can.
func (c *Client) executeTypedCommand(ctx context.Context, command *agentpb.StackKitCommand) *agentpb.StackKitResult {
	defer c.commandFinished(command)
	commandCtx := nodeproof.WithIdentity(ctx, nodeproof.Identity{TenantID: c.cfg.TenantID, OwnerID: c.cfg.OwnerID, ServerID: c.cfg.ServerID, StackID: c.cfg.StackID})
	var result *agentpb.StackKitResult
	recovery := stackkitcommand.IsOwnerRecoveryOperation(command.GetOperation())
	if streaming, ok := c.cfg.CommandExecutor.(streamingCommandExecutor); ok && !recovery {
		logQueue := make(chan *agentpb.LogEntry, 512)
		logsDone := make(chan struct{})
		go func() {
			defer close(logsDone)
			for entry := range logQueue {
				if err := c.submitRuntimeLog(ctx, entry); err != nil {
					c.log.Warn("guard_runtime_log_failed", "command_id", command.GetCommandId(), "error", err.Error())
				}
			}
		}()
		result = streaming.ExecuteStreaming(commandCtx, command, func(entry *agentpb.LogEntry) {
			select {
			case logQueue <- entry:
			case <-ctx.Done():
			}
		})
		close(logQueue)
		<-logsDone
	} else {
		result = c.cfg.CommandExecutor.Execute(commandCtx, command)
	}
	if result == nil {
		result = &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: false, Stderr: "typed command executor returned no result"}
	}
	if result.CommandId == "" {
		result.CommandId = command.GetCommandId()
	}
	if _, unknown := guardbinding.IsUnknownOutcome(result); recovery && !unknown {
		// What is journaled and sent is built new from a closed list, whichever
		// executor answered.
		return stackkitcommand.ProjectOwnerRecoveryResult(command, result)
	}
	return result
}
