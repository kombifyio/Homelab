package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	jobruntime "github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func (h stackLifecycleRouteHandlers) resumeManagedRuntimeServerJob(
	e *httpx.Event,
	stack managedRuntimeStackRef,
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
	externalReplay bool,
) (*ManagedRuntimeExpansionResult, error) {
	if job == nil || job.ID == "" || job.TenantID == "" || job.StackID != stack.ID {
		return nil, writeManagedRuntimeIdempotencyError(e, stack.ID, "", errManagedRuntimeReplayCorrupt)
	}
	if !managedRuntimeJobMatchesIdempotency(job, idempotency) || !managedRuntimeJobMatchesEffectiveIntent(job, idempotency, effective) {
		return nil, writeManagedRuntimeIdempotencyError(e, stack.ID, job.ID, errManagedRuntimeReplayCorrupt)
	}

	switch strings.ToLower(strings.TrimSpace(job.State)) {
	case managedRuntimeJobStateCompleted:
		return managedRuntimeCompletedJobResponse(e, stack.ID, job.ID, job, idempotency, effective, true)
	case monthlyRuntimeEnrollmentStatusFailed:
		return nil, writeManagedRuntimeTerminalFailure(e, stack.ID, job, idempotency, effective)
	case monthlyRuntimeEnrollmentStatusPending:
		return h.claimPendingManagedRuntimeServerJob(e, stack, job, idempotency, effective, externalReplay)
	case "running":
		// A running replay is the expected crash-resume path. NativeAdmission
		// serializes and resolves this exact deterministic operation identity.
		return h.admitAndFinalizeManagedRuntimeServerJob(e, stack, job, idempotency, effective, externalReplay)
	default:
		return nil, writeManagedRuntimeIdempotencyError(e, stack.ID, job.ID, errManagedRuntimeReplayCorrupt)
	}
}

func writeManagedRuntimeTerminalFailure(
	e *httpx.Event,
	stackID string,
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
) error {
	if denial, ok := managedRuntimeCapacityDenialFromJob(job, idempotency, effective); ok {
		return writeManagedRuntimeCapacityDenial(e, stackID, job.ID, denial)
	}
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		"Managed runtime request reached a terminal failure", map[string]any{
			managedRuntimeDetailsReasonCodeKey: "managed_runtime_request_failed",
			managedRuntimeDetailsJobIDKey:      job.ID,
			managedRuntimeDetailsRetryableKey:  false,
			preCheckStackIDField:               stackID,
		})
}

// claimPendingManagedRuntimeServerJob starts a pending job and runs its first
// native admission. Pending proves that no native admission was attempted yet.
// Re-evaluate mutable product authorization before claiming it; completed and
// running jobs deliberately bypass this gate because they may already own
// provider custody and can only be reconciled under the same operation identity.
func (h stackLifecycleRouteHandlers) claimPendingManagedRuntimeServerJob(
	e *httpx.Event,
	stack managedRuntimeStackRef,
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
	externalReplay bool,
) (*ManagedRuntimeExpansionResult, error) {
	if !stackUsesManagedRuntime(stack) {
		return nil, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This stack is not configured for kombify Cloud managed runtimes", map[string]any{
				preCheckStackIDField: stack.ID,
			})
	}
	if decision := h.evaluateManagedRuntimeServerEntitlement(
		e.Request.Context(), effective.OwnerSubjectID,
		managedRuntimeRequestFromEffectiveIntent(effective),
	); decision.Denied {
		return nil, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, decision.Message, decision.Details())
	}
	if h.managedLeases == nil {
		return nil, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Native managed runtime admission is not configured", map[string]any{
				managedRuntimeDetailsReasonCodeKey: "native_admission_unavailable",
				managedRuntimeDetailsJobIDKey:      job.ID,
				managedRuntimeDetailsRetryableKey:  true,
			})
	}
	if handled, err := h.preflightManagedRuntimeServer(e, effective, job.ID, job.ID); handled || err != nil {
		return nil, err
	}
	started, startErr := h.jobs.StartJob(e.Request.Context(), job.TenantID, job.ID, time.Now().UTC())
	if startErr == nil {
		return h.admitAndFinalizeManagedRuntimeServerJob(e, stack, started, idempotency, effective, externalReplay)
	}
	if errors.Is(startErr, controlplane.ErrStackExecutionBusy) {
		return nil, writeManagedRuntimeServerClaimError(e, stack.ID, job.ID, startErr)
	}
	current, reloadErr := h.jobs.GetJob(e.Request.Context(), job.TenantID, job.ID)
	if reloadErr == nil && current != nil && current.State != monthlyRuntimeEnrollmentStatusPending {
		return h.resumeManagedRuntimeServerJob(e, stack, current, idempotency, effective, true)
	}
	return nil, writeManagedRuntimeServerClaimError(e, stack.ID, job.ID, startErr)
}

func (h stackLifecycleRouteHandlers) admitAndFinalizeManagedRuntimeServerJob(
	e *httpx.Event,
	stack managedRuntimeStackRef,
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
	externalReplay bool,
) (*ManagedRuntimeExpansionResult, error) {
	admissionResult, admissionErr := h.admitManagedRuntimeServer(e, stack, effective, job)
	if admissionResult == nil || admissionErr != nil {
		return nil, admissionErr
	}

	return h.finalizeManagedRuntimeServerJob(e, stack, job, idempotency, effective, admissionResult, externalReplay)
}

func (h stackLifecycleRouteHandlers) admitManagedRuntimeServer(
	e *httpx.Event,
	stack managedRuntimeStackRef,
	effective managedRuntimeEffectiveIntent,
	job *controlplane.Job,
) (*jobruntime.ManagedLeaseResult, error) {
	if h.managedLeases == nil {
		return nil, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Native managed runtime admission is not configured", map[string]any{
				managedRuntimeDetailsReasonCodeKey: "native_admission_unavailable",
				managedRuntimeDetailsJobIDKey:      job.ID,
				managedRuntimeDetailsRetryableKey:  true,
			})
	}
	result, err := h.managedLeases.CreateOrBindLease(e.Request.Context(), managedRuntimeLeaseRequest(effective, job.ID))
	if err != nil {
		return nil, writeManagedRuntimeAdmissionError(e, stack, effective, job, err)
	}
	if result == nil || strings.TrimSpace(result.LeaseID) == "" ||
		strings.TrimSpace(result.RuntimeSlotKey) != effective.RuntimeSlotKey ||
		strings.TrimSpace(result.RuntimeSlotID) == "" ||
		strings.TrimSpace(result.RuntimeServerID) == "" ||
		strings.TrimSpace(result.ResourceGenerationID) == "" ||
		strings.TrimSpace(result.OperationID) == "" ||
		strings.TrimSpace(result.Provider) != effective.ProviderID ||
		result.Phase != jobruntime.RuntimePhaseLeasePending {
		return nil, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Native managed runtime admission returned no durable correlations", map[string]any{
				managedRuntimeDetailsReasonCodeKey: "native_admission_outcome_unconfirmed",
				managedRuntimeDetailsJobIDKey:      job.ID,
				managedRuntimeDetailsRetryableKey:  true,
				"stack_id":                         stack.ID,
			})
	}
	return result, nil
}

func (h stackLifecycleRouteHandlers) finalizeManagedRuntimeServerJob(
	e *httpx.Event,
	stack managedRuntimeStackRef,
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
	admissionResult *jobruntime.ManagedLeaseResult,
	externalReplay bool,
) (*ManagedRuntimeExpansionResult, error) {
	completedResult := cloneLifecycleMap(job.Result)
	for key, value := range managedRuntimePublicJobResult(effective) {
		completedResult[key] = value
	}
	completedResult["lease_id"] = admissionResult.LeaseID
	completedResult["runtime_slot_key"] = admissionResult.RuntimeSlotKey
	completedResult["runtime_slot_id"] = admissionResult.RuntimeSlotID
	completedResult["runtime_server_id"] = admissionResult.RuntimeServerID
	completedResult["resource_generation_id"] = admissionResult.ResourceGenerationID
	completedResult["operation_id"] = admissionResult.OperationID
	completedResult["idempotent_replay"] = admissionResult.IdempotentReplay
	completedResult["provider_id"] = admissionResult.Provider
	completedResult["runtime_phase"] = string(admissionResult.Phase)
	completedResult["desired_state"] = admissionResult.DesiredState
	completedResult["billing_mode"] = admissionResult.BillingMode
	completedResult["enrollment_status"] = monthlyRuntimeEnrollmentStatusPending
	completedResult["managed_runtime_addition"] = true
	completedResult["completion_receipt_hmac_sha256"] = managedRuntimeCompletionReceipt(job, completedResult, idempotency)

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(e.Request.Context()), managedRuntimeJobStoreWriteTimeout)
	defer cancel()
	completed, finishErr := h.jobs.CompleteJob(finishCtx, job.TenantID, job.ID, completedResult, time.Now().UTC())
	if finishErr == nil {
		return managedRuntimeCompletedJobResponse(e, stack.ID, job.ID, completed, idempotency, effective, externalReplay || admissionResult.IdempotentReplay)
	}
	if current, reloadErr := h.jobs.GetJob(e.Request.Context(), job.TenantID, job.ID); reloadErr == nil && current.State == managedRuntimeJobStateCompleted {
		return managedRuntimeCompletedJobResponse(e, stack.ID, job.ID, current, idempotency, effective, true)
	}
	// Native admission is known to be durable but the job completion result is
	// uncertain. Return its exact correlations and require the same key.
	response := managedRuntimeResponseFromAdmission(job.ID, effective, admissionResult, externalReplay || admissionResult.IdempotentReplay)
	response.Warnings = []string{"Native admission was accepted, but job finalization is pending; retry with the same Idempotency-Key"}
	return &response, nil
}

func managedRuntimeCompletedJobResponse(
	e *httpx.Event,
	stackID string,
	jobID string,
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
	replay bool,
) (*ManagedRuntimeExpansionResult, error) {
	response, responseErr := managedRuntimeResponseFromJob(job, replay)
	if responseErr != nil || !managedRuntimeResponseMatchesEffectiveIntent(response, effective) ||
		!managedRuntimeCompletionReceiptValid(job, idempotency) {
		return nil, writeManagedRuntimeIdempotencyError(e, stackID, jobID, responseErr)
	}
	return &response, nil
}

func managedRuntimeRequestFromEffectiveIntent(effective managedRuntimeEffectiveIntent) managedRuntimeServerRequest {
	return managedRuntimeServerRequest{
		recreateProviderPackage: effective.ProviderPackage,
		NodeRole:                effective.NodeRole,
		RuntimeOfferingID:       effective.RuntimeOfferingID,
		ProviderID:              effective.ProviderID,
		ProviderRegion:          effective.ProviderRegion,
		IONOSDatacenter:         effective.ionosDatacenter(),
		StackKit:                effective.StackKit,
		RuntimeSlotKey:          effective.RuntimeSlotKey,
		Services:                append([]string(nil), effective.Services...),
	}
}

func managedRuntimeLeaseRequest(effective managedRuntimeEffectiveIntent, operationKey string) jobruntime.ManagedLeaseRequest {
	metadata := map[string]string{"runtime_offering_id": effective.RuntimeOfferingID, "provider_region": effective.ProviderRegion}
	if effective.ProviderPackage != "" {
		metadata[monthlyruntime.MetadataKeyProviderPackage] = effective.ProviderPackage
	}
	return jobruntime.ManagedLeaseRequest{
		StackID:               effective.StackID,
		StackName:             effective.StackName,
		StackKit:              effective.StackKit,
		TenantID:              effective.TenantID,
		OwnerID:               effective.OwnerSubjectID,
		Provider:              effective.ProviderID,
		OperationKey:          strings.TrimSpace(operationKey),
		RuntimeSlotKey:        effective.RuntimeSlotKey,
		RuntimeSlotGeneration: effective.RuntimeSlotGeneration,
		NodeRole:              effective.NodeRole,
		Services:              append([]string(nil), effective.Services...),
		Metadata:              metadata,
	}
}
