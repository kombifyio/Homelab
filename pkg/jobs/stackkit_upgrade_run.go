package jobs

import (
	"context"
	"errors"
	"fmt"
)

// installUpgradeTargetCLI prepares an owner-approved upgrade on the node. It
// reports true when an earlier upgrade already brought the home to the target
// and the job is done.
func (run *stackKitLifecycleRun) installUpgradeTargetCLI(ctx context.Context) (bool, error) {
	if !run.approvedUpgrade() || run.cfg.InstallUpgradeTargetCLI == nil {
		return false, nil
	}
	job, req := run.job, run.req
	job.setStep("stackkits_target_cli")
	run.q.UpdateProgress(job.ID, 20, "Preparing the StackKits update to "+req.TargetRelease)
	current, err := run.cfg.InstallUpgradeTargetCLI(ctx, job.ID, req)
	if current {
		// A second press while the first was still running.
		job.replaceResult(map[string]interface{}{operationField: req.Operation, agentIDField: req.AgentID, successField: true,
			StackKitsTargetResultField: map[string]interface{}{versionField: req.TargetRelease, outcomeField: "already_current", "recorded": false}})
		return true, nil
	}
	if err != nil {
		return false, NewPermanentError(&StackKitLifecycleFailedError{Operation: req.Operation, Failure: run.targetCLIFailure(err)})
	}
	job.setStep("stackkit_dispatch")
	return false, nil
}

func (run *stackKitLifecycleRun) targetCLIFailure(err error) typedStackKitFailure {
	var stopped *UpgradeServiceStoppedError
	if errors.As(err, &stopped) {
		return typedStackKitFailure{ReasonCode: StackKitReasonUpgradeServiceStopped, Message: stopped.Error()}
	}
	if errors.Is(err, ErrUpgradeSourceTooOld) {
		return typedStackKitFailure{ReasonCode: StackKitReasonUpgradeSourceTooOld}
	}
	run.q.log.Warn("stackkits_target_cli_not_installed", "job_id", run.job.ID, "agent_id", run.req.AgentID, "release", run.req.TargetRelease, "error", err.Error())
	return typedStackKitFailure{ReasonCode: StackKitReasonTargetCLINotInstalled, Retryable: true}
}

// withdrawUpgrade ends the approval of an upgrade whose answer never arrived.
func (run *stackKitLifecycleRun) withdrawUpgrade(ctx context.Context) {
	if err := withdrawUnansweredUpgrade(ctx, run.cfg.StackKitsTargets, run.job.ID, run.req); err != nil {
		run.q.log.Warn("stackkits_target_not_withdrawn", "job_id", run.job.ID, "agent_id", run.req.AgentID, "error", err.Error())
	}
}

// recordUpgradeTarget records the release the node is on after an
// owner-approved upgrade.
func (run *stackKitLifecycleRun) recordUpgradeTarget(ctx context.Context) error {
	if !run.approvedUpgrade() {
		return nil
	}
	record, err := recordStackKitsTarget(ctx, run.cfg.StackKitsTargets, run.job.ID, run.req, run.result)
	run.normalized[StackKitsTargetResultField] = record
	if err != nil && run.result.Success {
		return run.failWithResult(fmt.Errorf("the StackKits upgrade succeeded on the node, but Homelab Runtime could not record its target: %w", err))
	}
	return nil
}
