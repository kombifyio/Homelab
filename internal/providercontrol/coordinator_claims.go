package providercontrol

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

type provisionDispatchClaimAcquirer func(
	context.Context,
	providerexecutor.Command,
	providerexecutor.Receipt,
	string,
	string,
	time.Duration,
) (ProvisionDispatchGrant, error)

type claimedAdapterCall func(context.Context, AdapterInvocation, *ExecutePermit) providerexecutor.ExecutionResult

type adapterResultValidator func(providerexecutor.Receipt, providerexecutor.ExecutionResult) error

func (c *Coordinator) advanceWithClaim(
	ctx context.Context,
	record OperationRecord,
	access ExecutionClaimAccess,
	dispatchAcquire provisionDispatchClaimAcquirer,
	execute claimedAdapterCall,
	validateResult adapterResultValidator,
	preparedBinding *PreparedProvisionBinding,
) (OperationRecord, bool, error) {
	token, err := executionClaimToken()
	if err != nil {
		return OperationRecord{}, false, err
	}
	request := providerexecutor.ExecutionRequest{Command: record.Command, Previous: record.Head}
	invocation, err := newAdapterInvocation(request)
	if err != nil {
		return OperationRecord{}, false, err
	}
	invocation.CreateRegion = record.CreateRegion
	acquisition := c.acquireAdapterExecutionClaim(
		ctx, record, access, dispatchAcquire, preparedBinding, token,
	)
	if acquisition.done {
		return acquisition.record, false, acquisition.err
	}
	claim, permit := acquisition.claim, acquisition.permit

	executionCtx, heartbeat := startClaimHeartbeat(ctx, c.ledger, claim, c.claimTTL)
	consumed := false
	defer func() {
		latest, _ := heartbeat.stop()
		if consumed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.ledger.ReleaseExecutionClaim(cleanupCtx, latest)
	}()
	result := execute(executionCtx, invocation, permit)
	if _, lost := heartbeat.snapshot(); lost {
		return OperationRecord{}, false, ErrExecutionClaimLost
	}
	if custodyErr := validateAdapterResultCustody(request.Command, result); custodyErr != nil {
		logAdapterExecution(record.Command, record.Head, result, "rejected_custody", custodyErr)
		return OperationRecord{}, false, custodyErr
	}
	if validateResult != nil {
		if validationErr := validateResult(record.Head, result); validationErr != nil {
			logAdapterExecution(record.Command, record.Head, result, "rejected_identity", validationErr)
			return OperationRecord{}, false, validationErr
		}
	}
	next, err := providerexecutor.AssembleReceipt(
		executionCtx,
		request,
		result, c.now(), c.verifier,
	)
	if err != nil {
		logAdapterExecution(record.Command, record.Head, result, "receipt_assembly_failed", err)
		return OperationRecord{}, false, err
	}
	if isNoProgressPendingReceipt(record.Head, next) {
		// Preserve the head. Crash-recoverable adapters may recover by their
		// invocation key; an AMO dispatch remains guarded and becomes manual.
		//
		// This branch is the silent-stall signature: the claim is taken and
		// released, no receipt is written, and no error is returned, so the
		// caller retries forever. It must always announce itself.
		logAdapterExecution(record.Command, record.Head, result, "no_progress", nil)
		if dispatchAcquire != nil {
			record.AutomationState = OperationAutomationManualReconcileRequired
			record.AutomationReasonCode = providerexecutor.ReasonCodeProviderPartialCreate
		}
		return record, false, nil
	}
	logAdapterExecution(record.Command, record.Head, result, "advanced", nil)
	_, lost, err := heartbeat.finalize(func(current ExecutionClaim) error {
		return c.ledger.AppendClaimedReceipt(ctx, record.Command, record.Head, next, current)
	})
	if lost {
		return OperationRecord{}, false, ErrExecutionClaimLost
	}
	if err != nil {
		return OperationRecord{}, false, err
	}
	consumed = true
	if shouldObserveTerminalProvisionFailure(record.Command, record.Head, next) {
		c.terminalFailureObserver(record, next)
	}
	return OperationRecord{
		ExecutionAuthority:      record.ExecutionAuthority,
		ExecutionProfile:        record.ExecutionProfile,
		ProvisionDispatch:       record.ProvisionDispatch,
		AutomationState:         deriveOperationAutomationState(OperationRecord{Command: record.Command, Head: next, ProvisionDispatch: record.ProvisionDispatch}, false),
		AutomationReasonCode:    "",
		RuntimeServerGeneration: record.RuntimeServerGeneration,
		Command:                 record.Command,
		Head:                    next,
		CreateRegion:            record.CreateRegion,
	}, true, nil
}

type adapterExecutionClaimAcquisition struct {
	claim  ExecutionClaim
	permit *ExecutePermit
	record OperationRecord
	done   bool
	err    error
}

func (c *Coordinator) acquireAdapterExecutionClaim(
	ctx context.Context,
	record OperationRecord,
	access ExecutionClaimAccess,
	dispatchAcquire provisionDispatchClaimAcquirer,
	preparedBinding *PreparedProvisionBinding,
	token string,
) adapterExecutionClaimAcquisition {
	if dispatchAcquire == nil {
		claim, err := c.ledger.AcquireExecutionClaim(
			ctx, record.Command, record.Head, access, c.claimOwner, token, c.claimTTL,
		)
		if err == nil {
			return adapterExecutionClaimAcquisition{claim: claim}
		}
		replay, _, replayErr := c.reconcileExecutionClaimAcquisitionError(ctx, record, err)
		return adapterExecutionClaimAcquisition{record: replay, done: true, err: replayErr}
	}
	if access != ExecutionClaimSideEffecting || preparedBinding == nil {
		return adapterExecutionClaimAcquisition{done: true, err: ErrDispatchPermitNeeded}
	}
	grant, err := dispatchAcquire(ctx, record.Command, record.Head, c.claimOwner, token, c.claimTTL)
	if err != nil {
		return adapterExecutionClaimAcquisition{done: true, err: err}
	}
	if !validExecutePermit(grant.Permit, grant.Claim, *preparedBinding) {
		return adapterExecutionClaimAcquisition{done: true, err: ErrDispatchPermitNeeded}
	}
	return adapterExecutionClaimAcquisition{claim: grant.Claim, permit: &grant.Permit}
}

func (c *Coordinator) reconcileExecutionClaimAcquisitionError(
	ctx context.Context,
	record OperationRecord,
	claimErr error,
) (OperationRecord, bool, error) {
	if !errors.Is(claimErr, ErrExecutionClaimHeld) && !errors.Is(claimErr, ErrLedgerConflict) {
		return OperationRecord{}, false, claimErr
	}
	latest, err := c.ledger.LoadOperation(ctx, record.Command.TenantID, record.Command.OperationID)
	if err != nil {
		return OperationRecord{}, false, claimErr
	}
	// The adapter never ran, so no result exists to describe. This still has to
	// speak: contention that never clears is the same forever-retry from the
	// caller's side as a no-progress result.
	logAdapterExecution(
		record.Command, record.Head,
		providerexecutor.ExecutionResult{Status: latest.Head.Status, Phase: latest.Head.Phase},
		"claim_contended", claimErr,
	)
	return latest, false, nil
}
