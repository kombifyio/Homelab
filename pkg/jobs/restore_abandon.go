package jobs

import (
	"context"
	"fmt"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitLifecycleBackupRestoreAbandon closes the restore operation that an
// earlier restore test of Homelab's own, or the failed copy of a server restore,
// left open. StackKits takes no new backup of a home while one is open. Only
// Homelab starts it by itself, and only for an operation it dispatched
// (backupjobs.OpenDrillCloser, abandonServerRestoreStage); no route takes it. It
// removes no copied data.
const StackKitLifecycleBackupRestoreAbandon = "backup_restore_abandon"

// restoreOperationIDField names the closed operation in a job's payload.
const restoreOperationIDField = "restore_operation_id"

func validateRestoreAbandonRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	if req.RestoreOperationID == "" || req.DryRun || req.Offline {
		return fmt.Errorf("%s takes exactly the restore operation of one restore test or copied backup", req.Operation)
	}
	return nil
}

// runRestoreAbandonJob closes every restore operation this test can have left
// open: a test that ran again under its id has more than one. A name that already
// carries its run is that one operation. It ends without an error only when the server closed them or said that nothing of the test is
// open. Any other refusal, such as a full disk, fails the job, and the schedule
// tries again (backupjobs.OpenDrillCloser).
func runRestoreAbandonJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	job.setStep("stackkit_" + StackKitLifecycleBackupRestoreAbandon)
	q.UpdateProgress(job.ID, 30, "Closing what an earlier restore left open")
	outcome, message := "nothing_open", "No earlier restore is open. The server's next report says whether it backs itself up"
	attempts := stackkitcommand.MaxDrillRestoreAttempts
	if stackkitcommand.NamesDrillRestoreAttempt(req.RestoreOperationID) {
		attempts = 1
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		closed, last, err := abandonRestore(ctx, cfg, job.ID, req, release, attempt)
		if err != nil {
			return NewPermanentError(fmt.Errorf("close an earlier restore: %w", err))
		}
		if closed {
			outcome, message = "abandoned", "The earlier restore is closed. The server backs itself up again in its next night"
		}
		if last {
			break
		}
	}
	job.mutateResult(func(stored map[string]interface{}) {
		stored["restore_abandonment"] = map[string]interface{}{resultStatusField: outcome, restoreOperationIDField: req.RestoreOperationID}
	})
	q.UpdateProgress(job.ID, 100, message)
	return nil
}

// abandonRestore closes the operation of one run of the test. last: the test has
// no such run, so it has no later one either.
func abandonRestore(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release, attempt int) (closed, last bool, err error) {
	commandID := jobID
	if attempt > 1 {
		commandID = fmt.Sprintf("%s-%d", jobID, attempt)
	}
	req.RestoreOperationID = stackkitcommand.DrillRestoreAttempt(req.RestoreOperationID, attempt)
	command, err := stackKitLifecycleCommand(commandID, req, release)
	if err != nil {
		return false, false, err
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
	if err != nil {
		return false, false, err
	}
	if stackKitServerBusy(result) {
		return false, false, errStackKitServerBusy
	}
	if absent, finished := stackkitcommand.RestoreAbandonRefusal(result); absent || finished {
		return false, absent, nil
	}
	if result == nil || !result.Success {
		return false, false, &StackKitLifecycleFailedError{Operation: req.Operation, Failure: typedStackKitFailureFromResult(result)}
	}
	return true, false, stackkitcommand.ParseBackupRestoreAbandonment(command, result)
}
