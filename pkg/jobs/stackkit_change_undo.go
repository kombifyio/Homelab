package jobs

import (
	"context"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Undoing the last change of a server is the coordinated rollback to the state
// StackKits recorded before that change set, bound to the change: it runs only
// while the change is still the last thing that happened to the server and only
// when the earlier state is known to fit the data the applications hold now.
// The Orchestrator judges that (LastChange); this file holds the reasons, the
// job's binding and what the change set's own result proves.

// Why the last change of a server cannot be undone. The SavedSetup reasons a
// rollback is certain to end with are reasons too.
const (
	// ChangeUndoNone: no verified change is on record as the server's last one.
	ChangeUndoNone = "no_verified_change"
	// ChangeUndoNotLast: the named change is not the last one.
	ChangeUndoNotLast = "change_not_last"
	// ChangeUndoRunning: a change of the server is running.
	ChangeUndoRunning = "change_running"
	// ChangeUndoServerChanged: something else changed the server since.
	ChangeUndoServerChanged = "server_changed_since"
	// ChangeUndoTooOld: Homelab no longer holds every later command.
	ChangeUndoTooOld = "change_too_old"
	// ChangeUndoServerUnknown: nothing says what happened on the server since.
	ChangeUndoServerUnknown = "server_state_unknown"
	// ChangeUndoSetupUnknown: the setup before or after the change is not on record.
	ChangeUndoSetupUnknown = "earlier_setup_unknown"
	// ChangeUndoStackKitsChanged: the change also moved the StackKits version,
	// and with it the versions of the applications.
	ChangeUndoStackKitsChanged = "stackkits_version_changed"
	// ChangeUndoStackKitsUnknown: the change does not say which version ran before.
	ChangeUndoStackKitsUnknown = "stackkits_version_unknown"
	// ChangeUndoAppVersion: an application that stays had another version before.
	ChangeUndoAppVersion = "app_version_changed"
	// ChangeUndoAppSettings: an application that stays had other settings before.
	ChangeUndoAppSettings = "app_settings_changed"
	// ChangeUndoAccess: undoing would change who reaches an application that stays.
	ChangeUndoAccess = "app_access_changed"
	// ChangeUndoSettings: the change also moved settings of the whole server.
	ChangeUndoSettings = "server_settings_changed"
	// ChangeUndoSetupUndecided: an earlier rollback waits for the owner.
	ChangeUndoSetupUndecided = "rolled_back_setup_undecided"
	// ChangeUndoServiceLocked: the owner locked a service of the home.
	ChangeUndoServiceLocked = "service_locked"
	// ChangeUndoKeyReused: the Idempotency-Key started the undo of another change.
	ChangeUndoKeyReused = "idempotency_key_reused"
)

// StackKitReasonChangeNotUndoable ends the job of an undo that no longer applied
// when it started. The node was sent nothing that changes it.
const StackKitReasonChangeNotUndoable = "change_not_undoable"

// ChangeUndoResultField is the job-result key that names the undone change, who
// asked, and why nothing was undone.
const ChangeUndoResultField = "change_undo"

const (
	undoneChangeIDField        = "undone_change_id"
	changeUndoRequestedByField = "change_undo_requested_by"
)

// UndoneChange is the change the job with this payload undoes, "" for any other job.
func UndoneChange(payload map[string]interface{}) string {
	return stringFromInterface(payload[undoneChangeIDField])
}

// ChangeUndoRefusedError says why a change is not undone (ChangeUndo* or
// SavedSetup*).
type ChangeUndoRefusedError struct{ Reason string }

func (e *ChangeUndoRefusedError) Error() string {
	return "the last change of this server cannot be undone: " + e.Reason
}

// ChangeUndoReceipt is what the job of an undo says about itself from the start;
// nil for every other job.
func ChangeUndoReceipt(req StackKitLifecycleRequest) map[string]interface{} {
	if req.UndoneChangeID == "" {
		return nil
	}
	return map[string]interface{}{"change_id": req.UndoneChangeID, "requested_by": req.ChangeUndoRequestedBy}
}

// changeSetVerifyCommandID is the last command of a change set's job: the Verify
// that proved what the change installed.
func changeSetVerifyCommandID(jobID string) string { return jobID + "-applied-state-verify" }

// keepsWhatTheServerRuns are the node operations of
// appliedStateUnchangedOperations: a restore point made after a change, for
// example, does not make it an older one.
var keepsWhatTheServerRuns = func() map[agentpb.StackKitOperation]bool {
	out := map[agentpb.StackKitOperation]bool{}
	for _, operation := range append(AppliedStateUnchangedOperations(), stackKitStepRestoreDrill) {
		if command, err := stackKitLifecycleAgentOperation(operation); err == nil {
			out[command] = true
		}
	}
	return out
}()

// SinceChange observes a server from the Verify that ended the change set of
// changeJobID. The commands of the undo's own job do not count: it can renew the
// registry access before the rollback.
func SinceChange(changeJobID, undoJobID string) agentcontrol.HostObservation {
	return agentcontrol.HostObservation{CommandID: changeSetVerifyCommandID(changeJobID), Ignore: func(command *agentpb.StackKitCommand) bool {
		id := command.GetCommandId()
		own := undoJobID != "" && (id == undoJobID || strings.HasPrefix(id, undoJobID+"-"))
		return own || keepsWhatTheServerRuns[command.GetOperation()]
	}}
}

// ChangeSetStackKits reads from a change set's result which StackKits version
// the server ran before it and which one applied it. Either is empty when the
// node did not say so.
func ChangeSetStackKits(result map[string]interface{}) (before, after string) {
	transaction := findUpgradeTransaction(result["command_result"], 0)
	version := func(part, key string) string {
		return strings.TrimPrefix(stringFromInterface(mapFromInterface(transaction[part])[key]), "v")
	}
	return version("rollback", "priorReleaseVersion"), version("target", "releaseVersion")
}

// runChangeUndoJob is a rollback that is bound to the change it undoes. Whether
// the change can still be undone is judged again when the job starts, and the
// node's queue takes the rollback only while nothing else changed the server.
func runChangeUndoJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	refuse := func(reason string) error {
		job.mutateResult(func(result map[string]interface{}) {
			receipt := ChangeUndoReceipt(req)
			receipt[advancedReasonCodeField] = reason
			result[ChangeUndoResultField] = receipt
			// The server was not asked to go back, so nothing is unconfirmed.
			delete(result, SavedSetupResultField)
		})
		return NewPermanentError(&StackKitLifecycleFailedError{Operation: req.Operation,
			Failure: typedStackKitFailure{ReasonCode: StackKitReasonChangeNotUndoable, Message: reason}})
	}
	if cfg.AdmitChangeUndo == nil {
		return refuse(ChangeUndoServerUnknown)
	}
	if err := cfg.AdmitChangeUndo(ctx, req, job.ID); err != nil {
		var refused *ChangeUndoRefusedError
		if errors.As(err, &refused) {
			return refuse(refused.Reason)
		}
		return NewPermanentError(err)
	}
	err := dispatchAdvancedStackKitLifecycleJob(agentcontrol.WithUnchangedSince(ctx, SinceChange(req.UndoneChangeID, job.ID)), cfg, job, q, req, release)
	switch {
	case errors.Is(err, agentcontrol.ErrHostChangedSinceObservation):
		return refuse(ChangeUndoServerChanged)
	case errors.Is(err, agentcontrol.ErrObservationUnavailable):
		return refuse(ChangeUndoTooOld)
	}
	return err
}

func validateChangeUndo(req StackKitLifecycleRequest) error {
	if req.UndoneChangeID == "" && req.ChangeUndoRequestedBy == "" {
		return nil
	}
	if req.Operation != StackKitLifecycleRollback || req.UndoneChangeID == "" || req.ChangeUndoRequestedBy == "" || req.DryRun {
		return errors.New("undoing a change is a rollback that names the change and who asked for it")
	}
	return nil
}
