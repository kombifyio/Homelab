package jobs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"google.golang.org/protobuf/proto"
)

// sendStackKitLifecycleCommand dispatches one typed lifecycle command. A Guard
// that refuses it because its runtime convergence is still pending (a server
// paired moments ago) has not run it, so the command is sent again under a new
// command ID after a short wait, like the deploy sequence does, instead of
// failing the job. The same holds for a server that is busy with its own work
// when the caller asked for that wait (withServerWait), except for a command
// with a grant that may end during it. Any other result, success or failure, is
// returned as is. The command is returned also when no answer to it came.
func sendStackKitLifecycleCommand(ctx context.Context, sender StackKitCommandSender, commandID string, req StackKitLifecycleRequest, release stackkitrelease.Release, expectedPlanHash string, original ...*agentpb.StackKitReleasePin) (*agentpb.StackKitCommand, *agentpb.StackKitResult, error) {
	wait := newLifecycleServerWait(ctx, req)
	for attempt := 1; ; attempt++ {
		id := commandID
		if attempt > 1 {
			id = fmt.Sprintf("%s-%d", commandID, attempt)
		}
		command, err := boundStackKitLifecycleCommand(id, req, release, expectedPlanHash, original)
		if err != nil {
			return nil, nil, err
		}
		result, err := sendStackKitCommandBoundedForTenant(ctx, sender, req.TenantID, req.AgentID, command)
		if err != nil {
			return command, nil, NewResourceError(fmt.Errorf("typed StackKits dispatch failed: %w", err))
		}
		waited, err := wait.whileBusy(ctx, &req, result)
		if err != nil {
			return nil, nil, err
		}
		if waited {
			continue
		}
		lastAttempt := attempt-wait.attempts == typedStackKitRuntimePendingMaxAttempts
		if command.AutomaticPolicyAuthorized || !stackKitRuntimeConvergencePending(result) || lastAttempt {
			return command, result, nil
		}
		if err := waitForTypedStackKitRuntimeRetry(ctx); err != nil {
			return command, result, nil
		}
	}
}

// boundStackKitLifecycleCommand builds the command and binds it to the plan,
// decision receipt and original release it was admitted with.
func boundStackKitLifecycleCommand(commandID string, req StackKitLifecycleRequest, release stackkitrelease.Release, expectedPlanHash string, original []*agentpb.StackKitReleasePin) (*agentpb.StackKitCommand, error) {
	command, err := stackKitLifecycleCommand(commandID, req, release)
	if err != nil {
		if req.AutomaticPolicyAuthorized {
			err = fmt.Errorf("%w: %w", agentcontrol.ErrCommandCancelledBeforeDispatch, err)
		}
		return nil, NewPermanentError(err)
	}
	command.ExpectedPlanHash = expectedPlanHash
	if req.decisionReceipt != "" && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE {
		// The checked receipt replaces the self-asserted approval of this
		// one activation; a recovery or any other command never carries it.
		command.DecisionReceipt, command.DecisionPrincipal = req.decisionReceipt, req.DecisionPrincipal
	}
	if len(original) > 0 && original[0] != nil {
		command.OriginalRecoveryRelease = proto.Clone(original[0]).(*agentpb.StackKitReleasePin)
	}
	return command, nil
}

// lifecycleServerWait is how long one command may wait for a server that is
// busy with its own work.
type lifecycleServerWait struct {
	// show reports the wait on the job; nil when the command does not wait.
	show  func(busy bool)
	until time.Time
	// attempts counts the sends the busy server refused. They do not use up the
	// attempts of a pending runtime convergence.
	attempts int
}

func newLifecycleServerWait(ctx context.Context, req StackKitLifecycleRequest) *lifecycleServerWait {
	wait := &lifecycleServerWait{show: serverWaitFrom(ctx), until: time.Now().Add(stackKitServerBusyWait)}
	grantMayEnd := len(req.applicationReleaseCapability) > 0 && req.renewCapability == nil
	if req.AutomaticPolicyAuthorized || req.decisionReceipt != "" || grantMayEnd {
		wait.show = nil
	}
	return wait
}

// whileBusy waits one poll interval when the result says that the server is
// busy, and reports whether the command is to be sent again. It renews the
// grant the command carries, which may have ended during the wait.
func (wait *lifecycleServerWait) whileBusy(ctx context.Context, req *StackKitLifecycleRequest, result *agentpb.StackKitResult) (bool, error) {
	if wait.show == nil {
		return false, nil
	}
	if !stackKitServerBusy(result) {
		wait.show(false)
		return false, nil
	}
	if !time.Now().Add(stackKitServerBusyPoll).Before(wait.until) {
		return false, nil
	}
	wait.show(true)
	if waitForStackKitServer(ctx) != nil {
		if ctx.Err() != nil {
			return false, NewResourceError(fmt.Errorf("%w: the change was stopped while it waited for the server: %w", agentcontrol.ErrCommandCancelledBeforeDispatch, context.Cause(ctx)))
		}
		return false, nil
	}
	wait.attempts++
	if req.renewCapability == nil {
		return true, nil
	}
	renewed, err := req.renewCapability(ctx)
	if err != nil {
		return false, NewConfigError(fmt.Errorf("%w: %w", agentcontrol.ErrCommandCancelledBeforeDispatch, err))
	}
	req.applicationReleaseCapability = renewed
	return true, nil
}

func planStackKitLifecycleApply(ctx context.Context, sender StackKitCommandSender, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release) (string, error) {
	planHash, _, err := planStackKitLifecycleWithRevision(ctx, sender, jobID, req, release, false)
	return planHash, err
}

// planStackKitLifecycleWithRevision plans like planStackKitLifecycleApply and
// also returns the Agent's digest of the workspace StackSpec the plan ran
// against: the revision a decision receipt for the following operation binds.
// Only initial admission should report that the job has not run its operation.
func planStackKitLifecycleWithRevision(ctx context.Context, sender StackKitCommandSender, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release, initialAdmission bool) (string, string, error) {
	planRequest := req
	planRequest.Operation = StackKitLifecyclePlan
	planRequest.OwnerApproved = false
	_, result, err := sendStackKitLifecycleCommand(ctx, sender, jobID+"-plan", planRequest, release, "")
	if failure := typedStackKitFailureFromResult(result); err == nil && failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision {
		return "", "", &StackKitLifecycleFailedError{Operation: req.Operation, Failure: failure}
	}
	if err != nil {
		return "", "", fmt.Errorf("typed StackKits plan admission dispatch failed: %w", err)
	}
	if stackKitServerBusy(result) {
		return "", "", serverStayedBusy()
	}
	if result == nil || !result.Success {
		failure := typedStackKitFailureFromResult(result)
		if !initialAdmission && !storedPlanNeedsRollout(failure.ReasonCode) {
			return "", "", fmt.Errorf("typed StackKits plan admission failed")
		}
		if failure.ReasonCode == "" {
			failure.ReasonCode = stackKitReasonPlanAdmissionFailed
			if stackKitRuntimeConvergencePending(result) {
				failure.ReasonCode = stackKitReasonRuntimeConvergencePending
			}
		}
		return "", "", &StackKitLifecycleFailedError{Operation: req.Operation, Failure: failure, PlanAdmission: initialAdmission}
	}
	planHash, err := typedStackKitPlanHash(result)
	if err != nil {
		return "", "", fmt.Errorf("admit typed StackKits plan: %w", err)
	}
	return planHash, strings.TrimSpace(result.WorkspaceRevision), nil
}

func sendStackKitCommandBoundedForTenant(ctx context.Context, sender StackKitCommandSender, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return sendStackKitCommandBoundedWithGraceForTenant(ctx, sender, tenantID, agentID, command, stackKitCommandResultGrace)
}

func sendStackKitCommandBoundedWithGraceForTenant(ctx context.Context, sender StackKitCommandSender, tenantID, agentID string, command *agentpb.StackKitCommand, resultGrace time.Duration) (*agentpb.StackKitResult, error) {
	if sender == nil {
		if command.GetAutomaticPolicyAuthorized() {
			return nil, fmt.Errorf("%w: typed StackKits dispatcher is not configured", agentcontrol.ErrCommandCancelledBeforeDispatch)
		}
		return nil, fmt.Errorf("typed StackKits dispatcher is not configured")
	}
	if _, fenced := agentcontrol.ExecutionFenceFromContext(ctx); fenced {
		// Only a sender that enforces the fence may carry a fenced command.
		if fencedSender, ok := sender.(agentcontrol.FencedSender); !ok || !fencedSender.EnforcesExecutionFence() {
			return nil, fmt.Errorf("%w: %w", agentcontrol.ErrExecutionFenceUnavailable, agentcontrol.ErrCommandCancelledBeforeDispatch)
		}
	}
	if resultGrace <= 0 {
		resultGrace = stackKitCommandResultGrace
	}
	timeout := stackKitReadCommandTimeout + resultGrace
	if command != nil && command.TimeoutSeconds > 0 {
		timeout = time.Duration(command.TimeoutSeconds)*time.Second + resultGrace
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if result, answered, err := answerFromEarlierProcess(commandCtx, sender, tenantID, command); answered {
		return result, err
	}
	if err := AddressNodeStackKitRelease(commandCtx, tenantID, agentID, command); err != nil {
		if command.GetAutomaticPolicyAuthorized() {
			return nil, fmt.Errorf("%w: %w", agentcontrol.ErrCommandCancelledBeforeDispatch, err)
		}
		return nil, err
	}
	if scoped, ok := sender.(tenantStackKitCommandSender); ok {
		return scoped.SendStackKitCommandForTenant(commandCtx, tenantID, agentID, command)
	}

	if command.GetAutomaticPolicyAuthorized() {
		return nil, fmt.Errorf("%w: automatic updates require the durable tenant Hub", agentcontrol.ErrCommandCancelledBeforeDispatch)
	}
	return sender.SendStackKitCommand(commandCtx, agentID, command)
}
