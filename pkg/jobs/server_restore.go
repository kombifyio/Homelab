package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Restoring a server puts its newest backup over the live data of its
// applications, in one job: the backup is copied beside the live data, and the
// restore activation that takes the owner's staged restores live
// (stackkit_restore_activation_run.go) does the same with this copy. StackKits
// makes a full snapshot of the live data first and activates nothing without it.
// Undoing a restore puts that snapshot back the same way, and so makes one of its
// own. The Orchestrator judges whether either may run (ServerRestoreStatus); this
// file holds the reasons, the binding of the job and its account of itself.

// Why a server is not restored, or its last restore not undone. The reasons a
// restore test waits (RestoreCheck*) are reasons too.
const (
	// ServerRestoreKitUnsupported: StackKits takes a restore live only on a
	// Basement Kit.
	ServerRestoreKitUnsupported = "restore_kit_unsupported"
	// ServerRestoreRunning: a restore of this server is running.
	ServerRestoreRunning = "restore_running"
	// ServerRestoreChangeRunning: another operation of the homelab is running.
	ServerRestoreChangeRunning = "change_running"
	// ServerRestoreUnresolved: the last restore has no confirmed end.
	ServerRestoreUnresolved = "restore_unresolved"
	// ServerRestoreBackupChanged: the server has another newest backup than the
	// one the request names.
	ServerRestoreBackupChanged = "newest_backup_changed"
	// ServerRestoreSafetyCopy: the newest backup is the snapshot the last restore
	// made of the data it replaced. Restoring it would only undo that restore.
	ServerRestoreSafetyCopy = "newest_backup_is_safety_copy"
	// ServerRestoreNone: no restore replaced the live data, so none can be undone.
	ServerRestoreNone = "no_restore"
	// ServerRestoreNotLast: the named restore is not the last one.
	ServerRestoreNotLast = "restore_not_last"
	// ServerRestoreServerChanged: something else changed the server since.
	ServerRestoreServerChanged = "server_changed_since"
	// ServerRestoreTooOld: Homelab no longer holds every later command.
	ServerRestoreTooOld = "restore_too_old"
	// ServerRestoreServerUnknown: nothing says which server this is or what
	// happened on it since.
	ServerRestoreServerUnknown = "server_state_unknown"
	// ServerRestoreServiceLocked: the owner locked a service of the home.
	ServerRestoreServiceLocked = "service_locked"
	// ServerRestoreKeyReused: the Idempotency-Key started another restore.
	ServerRestoreKeyReused = "idempotency_key_reused"
	// ServerRestoreNotStaged: the server could not copy the backup.
	ServerRestoreNotStaged = "backup_not_staged"
	// ServerRestoreNotStarted: the restore ended before it touched live data.
	ServerRestoreNotStarted = "restore_not_started"
	// ServerRestoreRolledBack: the restore failed and StackKits put the data back
	// that was live before.
	ServerRestoreRolledBack = "restore_rolled_back"
)

// StackKitReasonServerNotRestored ends the job of a restore that was refused
// before anything live was touched. The message is one of the reasons above.
const StackKitReasonServerNotRestored = "server_not_restored"

// ServerRestoreResultField is the job-result key under which a restore says what
// it restores or undoes, who asked, and why it did not happen.
const ServerRestoreResultField = "server_restore"

// How a restore activation ended, as its evidence says (member mode).
const (
	RestoreModeActivated = "activated"
	RestoreModeRecovered = "recovered"
	// RestoreModeNotStarted: the server proved that this activation never began,
	// or the command never left Homelab. The live data is as it was.
	RestoreModeNotStarted = "not-started"
)

const (
	restoreBackupTakenAtField     = "restore_backup_taken_at"
	undoneRestoreIDField          = "undone_restore_id"
	serverRestoreRequestedByField = "server_restore_requested_by"

	// ServerRestoreBackupTakenAtField, ServerRestoreUndoneIDField and
	// ServerRestoreCommandIDField are members of the account.
	ServerRestoreBackupTakenAtField = "backup_taken_at"
	ServerRestoreUndoneIDField      = "undone_restore_id"
	ServerRestoreCommandIDField     = "command_id"
	// ServerRestoreStageField names the restore operation of the copy in
	// StackKits when that copy failed. While it is open, StackKits takes no new
	// backup (backupjobs.OpenDrillCloser reads it).
	ServerRestoreStageField = "stage_operation_id"
)

// serverRestoreCopies is how often a restore holds the backup's data on the disk
// at once beside the live data: the staged copy, and the copy of the live data
// StackKits keeps until the restored applications run.
const serverRestoreCopies = 2

// ServerRestoreRefusedError says why a server is not restored.
type ServerRestoreRefusedError struct{ Reason string }

func (e *ServerRestoreRefusedError) Error() string { return "this server is not restored: " + e.Reason }

// ServerRestoreSource is what the records of the server say a restore works from.
type ServerRestoreSource struct {
	// LastSafetySnapshotID is the snapshot the last restore made of the data it
	// replaced, empty when there is none. An undo restores it; a restore refuses it.
	LastSafetySnapshotID string
	// PlanHash and Since are set for an undo: the plan that restore ran under, and
	// its own command, after which nothing else may have changed the server.
	PlanHash string
	Since    *agentcontrol.HostObservation
}

func isServerRestore(req StackKitLifecycleRequest) bool {
	return req.RestoreBackupTakenAt != "" || req.UndoneRestoreID != ""
}

// FormatBackupTime is the one spelling of a backup's time. Homelab keeps it to
// the microsecond.
func FormatBackupTime(at time.Time) string {
	return at.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

func validateServerRestore(req StackKitLifecycleRequest) error {
	if !isServerRestore(req) && req.ServerRestoreRequestedBy == "" {
		return nil
	}
	names := (req.RestoreBackupTakenAt == "") != (req.UndoneRestoreID == "")
	if req.Operation != StackKitLifecycleBackupRestoreActivate || !names || req.ServerRestoreRequestedBy == "" ||
		req.RestoreResultID != "" || NormalizeStackKitRef(req.StackKit) != DefaultBasementKitRef {
		return errors.New("restoring a server is a restore activation on a Basement Kit that names one backup or one restore to undo and who asked for it")
	}
	if req.RestoreBackupTakenAt != "" {
		if at, err := time.Parse(time.RFC3339Nano, req.RestoreBackupTakenAt); err != nil || FormatBackupTime(at) != req.RestoreBackupTakenAt {
			return errors.New("the backup a server is restored from is named by its time")
		}
	}
	return nil
}

// ServerRestoreReceipt is what the job of a restore says about itself from the
// start; nil for every other job.
func ServerRestoreReceipt(req StackKitLifecycleRequest) map[string]interface{} {
	if !isServerRestore(req) {
		return nil
	}
	receipt := map[string]interface{}{"requested_by": req.ServerRestoreRequestedBy}
	if req.RestoreBackupTakenAt != "" {
		receipt[ServerRestoreBackupTakenAtField] = req.RestoreBackupTakenAt
	}
	if req.UndoneRestoreID != "" {
		receipt[ServerRestoreUndoneIDField] = req.UndoneRestoreID
	}
	return receipt
}

// SinceRestore observes a server from the command commandID that took a restore
// live. The commands of ownJobIDs do not count: those of that restore, of the
// undo that asks, and of every later restore that provably never touched the live
// data or was rolled back. A job whose end is unknown must not be among them.
func SinceRestore(commandID string, ownJobIDs ...string) *agentcontrol.HostObservation {
	return &agentcontrol.HostObservation{CommandID: commandID, Ignore: func(command *agentpb.StackKitCommand) bool {
		return keepsWhatTheServerRuns[command.GetOperation()] ||
			slices.ContainsFunc(ownJobIDs, func(jobID string) bool { return belongsToRestoreJob(command, jobID) })
	}}
}

// belongsToRestoreJob reports a command of this restore's job, or the command of
// another job with which the owner had this restore's activation settled.
func belongsToRestoreJob(command *agentpb.StackKitCommand, jobID string) bool {
	if jobID == "" {
		return false
	}
	id := command.GetCommandId()
	return id == jobID || strings.HasPrefix(id, jobID+"-") || command.GetActivationOperationId() == restoreActivationID(jobID)
}

// serverRestoreStep is the request of one step of a restore other than its
// activation: it carries nothing of the activation's own identity.
func serverRestoreStep(req StackKitLifecycleRequest, operation string) StackKitLifecycleRequest {
	req.Operation, req.SnapshotAnchorID, req.RestoreResultID, req.ActivationOperationID = operation, "", "", ""
	req.RestoreIdempotencyKeySHA256, req.DurableJobID, req.ServiceActionDigest, req.DecisionPrincipal = "", "", "", ""
	req.RestoreBackupTakenAt, req.UndoneRestoreID, req.ServerRestoreRequestedBy = "", "", ""
	return req
}

// admitServerRestore judges the restore again: it can have waited, and copying
// the backup takes a while.
func (run *stackKitLifecycleRun) admitServerRestore(ctx context.Context) (ServerRestoreSource, error) {
	if run.cfg.AdmitServerRestore == nil {
		return ServerRestoreSource{}, &ServerRestoreRefusedError{Reason: ServerRestoreServerUnknown}
	}
	source, err := run.cfg.AdmitServerRestore(ctx, run.req, run.job.ID)
	if err == nil && source.PlanHash != "" && source.PlanHash != run.planHash {
		err = &ServerRestoreRefusedError{Reason: ServerRestoreServerChanged}
	}
	return source, err
}

// stageServerRestore copies the backup beside the live data and binds the
// activation to exactly that copy. Nothing live is touched. For every other
// restore activation it does nothing.
func (run *stackKitLifecycleRun) stageServerRestore(ctx context.Context) error {
	if !isServerRestore(run.req) {
		return nil
	}
	source, err := run.admitServerRestore(ctx)
	if err != nil {
		return serverNotRestored(err)
	}
	anchorID, err := run.serverRestoreAnchor(ctx, source)
	if err != nil {
		return serverNotRestored(err)
	}
	stage := serverRestoreStep(run.req, StackKitLifecycleBackupRestore)
	stage.SnapshotAnchorID = anchorID
	if stage, err = NormalizeStackKitLifecycleRequest(stage); err != nil {
		return NewPermanentError(err)
	}
	// StackKits names its restore operation after the command. The name is one
	// that Homelab may close again when the copy fails.
	stageID := stackkitcommand.DrillRestoreOperationID(run.job.ID)
	run.job.setStep("server_restore_stage")
	run.q.UpdateProgress(run.job.ID, 20, "Copying the backup beside the live data")
	command, result, err := sendStackKitLifecycleCommand(unchangedSince(ctx, source.Since), run.cfg.Sender, stageID, stage, run.release, run.planHash)
	run.activation.stageOperationID = command.GetCommandId()
	switch {
	case err != nil:
		return serverNotRestored(unansweredStage(err))
	case stackKitServerBusy(result):
		return serverNotRestored(errStackKitServerBusy)
	case result == nil || !result.Success:
		run.abandonServerRestoreStage(ctx)
		return serverNotRestored(errors.Join(&ServerRestoreRefusedError{Reason: ServerRestoreNotStaged},
			&StackKitLifecycleFailedError{Operation: StackKitLifecycleBackupRestore, Failure: typedStackKitFailureFromResult(result)}))
	}
	staged, err := stackkitcommand.ParseBackupRestoreEvidence(command, result)
	if err != nil {
		return serverNotRestored(errors.Join(&ServerRestoreRefusedError{Reason: ServerRestoreNotStaged}, err))
	}
	run.req.RestoreResultID, run.activation.stageOperationID = staged.RestoreResultID, ""
	return nil
}

// unansweredStage tells a copy that the server was still making, or whose answer
// was lost, from one that never reached the server.
func unansweredStage(err error) error {
	if errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) || errors.Is(err, context.Canceled) {
		return err
	}
	return errors.Join(&ServerRestoreRefusedError{Reason: ServerRestoreNotStaged}, err)
}

// abandonServerRestoreStage closes the restore operation a failed copy left open
// in StackKits, which takes no new backup until then. It runs only before the
// activation is admitted, so nothing it closes can have gone live. When this does
// not work, backupjobs.OpenDrillCloser does it later: also after a lost answer or
// a restart, where the server may still be copying.
func (run *stackKitLifecycleRun) abandonServerRestoreStage(ctx context.Context) {
	abandon := serverRestoreStep(run.req, StackKitLifecycleBackupRestoreAbandon)
	abandon.RestoreOperationID = run.activation.stageOperationID
	abandon, err := NormalizeStackKitLifecycleRequest(abandon)
	if err == nil {
		_, _, err = abandonRestore(ctx, run.cfg, run.job.ID+"-abandon", abandon, run.release, 1)
	}
	if err != nil {
		slog.WarnContext(ctx, "server_restore_stage_left_open", "job_id", run.job.ID, "restore_operation_id", run.activation.stageOperationID, "error", err)
		return
	}
	run.activation.stageOperationID = ""
}

// unchangedSince binds the commands sent under the context to what is known of
// the server; without an observation it binds nothing.
func unchangedSince(ctx context.Context, since *agentcontrol.HostObservation) context.Context {
	if since == nil {
		return ctx
	}
	return agentcontrol.WithUnchangedSince(ctx, *since)
}

// serverRestoreAnchor names the snapshot this job restores, once the server is
// known to have room for it.
func (run *stackKitLifecycleRun) serverRestoreAnchor(ctx context.Context, source ServerRestoreSource) (string, error) {
	err := admitRestoreCheck(ctx, run.cfg.RestoreChecks, run.req, RestoreSize{})
	if err != nil {
		return "", err
	}
	run.job.setStep("server_restore_backup")
	run.q.UpdateProgress(run.job.ID, 15, "Looking for the newest backup")
	newest, err := newestServerBackup(ctx, run.cfg.Sender, run.job.ID, serverRestoreStep(run.req, StackKitLifecycleBackupStatus), run.release)
	if err != nil {
		return "", err
	}
	anchorID := source.LastSafetySnapshotID
	if run.req.UndoneRestoreID == "" {
		if anchorID, err = backupToRestore(newest, run.req.RestoreBackupTakenAt, source.LastSafetySnapshotID); err != nil {
			return "", err
		}
	}
	size := RestoreSize{Asked: true}
	if newest.RestoredBytes != nil {
		// Right after a restore the newest backup is the one its undo restores;
		// later it is the closest the server can say.
		bytes := *newest.RestoredBytes * serverRestoreCopies
		size.Bytes = &bytes
	}
	return anchorID, admitRestoreCheck(ctx, run.cfg.RestoreChecks, run.req, size)
}

// confirmServerRestore judges once more directly before the activation is
// admitted. The activation of an undo leaves only while still nothing else
// changed the server: it waits in the queue as every command does.
func (run *stackKitLifecycleRun) confirmServerRestore(ctx context.Context) error {
	if !isServerRestore(run.req) {
		return nil
	}
	source, err := run.admitServerRestore(ctx)
	if err != nil {
		return serverNotRestored(err)
	}
	run.activation.since = source.Since
	return nil
}

// backupToRestore is the newest backup of the server when it is the one the
// request names.
func backupToRestore(newest stackkitcommand.NewestBackup, takenAt, lastSafetySnapshotID string) (string, error) {
	if newest.AnchorID == lastSafetySnapshotID {
		return "", &ServerRestoreRefusedError{Reason: ServerRestoreSafetyCopy}
	}
	named, err := time.Parse(time.RFC3339Nano, takenAt)
	// The store that keeps the reported time rounds it to a microsecond.
	if err != nil || newest.RecordedAt.Sub(named).Abs() >= time.Millisecond {
		return "", &ServerRestoreRefusedError{Reason: ServerRestoreBackupChanged}
	}
	return newest.AnchorID, nil
}

// serverNotRestored ends the job before its activation was admitted, with the
// reason the owner or the agent can act on.
func serverNotRestored(cause error) error {
	if errors.Is(cause, context.Canceled) {
		// This process stops, or the job was cancelled.
		return cause
	}
	reason := serverRestoreReason(cause)
	refused := &StackKitLifecycleFailedError{Operation: StackKitLifecycleBackupRestoreActivate,
		Failure: typedStackKitFailure{ReasonCode: StackKitReasonServerNotRestored, Message: reason}}
	if reason == ServerRestoreNotStarted || reason == ServerRestoreNotStaged {
		return NewPermanentError(errors.Join(refused, cause)) // only the cause says what went wrong
	}
	return NewPermanentError(refused)
}

// serverRestoreReason names why a restore ended before it touched live data.
func serverRestoreReason(err error) string {
	var refused *ServerRestoreRefusedError
	var blocked *restoreCheckBlockedError
	var outdated *agentcontrol.MissingCapabilityError
	var failed *StackKitLifecycleFailedError
	switch {
	case errors.As(err, &failed) && failed.Failure.ReasonCode == StackKitReasonServerNotRestored:
		return failed.Failure.Message
	case errors.As(err, &refused):
		return refused.Reason
	case errors.As(err, &blocked):
		return blocked.code
	case errors.Is(err, agentcontrol.ErrHostChangedSinceObservation):
		return ServerRestoreServerChanged
	case errors.Is(err, agentcontrol.ErrObservationUnavailable):
		return ServerRestoreTooOld
	case errors.Is(err, errStackKitServerBusy), errors.Is(err, agentcontrol.ErrCommandWithheldByMutatingFence):
		return RestoreCheckServerBusy
	case errors.Is(err, stackkitcommand.ErrNoCurrentBackup):
		return RestoreCheckNoBackup
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch):
		return RestoreCheckServerOff
	case errors.As(err, &outdated):
		return RestoreCheckNeedsUpdate
	default:
		return ServerRestoreNotStarted
	}
}

// recordServerRestore completes the account of a restore when its job ends. The
// result of the activation replaced what the job said before.
func (run *stackKitLifecycleRun) recordServerRestore(ctx context.Context, failure error) {
	account := ServerRestoreReceipt(run.req)
	if account == nil || run.job == nil || InterruptedByRestart(ctx) {
		return
	}
	account[ServerRestoreCommandIDField] = run.command.GetCommandId()
	if run.activation.stageOperationID != "" {
		account[ServerRestoreStageField] = run.activation.stageOperationID
	}
	if failure != nil {
		mode := stringFromInterface(mapFromInterface(run.job.Snapshot().Result["backup"])[resultModeField])
		switch {
		case !run.activation.dispatched && run.denial.before.Result[restoreActivationCheckpointKey] == nil:
			// No process ever sent the activation.
			account[advancedReasonCodeField] = serverRestoreReason(failure)
		case mode == RestoreModeRecovered:
			account[advancedReasonCodeField] = ServerRestoreRolledBack
		case run.activation.neverSent != nil:
			account[advancedReasonCodeField] = serverRestoreReason(run.activation.neverSent)
		case run.activation.notStarted, mode == RestoreModeNotStarted:
			account[advancedReasonCodeField] = ServerRestoreNotStarted
		default:
			account[advancedReasonCodeField] = ServerRestoreUnresolved
		}
	}
	run.job.mutateResult(func(result map[string]interface{}) { result[ServerRestoreResultField] = account })
}

// restoreActivationNotStartedPrefix begins the reason of every StackKits stage
// before the activation's journal.
const restoreActivationNotStartedPrefix = "restore_activation_not_started_at_"

// restoreActivationNotStarted reports an activation the server refused before its
// first change.
func restoreActivationNotStarted(result *agentpb.StackKitResult, err error) bool {
	return err == nil && (stackKitServerBusy(result) || strings.HasPrefix(typedStackKitFailureFromResult(result).ReasonCode, restoreActivationNotStartedPrefix))
}

// serverNotRestoredText is the failure of a refused restore in the job's words.
func serverNotRestoredText(reason string) string {
	return fmt.Sprintf("the server was not restored (%s); its live data is unchanged", reason)
}
