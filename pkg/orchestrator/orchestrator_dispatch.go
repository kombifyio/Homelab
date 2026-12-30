package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

func (o *Orchestrator) findStackForJob(ctx context.Context, stackID string, opts ProvisionStackOptions) (*orchestratorStack, error) {
	stack, err := o.findControlPlaneStackForJob(ctx, stackID, opts)
	if err != nil {
		return nil, err
	}
	if stack.tenantID != strings.TrimSpace(opts.TenantID) || stack.ownerID != strings.TrimSpace(opts.OwnerID) {
		return nil, controlplane.ErrNotFound
	}
	return stack, nil
}

func (o *Orchestrator) findControlPlaneStackForJob(ctx context.Context, stackID string, opts ProvisionStackOptions) (*orchestratorStack, error) {
	tenantID := strings.TrimSpace(opts.TenantID)
	stackStore := o.effectiveStackStore()
	if tenantID == "" || stackStore == nil {
		return nil, fmt.Errorf("stack not found")
	}
	stack, err := stackStore.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return nil, fmt.Errorf("stack not found: %w", err)
	}
	return controlPlaneOrchestratorStack(stack, opts), nil
}

func (o *Orchestrator) findArchivedControlPlaneStackForRecovery(ctx context.Context, stackID string, opts ProvisionStackOptions) (*orchestratorStack, error) {
	tenantID := strings.TrimSpace(opts.TenantID)
	reader, ok := o.effectiveStackStore().(controlplane.ArchivedStackReceiptReader)
	if tenantID == "" || !ok {
		return nil, fmt.Errorf("stack recovery receipt not found")
	}
	stack, err := reader.GetStackIncludingDeleted(ctx, tenantID, stackID)
	if err != nil {
		return nil, fmt.Errorf("stack recovery receipt not found: %w", err)
	}
	return controlPlaneOrchestratorStack(stack, opts), nil
}

func controlPlaneOrchestratorStack(stack *controlplane.Stack, opts ProvisionStackOptions) *orchestratorStack {
	return &orchestratorStack{
		id:                 stack.ID,
		stackKitInstanceID: stack.StackKitInstanceID,
		name:               firstNonEmptyString(opts.StackName, stack.Name),
		status:             stack.Status,
		driftStatus:        stack.DriftStatus,
		ownerID:            stack.OwnerSubjectID,
		tenantID:           stack.TenantID,
		config:             stack.Config,
		runtimeSummary:     stack.RuntimeSummary,
	}
}

func (o *Orchestrator) createJobRecordForStack(
	ctx context.Context,
	stack *orchestratorStack,
	jobID, jobType, currentStep string,
	payload, result map[string]any,
) (string, error) {
	if o.jobStore == nil || stack == nil || strings.TrimSpace(stack.tenantID) == "" {
		return "", fmt.Errorf("durable job store is required")
	}
	if strings.TrimSpace(jobID) == "" {
		jobID = jobs.NewID()
	}
	if _, err := o.jobStore.CreateJob(ctx, controlplane.UpsertJobRequest{
		ID:           jobID,
		TenantID:     stack.tenantID,
		StackID:      stack.id,
		Type:         jobType,
		State:        persistentStatePending,
		Progress:     0,
		Step:         currentStep,
		Message:      currentStep,
		Result:       result,
		Payload:      redactedJobPayloadForRecovery(payload),
		ScheduledFor: time.Now().UTC(),
	}); err != nil {
		return "", fmt.Errorf("failed to create control-plane job record: %w", err)
	}
	return jobID, nil
}

// persistDeployDispatchReceipt makes an exact-target dispatch durable before
// the process-local queue can execute it.
func (o *Orchestrator) persistDeployDispatchReceipt(ctx context.Context, stack *orchestratorStack, jobID string, payload, result map[string]any, opts ProvisionStackOptions) error {
	if len(result) == 0 {
		return nil
	}
	dispatchName, unavailable := deployDispatchAuthority(opts)
	if !deployDispatchReceiptReady(o, stack, jobID) {
		return fmt.Errorf("%w: durable job store is required for %s dispatch receipts", unavailable, dispatchName)
	}
	request := controlplane.UpsertJobRequest{
		ID:           jobID,
		TenantID:     stack.tenantID,
		StackID:      stack.id,
		Type:         persistentJobTypeDeploy,
		State:        persistentStatePending,
		Progress:     0,
		Step:         "Queued for deployment",
		Message:      "Queued for deployment",
		Result:       result,
		Payload:      redactedJobPayloadForRecovery(payload),
		ScheduledFor: time.Now().UTC(),
	}
	if isDeterministicExactRecovery(opts) {
		return o.persistDeterministicDispatchReceipt(ctx, stack, request, result, opts, unavailable, dispatchName)
	}
	if _, err := o.jobStore.UpsertJob(ctx, request); err != nil {
		return fmt.Errorf("%w: persist %s dispatch receipt: %v", unavailable, dispatchName, err)
	}
	return nil
}

func deployDispatchAuthority(opts ProvisionStackOptions) (string, error) {
	if isEnrollmentResume(opts) {
		return "enrollment resume", ErrEnrollmentResumeUnavailable
	}
	if isRolloutRetry(opts) {
		return "exact rollout retry", ErrRolloutRetryUnavailable
	}
	return "routing", stackrouting.ErrUnavailable
}

func deployDispatchReceiptReady(o *Orchestrator, stack *orchestratorStack, jobID string) bool {
	return o != nil && o.jobStore != nil && stack != nil && strings.TrimSpace(stack.tenantID) != "" && strings.TrimSpace(jobID) != ""
}

func (o *Orchestrator) persistDeterministicDispatchReceipt(
	ctx context.Context,
	stack *orchestratorStack,
	request controlplane.UpsertJobRequest,
	result map[string]any,
	opts ProvisionStackOptions,
	unavailable error,
	dispatchName string,
) error {
	if _, createErr := o.jobStore.CreateJob(ctx, request); createErr == nil {
		return nil
	} else if !errors.Is(createErr, controlplane.ErrConflict) {
		return fmt.Errorf("%w: persist %s dispatch receipt: %w", unavailable, dispatchName, createErr)
	}
	existing, getErr := o.jobStore.GetJob(ctx, stack.tenantID, request.ID)
	if getErr != nil {
		return fmt.Errorf("%w: load existing %s dispatch: %v", unavailable, dispatchName, getErr)
	}
	exact, exactErr := exactRecoveryDispatchReceipt(existing.Result, result, opts)
	if exactErr != nil || !exact || existing.StackID != stack.id ||
		strings.ToLower(strings.TrimSpace(existing.Type)) != string(jobs.JobTypeDeploy) {
		return fmt.Errorf("%w: deterministic %s job ID belongs to another dispatch", stackrouting.ErrIdempotencyConflict, dispatchName)
	}
	if canonicalEnrollmentJobState(existing.State) != persistentStatePending {
		return fmt.Errorf("%w: deterministic %s job is already %s", unavailable, dispatchName, existing.State)
	}
	return nil
}

func (o *Orchestrator) updateStackStatusForJob(ctx context.Context, stack *orchestratorStack, status string) {
	if err := o.persistStackStatusForJob(ctx, stack, status); err != nil {
		o.log.Error("failed_to_update_stack_status", "stack_id", stack.id, "error", err)
	}
}

func (o *Orchestrator) persistStackStatusForJob(ctx context.Context, stack *orchestratorStack, status string) error {
	if stack == nil || status == "" {
		return nil
	}
	store := o.effectiveStackStore()
	if store == nil || strings.TrimSpace(stack.tenantID) == "" {
		return fmt.Errorf("canonical stack store is required")
	}
	if _, err := store.UpdateStackRuntime(ctx, stack.tenantID, stack.id, controlplane.RuntimeUpdate{
		Status: status,
	}); err != nil {
		return fmt.Errorf("persist control-plane stack status: %w", err)
	}
	stack.status = status
	return nil
}

// payloadStrings reads a string list from a job payload, nil when absent.
func payloadStrings(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}
