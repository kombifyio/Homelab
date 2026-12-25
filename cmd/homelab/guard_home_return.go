package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// homeReturnFile keeps the tries of one change across restarts, so that a
	// server that starts again and again does not try without an end.
	homeReturnFile = "home-return.json"
	// homeReturnWait is how long the way back of a home waits without a break for
	// Docker or for the installed StackKits. The command stays open meanwhile and
	// keeps every other change away, also the one that would repair the server.
	homeReturnWait = 10 * time.Minute
	// homeWaitStep is the most that one look adds to the wait: the pause before it
	// and the time Docker may take to answer.
	homeWaitStep = 2 * backupReadRetry
	// homeStopNotice is how much later than Docker or StackKits this Guard may
	// hear that the server shuts down.
	homeStopNotice = 2 * time.Second

	homeUpdateReturning = "home_update_returning"

	// Closed reasons of this Guard, beside those of guardexec.
	homeReturnNotRun      = "return_did_not_run"
	homeReturnInterrupted = "return_interrupted_too_often"
	// homeReturnAnswered: the command itself reported that the way back failed.
	// The owner knows, and only the owner starts it again.
	homeReturnAnswered = "return_failed_in_command"
	// homeCommandCutOff is the unknown outcome of a command whose StackKits was
	// ended while the home was on its way back.
	homeCommandCutOff = "home_command_cut_off"
)

// homeReturns is what the Guard keeps about a change of the whole home that was
// cut off on its way back.
type homeReturns struct {
	// custody is the Guard's own state folder; nil keeps the tries in memory.
	custody *os.Root
	loaded  bool
	tries   homeReturnTries
	// arrived is the change that arrived back last, and what is proven about it.
	arrived   string
	proof     guardexec.HomeReturn
	askedID   string
	askedFrom time.Time
	wait      homeWait
	// trying is the change this Guard returns right now, command the one that
	// runs on the owner's order. Never both start: the answer of a command must
	// not be about what the Guard did, nor the other way round.
	trying  string
	command *homeCommand
}

// homeWait is a wait for Docker or for the installed StackKits that goes on: one
// look after the other had to wait for the same change.
type homeWait struct {
	operationID string
	// at is the last of these looks. Looks can come early, so the time between
	// them counts and not their number.
	at time.Time
	// reason is in the log already.
	reason string
}

// homeCommand is a command that can bring the home on its way back, and what the
// server had recorded before it.
type homeCommand struct {
	before guardexec.StackKitChange
	// tries were ended before the owner sent this command.
	tries homeReturnTries
	// met is the change this Guard was returning when the command came.
	met string
}

// homeReturnTries is how often the way back of one change was tried. Once it has
// ended, one way or the other, the owner was told and this Guard leaves it alone
// until the owner sends the update again.
type homeReturnTries struct {
	OperationID string `json:"operation_id"`
	Attempts    int    `json:"attempts"`
	// Waited is the wait that goes on, also across restarts.
	Waited time.Duration `json:"waited,omitempty"`
	Next   time.Time     `json:"next,omitzero"`
	// Ended is the closed reason of the end.
	Ended string `json:"ended,omitempty"`
}

func (b *interruptedBackups) homeTries(operationID string) homeReturnTries {
	if kept := b.keptHomeTries(); kept.OperationID == operationID {
		return kept
	}
	return homeReturnTries{OperationID: operationID}
}

func (b *interruptedBackups) keptHomeTries() homeReturnTries {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.home.loaded || b.home.custody == nil {
		return b.home.tries
	}
	b.home.loaded = true
	raw, err := b.home.custody.ReadFile(homeReturnFile)
	if err == nil {
		err = json.Unmarshal(raw, &b.home.tries)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		b.log.Warn("guard_home_return_tries_unreadable", "error", err.Error())
	}
	return b.home.tries
}

func (b *interruptedBackups) keepHomeTries(tries homeReturnTries) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.home.loaded, b.home.tries = true, tries
	if b.home.custody == nil {
		return
	}
	raw, err := json.Marshal(tries)
	if err == nil {
		err = replaceCustodyFile(b.home.custody, homeReturnFile, raw)
	}
	if err != nil {
		// StackKits bounds the change's own record, so this never runs for ever.
		b.log.Error("guard_home_return_tries_not_kept", "operation_id", tries.OperationID, "error", err.Error())
	}
}

func replaceCustodyFile(custody *os.Root, name string, content []byte) error {
	file, err := custody.OpenFile(name+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return custody.Rename(name+".new", name)
}

// returnHome finishes the way back of the home and returns when to look again:
// soon while another StackKits command runs or while Docker or the installed
// StackKits is not there yet, after a growing pause when a try failed, and never
// after the end. A try counts before it starts: a power cut may end it.
func (b *interruptedBackups) returnHome(ctx context.Context, id string) time.Duration {
	release, err := b.hold(ctx)
	if err != nil {
		return 0
	}
	defer release()
	if !b.homeTryStarts(id) {
		return backupReadRetry // The command that runs may finish it, or answer.
	}
	defer b.homeTryEnds()
	tries := b.homeTries(id)
	if tries.Ended != "" {
		return 0
	}
	if left := time.Until(tries.Next); left > 0 {
		return min(left, backupResumeRetryMax)
	}
	if tries.Attempts >= backupResumeLimit {
		return b.endHomeReturn(tries, homeReturnInterrupted)
	}
	before := tries
	tries.Attempts, tries.Next = tries.Attempts+1, time.Time{}
	b.keepHomeTries(tries)
	if !b.homeWaits() {
		b.log.Warn("guard_home_returning", "operation_id", id, "attempt", tries.Attempts)
	}
	after, err := b.source.ResumeBackup(ctx, id)
	if ctx.Err() != nil {
		return 0
	}
	if err == nil && guardexec.HomeReturnWaits(after.Failure) {
		step, logged := b.homeStillWaits(id, after.Failure)
		before.Waited += step
		if !logged {
			b.log.Warn("guard_home_return_waits", "operation_id", id, "reason", after.Failure, "waited", before.Waited.Round(time.Second).String())
		}
		if before.Waited >= homeReturnWait {
			return b.endHomeReturn(before, after.Failure)
		}
		b.keepHomeTries(before)
		return backupReadRetry
	}
	// Docker and StackKits are there: a later wait counts from its own start.
	before.Waited, tries.Waited = 0, 0
	held := err == nil && after.Failure == guardexec.ReleaseReturnHeld
	logged := b.homeWaitEnds(held)
	switch {
	case err != nil:
		b.log.Error("guard_home_return_not_run", "operation_id", id, "error", err.Error())
		after.Failure = homeReturnNotRun
	case after.Returned != nil:
		b.mu.Lock()
		b.home.arrived, b.home.proof = id, *after.Returned
		b.mu.Unlock()
		b.log.Info("guard_home_returned", "operation_id", id, "data_restored", after.Returned.DataRestored)
		return time.Second // The home is free again for what waited behind it.
	case held:
		// Another StackKits command of this home comes first, however long it takes.
		b.keepHomeTries(before)
		if !logged {
			b.log.Warn("guard_home_return_waits", "operation_id", id, "reason", after.Failure)
		}
		return backupReadRetry
	case after.Failure == "":
		// Nothing was on its way back any more.
		b.keepHomeTries(before)
		return backupReadRetry
	}
	if tries.Attempts >= backupResumeLimit || after.Failure == guardexec.HomeReturnTriedOften {
		return b.endHomeReturn(tries, after.Failure)
	}
	retry := min(backupResumeRetryMin<<(tries.Attempts-1), backupResumeRetryMax)
	tries.Next = time.Now().Add(retry)
	b.keepHomeTries(tries)
	b.log.Error("guard_home_not_returned", "operation_id", id, "attempt", tries.Attempts, "reason", after.Failure, "retry_in", retry.String())
	return retry
}

// homeTryStarts claims the change for this Guard, unless a command runs that
// may be about it.
func (b *interruptedBackups) homeTryStarts(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.home.command != nil {
		return false
	}
	b.home.trying = id
	return true
}

func (b *interruptedBackups) homeTryEnds() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.home.trying = ""
}

// homeWaits reports whether the log already says that the home waits.
func (b *interruptedBackups) homeWaits() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.home.wait.reason != ""
}

// homeStillWaits is what this look adds to the wait: the time since the look
// before it, as long as that one had to wait for the same change, and at most
// homeWaitStep, because the Guard may have looked at nothing for hours. The
// first look counts as one pause, so that a server that restarts again and again
// comes to an end too. logged is true when the log names the reason already.
func (b *interruptedBackups) homeStillWaits(id, reason string) (step time.Duration, logged bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	step = backupReadRetry
	if last := b.home.wait; last.operationID == id && !last.at.IsZero() {
		step, logged = min(time.Since(last.at), homeWaitStep), last.reason == reason
	}
	b.home.wait = homeWait{operationID: id, at: time.Now(), reason: reason}
	return step, logged
}

// homeWaitEnds follows a look that did not wait for Docker or for StackKits.
// Another command that runs is waited for without an end; it is logged once.
func (b *interruptedBackups) homeWaitEnds(held bool) (logged bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	logged = b.home.wait.reason == guardexec.ReleaseReturnHeld
	b.home.wait = homeWait{}
	if held {
		b.home.wait.reason = guardexec.ReleaseReturnHeld
	}
	return logged
}

func (b *interruptedBackups) endHomeReturn(tries homeReturnTries, reason string) time.Duration {
	tries.Ended = reason
	b.keepHomeTries(tries)
	b.log.Error("guard_home_return_given_up", "operation_id", tries.OperationID, "attempts", tries.Attempts, "reason", reason)
	return 0
}

// changesHome reports a command that can bring the whole home on its way back.
func changesHome(command *agentpb.StackKitCommand) bool {
	switch command.GetOperation() {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
		return !command.GetDryRun()
	}
	return false
}

// commandStarts notes what the server had recorded before a command that can
// bring the home on its way back, and keeps the Guard's own tries away until
// commandEnds. A change whose tries have ended gets them back when the owner
// sends the update again: if that is cut off, it is finished like the first one.
func (b *interruptedBackups) commandStarts(ctx context.Context, command *agentpb.StackKitCommand) {
	if b == nil || !changesHome(command) {
		return
	}
	started := &homeCommand{}
	b.mu.Lock()
	b.home.command, started.met = started, b.home.trying
	b.mu.Unlock()
	if change := b.lastChange(ctx); change != nil {
		started.before = *change
	}
	if started.met != "" || !command.GetOwnerApproved() {
		return
	}
	if started.tries = b.keptHomeTries(); started.tries.Ended != "" {
		b.keepHomeTries(homeReturnTries{})
	}
}

// commandEnds runs after every command, before its answer leaves, and returns
// that answer. When StackKits itself answered that a change did not arrive back,
// the owner gets that as the end of the change; finishing it later would leave
// the notice wrong. A command that was cut off answered nothing: its outcome
// stays open and this Guard finishes the way back.
func (b *interruptedBackups) commandEnds(ctx context.Context, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) *agentpb.StackKitResult {
	if b == nil {
		return result
	}
	if !result.GetSuccess() {
		defer b.check()
	}
	if !changesHome(command) {
		return result
	}
	b.mu.Lock()
	started := b.home.command
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.home.command = nil
		b.mu.Unlock()
	}()
	if _, unknown := guardbinding.IsUnknownOutcome(result); started == nil || unknown || result.GetSuccess() || ctx.Err() != nil {
		return result // The Guard is stopping, or lost the command: it stays open.
	}
	return b.homeCommandFailed(ctx, command, result, started)
}

// homeCommandFailed decides whose the change is after a command that failed: the
// owner's when StackKits answered about it, else still this Guard's.
func (b *interruptedBackups) homeCommandFailed(ctx context.Context, command *agentpb.StackKitCommand, result *agentpb.StackKitResult, started *homeCommand) *agentpb.StackKitResult {
	change := b.lastChange(ctx)
	switch {
	case change == nil || !change.Returning || change.OperationID == started.met:
		return result
	case change.OperationID == started.before.OperationID && change.UpdatedAt.Equal(started.before.UpdatedAt):
		// StackKits refused the command and did nothing to the change.
		if started.tries.OperationID == change.OperationID && started.tries.Ended != "" {
			b.keepHomeTries(started.tries)
		}
		return result
	case agentpkg.StackKitCommandCutOff(result):
		b.log.Warn("guard_home_command_cut_off", "operation_id", change.OperationID, "command_id", command.GetCommandId())
		return guardbinding.UnknownOutcomeResult(command.GetCommandId(), homeCommandCutOff)
	}
	select {
	case <-ctx.Done():
		// The server shuts down: Docker went first, and that is what StackKits
		// answered.
		return result
	case <-time.After(homeStopNotice):
	}
	tries := b.homeTries(change.OperationID)
	tries.Ended = homeReturnAnswered
	b.keepHomeTries(tries)
	return result
}

// lastChange reads the change StackKits recorded last; nil when it cannot be
// read.
func (b *interruptedBackups) lastChange(ctx context.Context) *guardexec.StackKitChange {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backupReadTimeout)
	defer cancel()
	state, err := b.source.InterruptedBackups(readCtx, "")
	if err != nil {
		b.log.Warn("guard_home_change_unreadable", "error", err.Error())
		return nil
	}
	return state.Change
}

func homeNotReturned(change guardexec.StackKitChange, reason string) httpguard.ReconcileOutcome {
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: stackkitcommand.HomeUpdateReturn{
		OperationID: change.OperationID, PriorRelease: change.Prior, Failure: reason,
	}.String()}
}

// reconcileReturnedHome names what is proven about a home that arrived back. A
// Guard that started again since then asks StackKits once more, which only
// repeats its result. When it cannot be asked for homeReturnWait, the record
// still proves that the home arrived, and only its data is not confirmed.
func (b *interruptedBackups) reconcileReturnedHome(ctx context.Context, change guardexec.StackKitChange) httpguard.ReconcileOutcome {
	b.mu.Lock()
	known, proof := b.home.arrived == change.OperationID, b.home.proof
	if b.home.askedID != change.OperationID {
		b.home.askedID, b.home.askedFrom = change.OperationID, time.Now()
	}
	waited := time.Since(b.home.askedFrom)
	b.mu.Unlock()
	if !known {
		release, err := b.hold(ctx)
		if err != nil {
			return stillOpen(homeUpdateReturning)
		}
		after, err := b.source.ResumeBackup(ctx, change.OperationID)
		release()
		if err != nil {
			b.log.Error("guard_home_return_not_read", "operation_id", change.OperationID, "error", err.Error())
			after.Failure = homeReturnNotRun
		}
		switch {
		case after.Returned != nil:
			proof = *after.Returned
		case after.Failure == guardexec.ReleaseReturnHeld:
			return stillOpen(homeUpdateReturning)
		case waited < homeReturnWait:
			return stillOpen(homeUpdateReturning)
		default:
			proof = guardexec.HomeReturn{Verified: true}
		}
		b.mu.Lock()
		b.home.arrived, b.home.proof = change.OperationID, proof
		b.mu.Unlock()
	}
	if !proof.Verified {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "upgrade_ended_without_change"}
	}
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: stackkitcommand.HomeUpdateReturn{
		OperationID: change.OperationID, PriorRelease: change.Prior, Returned: true, DataRestored: proof.DataRestored,
	}.String()}
}

// reconcileChange settles an interrupted repair or change set that StackKits had
// begun to take back, once the home has arrived or the tries have ended. Every
// other end stays open.
func (b *interruptedBackups) reconcileChange(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	state, open := b.read(ctx, request, "")
	switch change := state.Change; {
	case open != "":
		return stillOpen(open)
	case change != nil && change.Returning && b.homeTries(change.OperationID).Ended == "":
		b.check()
		return stillOpen("home_change_returning")
	case change != nil && change.Returning:
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: stackkitcommand.HomeChangeNotReturned}
	case change != nil && change.Kind == "upgrade" && change.Status == "recovered" && change.Target == change.Prior && change.UpdatedAt.After(request.DispatchedAt):
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: stackkitcommand.HomeChangeReturned}
	}
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
}
