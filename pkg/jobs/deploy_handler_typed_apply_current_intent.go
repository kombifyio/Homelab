package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// bindExpectedIntent decides which node intent INIT may replace: the one the
// node plans now, or none on a rollout that never read one.
func (run *typedPreApplyRun) bindExpectedIntent(ctx context.Context) error {
	if run.base.inspectCurrentIntent {
		return run.bindCurrentIntent(ctx)
	}
	if run.base.ExpectedSpecHash != "" {
		return nil
	}
	// A rollout without a current node intent: let a node whose stack never
	// applied anything run the INIT on the release that authored the candidate.
	if err := admitFirstRolloutStackKitsRelease(ctx, run.jobID, run.base, run.release); err != nil {
		return &typedStackKitOperationError{Operation: StackKitLifecycleInit, CommandID: run.jobID + "-" + StackKitLifecycleInit, Err: err}
	}
	return nil
}

func (run *typedPreApplyRun) bindCurrentIntent(ctx context.Context) error {
	request := run.base
	request.Operation = StackKitLifecyclePlan
	// Inspect the existing intent with its persisted inventory, before the
	// replacement's inventory or INIT can change the node's authority.
	request.InventoryJSON = nil
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return err
	}
	result, commandID, err := dispatchTypedStackKitOperation(ctx, run.sender, run.jobID+"-current-intent", request, run.release, nil)
	if initDecidesCurrentIntent(run.base, err) {
		run.base.ExpectedSpecHash = ""
		return nil
	}
	if err != nil {
		return err
	}
	if run.base.privilegedRouteSettlement {
		// The node's intent plans: it is no longer the legacy intent the
		// owner settled, so the settlement replaces nothing.
		return currentIntentError(commandID, errors.New("the node's StackSpec is no longer the saved intent this privileged route settlement was approved for"))
	}
	_, specHash, err := typedStackKitPlanBinding(result, true)
	if err != nil {
		return currentIntentError(commandID, err)
	}
	if run.base.routingAdditionalDomains {
		if err := run.reconcileAdditionalDomains(ctx, result, commandID, specHash); err != nil {
			return err
		}
	}
	run.base.ExpectedSpecHash = specHash
	return nil
}

// initDecidesCurrentIntent reports the plan answers after which INIT runs
// without an expected hash and StackKits itself accepts or refuses the document.
func initDecidesCurrentIntent(base StackKitLifecycleRequest, planErr error) bool {
	if planErr != nil && base.privilegedRouteSettlement && currentIntentAwaitsPrivilegedRouteSettlement(planErr, base.CandidateSpecJSON) {
		// The stored intent predates the owner opt-in rule and plans no
		// more. It has no normalized hash to compare; INIT runs without
		// one and StackKits replaces it only with the exact settlement of
		// the refused policies, which the owner approved at the route.
		return true
	}
	if !nodeAnsweredStackKitCommand(planErr) {
		return false
	}
	if len(base.earlierSettlements) > 0 {
		// An earlier rollout of the owner's choice may have replaced the
		// refused intent before it ended, so the node can plan, or not plan
		// for lack of the generation that follows. INIT decides: StackKits
		// accepts only the refused intent, this choice, or an earlier one.
		return true
	}
	// A change stopped between its INIT and its generation left an
	// intent that does not plan. INIT decides without a hash: it accepts
	// exactly the document the node holds and refuses any other.
	return base.modern != nil && base.modern.Change != nil && planErr != nil
}

// reconcileAdditionalDomains requires the candidate to change nothing but route
// addresses of the setup the node holds, and keeps that setup's sign-in key.
func (run *typedPreApplyRun) reconcileAdditionalDomains(ctx context.Context, result *agentpb.StackKitResult, commandID, specHash string) error {
	baseline, err := run.currentBaseline(ctx, result, specHash)
	if err != nil {
		return currentIntentError(commandID, err)
	}
	if err = requireOnlyRouteAddressesChanged(baseline, run.base.CandidateSpecJSON); err != nil {
		return currentIntentError(commandID, err)
	}
	run.base.CandidateSpecJSON, err = withSignInKeyOf(baseline, run.base.CandidateSpecJSON)
	if err != nil {
		return currentIntentError(commandID, fmt.Errorf("keep the home's sign-in key: %w", err))
	}
	return nil
}

// currentBaseline returns the setup the node's spec hash names, from the plan
// receipt or else from the setups this homelab saved.
func (run *typedPreApplyRun) currentBaseline(ctx context.Context, result *agentpb.StackKitResult, specHash string) ([]byte, error) {
	baseline, err := stackkitcommand.CommittedBaselineSpec(result)
	if err != nil {
		return nil, fmt.Errorf("read current node StackSpec before reconciling additional domains: %w", err)
	}
	if len(baseline) == 0 && run.lifecycle.SavedSpec != nil {
		baseline, err = run.lifecycle.SavedSpec(ctx, run.base, specHash)
		if err != nil {
			return nil, fmt.Errorf("read saved StackSpec for current node hash before reconciling additional domains: %w", err)
		}
	}
	if len(baseline) == 0 {
		return nil, errors.New("cannot verify the node's current StackSpec before reconciling additional domains: neither the Guard plan receipt nor Homelab's saved setups contain the current spec hash")
	}
	return baseline, nil
}

func currentIntentError(commandID string, err error) error {
	return &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID, Err: err}
}
