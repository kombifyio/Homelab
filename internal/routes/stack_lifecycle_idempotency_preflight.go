package routes

import (
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	jobruntime "github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const managedLocationUnavailableBody = "Fewer than two providers have a free server of this size at this location."

func managedLocationUnavailableSteps() []string {
	return []string{"Send the order again later.", "For another location or size, send a new order with a new Idempotency-Key."}
}

func (h stackLifecycleRouteHandlers) preflightManagedRuntimeServer(
	e *httpx.Event,
	effective managedRuntimeEffectiveIntent,
	operationKey string,
	persistedJobID string,
) (bool, error) {
	preflight, ok := h.managedLeases.(jobruntime.ManagedLeaseAdmissionPreflighter)
	if !ok || preflight == nil {
		return true, writeManagedRuntimePreflightUnavailable(
			e, effective, persistedJobID, "native_admission_preflight_unavailable", true,
			"Managed server availability could not be verified",
			"This deployment does not have the required native admission preflight.",
			[]string{"Retry after the Homelab Runtime has been updated.", "Contact kombify support if this state persists."},
		)
	}
	err := preflight.PreflightCreateOrBindLease(e.Request.Context(), managedRuntimeLeaseRequest(effective, operationKey))
	if err == nil {
		return false, nil
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return true, refusal
	}
	if denial := managedRuntimeCapacityPolicyDenial(err, effective); denial != nil {
		details := denial.Details()
		details["stack_id"] = effective.StackID
		appendManagedRuntimePreflightState(details, persistedJobID)
		return true, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, denial.Error(), details)
	}
	var capacity *providercontrol.ManagedRuntimeCapacityExceededError
	if errors.As(err, &capacity) && capacity != nil &&
		strings.TrimSpace(capacity.TenantID) == effective.TenantID &&
		strings.TrimSpace(capacity.OwnerSubjectID) == effective.OwnerSubjectID &&
		capacity.Limit > 0 && capacity.Held >= capacity.Limit {
		details := monthlyruntime.ManagedRuntimeCapacityReservationDenialDetails(
			effective.ProviderID, capacity.Limit, capacity.Held,
		)
		details["stack_id"] = effective.StackID
		appendManagedRuntimePreflightState(details, persistedJobID)
		return true, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This account already holds the maximum number of managed server slots", details)
	}
	var abuseErr *providercontrol.ManagedRuntimeAbuseGuardrailError
	if errors.As(err, &abuseErr) && abuseErr != nil &&
		strings.TrimSpace(abuseErr.TenantID) == effective.TenantID &&
		strings.TrimSpace(abuseErr.OwnerSubjectID) == effective.OwnerSubjectID {
		details := abuseErr.PublicDetails()
		details["stack_id"] = effective.StackID
		appendManagedRuntimePreflightState(details, persistedJobID)
		return true, writeManagedRuntimeAbuseGuardrailDenial(e, abuseErr, details)
	}
	if errors.Is(err, providercontrol.ErrManagedRuntimeCapacityPolicyUnavailable) ||
		errors.Is(err, monthlyruntime.ErrCapacityPolicyAuthorityUnavailable) {
		return true, writeManagedRuntimePreflightUnavailable(
			e, effective, persistedJobID, "managed_runtime_capacity_policy_unavailable", true,
			"Managed server entitlement could not be verified",
			"The current account entitlement and managed-server budget could not be verified.",
			[]string{"Retry after the account decision has refreshed.", "Contact kombify support if the account should include managed servers."},
		)
	}
	if errors.Is(err, providercontrol.ErrMutationActivationBlocked) {
		return true, writeManagedRuntimePreflightUnavailable(
			e, effective, persistedJobID, "provider_control_not_activated", false,
			"Managed provider provisioning is not active",
			"This Homelab Runtime deployment has not activated its certified native provider path.",
			[]string{"Use a deployment with certified provider control enabled.", "Contact kombify support for activation status."},
		)
	}
	if errors.Is(err, providercontrol.ErrManagedRuntimeUnclassifiedCustody) {
		return true, writeManagedRuntimePreflightUnavailable(
			e, effective, persistedJobID, "provider_custody_reconciliation_required", false,
			"Existing provider custody must be reconciled first",
			"This stack already has a managed lease or server without a verified runtime-slot binding. Homelab Runtime will not guess ownership or create another provider resource.",
			[]string{"Do not create a replacement server.", "Ask kombify support to reconcile the existing lease/server with immutable provider evidence."},
		)
	}
	var protection providercontrol.CreateProtectionError
	if errors.As(err, &protection) {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"New VM creation is temporarily protected", map[string]any{
				"reason_code": protection.Protection.ReasonCode, "retryable": protection.Protection.State == "paused",
				"create_protection": protection.Protection,
			})
	}
	var createBlocked providercontrol.ProviderCreateBlockedError
	if errors.As(err, &createBlocked) {
		if createBlocked.LocationUnavailable() {
			return true, writeManagedRuntimePreflightUnavailable(
				e, effective, persistedJobID, createBlocked.ReasonCode, true,
				createBlocked.PublicMessage(), managedLocationUnavailableBody, managedLocationUnavailableSteps(),
			)
		}
		return true, writeManagedRuntimePreflightUnavailable(
			e, effective, persistedJobID, createBlocked.ReasonCode, false,
			createBlocked.PublicMessage(),
			"The provider-specific create safety switch is closed. Existing cleanup and reconciliation remain available.",
			[]string{"Retry with the same server slot after provider create is re-enabled.", "Contact kombify support with the provider and stack ID."},
		)
	}
	if errors.Is(err, providercontrol.ErrNativeAdmissionConflict) {
		details := managedRuntimePreflightDetails(
			effective, persistedJobID, "native_admission_conflict", false,
			"Managed server request conflicts with an existing operation",
			"The same operation identity is already bound to different managed-server intent.",
			[]string{"Retry with the original request body and Idempotency-Key.", "Use a new Idempotency-Key only for genuinely new intent."},
		)
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Native managed runtime admission conflicts with the persisted operation", details)
	}
	return true, writeManagedRuntimePreflightUnavailable(
		e, effective, persistedJobID, "native_admission_preflight_unavailable", true,
		"Managed server availability could not be verified",
		"The native admission preflight did not return a conclusive result.",
		[]string{"Retry the request.", "Contact kombify support if this state persists."},
	)
}

func writeManagedRuntimePreflightUnavailable(
	e *httpx.Event,
	effective managedRuntimeEffectiveIntent,
	persistedJobID string,
	reasonCode string,
	retryable bool,
	title string,
	body string,
	nextSteps []string,
) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, title,
		managedRuntimePreflightDetails(effective, persistedJobID, reasonCode, retryable, title, body, nextSteps))
}

func managedRuntimePreflightDetails(
	effective managedRuntimeEffectiveIntent,
	persistedJobID string,
	reasonCode string,
	retryable bool,
	title string,
	body string,
	nextSteps []string,
) map[string]any {
	details := map[string]any{
		"error_code":        "managed_runtime_preflight_unavailable",
		"reason_code":       reasonCode,
		"capability":        monthlyruntime.ManagedRuntimeCapability,
		"provider_id":       effective.ProviderID,
		"required_features": monthlyruntime.RequiredFeatureKeys(),
		"missing_features":  []string{},
		"retryable":         retryable,
		"stack_id":          effective.StackID,
		"user_guidance": map[string]any{
			"title":      title,
			"body":       body,
			"next_steps": append([]string(nil), nextSteps...),
		},
		"remediation": "Restore the request-bound entitlement decision and certified native provider-control availability before retrying.",
		"support_context": map[string]any{
			"feature_source": "Stripe/FGA/Flagship entitlement chain",
			"cost_bearing":   true,
		},
	}
	appendManagedRuntimePreflightState(details, persistedJobID)
	return details
}

func appendManagedRuntimePreflightState(details map[string]any, persistedJobID string) {
	if details == nil {
		return
	}
	persistedJobID = strings.TrimSpace(persistedJobID)
	workflowState := "No job was queued."
	if persistedJobID != "" {
		details[managedRuntimeDetailsJobIDKey] = persistedJobID
		workflowState = "The existing job remains pending and no native admission was written; retry with the same Idempotency-Key."
	}
	guidance, _ := details["user_guidance"].(map[string]any)
	if guidance == nil {
		return
	}
	body, _ := guidance["body"].(string)
	guidance["body"] = strings.TrimSpace(body + " " + workflowState)
	steps, _ := guidance["next_steps"].([]string)
	if persistedJobID != "" {
		steps = append([]string{"Retry this pending operation with the same Idempotency-Key; do not create a replacement operation."}, steps...)
	}
	guidance["next_steps"] = steps
}
