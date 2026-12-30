package providercontrol

import (
	"context"
	"fmt"
	"reflect"

	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// Structured log field names shared by the provider-adapter execution record.
const (
	logFieldOperation   = "operation"
	logFieldOperationID = "operation_id"
	logFieldTenantID    = "tenant_id"
	logFieldLeaseID     = "lease_id"
)

// logAdapterExecution records every provider-adapter execution at the one
// boundary all of them cross. Without it a stalled operation is indivisible
// from an idle one: the adapters log only their own failures, so a result that
// is rejected, or accepted but carries no progress, leaves no trace anywhere.
//
// Diagnosed in production on 2026-07-26: two decommissions took a
// side-effecting claim every ~15s for hours and released it again without a
// receipt, and no query over any adapter, provider, or operation term returned
// a single line.
func logAdapterExecution(
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	result providerexecutor.ExecutionResult,
	outcome string,
	detail error,
) {
	logger.Get().Info(
		"provider_adapter_execution",
		adapterExecutionAttrs(command, head, result, outcome, detail)...,
	)
}

const terminalFailureObservationEvent = "provider_operation_terminal_failure"

type TerminalFailureObserver func(record OperationRecord, next providerexecutor.Receipt)

func logTerminalFailureObservation(command providerexecutor.Command, previous, next providerexecutor.Receipt) {
	logger.Get().Info(
		terminalFailureObservationEvent,
		terminalFailureObservationAttrs(command, previous, next)...,
	)
}

func terminalFailureObservationAttrs(command providerexecutor.Command, previous, next providerexecutor.Receipt) []any {
	reasonCode := ""
	retryable := false
	if next.Reason != nil {
		reasonCode = next.Reason.Code
		retryable = next.Reason.Retryable
	}
	return []any{
		logFieldOperation, string(command.Operation),
		logFieldOperationID, command.OperationID,
		logFieldLeaseID, command.LeaseID,
		"provider_id", command.ProviderID,
		"resource_generation_id", command.ResourceGenerationID,
		"correlation_id", command.OperationID,
		"phase", string(next.Phase),
		"previous_phase", string(previous.Phase),
		"reason_code", reasonCode,
		"retryable", retryable,
		"receipt_sequence", next.Sequence,
	}
}

func shouldObserveTerminalProvisionFailure(command providerexecutor.Command, previous, next providerexecutor.Receipt) bool {
	return command.Operation == providerexecutor.OperationProvision &&
		!isTerminal(previous) &&
		next.Status == providerexecutor.StatusFailed &&
		isTerminal(next)
}

// adapterExecutionAttrs is separated from emission so the exact field set is
// assertable without capturing process stdout.
func adapterExecutionAttrs(
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	result providerexecutor.ExecutionResult,
	outcome string,
	detail error,
) []any {
	reasonCode := ""
	retryable := false
	if result.Reason != nil {
		reasonCode = result.Reason.Code
		retryable = result.Reason.Retryable
	}
	message := ""
	if detail != nil {
		message = detail.Error()
	}
	return []any{
		logFieldOperation, string(command.Operation),
		logFieldOperationID, command.OperationID,
		logFieldTenantID, command.TenantID,
		logFieldLeaseID, command.LeaseID,
		"phase_before", string(head.Phase),
		"phase_after", string(result.Phase),
		"result_status", string(result.Status),
		"reason_code", reasonCode,
		"retryable", retryable,
		"resources", len(result.Resources),
		"outcome", outcome,
		"detail", message,
	}
}

func validateOperationRecord(ctx context.Context, record OperationRecord, verifier providerexecutor.EvidenceVerifier) error {
	if err := requireExecutionAuthority(record, ExecutionAuthorityHomelabProviderControl); err != nil {
		return err
	}
	if err := record.Command.Validate(); err != nil {
		return err
	}
	if err := validateProvisionDispatchMode(record.Command.Operation, record.ProvisionDispatch); err != nil {
		return err
	}
	if err := validateExecutionProfileSnapshot(record.ExecutionProfile, record.Command); err != nil {
		return err
	}
	if record.ProvisionDispatch != record.ExecutionProfile.ProvisionDispatchMode {
		return fmt.Errorf("%w: operation and execution-profile dispatch pins differ", ErrLedgerConflict)
	}
	if err := record.Head.ValidateFor(ctx, record.Command, verifier); err != nil {
		return fmt.Errorf("providercontrol: invalid ledger head: %w", err)
	}
	return nil
}

func isNoProgressPendingReceipt(previous, next providerexecutor.Receipt) bool {
	return previous.Status == providerexecutor.StatusPending &&
		next.Status == providerexecutor.StatusPending &&
		previous.Phase == next.Phase &&
		reflect.DeepEqual(previous.Resources, next.Resources)
}

func validateAdapterResultCustody(command providerexecutor.Command, result providerexecutor.ExecutionResult) error {
	if result.Status == providerexecutor.StatusDenied || result.Phase == providerexecutor.PhaseDenied {
		return fmt.Errorf("%w: adapter denial is not an execution result", ErrInvalidRequest)
	}
	if result.Status != providerexecutor.StatusFailed || len(result.Resources) == 0 {
		return nil
	}
	if command.Operation == providerexecutor.OperationProvision && (result.Reason == nil ||
		(result.Reason.Code != providerexecutor.ReasonCodeProviderPartialCreate &&
			result.Reason.Code != providerexecutor.ReasonCodeProviderCleanupRequired)) {
		return fmt.Errorf("%w: failed result with provider handles requires partial-create or cleanup-required reason", ErrCleanupCustody)
	}
	for _, resource := range result.Resources {
		if resource.Cleanup != providerexecutor.CleanupRequired &&
			resource.Cleanup != providerexecutor.CleanupPending &&
			resource.Cleanup != providerexecutor.CleanupBlocked {
			return fmt.Errorf("%w: failed provider resource %q is not retained for cleanup", ErrCleanupCustody, resource.BindingID)
		}
	}
	return nil
}

func isTerminal(receipt providerexecutor.Receipt) bool {
	return receipt.Status == providerexecutor.StatusSucceeded ||
		receipt.Status == providerexecutor.StatusFailed ||
		receipt.Status == providerexecutor.StatusDenied ||
		receipt.Phase == providerexecutor.PhaseAbsent ||
		receipt.Phase == providerexecutor.PhasePresent ||
		receipt.Phase == providerexecutor.PhasePlanned
}
