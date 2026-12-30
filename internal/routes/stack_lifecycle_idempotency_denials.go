package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func managedRuntimeCapacityPolicyDenial(cause error, effective managedRuntimeEffectiveIntent) *monthlyruntime.CapacityPolicyDenialError {
	var denial *monthlyruntime.CapacityPolicyDenialError
	if !errors.As(cause, &denial) || denial == nil ||
		denial.TenantID != effective.TenantID || denial.OwnerSubjectID != effective.OwnerSubjectID ||
		denial.ProviderID != effective.ProviderID {
		return nil
	}
	return denial
}

func writeManagedRuntimeAdmissionError(
	e *httpx.Event,
	stack managedRuntimeStackRef,
	effective managedRuntimeEffectiveIntent,
	job *controlplane.Job,
	admissionErr error,
) error {
	if refusal := tenantguard.ExecutionRefusal(admissionErr); refusal != nil {
		return refusal
	}
	if denial := managedRuntimeCapacityPolicyDenial(admissionErr, effective); denial != nil {
		details := denial.Details()
		details["stack_id"] = effective.StackID
		details[managedRuntimeDetailsJobIDKey] = job.ID
		details["job_state"] = "running"
		details["retry_scope"] = "exact_same_idempotency_key"
		details["attempt_outcome"] = "rejected_before_native_write"
		if guidance, ok := details["user_guidance"].(map[string]any); ok {
			guidance["body"] = fmt.Sprint(guidance["body"]) + " This attempt returned before its own native write. The existing running job remains the only reconciliation identity; retry only with the same Idempotency-Key."
		}
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, denial.Error(), details)
	}
	var capacityErr *providercontrol.ManagedRuntimeCapacityExceededError
	if errors.As(admissionErr, &capacityErr) {
		return writeManagedRuntimeAdmissionCapacityRecheckDenial(e, effective, job, capacityErr)
	}
	var abuseErr *providercontrol.ManagedRuntimeAbuseGuardrailError
	if errors.As(admissionErr, &abuseErr) && abuseErr != nil &&
		strings.TrimSpace(abuseErr.TenantID) == effective.TenantID &&
		strings.TrimSpace(abuseErr.OwnerSubjectID) == effective.OwnerSubjectID {
		details := abuseErr.PublicDetails()
		details["stack_id"] = effective.StackID
		details[managedRuntimeDetailsJobIDKey] = job.ID
		details["job_state"] = "running"
		details["retry_scope"] = "exact_same_idempotency_key"
		details["attempt_outcome"] = "rejected_before_native_write"
		return writeManagedRuntimeAbuseGuardrailDenial(e, abuseErr, details)
	}
	if errors.Is(admissionErr, providercontrol.ErrNativeAdmissionConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Native managed runtime admission conflicts with the persisted operation", map[string]any{
				managedRuntimeDetailsReasonCodeKey: "native_admission_conflict",
				managedRuntimeDetailsJobIDKey:      job.ID,
				managedRuntimeDetailsRetryableKey:  false,
				"stack_id":                         stack.ID,
			})
	}
	if errors.Is(admissionErr, providercontrol.ErrManagedRuntimeCapacityPolicyUnavailable) ||
		errors.Is(admissionErr, monthlyruntime.ErrCapacityPolicyAuthorityUnavailable) {
		return writeManagedRuntimeAdmissionRecheckDenial(
			e, effective, job, "managed_runtime_capacity_policy_unavailable", true,
			"Managed server entitlement could not be verified",
			"The authoritative admission recheck could not verify the current account entitlement and managed-server budget.",
			[]string{"Refresh the account decision, then retry with the same Idempotency-Key.", "Contact kombify support if the account should include managed servers."},
		)
	}
	if errors.Is(admissionErr, providercontrol.ErrMutationActivationBlocked) {
		return writeManagedRuntimeAdmissionRecheckDenial(
			e, effective, job, "provider_control_not_activated", false,
			"Managed provider provisioning is not active",
			"The authoritative admission recheck found that this deployment's certified native provider path is not active.",
			[]string{"Retry with the same Idempotency-Key after native provider control is activated.", "Contact kombify support for activation status."},
		)
	}
	if errors.Is(admissionErr, providercontrol.ErrManagedRuntimeUnclassifiedCustody) {
		return writeManagedRuntimeAdmissionRecheckDenial(
			e, effective, job, "provider_custody_reconciliation_required", false,
			"Existing provider custody must be reconciled first",
			"This stack already has a managed lease or server without a verified runtime-slot binding. Homelab Runtime will not guess ownership or create another provider resource.",
			[]string{"Keep the provider create switch closed for this stack.", "Ask kombify support to reconcile the existing lease/server with immutable provider evidence."},
		)
	}
	var protection providercontrol.CreateProtectionError
	if errors.As(admissionErr, &protection) {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"New VM creation is temporarily protected", map[string]any{
				"reason_code": protection.Protection.ReasonCode, "retryable": protection.Protection.State == "paused",
				"create_protection": protection.Protection, "job_id": job.ID,
			})
	}
	var createBlocked providercontrol.ProviderCreateBlockedError
	if errors.As(admissionErr, &createBlocked) {
		if createBlocked.LocationUnavailable() {
			return writeManagedRuntimeAdmissionRecheckDenial(
				e, effective, job, createBlocked.ReasonCode, true,
				createBlocked.PublicMessage(), managedLocationUnavailableBody, managedLocationUnavailableSteps(),
			)
		}
		return writeManagedRuntimeAdmissionRecheckDenial(
			e, effective, job, createBlocked.ReasonCode, false,
			createBlocked.PublicMessage(),
			"The provider-specific create safety switch is closed. Existing cleanup and reconciliation remain available.",
			[]string{"Retry with the same server slot after provider create is re-enabled.", "Contact kombify support with the job ID and provider."},
		)
	}
	// The handler cannot prove whether the native transaction committed. Keep
	// the running job as the only exact same-key reconciliation identity.
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		"Native managed runtime admission has not been confirmed", map[string]any{
			managedRuntimeDetailsReasonCodeKey: "native_admission_outcome_unconfirmed",
			managedRuntimeDetailsJobIDKey:      job.ID,
			managedRuntimeDetailsRetryableKey:  true,
			"stack_id":                         stack.ID,
		})
}

// writeManagedRuntimeAbuseGuardrailDenial maps a section 6.1 abuse guardrail to
// 429 (daily creation limit), 403 (new-account ramp) or 503 (operator kill
// switch) with a Retry-After header when the end of the denial is known.
func writeManagedRuntimeAbuseGuardrailDenial(e *httpx.Event, denial *providercontrol.ManagedRuntimeAbuseGuardrailError, details map[string]any) error {
	status := denial.StatusCode()
	code := ksapi.ErrCodeForbidden
	switch status {
	case http.StatusTooManyRequests:
		code = ksapi.ErrCodeRateLimited
	case http.StatusServiceUnavailable:
		code = ksapi.ErrCodeUnavailable
	}
	if seconds := denial.RetryAfterSeconds(); seconds > 0 {
		e.Response.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	return httpx.Error(e, status, code, denial.PublicMessage(), details)
}

func writeManagedRuntimeAdmissionCapacityRecheckDenial(
	e *httpx.Event,
	effective managedRuntimeEffectiveIntent,
	job *controlplane.Job,
	capacity *providercontrol.ManagedRuntimeCapacityExceededError,
) error {
	if job == nil || capacity == nil || capacity.Limit <= 0 || capacity.Held < capacity.Limit {
		return writeManagedRuntimeIdempotencyError(e, effective.StackID, "", errManagedRuntimeReplayCorrupt)
	}
	if strings.TrimSpace(capacity.TenantID) != effective.TenantID ||
		strings.TrimSpace(capacity.OwnerSubjectID) != effective.OwnerSubjectID {
		return writeManagedRuntimeIdempotencyError(e, effective.StackID, job.ID, errManagedRuntimeReplayCorrupt)
	}
	details := monthlyruntime.ManagedRuntimeCapacityReservationDenialDetails(
		effective.ProviderID, capacity.Limit, capacity.Held,
	)
	details[managedRuntimeDetailsJobIDKey] = job.ID
	details["stack_id"] = effective.StackID
	details["job_state"] = "running"
	details["retry_scope"] = "exact_same_idempotency_key"
	details["attempt_outcome"] = "rejected_before_native_write"
	if guidance, ok := details["user_guidance"].(map[string]any); ok {
		guidance["body"] = "This admission attempt found that all managed-server slots were reserved and returned before its own native write. The existing running job remains the only reconciliation identity because another concurrent same-key attempt may still be completing."
		steps, _ := guidance["next_steps"].([]string)
		guidance["next_steps"] = append(
			[]string{"Retry this running operation with the same Idempotency-Key; do not create a replacement operation."},
			steps...,
		)
	}
	return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
		"This account already holds the maximum number of managed server slots", details)
}

func managedRuntimeCapacityDenialFromJob(
	job *controlplane.Job,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
) (managedRuntimeCapacityDenial, bool) {
	if job == nil || strings.ToLower(strings.TrimSpace(job.State)) != monthlyRuntimeEnrollmentStatusFailed ||
		strings.TrimSpace(job.ErrorDetails) == "" {
		return managedRuntimeCapacityDenial{}, false
	}
	var denial managedRuntimeCapacityDenial
	if err := json.Unmarshal([]byte(job.ErrorDetails), &denial); err != nil ||
		denial.Version != managedRuntimeCapacityDenialVersion ||
		denial.ReasonCode != monthlyruntime.ReasonMaxServersReached ||
		denial.ProviderID != effective.ProviderID || denial.Limit <= 0 || denial.Held < denial.Limit {
		return managedRuntimeCapacityDenial{}, false
	}
	want := managedRuntimeCapacityDenialReceipt(job, denial, idempotency, effective)
	return denial, managedRuntimeHMACEqual(denial.ReceiptHMAC, want)
}

func managedRuntimeCapacityDenialReceipt(
	job *controlplane.Job,
	denial managedRuntimeCapacityDenial,
	idempotency managedRuntimeIdempotency,
	effective managedRuntimeEffectiveIntent,
) string {
	if job == nil {
		return ""
	}
	effectiveDigest, _ := managedRuntimeEffectiveIntentDigest(effective)
	return managedRuntimeHMACDigest(
		idempotency.completionSealKey[:], managedRuntimeCapacityDenialVersion,
		job.ID, job.TenantID, job.StackID, effectiveDigest, denial.ReasonCode,
		denial.ProviderID, fmt.Sprintf("%d", denial.Limit), fmt.Sprintf("%d", denial.Held),
	)
}

func writeManagedRuntimeCapacityDenial(
	e *httpx.Event,
	stackID, jobID string,
	denial managedRuntimeCapacityDenial,
) error {
	details := monthlyruntime.ManagedRuntimeCapacityReservationDenialDetails(denial.ProviderID, denial.Limit, denial.Held)
	details[managedRuntimeDetailsJobIDKey] = jobID
	details["stack_id"] = stackID
	return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
		"This account already holds the maximum number of managed server slots", details)
}

func writeManagedRuntimeAdmissionRecheckDenial(
	e *httpx.Event,
	effective managedRuntimeEffectiveIntent,
	job *controlplane.Job,
	reasonCode string,
	retryable bool,
	title string,
	body string,
	nextSteps []string,
) error {
	jobID := ""
	if job != nil {
		jobID = strings.TrimSpace(job.ID)
	}
	details := managedRuntimePreflightDetails(
		effective, "", reasonCode, retryable, title, body, nextSteps,
	)
	if guidance, ok := details["user_guidance"].(map[string]any); ok {
		guidance["body"] = strings.TrimSpace(body + " This attempt returned before its own native write. The existing running job remains the only reconciliation identity because another concurrent same-key attempt may still be completing. Retry only with the same Idempotency-Key.")
		guidance["next_steps"] = append(
			[]string{"Retry this running operation with the same Idempotency-Key; do not create a replacement operation."},
			nextSteps...,
		)
	}
	if jobID != "" {
		details[managedRuntimeDetailsJobIDKey] = jobID
	}
	details["job_state"] = "running"
	details["retry_scope"] = "exact_same_idempotency_key"
	details["attempt_outcome"] = "rejected_before_native_write"
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		title, details)
}
