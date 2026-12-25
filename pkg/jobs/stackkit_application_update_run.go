package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// automaticUpdateRun follows the policy claim of an automatic application
// update. A dispatched claim always gets an outcome, also when the job ends
// early (closeAutomaticUpdate).
type automaticUpdateRun struct {
	claimDispatched bool
	nodeContacted   bool
	outcomeRecorded bool
}

// automaticUpdateRequested reports an application update the tenant's policy
// authorized instead of an owner.
func (run *stackKitLifecycleRun) automaticUpdateRequested() bool {
	return run.req.Operation == StackKitLifecycleApplicationUpdate && run.req.AutomaticPolicyAuthorized
}

// refuseApplicationUpdate retains that the update did not start and why.
func (run *stackKitLifecycleRun) refuseApplicationUpdate(reason string) {
	run.job.replaceResult(applicationUpdateFailureResult(run.req, ApplicationUpdateRefused, reason))
}

// admitApplicationUpdate refuses an update the release or the home cannot
// carry out, consumes the claim of an automatic one and issues the capability.
func (run *stackKitLifecycleRun) admitApplicationUpdate(ctx context.Context) error {
	if err := run.requireUpdatableHome(ctx); err != nil {
		run.refuseApplicationUpdate("stackkits_release_too_old")
		return NewPermanentError(err)
	}
	if run.req.AutomaticPolicyAuthorized {
		claim, err := dispatchAutomaticApplicationUpdateClaim(ctx, run.cfg, run.release, run.req)
		if err != nil {
			run.refuseApplicationUpdate(automaticPolicyReasonCode(err))
			return NewPermanentError(err)
		}
		run.req.automaticClaim = &claim
		run.automaticUpdate.claimDispatched = true
	}
	return run.issueUpdateCapability(ctx)
}

func (run *stackKitLifecycleRun) requireUpdatableHome(ctx context.Context) error {
	operation := stackkitcommand.ApplicationForwardCatalogOperation(run.req.ApplicationReleaseStep, run.req.ApplicationComponentRef)
	if err := requireApplicationUpdateRelease(run.release, operation); err != nil {
		return err
	}
	// The node stops the app before it finds out, so refuse it here.
	if run.req.ApplicationReleaseStep == "" && !HomeRunsApplicationUpdates(ctx, run.req.TenantID, run.req.AgentID) {
		return ErrHomeCannotUpdateApplications
	}
	return nil
}

func (run *stackKitLifecycleRun) issueUpdateCapability(ctx context.Context) error {
	capability, err := issueApplicationUpdateCapability(ctx, run.cfg.AdvancedIssuer, run.req)
	if err != nil {
		const reason = "application_update_capability_unavailable"
		failure := applicationUpdateFailureResult(run.req, ApplicationUpdateRefused, reason)
		run.finishAutomaticUpdate(ctx, failure, ApplicationUpdateRefused, reason)
		run.job.replaceResult(failure)
		return NewConfigError(fmt.Errorf("issue the application-release.update capability: %w", err))
	}
	run.req.applicationReleaseCapability = capability.Raw
	if capability.ID == "" {
		return nil
	}
	run.showCapability(capability.ID)
	if !run.req.AutomaticPolicyAuthorized {
		run.req.renewCapability = run.updateCapabilityRenewal()
	}
	return nil
}

func (run *stackKitLifecycleRun) showCapability(id string) {
	run.job.mutateResult(func(result map[string]interface{}) { result["capability_id"] = id })
}

// updateCapabilityRenewal issues the capability again: it may end while the
// update waits for a busy server; the refused command did nothing with it.
func (run *stackKitLifecycleRun) updateCapabilityRenewal() func(context.Context) ([]byte, error) {
	waiting := run.req
	return func(ctx context.Context) ([]byte, error) {
		renewed, err := issueApplicationUpdateCapability(ctx, run.cfg.AdvancedIssuer, waiting)
		if err != nil {
			return nil, fmt.Errorf("issue the application-release.update capability: %w", err)
		}
		run.showCapability(renewed.ID)
		return renewed.Raw, nil
	}
}

// finishAutomaticUpdate records the outcome of an automatic update on its
// claim. It reports false when the outcome is not settled; the result then
// says so. The update of an owner has no claim and passes through.
func (run *stackKitLifecycleRun) finishAutomaticUpdate(ctx context.Context, normalized map[string]interface{}, outcome, reason string) bool {
	run.automaticUpdate.outcomeRecorded = true
	if !recordAutomaticApplicationUpdateOutcome(ctx, run.cfg, run.req, outcome, reason, normalized) {
		normalized["automatic_policy_outcome_recorded"] = false
		outcome, reason = ApplicationUpdateUnresolved, "automatic_policy_outcome_unconfirmed"
	}
	if outcome != ApplicationUpdateUnresolved {
		return true
	}
	normalized[successField] = false
	normalized[ApplicationUpdateResultField] = map[string]interface{}{resultField: outcome, reasonCodeField: reason}
	// An unverified node document must not expose a conflicting success
	// through the durable job result.
	delete(normalized, resultStatusField)
	delete(normalized, "command_result")
	delete(normalized, "events")
	delete(normalized, "stderr")
	return false
}

// closeAutomaticUpdate settles a dispatched claim whose job ended before its
// outcome was recorded.
func (run *stackKitLifecycleRun) closeAutomaticUpdate(ctx context.Context) {
	if !run.automaticUpdate.claimDispatched || run.automaticUpdate.outcomeRecorded {
		return
	}
	outcome, reason := ApplicationUpdateRefused, "automatic_update_pre_dispatch_error"
	if run.automaticUpdate.nodeContacted {
		outcome, reason = ApplicationUpdateUnresolved, "node_outcome_unknown"
	}
	recordAutomaticApplicationUpdateOutcome(ctx, run.cfg, run.req, outcome, reason, nil)
}

// applicationUpdateUnanswered ends an update without an answer. Unless it is
// certain that the server never got it, the node may have started, finished or
// rolled back the update: never retried, never inferred, the owner is told.
func (run *stackKitLifecycleRun) applicationUpdateUnanswered(ctx context.Context, cause error) error {
	var missing *agentcontrol.MissingCapabilityError
	guardTooOld := errors.As(cause, &missing)
	undelivered := errors.Is(cause, agentcontrol.ErrCommandCancelledBeforeDispatch)
	automatic := run.req.AutomaticPolicyAuthorized
	switch {
	case automatic && (guardTooOld || undelivered):
		const reason = "automatic_update_not_dispatched"
		failure := applicationUpdateFailureResult(run.req, ApplicationUpdateRefused, reason)
		run.finishAutomaticUpdate(ctx, failure, ApplicationUpdateRefused, reason)
		run.job.replaceResult(failure)
		return NewPermanentError(fmt.Errorf("automatic update was not delivered to Guard: %w", cause))
	case run.req.ApplicationComponentRef != "" && guardTooOld:
		// Refused before dispatch: this Guard moves no database yet.
		run.refuseApplicationUpdate("guard_update_required")
		return NewPermanentError(fmt.Errorf("the database move was not delivered to Guard: %w", cause))
	case !automatic && undelivered:
		// The server never got the update, so its outcome is known.
		run.refuseApplicationUpdate("update_not_dispatched")
		return NewPermanentError(fmt.Errorf("the application update was not delivered to the server: %w", cause))
	}
	failure := applicationUpdateUnresolvedResult(run.req)
	run.finishAutomaticUpdate(ctx, failure, ApplicationUpdateUnresolved, "node_outcome_unknown")
	failure[ApplicationUpdateResultField] = applicationUpdateInterruptedResult(run.req, cause)[ApplicationUpdateResultField]
	run.job.replaceResult(failure)
	return NewPermanentError(fmt.Errorf("the application update outcome on the node is unknown: %w", cause))
}

// recordApplicationUpdate: only the CLI's own outcome document says what
// happened; a success without "updated" is not an update.
func (run *stackKitLifecycleRun) recordApplicationUpdate(ctx context.Context) error {
	if run.req.Operation != StackKitLifecycleApplicationUpdate {
		return nil
	}
	if err := run.recordAutomaticUpdate(ctx); err != nil {
		return err
	}
	outcome, _ := run.normalized[ApplicationUpdateResultField].(map[string]interface{})
	contradicted := run.result.Success && outcome["result"] != applicationReleaseStepSucceeded(run.req.ApplicationReleaseStep)
	if outcome != nil && !contradicted {
		return nil
	}
	if outcome == nil {
		run.normalized[ApplicationUpdateResultField] = applicationUpdateUnresolvedResult(run.req)[ApplicationUpdateResultField]
	}
	run.normalized[successField] = false
	return run.failWithResult(fmt.Errorf("the application update returned no verified outcome"))
}

func (run *stackKitLifecycleRun) recordAutomaticUpdate(ctx context.Context) error {
	if !run.req.AutomaticPolicyAuthorized {
		return nil
	}
	outcome, reason := verifiedAutomaticUpdateOutcome(run.req, run.normalized, run.result.Success, run.result.StartedAtUnix, run.result.FinishedAtUnix)
	if !run.finishAutomaticUpdate(ctx, run.normalized, outcome, reason) {
		return run.failWithResult(fmt.Errorf("the automatic application update has no confirmed outcome"))
	}
	if outcome == ApplicationUpdateRefused && reason == "service_stopped_by_owner" {
		return run.failWithResult(fmt.Errorf("automatic update deferred because the owner stopped the service"))
	}
	return nil
}
