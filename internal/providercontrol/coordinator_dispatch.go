package providercontrol

import (
	"context"
	"fmt"
	"time"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

func (c *Coordinator) advanceClaimed(ctx context.Context, record OperationRecord) (OperationRecord, bool, error) {
	access, accessErr := classifyExecutionClaimAccess(record.Command.Operation, record.Head.Phase)
	if accessErr != nil {
		return OperationRecord{}, false, accessErr
	}
	adapter, err := c.registry.resolveAdapter(record.Command.AdapterID)
	if err != nil {
		return OperationRecord{}, false, err
	}
	if record.ProvisionDispatch != record.ExecutionProfile.ProvisionDispatchMode {
		return OperationRecord{}, false, fmt.Errorf("%w: operation and execution-profile dispatch pins differ", ErrLedgerConflict)
	}
	if err := adapter.validateProvisionContinuationPin(
		record.Command.Operation, record.ProvisionDispatch, record.ExecutionProfile.AdapterManifestHash,
		record.Head.Phase,
	); err != nil {
		return OperationRecord{}, false, err
	}

	if adapter.crashReadOnly != nil || adapter.crashMutation != nil {
		return c.advanceCrashRecoverable(ctx, record, access, adapter)
	}
	if adapter.atMostOnce == nil {
		return OperationRecord{}, false, ErrAdapterNotRegistered
	}

	switch record.Command.Operation {
	case providerexecutor.OperationProvision:
		return c.advanceAtMostOnceProvision(ctx, record, access, adapter.atMostOnce)
	case providerexecutor.OperationPlan, providerexecutor.OperationObserve:
		return c.advanceWithClaim(ctx, record, access, nil,
			func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
				return adapter.atMostOnce.ObserveReadOnly(executionCtx, invocation)
			}, nil, nil)
	case providerexecutor.OperationDecommission:
		switch record.Head.Phase {
		case providerexecutor.PhaseAccepted:
			return c.advanceWithClaim(ctx, record, access, nil,
				func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
					return adapter.atMostOnce.DecommissionExactHandles(executionCtx, invocation)
				}, nil, nil)
		case providerexecutor.PhaseDeleteAccepted, providerexecutor.PhaseAbsencePending:
			return c.advanceWithClaim(ctx, record, access, nil,
				func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
					return adapter.atMostOnce.PollDecommissionAbsence(executionCtx, invocation)
				}, validateDecommissionPollIdentity, nil)
		default:
			return OperationRecord{}, false, fmt.Errorf("%w: unsupported decommission head %q", ErrAdapterSafety, record.Head.Phase)
		}
	case providerexecutor.OperationReconcile:
		return c.advanceExactHandleReconcile(ctx, record, access, adapter.reconcile)
	default:
		return OperationRecord{}, false, fmt.Errorf("%w: operation %q is not admitted for an at-most-once provision adapter", ErrAdapterSafety, record.Command.Operation)
	}
}

func (c *Coordinator) advanceAtMostOnceProvision(
	ctx context.Context,
	record OperationRecord,
	access ExecutionClaimAccess,
	executor AtMostOnceProvisionExecutor,
) (OperationRecord, bool, error) {
	switch record.Head.Phase {
	case providerexecutor.PhaseAccepted:
		invocation, err := newAdapterInvocation(providerexecutor.ExecutionRequest{
			Command: record.Command, Previous: record.Head,
		})
		if err != nil {
			return OperationRecord{}, false, err
		}
		prepared, err := executor.PrepareProvision(ctx, invocation)
		if err != nil {
			return OperationRecord{}, false, fmt.Errorf("providercontrol: prepare provision request: %w", err)
		}
		binding, err := validatePreparedProvisionRequest(
			prepared, invocation, record.ExecutionProfile.AdapterManifestHash,
		)
		if err != nil {
			return OperationRecord{}, false, err
		}
		acquirePrepared := func(
			acquireCtx context.Context,
			command providerexecutor.Command,
			head providerexecutor.Receipt,
			owner string,
			token string,
			ttl time.Duration,
		) (ProvisionDispatchGrant, error) {
			return c.ledger.AcquireProvisionDispatchClaim(
				acquireCtx, command, head, binding, owner, token, ttl,
			)
		}
		return c.advanceWithClaim(ctx, record, access, acquirePrepared,
			func(executionCtx context.Context, _ AdapterInvocation, permit *ExecutePermit) providerexecutor.ExecutionResult {
				return executor.DispatchPreparedProvision(executionCtx, prepared, *permit)
			}, validateAtMostOnceProvisionDispatchResult, &binding)
	case providerexecutor.PhaseResourcesBound:
		return c.advanceWithClaim(ctx, record, access, nil,
			func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
				return executor.PollProvisionPresence(executionCtx, invocation)
			}, validateProvisionPollIdentity, nil)
	default:
		return OperationRecord{}, false, fmt.Errorf(
			"%w: unsupported at-most-once provision head %q", ErrAdapterSafety, record.Head.Phase,
		)
	}
}

// advanceExactHandleReconcile runs the one side-effecting reconcile step under
// the accepted-head claim, then observes convergence read-only. Neither step
// may change the exact target graph the ledger admitted at start.
func (c *Coordinator) advanceExactHandleReconcile(
	ctx context.Context,
	record OperationRecord,
	access ExecutionClaimAccess,
	executor ExactHandleReconcileExecutor,
) (OperationRecord, bool, error) {
	if executor == nil {
		return OperationRecord{}, false, fmt.Errorf(
			"%w: operation %q is not admitted for an at-most-once provision adapter", ErrAdapterSafety, record.Command.Operation,
		)
	}
	switch record.Head.Phase {
	case providerexecutor.PhaseAccepted:
		return c.advanceWithClaim(ctx, record, access, nil,
			func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
				return executor.ReconcileExactHandles(executionCtx, invocation)
			}, validateReconcileDispatchResult, nil)
	case providerexecutor.PhaseResourcesBound:
		return c.advanceWithClaim(ctx, record, access, nil,
			func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
				return executor.PollReconcileConvergence(executionCtx, invocation)
			}, validateReconcilePollIdentity, nil)
	default:
		return OperationRecord{}, false, fmt.Errorf("%w: unsupported reconcile head %q", ErrAdapterSafety, record.Head.Phase)
	}
}

func (c *Coordinator) advanceCrashRecoverable(
	ctx context.Context,
	record OperationRecord,
	access ExecutionClaimAccess,
	adapter registeredAdapter,
) (OperationRecord, bool, error) {
	switch access {
	case ExecutionClaimReadOnly:
		return c.advanceCrashRecoverableReadOnly(ctx, record, adapter.crashReadOnly)
	case ExecutionClaimSideEffecting:
		return c.advanceCrashRecoverableMutation(ctx, record, adapter.crashMutation)
	default:
		return OperationRecord{}, false, fmt.Errorf(
			"%w: unsupported crash-recoverable claim access %q", ErrAdapterSafety, access,
		)
	}
}

func (c *Coordinator) advanceCrashRecoverableReadOnly(
	ctx context.Context,
	record OperationRecord,
	executor CrashRecoverableReadOnlyExecutor,
) (OperationRecord, bool, error) {
	if executor == nil {
		return OperationRecord{}, false, ErrAdapterNotRegistered
	}
	return c.advanceWithClaim(ctx, record, ExecutionClaimReadOnly, nil,
		func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
			return executor.ExecuteCrashRecoverableReadOnly(executionCtx, invocation)
		}, nil, nil)
}

func (c *Coordinator) advanceCrashRecoverableMutation(
	ctx context.Context,
	record OperationRecord,
	executor CrashRecoverableMutationExecutor,
) (OperationRecord, bool, error) {
	if executor == nil {
		return OperationRecord{}, false, ErrAdapterNotRegistered
	}
	return c.advanceWithClaim(ctx, record, ExecutionClaimSideEffecting, nil,
		func(executionCtx context.Context, invocation AdapterInvocation, _ *ExecutePermit) providerexecutor.ExecutionResult {
			return executor.ExecuteCrashRecoverableMutation(executionCtx, invocation)
		}, nil, nil)
}
