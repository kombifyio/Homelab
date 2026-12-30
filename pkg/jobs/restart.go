package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"google.golang.org/protobuf/proto"
)

// A release or a crash ends the Homelab process, not the work on the server:
// the Guard finishes the command it runs and keeps the result. The job of that
// work stays running in the database, the next process replays its handler under
// the same job ID, and every command the job sent before answers from its
// durable record instead of being sent again.

// RecoveryRedactedKeysPayloadKey lists the payload keys that were taken out
// before the job was stored (the orchestrator's recovery payload).
const RecoveryRedactedKeysPayloadKey = "_recovery_redacted_keys"

func recoveryRedacted(payload map[string]any, key string) bool {
	return slices.Contains(payloadMapStringSlice(payload, RecoveryRedactedKeysPayloadKey), key)
}

// handOverTimeout bounds the last write of a job that the next process goes on
// with. Without it the job's lease lapses by itself.
const handOverTimeout = 10 * time.Second

// ErrRestarting refuses a request about a job that this process no longer owns
// because it is stopping.
var ErrRestarting = errors.New("homelab is restarting, try again in a moment")

var errInterruptedByRestart = errors.New("homelab stopped, the next process goes on with the job")

// JobRestart is how a job came through earlier ends of its process.
type JobRestart struct {
	// Since is the start of the first interrupted execution.
	Since time.Time
	// Crashes counts the ends without a hand-over.
	Crashes int
	// HandedOver: the process stopped in good order and wrote the job last.
	HandedOver bool
}

// InterruptedByRestart reports that ctx ended because this process stops and
// the next one goes on with the job. A handler then neither records a failure
// nor takes anything back.
func InterruptedByRestart(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), errInterruptedByRestart)
}

// ResumesAfterRestart reports a job that the next process goes on with. The
// others have a recovery of their own (moves between homes, automatic updates,
// the schedule of a restore test).
func ResumesAfterRestart(jobType JobType, targetID string, payload map[string]any) bool {
	if strings.TrimSpace(targetID) == "" {
		return false
	}
	switch jobType {
	case JobTypeStackKitLifecycle:
		return payload["automatic_policy_authorized"] != true && payload[ScheduledRestoreCheckKey] != true
	case JobTypeProvision, JobTypeDeploy, JobTypeDestroy, JobTypeDriftCheck, JobTypeDriftResolve,
		JobTypeReconcileLease, JobTypeBackup, JobTypeRemoteEnrollment, JobTypeHomelabIdentityJoin, JobTypeModernLinkRenew,
		JobTypeSupportIONOSMemoryReplacement:
		return true
	default:
		return false
	}
}

// goesOnAfterRestart reports whether the next process continues this running
// job. A person's cancellation stays one.
func (q *Queue) goesOnAfterRestart(job *Job) bool {
	if q.executionSnapshotSyncer() == nil {
		return false
	}
	job.mu.RLock()
	defer job.mu.RUnlock()
	return !job.cancellationRequested && ResumesAfterRestart(job.Type, job.TargetID, job.Payload)
}

// prepareHandOver keeps the state of every running job as it is before the
// contexts end, so that nothing a handler records on its way out reaches the
// next process.
func (q *Queue) prepareHandOver() {
	for _, job := range q.List(JobStateRunning) {
		if !q.goesOnAfterRestart(job) {
			continue
		}
		snapshot := job.Snapshot()
		job.mu.Lock()
		if job.State == JobStateRunning && !job.cancellationRequested && !job.executionClaimPending && !job.suppressPersistence {
			job.handOver = &snapshot
			job.suppressPersistence = true
		}
		job.mu.Unlock()
	}
}

// handOverJob leaves the running job to the next process, after its handler
// has ended here.
func (q *Queue) handOverJob(job *Job) {
	job.mu.Lock()
	snapshot, fenced := job.handOver, job.handOver == nil && job.suppressPersistence
	job.mu.Unlock()
	if fenced {
		return
	}
	if snapshot == nil {
		current := job.Snapshot()
		snapshot = &current
		job.mu.Lock()
		job.handOver = snapshot
		job.suppressPersistence = true
		job.mu.Unlock()
	}
	last := *snapshot
	last.PersistenceSuppressed = false
	last.HandedOver = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), handOverTimeout)
	defer cancel()
	if err := q.executionSnapshotSyncer()(ctx, last); err != nil {
		q.log.Warn("job_hand_over_failed", "id", last.ID, "type", last.Type, "target", last.TargetID, "error", err)
		return
	}
	q.log.Info("job_handed_over", "id", last.ID, "type", last.Type, "target", last.TargetID, "step", last.Step)
}

type interruptedRunContext struct{}

type changingJobRecordedContext struct{}

func contextWithInterruptedRun(ctx context.Context, job *Job) context.Context {
	job.mu.RLock()
	defer job.mu.RUnlock()
	if !job.Interrupted {
		return ctx
	}
	if !ChangesNothingOnHome(job.Type, job.Payload, job.Result) {
		// The stored start is only the latest: a job that waited overwrites it
		// each time it goes on. No command is older than the job's row. Zero is
		// unknown, and then no missing command counts as never sent.
		ctx = context.WithValue(ctx, changingJobRecordedContext{}, job.Recorded)
	}
	return context.WithValue(ctx, interruptedRunContext{}, true)
}

// retentionMargin is how much earlier than the database, whose clock removes
// settled commands, this process takes a missing one for possibly removed.
const retentionMargin = time.Hour

// commandsKeptSince reports that retention cannot have removed a command that
// was queued at since or later.
func commandsKeptSince(since time.Time) bool {
	return commandsKeptSinceAt(since, time.Now())
}

func commandsKeptSinceAt(since, now time.Time) bool {
	return now.Sub(since) < guardcompat.SettledCommandRetention-retentionMargin
}

// AfterRestart reports that an earlier process already ran a part of this
// job and may have sent its commands.
func AfterRestart(ctx context.Context) bool {
	interrupted, _ := ctx.Value(interruptedRunContext{}).(bool)
	return interrupted
}

// contextWithNewRead is for a command that only reads and whose ID was made just
// now. A change never gets it: under a new ID it could run a second time.
func contextWithNewRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, interruptedRunContext{}, false)
}

// contextWithEarlierCommands reads the record of a command also in a job that
// was never interrupted but may come back to the same step.
func contextWithEarlierCommands(ctx context.Context) context.Context {
	return context.WithValue(ctx, interruptedRunContext{}, true)
}

// stackKitCommandRecord is the durable command channel that knows the commands
// an earlier process sent (the HTTPS agent hub).
type stackKitCommandRecord interface {
	stackKitCommandAwaiter
	InspectStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandInspection, error)
	WithdrawQueuedStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandWithdrawal, error)
}

// maxCommandRenewals bounds the IDs one command can have: each restart that
// takes a command back before the server got it uses one.
const maxCommandRenewals = 20

func renewedCommandID(commandID string, renewal int) string {
	if renewal == 0 {
		return commandID
	}
	return fmt.Sprintf("%s-r%d", commandID, renewal)
}

// commandSentBefore finds what became of a command that an earlier process of
// this job may have sent. It returns the stored command when the server got it
// or still gets it, and otherwise the ID under which it can be sent now.
// Retention may have removed an earlier ID while a later one still waits for its
// answer, so every ID is read, and a new one follows the last that was used. A
// job that changes the home neither sends nor takes an answer when a command may
// have been removed: a missing ID before a used one, or a next ID that could
// have been queued too long ago, may have run.
func commandSentBefore(ctx context.Context, sender StackKitCommandSender, tenantID, commandID string, operation agentpb.StackKitOperation) (*agentpb.StackKitCommand, string, error) {
	record, ok := sender.(stackKitCommandRecord)
	if !ok || !AfterRestart(ctx) {
		return nil, commandID, nil
	}
	var sent *agentpb.StackKitCommand
	sentID, next := "", 0
	nextSince, changes := ctx.Value(changingJobRecordedContext{}).(time.Time)
	missing, gap := false, false
	for renewal := 0; renewal <= maxCommandRenewals; renewal++ {
		id := renewedCommandID(commandID, renewal)
		inspection, err := inspectEarlierCommand(ctx, record, tenantID, id)
		if errors.Is(err, agentcontrol.ErrTransientIdentityResultUnavailable) {
			// The answer was a one-time access that nobody received. A fresh one
			// is asked for.
			next, gap = renewal+1, gap || missing
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("read the command of the earlier process: %w", err)
		}
		if !inspection.Found {
			missing = true
			continue
		}
		next, gap = renewal+1, gap || missing
		if inspection.Command.GetOperation() != operation {
			continue
		}
		if commandNeverRan(inspection) {
			if since := neverRanSince(inspection); since.After(nextSince) {
				nextSince = since
			}
			continue
		}
		if sent != nil {
			return nil, "", fmt.Errorf("commands %s and %s were both sent; one answer does not speak for both", sentID, id)
		}
		sent, sentID = inspection.Command, id
	}
	if sent != nil && !(changes && gap) {
		return sent, sentID, nil
	}
	if changes && (gap || !commandsKeptSince(nextSince)) {
		return nil, "", fmt.Errorf("command %s may have a record that was removed, so nobody can tell whether it ran", commandID)
	}
	if next > maxCommandRenewals {
		return nil, "", fmt.Errorf("command %s was taken back too often", commandID)
	}
	return nil, renewedCommandID(commandID, next), nil
}

// inspectEarlierCommand reads one command and withdraws it when it still waits
// after its authority ended. The clock here only decides when to try: a hand-out
// that began in time may commit later, and only the write that competes with it
// proves that no server gets the command.
func inspectEarlierCommand(ctx context.Context, record stackKitCommandRecord, tenantID, commandID string) (agentcontrol.CommandInspection, error) {
	inspection, err := record.InspectStackKitCommandForTenant(ctx, tenantID, commandID)
	if err != nil || !inspection.Found || inspection.State != agentcontrol.CommandStateQueued ||
		inspection.ExpiresAt.IsZero() || !time.Now().After(inspection.ExpiresAt) {
		return inspection, err
	}
	if _, err = record.WithdrawQueuedStackKitCommandForTenant(ctx, tenantID, commandID); err != nil {
		return inspection, fmt.Errorf("withdraw the expired command: %w", err)
	}
	if inspection, err = record.InspectStackKitCommandForTenant(ctx, tenantID, commandID); err == nil && !inspection.Found {
		err = errors.New("the command was removed while it was read")
	}
	return inspection, err
}

// commandNeverRan reports a command that ended before a server got it.
func commandNeverRan(inspection agentcontrol.CommandInspection) bool {
	return inspection.State == agentcontrol.CommandStateFailed &&
		(strings.HasPrefix(inspection.Error, unwindCancelledBeforeDispatch) || strings.HasPrefix(inspection.Error, unwindAuthorityExpired))
}

// answerFromEarlierProcess waits for the outcome of the command when an earlier
// process sent it. The caller goes on with the stored command, whose one-time
// values the answer belongs to. Otherwise the command is renamed if its first ID
// is used up, and the caller sends it.
func answerFromEarlierProcess(ctx context.Context, sender StackKitCommandSender, tenantID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, bool, error) {
	if command == nil {
		return nil, false, nil
	}
	sent, id, err := commandSentBefore(ctx, sender, tenantID, command.GetCommandId(), command.GetOperation())
	if err != nil {
		return nil, true, err
	}
	if sent == nil {
		command.CommandId = id
		return nil, false, nil
	}
	proto.Reset(command)
	proto.Merge(command, sent)
	result, err := sender.(stackKitCommandRecord).AwaitStackKitCommandForTenant(ctx, tenantID, id)
	return result, true, err
}
