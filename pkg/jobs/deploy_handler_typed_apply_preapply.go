package jobs

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// stackKitStepBackupTargetDelivery is the managed rollout's sealed delivery of
// the off-site backup target between its two generates.
const stackKitStepBackupTargetDelivery = "backup_target_delivery"

// typedPreApplyRun is one pre-Apply sequence on one node. base and commandScope
// change while it runs: the current intent binds the expected hash, and the
// custody import takes the Inventory out of every later command.
type typedPreApplyRun struct {
	lifecycle  StackKitLifecycleConfig
	sender     StackKitCommandSender
	jobID      string
	release    stackkitrelease.Release
	admitTrust advancedTrustAdmission
	base       StackKitLifecycleRequest
	// commandScope prefixes the command IDs, which are unique per node: the
	// steps after the custody import get their own scope, so the second
	// generate never reuses the first one's ID.
	commandScope string
}

// runTypedStackKitPreApplySequence runs init, the Advanced trust import,
// the optional address bind, generate and plan, and returns the node-local
// plan hash that Apply must match.
func runTypedStackKitPreApplySequence(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, baseRequest StackKitLifecycleRequest, release stackkitrelease.Release, admitTrust advancedTrustAdmission) (string, error) {
	run := &typedPreApplyRun{
		lifecycle: lifecycle, sender: sender, jobID: jobID, release: release,
		admitTrust: admitTrust, base: baseRequest, commandScope: jobID,
	}
	if err := run.bindExpectedIntent(ctx); err != nil {
		return "", err
	}
	nodePlanHash := ""
	for _, operation := range typedPreApplyOperations(run.base) {
		if operation == stackKitStepBackupTargetDelivery {
			if err := run.deliverBackupTarget(ctx); err != nil {
				return "", err
			}
			continue
		}
		planHash, err := run.runOperation(ctx, operation)
		if err != nil {
			return "", err
		}
		if operation == StackKitLifecyclePlan {
			nodePlanHash = planHash
		}
	}
	return nodePlanHash, nil
}

func typedPreApplyOperations(base StackKitLifecycleRequest) []string {
	operations := []string{StackKitLifecycleInit, StackKitLifecycleAdvancedTrustImport}
	if base.AddressPrefix != "" {
		operations = append(operations, StackKitLifecycleAddressBind)
	}
	operations = append(operations, StackKitLifecycleGenerate)
	if base.managedBackupDelivery != nil {
		// The documented sequence: generate with the channel-only Inventory,
		// import the node's custody from the sealed delivery, then generate
		// again. Nothing replaces the node's Inventory afterwards, so the binding
		// the node issued stays the one Apply and Plan see.
		operations = append(operations, stackKitStepBackupTargetDelivery, StackKitLifecycleGenerate)
	}
	return append(operations, StackKitLifecyclePlan)
}

func (run *typedPreApplyRun) deliverBackupTarget(ctx context.Context) error {
	if _, err := deliverManagedBackupTarget(ctx, run.sender, run.jobID, run.base, run.release, run.base.managedBackupDelivery, StackKitLifecycleBackupTargetImport); err != nil {
		return err
	}
	run.base.InventoryJSON = nil
	run.commandScope = run.jobID + "-custodied"
	return nil
}

// runOperation dispatches one operation, recovers a refusal that a saved or
// settled setup resolves, and records what the operation proved. Only Plan
// returns a hash.
func (run *typedPreApplyRun) runOperation(ctx context.Context, operation string) (string, error) {
	request, err := run.operationRequest(ctx, operation)
	if err != nil {
		return "", err
	}
	var dispatched *agentpb.StackKitCommand
	result, commandID, err := dispatchTypedStackKitOperation(ctx, run.sender, run.commandScope, request, run.release, func(command *agentpb.StackKitCommand) {
		dispatched = command
	})
	switch operation {
	case StackKitLifecycleInit:
		result, commandID, err = run.recoverRefusedInit(ctx, request, result, commandID, err)
	case StackKitLifecycleAddressBind:
		if err != nil && (len(request.legacyBoundSettlementCandidates) > 0 || len(request.AdvancedTrustBundle) > 0) {
			result, commandID, err = addressBindOverLegacyRefusedBoundSpec(ctx, run.sender, run.jobID, request, run.release, run.admitTrust, result, commandID, err)
		}
	}
	if err != nil {
		if operation == StackKitLifecycleInit {
			run.admitRefusedHomeRelease(ctx, request, dispatched, result, err)
		}
		return "", err
	}
	switch operation {
	case StackKitLifecycleInit:
		return "", run.commitCanonicalSpec(ctx, request, result)
	case StackKitLifecycleAdvancedTrustImport:
		if admitErr := admitTypedAdvancedTrustImport(ctx, run.admitTrust, dispatched, result); admitErr != nil {
			return "", &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: admitErr}
		}
	case StackKitLifecyclePlan:
		// The node-local generation is authoritative for the node-local apply.
		// Controller generation includes controller-only inventory inputs and
		// therefore cannot be used as an equality gate for this workspace.
		return typedStackKitPlanHash(result)
	}
	return "", nil
}

// operationRequest derives the normalized request of one operation from the
// base request. Only INIT carries the expected hash.
func (run *typedPreApplyRun) operationRequest(ctx context.Context, operation string) (StackKitLifecycleRequest, error) {
	request := run.base
	request.Operation = operation
	if operation != StackKitLifecycleInit {
		request.ExpectedSpecHash = ""
	} else if request.ExpectedSpecHash != "" || request.privilegedRouteSettlement || len(request.earlierSettlements) > 0 {
		// The node holds a setup already. A first INIT gets no key: the
		// server makes its own.
		var err error
		if request.CandidateSpecJSON, err = withHomeSignInKey(ctx, run.lifecycle, request, request.ExpectedSpecHash); err != nil {
			return StackKitLifecycleRequest{}, err
		}
	}
	if operation != StackKitLifecycleInit && operation != StackKitLifecycleAdvancedTrustImport &&
		operation != StackKitLifecycleAddressBind && request.BoundSpecPath != "" {
		request.SpecPath = request.BoundSpecPath
	}
	return NormalizeStackKitLifecycleRequest(request)
}

// recoverRefusedInit repeats a refused INIT over the setup the node holds, when
// an earlier settlement, a saved setup or a legacy settlement explains it. Any
// other answer passes through unchanged.
func (run *typedPreApplyRun) recoverRefusedInit(ctx context.Context, request StackKitLifecycleRequest, result *agentpb.StackKitResult, commandID string, err error) (*agentpb.StackKitResult, string, error) {
	if err == nil {
		return result, commandID, nil
	}
	var refused *typedStackKitOperationError
	if errors.As(err, &refused) && refused.CompareAndSwapConflict() {
		if len(request.earlierSettlements) > 0 {
			return initOverEarlierSettlement(ctx, run.lifecycle, run.sender, run.jobID, request, run.release, err)
		}
		result, commandID, err = initOverSavedSetup(ctx, run.lifecycle, run.sender, run.jobID, request, run.release, result, commandID, err)
		if err != nil && len(request.legacyInitSettlementCandidates) > 0 {
			return initOverLegacyRefusedIntent(ctx, run.sender, run.jobID, request, run.release, run.admitTrust, result, commandID, err)
		}
		return result, commandID, err
	}
	if isLegacySettlementOnlyRefusal(result) && (len(request.legacyInitSettlementCandidates) > 0 || len(request.AdvancedTrustBundle) > 0) {
		return initOverLegacyRefusedIntent(ctx, run.sender, run.jobID, request, run.release, run.admitTrust, result, commandID, err)
	}
	return result, commandID, err
}

// admitRefusedHomeRelease admits the published release for a home whose stored
// intent the executed one refuses, and marks the failure in err retryable once
// it is admitted.
func (run *typedPreApplyRun) admitRefusedHomeRelease(ctx context.Context, request StackKitLifecycleRequest, dispatched *agentpb.StackKitCommand, result *agentpb.StackKitResult, err error) {
	reason := RefusedStoredIntentReason(agentpb.StackKitOperation_STACKKIT_OPERATION_INIT, result)
	if reason == "" {
		return
	}
	admitted, _ := AdmitRefusedHomeStackKitsRelease(ctx, RefusedHomeStackKitsRequest{
		TenantID: request.TenantID, OwnerID: request.OwnerID, StackID: request.StackID, AgentID: request.AgentID,
		JobID: run.jobID, ExecutedVersion: dispatched.GetRelease().GetVersion(), Published: run.release.Receipt().Version, Reason: reason,
	})
	var refused *typedStackKitOperationError
	if !admitted || !errors.As(err, &refused) {
		return
	}
	if refused.Failure.ReasonCode == "" {
		refused.Failure.ReasonCode = reason
	}
	refused.Failure.Retryable = true
}

// commitCanonicalSpec stores the setup the node committed at INIT.
func (run *typedPreApplyRun) commitCanonicalSpec(ctx context.Context, request StackKitLifecycleRequest, result *agentpb.StackKitResult) error {
	if run.lifecycle.CommitSpecCanonical == nil {
		return nil
	}
	canonical, err := stackkitcommand.CommittedBaselineSpec(result)
	if err != nil {
		return err
	}
	// Bound to the setup the owner chose, not to the copy that
	// carries the home's sign-in key.
	committed := request
	committed.CandidateSpecJSON = run.base.CandidateSpecJSON
	return run.lifecycle.CommitSpecCanonical(ctx, committed, canonical)
}

func admitTypedAdvancedTrustImport(ctx context.Context, admitTrust advancedTrustAdmission, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if _, err := stackkitcommand.ParseAdvancedTrustImportEvidence(command, result); err != nil {
		return err
	}
	if admitTrust == nil {
		return nil
	}
	return admitTrust(ctx, command, result)
}
