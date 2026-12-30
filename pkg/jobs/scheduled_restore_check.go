package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// ScheduledRestoreCheckKey marks a restore test Homelab started by itself in
	// its job's payload.
	ScheduledRestoreCheckKey = "scheduled_restore_check"
	// restoreCheckRequestedByField names who asked for a test that the schedule
	// did not start.
	restoreCheckRequestedByField = "requested_by"
	// RestoreCheckResultField is the account such a test gives of itself in its
	// job's result: "status" is one of the states below, "code" says why it did
	// not pass and "proof" names the receipt of one that did
	// (stackkitcommand.RestoreProof). The scheduler reads only this.
	RestoreCheckResultField = "restore_check"
)

// How a scheduled restore test ended.
const (
	RestoreCheckPassed = "passed"
	RestoreCheckFailed = "failed"
	// RestoreCheckWaiting: the test did not run, and that is no failure.
	RestoreCheckWaiting = "waiting"
)

// Why a restore test waits.
const (
	RestoreCheckServerOff = "server_off"
	// RestoreCheckHomeOff: the home server of a Modern Homelab does not answer,
	// and only it can approve the test of the Cloud server.
	RestoreCheckHomeOff = "home_off"
	// RestoreCheckServerUnconfirmed: nobody confirmed the Cloud server at home yet.
	RestoreCheckServerUnconfirmed = controlplane.RestoreCheckServerUnconfirmed
	RestoreCheckServerBusy        = "server_busy"
	RestoreCheckNoBackup          = "no_backup"
	RestoreCheckNeedsUpdate       = "needs_update"
	RestoreCheckOwnerDecision     = "owner_decision"
	// RestoreCheckNoRoom: the test copy would not fit beside the home's data.
	// RestoreCheckRoomUnknown: nobody could tell, so nothing is copied.
	RestoreCheckNoRoom      = "no_room"
	RestoreCheckRoomUnknown = "room_unknown"
	// RestoreCheckNotStarted: Homelab could not start it.
	RestoreCheckNotStarted = "not_started"
)

// What a failed restore test could not do.
const (
	// RestoreCheckBackupUnreadable: the backup could not be restored, or what
	// came back was incomplete.
	RestoreCheckBackupUnreadable = "backup_unreadable"
	// RestoreCheckAppsNotReady: something on the server was not running before
	// or after the test.
	RestoreCheckAppsNotReady = "apps_not_ready"
	// RestoreCheckLeftovers: the test copy could not be removed.
	RestoreCheckLeftovers = "leftovers"
	// RestoreCheckNoAnswer: the server took the test and did not answer in time.
	RestoreCheckNoAnswer = "no_answer"
	// RestoreCheckInterrupted: the job or its snapshot check ended without a verdict.
	RestoreCheckInterrupted = "interrupted"
	RestoreCheckOther       = "other"
)

// RestoreCheckGate says whether the server may take the restored copy, before the
// first command of a test and again directly before the copy is written.
type RestoreCheckGate interface {
	// RestoreCheckBlocker judges the server with this agent from its newest
	// reports. It returns one of the codes of a test that waits, empty when
	// nothing is in the way. RestoreCheckRoomUnknown also stands for a disk
	// report that is not fresh.
	RestoreCheckBlocker(ctx context.Context, tenantID, stackID, agentID string, size RestoreSize) (string, error)
}

// RestoreSize is what the server said about how much the test writes. The zero
// value stands for a server that was not asked yet.
type RestoreSize struct {
	Asked bool
	// Bytes is nil when the server does not know.
	Bytes *int64
}

// restoreCheckRoomWait is how long a test waits for a fresh report about the
// disk. A server confirms its report about once a minute. restoreCheckRoomPoll is
// the time between two looks; tests shorten both.
var restoreCheckRoomWait, restoreCheckRoomPoll = 3 * time.Minute, 15 * time.Second

// restoreCheckBlockedError ends a test before anything was restored.
type restoreCheckBlockedError struct{ code string }

func (e *restoreCheckBlockedError) Error() string { return "the restore test has to wait: " + e.code }

// admitRestoreCheck asks the gate, and again while only a fresh report is
// missing. Without an answer nothing is copied. StackKits checks the room once
// more itself, directly before it writes.
func admitRestoreCheck(ctx context.Context, gate RestoreCheckGate, req StackKitLifecycleRequest, size RestoreSize) error {
	if gate == nil {
		return &restoreCheckBlockedError{code: RestoreCheckRoomUnknown}
	}
	for deadline := time.Now().Add(restoreCheckRoomWait); ; {
		code, err := gate.RestoreCheckBlocker(ctx, req.TenantID, req.StackID, req.AgentID, size)
		if err != nil {
			return errors.Join(&restoreCheckBlockedError{code: RestoreCheckRoomUnknown}, err)
		}
		if code == "" {
			return nil
		}
		if code != RestoreCheckRoomUnknown || size.Asked && size.Bytes == nil || time.Now().Add(restoreCheckRoomPoll).After(deadline) {
			return &restoreCheckBlockedError{code: code}
		}
		timer := time.NewTimer(restoreCheckRoomPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// errServerSilent: the server did not answer before the test began.
var errServerSilent = errors.New("the server does not answer")

// restoreDrillPhases are the phases of `stackkit advanced restore-drill run`
// and what their failure means. The first failed one decides.
var restoreDrillPhases = map[string]string{
	"verify-runtime":        RestoreCheckAppsNotReady,
	"verify-live-unchanged": RestoreCheckAppsNotReady,
	"select-anchor":         RestoreCheckBackupUnreadable,
	// A missing snapshot or a signed record mismatch is a failed read.
	// An interruption and a lack of room have explicit reasons below.
	"check-space":           RestoreCheckBackupUnreadable,
	"stage-restore":         RestoreCheckBackupUnreadable,
	"verify-staged-restore": RestoreCheckBackupUnreadable,
	"cleanup-staging":       RestoreCheckLeftovers,
}

// runScheduledRestoreCheck repeats the restore drill for one server by itself.
// It is the same operation an owner or a rollout runs, with two differences: it
// reads the newest backup that exists instead of making another one, so no
// application stops for it, and a server that is off or busy ends the job
// without a failure.
func runScheduledRestoreCheck(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	job.setStep("restore_check_backup")
	q.UpdateProgress(job.ID, 10, "Looking for the newest backup")
	summary, proof, err := scheduledRestoreCheck(ctx, cfg, job, q, req, release)
	if summary != nil {
		job.replaceStackKitLifecycleResult(req, summary)
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		// This process stops; that says nothing about the backup.
		return err
	}
	status, code := restoreCheckOutcome(summary, err)
	account := map[string]interface{}{resultStatusField: status, "code": code}
	if status == RestoreCheckPassed {
		account["proof"] = map[string]interface{}{"receipt": proof.Receipt, "verified_at": proof.VerifiedAt.Format(time.RFC3339Nano)}
	}
	job.mutateResult(func(result map[string]interface{}) { result[RestoreCheckResultField] = account })
	switch status {
	case RestoreCheckPassed:
		q.UpdateProgress(job.ID, 100, "The newest backup was restored for a test and removed again")
		return nil
	case RestoreCheckWaiting:
		job.setStep("restore_check_waiting")
		q.UpdateProgress(job.ID, 100, "The restore test did not run and starts again later")
		return nil
	default:
		return NewPermanentError(err)
	}
}

func scheduledRestoreCheck(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) (map[string]interface{}, stackkitcommand.RestoreProof, error) {
	var none stackkitcommand.RestoreProof
	// Whether this is still the right server is asked before the first command.
	// Only the server knows how much its backup writes, so whether there is room
	// is judged after it said that: before the setup of the backup changes the
	// server, and again directly before the copy is written.
	if err := admitRestoreCheck(ctx, cfg.RestoreChecks, req, RestoreSize{}); err != nil {
		return nil, none, err
	}
	newest, err := newestServerBackup(ctx, cfg.Sender, job.ID, req, release)
	size := RestoreSize{Asked: true, Bytes: newest.RestoredBytes}
	if err == nil {
		req.SnapshotAnchorID = newest.AnchorID
		err = admitRestoreCheck(ctx, cfg.RestoreChecks, req, size)
	}
	if err == nil {
		err = configureStackKitBackupForDrill(ctx, cfg.Sender, job.ID, req, release)
	}
	if err == nil {
		err = admitRestoreCheck(ctx, cfg.RestoreChecks, req, size)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// Nothing was restored yet, so nothing failed: the server went off.
		err = fmt.Errorf("%w: %w", errServerSilent, err)
	}
	if err != nil {
		return nil, none, err
	}
	job.setStep("stackkit_advanced_" + req.Operation)
	q.UpdateProgress(job.ID, 40, "Restoring the newest backup for a test")
	summary, err := runAdvancedStackKitLifecycle(ctx, cfg, release, job.ID, req)
	if err != nil {
		return summary, none, err
	}
	admitted, _ := summary[advancedResultField].(map[string]interface{})
	report, err := json.Marshal(admitted["report"])
	if err != nil {
		return summary, none, err
	}
	proof, err := stackkitcommand.ParseRestoreProof(report, newest.AnchorID, time.Now().UTC())
	return summary, proof, err
}

// newestServerBackup asks the server for its newest backup.
func newestServerBackup(ctx context.Context, sender StackKitCommandSender, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release) (stackkitcommand.NewestBackup, error) {
	var none stackkitcommand.NewestBackup
	status := req
	status.Operation, status.OwnerApproved, status.SnapshotAnchorID = StackKitLifecycleBackupStatus, false, ""
	status, err := NormalizeStackKitLifecycleRequest(status)
	if err != nil {
		return none, err
	}
	command, err := stackKitLifecycleCommand(jobID+"-"+StackKitLifecycleBackupStatus, status, release)
	if err != nil {
		return none, err
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, sender, req.TenantID, req.AgentID, command)
	if err != nil {
		return none, fmt.Errorf("ask the server for its newest backup: %w", err)
	}
	if stackKitServerBusy(result) {
		return none, errStackKitServerBusy
	}
	if result == nil || !result.Success {
		return none, &StackKitLifecycleFailedError{Operation: StackKitLifecycleBackupStatus, Failure: typedStackKitFailureFromResult(result)}
	}
	return stackkitcommand.ParseNewestBackup(command, result)
}

// restoreCheckOutcome reads what a test came to. A server that was off, busy or
// not ready for a test is no failure; everything that is not known to be one of
// those is, so that no failed test ever stays unseen.
func restoreCheckOutcome(summary map[string]interface{}, err error) (status, code string) {
	var outdated *agentcontrol.MissingCapabilityError
	var refused *StackKitLifecycleFailedError
	var blocked *restoreCheckBlockedError
	var denied *AdvancedOperationDeniedError
	var unavailable *AdvancedOperationUnavailableError
	switch {
	case err == nil:
		return RestoreCheckPassed, ""
	case errors.As(err, &blocked):
		return RestoreCheckWaiting, blocked.code
	case errors.Is(err, errStackKitServerBusy):
		return RestoreCheckWaiting, RestoreCheckServerBusy
	case errors.Is(err, stackkitcommand.ErrNoCurrentBackup):
		return RestoreCheckWaiting, RestoreCheckNoBackup
	case errors.Is(err, errServerSilent), errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch):
		// The server never got the command, or the test had not begun.
		return RestoreCheckWaiting, RestoreCheckServerOff
	case errors.As(err, &outdated), errors.As(err, &unavailable):
		// The Guard, or the StackKits release of this home, does not know the test.
		return RestoreCheckWaiting, RestoreCheckNeedsUpdate
	case errors.As(err, &refused) && refused.Failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision:
		return RestoreCheckWaiting, RestoreCheckOwnerDecision
	case errors.As(err, &denied):
		// StackKits refused the test before it did anything, for example because
		// its permission ran out while the server was busy. Nothing was tested.
		return RestoreCheckWaiting, RestoreCheckNotStarted
	case errors.Is(err, context.DeadlineExceeded):
		return RestoreCheckFailed, RestoreCheckNoAnswer
	default:
		return failedDrill(summary["command_result"])
	}
}

// Closed reasons of the drill's own report (stackkit.restore-drill-report/v1).
const (
	restoreDrillCheckInterrupted = "restore_drill_check_interrupted"
	restoreDrillNoSpace          = "restore_drill_no_space"
	restoreDrillSpaceUnknown     = "restore_drill_space_unknown"
	restoreDrillLeftovers        = "restore_drill_leftovers"
)

// failedDrill reads the drill's own report. A copy that does not fit was never
// written, so that test did not fail but waits. Otherwise the first failed phase
// says what went wrong: when the backup did not come back and something was left
// behind too, the backup is what counts. Leftovers of an earlier drill end this
// one before its first phase.
func failedDrill(commandResult interface{}) (status, code string) {
	raw, err := json.Marshal(commandResult)
	if err != nil {
		return RestoreCheckFailed, RestoreCheckOther
	}
	var document struct {
		Data struct {
			ReasonCode string `json:"reasonCode"`
			Phases     []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"phases"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &document) != nil {
		return RestoreCheckFailed, RestoreCheckOther
	}
	switch document.Data.ReasonCode {
	case restoreDrillCheckInterrupted:
		return RestoreCheckFailed, RestoreCheckInterrupted
	case restoreDrillNoSpace:
		return RestoreCheckWaiting, RestoreCheckNoRoom
	case restoreDrillSpaceUnknown:
		return RestoreCheckWaiting, RestoreCheckRoomUnknown
	}
	for _, phase := range document.Data.Phases {
		if phase.Status == RestoreCheckFailed {
			return RestoreCheckFailed, firstNonEmpty(restoreDrillPhases[phase.Name], RestoreCheckOther)
		}
	}
	if document.Data.ReasonCode == restoreDrillLeftovers {
		return RestoreCheckFailed, RestoreCheckLeftovers
	}
	return RestoreCheckFailed, RestoreCheckOther
}
