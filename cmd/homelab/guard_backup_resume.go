package main

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"golang.org/x/mod/semver"
)

const (
	// backupReadTimeout bounds one read of the home's backup record.
	backupReadTimeout = 45 * time.Second
	// backupReadRetry is short: right after a power cut Docker may still start.
	backupReadRetry = 15 * time.Second
	// backupResumeRetryMin and backupResumeRetryMax pace the attempts for a
	// backup that keeps applications stopped.
	backupResumeRetryMin = time.Minute
	backupResumeRetryMax = 15 * time.Minute
	// backupResumeAttempts is how often a backup is resumed before its command
	// stops fencing the server, so that a repair can start the applications.
	backupResumeAttempts = 3
	// backupResumeLimit ends the attempts until the next start of the Guard, after
	// about half an hour. Each attempt can stop the healthy applications again, so
	// one that never starts must not cost the others.
	backupResumeLimit = 6
	// guardUpdateJobWait bounds how long a due Guard update waits for the
	// running StackKits job. Every job ends by its own timeout before that.
	guardUpdateJobWait = stackkitcommand.AdvancedChangeCommandTimeout + 15*time.Minute
	// homeNotCreated is a server whose first setup ended before its home folder
	// existed: no backup can keep anything stopped there.
	homeNotCreated = "home_not_created"
)

// backupResumer reads interrupted backups and finishes one: the privileged
// executor in the split layout, the in-process runtime on a root Guard.
type backupResumer interface {
	InterruptedBackups(ctx context.Context, operationID string) (guardexec.BackupInterruption, error)
	ResumeBackup(ctx context.Context, operationID string) (guardexec.BackupInterruption, error)
}

// interruptedBackups starts the applications again that a backup, or an update
// in its snapshot, stopped when it was cut off by a Guard restart, a timeout or a
// power cut, and takes back an application update that was cut off like that. A
// change of the whole home that was cut off on its way back arrives first. It
// needs no control plane: it reads the home's own record and lets the executor
// finish the backup. A nil value is a Guard without an executor: it finishes
// nothing and proves nothing.
type interruptedBackups struct {
	source backupResumer
	log    *slog.Logger
	// gate is held while a backup is being finished; a Guard update waits for it.
	gate chan struct{}
	wake chan struct{}

	mu     sync.Mutex
	failed map[string]backupResumeFailure
	// returned holds the application releases this Guard took back or tried to.
	// Each is tried once.
	returned map[string]releaseReturn
	// home finishes a change of the whole home that was cut off on its way back.
	home homeReturns
	// returnsDone is set once no release that was interrupted before this start
	// waits any more. What a command leaves behind later is its own result.
	returnsDone bool
}

// backupResumeFailure is how often one backup could not be resumed and when it
// is tried again.
type backupResumeFailure struct {
	attempts int
	next     time.Time
}

// releaseReturn is the one attempt to take an application release back.
type releaseReturn struct {
	stackkitcommand.ReleaseReturn
	// interrupted is the last step StackKits recorded before the attempt.
	interrupted time.Time
}

func newInterruptedBackups(source backupResumer, log *slog.Logger) *interruptedBackups {
	return &interruptedBackups{source: source, log: log, gate: make(chan struct{}, 1), wake: make(chan struct{}, 1), failed: map[string]backupResumeFailure{}, returned: map[string]releaseReturn{}}
}

func (b *interruptedBackups) hold(ctx context.Context) (release func(), err error) {
	if b == nil {
		return func() {}, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case b.gate <- struct{}{}:
		return func() { <-b.gate }, nil
	}
}

// check looks again soon, after a command failed or its outcome is asked for.
func (b *interruptedBackups) check() {
	if b == nil {
		return
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *interruptedBackups) failure(operationID string) backupResumeFailure {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failed[operationID]
}

// run looks once at every start of the Guard, and again after check or when the
// next attempt is due.
func (b *interruptedBackups) run(ctx context.Context) {
	for b != nil && ctx.Err() == nil {
		var due <-chan time.Time
		if retry := b.settle(ctx); retry > 0 {
			due = time.After(retry)
		}
		select {
		case <-ctx.Done():
		case <-b.wake:
		case <-due:
		}
	}
}

// settle finishes every interrupted backup that is due and returns when to look
// again; zero when there is nothing left to try.
func (b *interruptedBackups) settle(ctx context.Context) time.Duration {
	readCtx, cancel := context.WithTimeout(ctx, backupReadTimeout)
	state, err := b.source.InterruptedBackups(readCtx, "")
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			b.log.Warn("guard_interrupted_backups_unreadable", "error", err.Error())
		}
		return backupReadRetry
	}
	b.mu.Lock()
	maps.DeleteFunc(b.failed, func(id string, _ backupResumeFailure) bool { return !slices.Contains(state.Held, id) })
	b.mu.Unlock()
	if state.Change != nil && state.Change.Returning {
		// StackKits refuses everything else until the home has arrived.
		return b.returnHome(ctx, state.Change.OperationID)
	}
	var retry time.Duration
	for _, id := range state.Held {
		failure := b.failure(id)
		if failure.attempts >= backupResumeLimit {
			continue
		}
		left := time.Until(failure.next)
		if left <= 0 {
			left = b.resume(ctx, id)
		}
		if left > 0 && (retry == 0 || left < retry) {
			retry = left
		}
	}
	if left := b.returnReleases(ctx, state, retry > 0); left > 0 && (retry == 0 || left < retry) {
		retry = left
	}
	return retry
}

// returnReleases takes back every application release that was cut off before
// this start of the Guard and left its application stopped, once each. It
// returns when to look again while one still waits: for Docker, for a backup
// that keeps applications stopped, or for a StackKits command that runs.
func (b *interruptedBackups) returnReleases(ctx context.Context, state guardexec.BackupInterruption, backupWaits bool) time.Duration {
	b.mu.Lock()
	done := b.returnsDone
	b.mu.Unlock()
	switch {
	case done || ctx.Err() != nil:
		return 0
	case state.ReleasesUnread != "":
		b.log.Warn("guard_application_releases_unreadable", "error", state.ReleasesUnread)
		return backupReadRetry
	case backupWaits:
		return backupResumeRetryMin
	}
	waits := false
	for _, release := range state.Releases {
		b.mu.Lock()
		_, tried := b.returned[release.OperationID]
		b.mu.Unlock()
		if tried || !release.Stopped {
			continue
		}
		waits = b.returnRelease(ctx, release) || waits
	}
	if ctx.Err() != nil {
		return 0
	}
	if waits {
		return backupResumeRetryMin
	}
	b.mu.Lock()
	b.returnsDone = true
	b.mu.Unlock()
	return 0
}

// returnRelease reports whether the release still waits for its one attempt.
func (b *interruptedBackups) returnRelease(ctx context.Context, release guardexec.ApplicationRelease) (waits bool) {
	unlock, err := b.hold(ctx)
	if err != nil {
		return false
	}
	defer unlock()
	b.log.Warn("guard_application_release_returning", "operation_id", release.OperationID, "state", release.State)
	after, err := b.source.ResumeBackup(ctx, release.OperationID)
	if ctx.Err() != nil {
		return false
	}
	if err != nil || guardexec.ReleaseReturnRepeats(after.Failure) {
		reason := after.Failure
		if err != nil {
			reason = err.Error()
		}
		b.log.Warn("guard_application_release_waits", "operation_id", release.OperationID, "reason", reason)
		return true
	}
	b.mu.Lock()
	b.returned[release.OperationID] = releaseReturn{
		ReleaseReturn: stackkitcommand.ReleaseReturn{OperationID: release.OperationID, PriorRelease: release.PriorRelease, Failure: after.Failure},
		interrupted:   release.UpdatedAt,
	}
	b.mu.Unlock()
	if after.Failure != "" {
		b.log.Error("guard_application_release_not_returned", "operation_id", release.OperationID, "reason", after.Failure)
		return false
	}
	b.log.Info("guard_application_release_returned", "operation_id", release.OperationID)
	return false
}

// reconcileApplicationUpdate settles an interrupted update of an application, or
// its rollback, once this Guard has taken it back, and names the release
// operation in the result. After a failed attempt the update is not applied
// either: an outcome left open would keep the owner's own rollback away from the
// server. Every other end stays open.
func (b *interruptedBackups) reconcileApplicationUpdate(request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	unresolved := httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
	if b == nil {
		return unresolved
	}
	b.mu.Lock()
	done, returned := b.returnsDone, maps.Clone(b.returned)
	b.mu.Unlock()
	for _, attempt := range returned {
		// The server runs one such command at a time, so the release it recorded
		// after the dispatch is the one of this command.
		if attempt.interrupted.Before(request.DispatchedAt) {
			continue
		}
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: attempt.String()}
	}
	if !done {
		return stillOpen("application_update_returning")
	}
	return unresolved
}

func (b *interruptedBackups) resume(ctx context.Context, id string) time.Duration {
	release, err := b.hold(ctx)
	if err != nil {
		return 0
	}
	defer release()
	b.log.Warn("guard_interrupted_backup_resuming", "operation_id", id)
	after, err := b.source.ResumeBackup(ctx, id)
	if ctx.Err() != nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil && after.Operation != guardexec.BackupOperationHeld {
		delete(b.failed, id)
		b.log.Info("guard_interrupted_backup_settled", "operation_id", id, "state", after.Operation, "reason", after.Failure)
		return 0
	}
	reason := after.Failure
	if err != nil {
		reason = err.Error()
	}
	attempts := b.failed[id].attempts + 1
	retry := min(backupResumeRetryMin<<(attempts-1), backupResumeRetryMax)
	b.failed[id] = backupResumeFailure{attempts: attempts, next: time.Now().Add(retry)}
	if attempts >= backupResumeLimit {
		b.log.Error("guard_interrupted_backup_given_up", "operation_id", id, "attempt", attempts, "reason", reason)
		return 0
	}
	b.log.Error("guard_interrupted_backup_still_held", "operation_id", id, "attempt", attempts, "reason", reason, "retry_in", retry.String())
	return retry
}

// reconcile settles an interrupted backup command by reading the server. A
// signed snapshot in the home's own record is the only proof that the backup was
// made. While the backup keeps applications stopped, the outcome stays open and
// nothing else changes the server; once they run, or after several failed
// attempts, the server accepts the next job.
func (b *interruptedBackups) reconcile(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	id := strings.TrimSpace(request.CommandID)
	state, open := b.read(ctx, request, id)
	if open != "" {
		return stillOpen(open)
	}
	switch state.Operation {
	case guardexec.BackupOperationCompleted:
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: "backup_snapshot_recorded"}
	case guardexec.BackupOperationHeld:
		if b.failure(id).attempts < backupResumeAttempts {
			b.check()
			return stillOpen("backup_resuming_applications")
		}
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "backup_resume_failed"}
	default:
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "backup_ended_without_snapshot"}
	}
}

// reconcileUpgrade settles an interrupted update of the home by the change
// StackKits recorded last. One that died while it loaded the release or took its
// snapshot has changed nothing. One that died on its way back stays open until
// this Guard has finished that, or tried for the last time, and the outcome names
// what is proven. One that died before stays recorded as unfinished: StackKits
// refuses every other change until the update is sent again, and that one
// completes it or returns to the previous release. An outcome left open here
// would keep exactly that update away from the server.
func (b *interruptedBackups) reconcileUpgrade(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	target := strings.TrimSpace(request.Hint.TargetRelease)
	if !semver.IsValid(target) {
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: "no_reconciliation_oracle_for_action"}
	}
	state, open := b.read(ctx, request, "")
	if open != "" {
		return stillOpen(open)
	}
	if slices.ContainsFunc(state.Held, func(id string) bool { return b.failure(id).attempts < backupResumeAttempts }) {
		b.check()
		return stillOpen("backup_resuming_applications")
	}
	switch change := state.Change; {
	case change == nil:
	case change.Returning:
		tries := b.homeTries(change.OperationID)
		if tries.Ended == "" {
			b.check()
			return stillOpen(homeUpdateReturning)
		}
		return homeNotReturned(*change, tries.Ended)
	case change.Kind == "upgrade" && change.Status == "recovered" && "v"+strings.TrimPrefix(change.Target, "v") == target &&
		change.UpdatedAt.After(request.DispatchedAt):
		return b.reconcileReturnedHome(ctx, *change)
	case change.Status == guardexec.StackKitChangeActive:
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "upgrade_interrupted_reissue_settles_it"}
	case change.Kind == "upgrade" && change.Status == "succeeded" && "v"+strings.TrimPrefix(change.Target, "v") == target &&
		change.UpdatedAt.After(request.DispatchedAt):
		return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: "upgrade_recorded"}
	}
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "upgrade_ended_without_change"}
}

// reconcileSetup settles an interrupted step of a setup, for example when the
// server lost power while it installed the applications. Each of these steps
// names the whole wanted state and the next setup sends all of them again, the
// same way it repeats a step that ended by its timeout. An outcome left open
// here would refuse that setup, and every other change, for good. Applications
// that an interrupted backup keeps stopped start first.
func (b *interruptedBackups) reconcileSetup(ctx context.Context, request httpguard.ReconcileRequest) httpguard.ReconcileOutcome {
	state, open := b.read(ctx, request, "")
	if open != "" && open != homeNotCreated {
		return stillOpen(open)
	}
	if slices.ContainsFunc(state.Held, func(id string) bool { return b.failure(id).attempts < backupResumeAttempts }) {
		b.check()
		return stillOpen("backup_resuming_applications")
	}
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "setup_interrupted_starts_again"}
}

func stillOpen(reason string) httpguard.ReconcileOutcome {
	return httpguard.ReconcileOutcome{Resolution: guardbinding.ResolutionEscalated, Reason: reason, RetryAfter: backupReadRetry}
}

// read reads the home the command was sent to, but only when nothing works on
// its backups: between starting the applications and signing the snapshot, and
// before an off-site copy stops them once more, a backup that is being finished
// looks ended. open names why the outcome cannot be read yet.
func (b *interruptedBackups) read(ctx context.Context, request httpguard.ReconcileRequest, operationID string) (state guardexec.BackupInterruption, open string) {
	if b == nil {
		return state, "backup_record_unavailable"
	}
	select {
	case b.gate <- struct{}{}:
		defer func() { <-b.gate }()
	default:
		return state, "backup_resuming_applications"
	}
	readCtx, cancel := context.WithTimeout(ctx, backupReadTimeout)
	defer cancel()
	state, err := b.source.InterruptedBackups(readCtx, operationID)
	if err == nil && state.Workspace == "" {
		return state, homeNotCreated
	}
	if err != nil || filepath.Clean(strings.TrimSpace(request.Hint.WorkingDirectory)) != filepath.Clean(state.Workspace) {
		return state, "backup_record_unavailable"
	}
	return state, ""
}

// guardUpdateJobs lets a due Guard update wait for the running StackKits job.
// The switch restarts the Guard and ends whatever its executor runs, in the
// middle of a backup as well.
type guardUpdateJobs struct {
	log   *slog.Logger
	since atomic.Int64
}

// hold takes every given hold, one after the other, and keeps them until the
// Guard restarts or release is called. The wait is bounded: a job that outlives
// its own longest timeout is lost, and the update may be what repairs it.
func (g *guardUpdateJobs) hold(ctx context.Context, holds ...func(context.Context) (func(), error)) (release func(), err error) {
	waitCtx, cancel := context.WithTimeout(ctx, guardUpdateJobWait)
	defer cancel()
	g.since.Store(time.Now().UnixNano())
	defer g.since.Store(0)
	var held []func()
	release = func() {
		for _, release := range held {
			release()
		}
	}
	for _, hold := range holds {
		one, err := hold(waitCtx)
		if ctx.Err() != nil {
			release()
			return nil, ctx.Err()
		}
		if err != nil {
			g.log.Warn("guard_update_job_wait_exceeded", "limit", guardUpdateJobWait.String())
			continue
		}
		held = append(held, one)
	}
	return release, nil
}

// report names the wait in the posture once it is more than the pause between
// two commands.
func (g *guardUpdateJobs) report(posture *guardbinding.Posture) {
	since := g.since.Load()
	if posture == nil || since == 0 || time.Since(time.Unix(0, since)) < 30*time.Second {
		return
	}
	posture.UpdateState, posture.UpdateReason = guardexec.StateStaged, guardexec.ReasonUpdateWaitsForJob
}
