package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// Who settled a rollback command after its job had ended without an answer.
const (
	RollbackNeverStarted      = "never_started"
	RollbackSettledByServer   = "server"
	RollbackSettledByOperator = "operator"
)

// Closed reasons naming a rollback command-record gap that stays blocked until
// the current owner documents an independently verified outcome for this exact
// operation.
const (
	// RollbackGapEarlierRecordMissing means an earlier renewal command ID is
	// missing before a later recorded command ID.
	RollbackGapEarlierRecordMissing = "earlier_command_record_missing"
	// RollbackGapBeyondRetention means no sent command record remains and the
	// earliest time a command could have been queued is outside the retention
	// margin, so retention may already have removed it.
	RollbackGapBeyondRetention = "command_record_beyond_retention"
)

// IsRollbackGap reports whether gap names one of the closed rollback
// command-record gap reasons.
func IsRollbackGap(gap string) bool {
	return gap == RollbackGapEarlierRecordMissing || gap == RollbackGapBeyondRetention
}

// RollbackRecord is what the durable command channel knows about the rollback
// command of a job that ended without the server's own answer.
type RollbackRecord struct {
	// Source is empty while nobody settled the command.
	Source string
	// Gap names why the durable command channel cannot prove what ran because a
	// command record was already removed (or may have been removed by
	// retention). Empty when Source is set or when no record gap exists.
	Gap string
	// MissingCommandID is the earliest missing command ID of a named gap.
	MissingCommandID string
	// Disposition and Revision name the committed decision of a settled command.
	Disposition string
	Revision    int64
	// Result is the answer the server delivered after the job had ended, in the
	// shape of a lifecycle result. It is only set with RollbackSettledByServer.
	Result map[string]any
}

// jobEndMargin separates a proof that came after the end of a job from one
// around it, whatever clock stamped the two.
const jobEndMargin = time.Minute

// ReadRollbackRecord reads the commands of one rollback job that ended. It never
// sends or settles anything. A command nobody fetched while its authority lasted
// is withdrawn, because only the write that competes with the hand-out proves
// that no server gets it.
//
// The command is queued under the job's execution fence. After the job ended no
// command can appear, so one that is missing was never queued or was removed by
// retention.
func ReadRollbackRecord(ctx context.Context, sender StackKitCommandSender, tenantID, agentID, jobID string, jobCreated, jobEnded time.Time) (RollbackRecord, error) {
	return readRollbackRecordAt(ctx, sender, tenantID, agentID, jobID, jobCreated, jobEnded, time.Now())
}

func readRollbackRecordAt(ctx context.Context, sender StackKitCommandSender, tenantID, agentID, jobID string, jobCreated, jobEnded, now time.Time) (RollbackRecord, error) {
	record, ok := sender.(stackKitCommandRecord)
	if !ok {
		return RollbackRecord{}, nil
	}
	// Retention may have removed an earlier ID while a later one still waits
	// for its answer, so every ID is read.
	var sent *agentcontrol.CommandInspection
	// A next command could be queued from nextSince on, and none after a
	// failure that no restart renews.
	nextSince, final := jobCreated, false
	// A missing ID before a stored one was used and removed. It may have run,
	// and no later one speaks for it.
	missing, gap := false, false
	firstMissingID, nextMissingID := "", ""
	for renewal := 0; renewal <= maxCommandRenewals; renewal++ {
		id := renewedCommandID(jobID, renewal)
		inspection, err := inspectRollbackCommand(ctx, record, tenantID, agentID, id)
		if err != nil {
			return RollbackRecord{}, err
		}
		if !inspection.Found {
			if !missing {
				firstMissingID = id
			}
			if nextMissingID == "" {
				nextMissingID = id
			}
			missing = true
			continue
		}
		gap = gap || missing
		nextMissingID = ""
		switch {
		case commandNeverRan(inspection):
			nextSince, final = neverRanSince(inspection), false
		case inspection.State == agentcontrol.CommandStateFailed && inspection.DispatchedAt.IsZero():
			final = true
		case sent != nil:
			// Two commands reached a server; one answer does not speak for both.
			return RollbackRecord{}, nil
		default:
			sent = &inspection
		}
	}
	if gap {
		return RollbackRecord{
			Gap:              RollbackGapEarlierRecordMissing,
			MissingCommandID: firstMissingID,
		}, nil
	}
	if sent != nil {
		return settledRollback(*sent)
	}
	// A next command keeps its row for the retention, and nobody queued one
	// after the job ended. If every renewal ID up to maxCommandRenewals was
	// accounted for as never-ran, no further renewal could have been queued.
	if final || nextMissingID == "" || commandsKeptSinceAt(nextSince, now) || nextSince.After(jobEnded.Add(jobEndMargin)) {
		return RollbackRecord{Source: RollbackNeverStarted}, nil
	}
	return RollbackRecord{
		Gap:              RollbackGapBeyondRetention,
		MissingCommandID: nextMissingID,
	}, nil
}

func inspectRollbackCommand(ctx context.Context, record stackKitCommandRecord, tenantID, agentID, commandID string) (agentcontrol.CommandInspection, error) {
	inspection, err := inspectEarlierCommand(ctx, record, tenantID, commandID)
	if err != nil {
		return inspection, fmt.Errorf("read the rollback command: %w", err)
	}
	if inspection.Found && (inspection.AgentID != agentID || inspection.Command.GetOperation() != agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK) {
		return inspection, errors.New("the rollback command belongs to another operation")
	}
	return inspection, nil
}

// neverRanSince is the earliest time at which a restart could take a command
// that ended before a server ran it for unused, and queue the next one.
func neverRanSince(inspection agentcontrol.CommandInspection) time.Time {
	if inspection.DispatchedAt.IsZero() && inspection.ExpiresAt.Before(inspection.CompletedAt) {
		return inspection.ExpiresAt
	}
	return inspection.CompletedAt
}

func settledRollback(inspection agentcontrol.CommandInspection) (RollbackRecord, error) {
	settled := RollbackRecord{Disposition: inspection.Resolution, Revision: inspection.Revision}
	switch {
	case inspection.State == agentcontrol.CommandStateCompleted && inspection.Result != nil:
		// A Guard without the binding contract answers without a revision.
		if inspection.Result.GetCommandId() != inspection.Command.GetCommandId() || inspection.SettledByOperator ||
			inspection.Revision != 0 && inspection.RevisionState != guardbinding.ReportTerminal {
			return RollbackRecord{}, errors.New("the late rollback answer belongs to another command")
		}
		var answer map[string]any
		if err := json.Unmarshal(inspection.Result.GetCommandResultJson(), &answer); err != nil {
			return RollbackRecord{}, fmt.Errorf("decode the late rollback answer: %w", err)
		}
		settled.Source = RollbackSettledByServer
		settled.Result = map[string]any{successField: inspection.Result.GetSuccess(), "command_result": answer}
	case inspection.State != agentcontrol.CommandStateFailed:
		return RollbackRecord{}, nil
	case inspection.SettledByOperator && inspection.RevisionState == guardbinding.ReportResolved && guardbinding.OperatorDisposition(inspection.Resolution):
		settled.Source = RollbackSettledByOperator
	case !inspection.SettledByOperator && inspection.RevisionState == guardbinding.ReportRejected:
		// The Guard refused the command and ran nothing.
		settled.Source = RollbackNeverStarted
	default:
		return RollbackRecord{}, nil
	}
	return settled, nil
}
