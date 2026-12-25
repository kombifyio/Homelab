package jobs

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// settledUpgradeResult is the answer of an update whose command was cut off on
// the server, for example by a power cut, while the home was on its way back.
// The Guard finishes that by itself and settles the command with what StackKits
// proved (stackkitcommand.HomeUpdateReturn). It takes the form of the answer the
// command would have given, so that it is recorded, shown and told like one.
func settledUpgradeResult(commandID, target, settlement string) (*agentpb.StackKitResult, bool) {
	returned, ok := stackkitcommand.ParseHomeUpdateReturn(settlement)
	if !ok {
		return nil, false
	}
	status, rollback := "recovered", map[string]any{
		"status": "runtime-restored,dataStaged", "verified": true, "priorReleaseVersion": stackKitReleaseTag(returned.PriorRelease),
	}
	switch {
	case !returned.Returned:
		status, rollback["status"], rollback["verified"] = "failed", "rollback-failed,dataStaged", false
	case returned.DataRestored:
		rollback["status"], rollback["dataRestored"] = "runtime-restored,data-restored", true
	}
	document, err := json.Marshal(map[string]any{"data": map[string]any{
		"apiVersion": upgradeTransactionAPIVersion, "operationId": returned.OperationID, "status": status,
		"failedPhase": "interrupted", "target": map[string]any{"releaseVersion": stackKitReleaseTag(target)}, "rollback": rollback,
	}})
	if err != nil {
		return nil, false
	}
	return &agentpb.StackKitResult{CommandId: commandID, ExitCode: 1, CommandResultJson: document}, true
}

// LateUpgradeReturn is the terminal job of an update whose server settled it
// after the job had ended, because the server or Homelab was away for longer
// than the job waits. It records what is proven about the home and returns the
// job with that outcome. ok is false when there is nothing new to tell: the job
// still runs and gets the answer itself, or its outcome is known already.
func LateUpgradeReturn(ctx context.Context, recorder controlplane.WorkerStackKitsTargetRecorder, job JobSnapshot, settlement string) (JobSnapshot, bool, error) {
	if job.Type != JobTypeStackKitLifecycle || job.State != JobStateFailed || UpgradeHomeState(job) != "" {
		return job, false, nil
	}
	req, err := stackKitLifecycleRequestFromJob(&Job{ID: job.ID, Type: job.Type, TargetID: job.TargetID, Payload: job.Payload})
	if err != nil || req.Operation != StackKitLifecycleUpgrade || req.DryRun {
		return job, false, err
	}
	result, ok := settledUpgradeResult(job.ID, req.TargetRelease, settlement)
	if !ok {
		return job, false, nil
	}
	var document map[string]any
	if err = json.Unmarshal(result.CommandResultJson, &document); err != nil {
		return job, false, err
	}
	outcome := make(map[string]any, len(job.Result)+1)
	for key, value := range job.Result {
		outcome[key] = value
	}
	outcome[UpgradeOutcomeResultField] = upgradeOutcome(document, false)
	job.Result = outcome
	_, err = recordStackKitsTarget(ctx, recorder, job.ID, req, result)
	return job, true, err
}

// HomeChangeNotReturned reports a repair or a change set that failed and whose
// way back failed too, by the answer the server gave to the job itself. The
// applications may be stopped, and nothing brings them back by itself.
func HomeChangeNotReturned(job JobSnapshot) bool {
	if job.State != JobStateFailed || !changesHome(job) {
		return false
	}
	transaction := findUpgradeTransaction(job.Result["command_result"], 0)
	return transaction != nil && upgradeHomeState(transaction, false) == controlplane.StackKitsHomeUnfinished
}

// changesHome reports the job of a repair or a change set.
func changesHome(job JobSnapshot) bool {
	switch job.Type {
	case JobTypeDriftResolve:
		return true
	case JobTypeStackKitLifecycle:
		operation := strings.TrimSpace(stringFromInterface(job.Payload["operation"]))
		return operation == StackKitLifecycleAdvancedChangeSet || operation == StackKitLifecycleDriftReconcile
	}
	return false
}

// LifecycleJobID is the job a lifecycle command belongs to: a command that a
// busy server refused is sent again under the job's ID with a number, and the
// last step of a repair or a change set carries the name of the step.
func LifecycleJobID(commandID string) string {
	if at := strings.LastIndexByte(commandID, '-'); at > 0 && len(commandID)-at <= 4 && strings.Trim(commandID[at+1:], "0123456789") == "" {
		commandID = commandID[:at]
	}
	for _, step := range []string{stackKitStepChangeSetApply, stackKitStepDriftReconcile} {
		if job, found := strings.CutSuffix(commandID, "-"+step); found {
			return job
		}
	}
	return commandID
}
