package stacks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/denial"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// createNormalizedStack runs the create flow as a flat sequence of phases:
// persist -> apply owner bootstrap -> issue owner-spec access -> dispatch. Each
// phase is a helper so this function stays a single, readable happy path and the
// per-phase conditional nesting lives where it belongs.
func (h crudRouteHandlers) createNormalizedStack(e *httpx.Event, ownerID, tenantID string, normalized normalizedCreateStackRequest) error {
	canonicalConfig, providerErr := canonicalizeFreshProvisionSpec(runtimePolicyConfigFromRequest(normalized))
	if providerErr != nil {
		return httpx.BadRequest(e, "Invalid provider selection: "+providerErr.Error(), nil)
	}
	if providerID := fieldString(canonicalConfig, "provider_id"); providerID != "" {
		normalized.ProviderID = providerID
		applyCanonicalProviderID(normalized.UserConfig, providerID)
	}
	if hasManagedRuntimeFields(canonicalConfig, runtimeFieldsFromConfig(canonicalConfig)) && createStackIdempotencyKey(e) == "" {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
			"X-Idempotency-Key is required for managed server creation", map[string]any{
				"reason_code": "idempotency_key_invalid", "retryable": false,
			})
	}
	if walletErr := h.requireWalletForCreate(e, ownerID, normalized); walletErr != nil {
		return walletErr
	}
	stack, err := h.persistStack(e, ownerID, tenantID, normalized)
	if err != nil {
		return err
	}
	if stack == nil {
		return nil
	}
	// persistStack may have auto-resolved a duplicate name; downstream specs,
	// bootstrap, and the create response must use the actually-persisted name.
	if stack.Name != "" {
		normalized.Name = stack.Name
	}
	serverID, preparedLease, admissionHandled, admissionErr := h.admitManagedCreate(e, ownerID, tenantID, stack, normalized)
	if admissionHandled || admissionErr != nil {
		h.markStackProvisionStartFailed(e.Request.Context(), stack.Id, tenantID)
		return admissionErr
	}
	var serverErr error
	if serverID == "" {
		serverID, serverErr = h.persistCreateServerIntent(e, ownerID, tenantID, stack, normalized, "")
	}
	if serverErr != nil {
		h.markStackProvisionStartFailed(e.Request.Context(), stack.Id, tenantID)
		logger.Default().Error("create_server_intent_failed", "error", serverErr, "stack_id", stack.Id, "tenant_id", tenantID)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist server intent", map[string]any{
			creationStackIDField: stack.Id, creationOperationsURLField: homelabDashboardURL(),
		})
	}
	if stack.IdempotentReplay {
		if handled, replayErr := h.replayCreateJob(e, tenantID, stack, serverID); handled || replayErr != nil {
			return replayErr
		}
		if normalized.importValidation != nil {
			if err := h.refreshPreJobImportEvidence(e.Request.Context(), tenantID, stack.Id, normalized); err != nil {
				if errors.Is(err, controlplane.ErrConflict) {
					if handled, replayErr := h.replayCreateJob(e, tenantID, stack, serverID); handled || replayErr != nil {
						return replayErr
					}
				}
				return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Could not resume the validated import", map[string]any{"reason": err.Error()})
			}
		}
	}
	if bootstrapErr := h.applyCreateOwnerBootstrap(e, ownerID, tenantID, stack, normalized); bootstrapErr != nil {
		return bootstrapErr
	}
	ownerSpecAccess, accessErr := h.issueCreateOwnerSpecAccess(e, stack, ownerID, tenantID, normalized)
	if accessErr != nil {
		return accessErr
	}
	return h.dispatchCreateStack(e, createStackDispatch{
		tenantID:         tenantID,
		stackID:          stack.Id,
		serverID:         serverID,
		name:             normalized.Name,
		spec:             createStackJobSpec(normalized),
		importValidation: normalized.importValidation,
		ownerSpecAccess:  ownerSpecAccess,
		preparedLease:    preparedLease,
	})
}

// refreshPreJobImportEvidence is called only after replayCreateJob found no
// job. The stack revision and job reservation fences close the race with a
// concurrent stack change or dispatch.
func (h crudRouteHandlers) refreshPreJobImportEvidence(ctx context.Context, tenantID, stackID string, req normalizedCreateStackRequest) error {
	stack, err := h.stackStore.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return fmt.Errorf("load persisted import validation: %w", err)
	}
	stored, _ := stack.Config[stackConfigKeyImportCandidateValidation].(map[string]any)
	incoming := importCandidateValidationMetadata(req.importValidation, req.importInventorySHA256)
	if err := specv2.CompareImportCandidateEvidence(stored, incoming, true); err != nil {
		return err
	}
	storedCompiler, _ := stored["compiler_version"].(string)
	storedInventory, _ := stack.Config[specv2.ImportCandidateInventoryKey].(string)
	if storedCompiler == req.importValidation.CompilerVersion && storedInventory == req.importInventory {
		return nil
	}
	config := cloneMapForMutation(stack.Config)
	config[stackConfigKeyImportCandidateValidation] = incoming
	if req.importInventory != "" {
		config[specv2.ImportCandidateInventoryKey] = req.importInventory
	}
	_, err = h.stackStore.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config, RequireNoJobs: true,
	})
	if err != nil {
		return fmt.Errorf("refresh persisted import validation: %w", err)
	}
	return nil
}

func (h crudRouteHandlers) admitManagedCreate(e *httpx.Event, ownerID, tenantID string, stack *persistedStack, normalized normalizedCreateStackRequest) (string, *jobs.ManagedLeaseRequest, bool, error) {
	policyConfig := runtimePolicyConfigFromRequest(normalized)
	if !hasManagedRuntimeFields(policyConfig, runtimeFieldsFromConfig(policyConfig)) {
		return "", nil, false, nil
	}
	if h.managedLeases == nil {
		return "", nil, true, managedCreateUnavailable(e, stack.Id, "native_admission_unavailable", true, "Native managed runtime admission is not configured")
	}
	request, err := jobs.PrimaryManagedLeaseRequestFromUIConfig(
		createStackJobSpec(normalized), stack.Id, stack.Name, tenantID, ownerID,
	)
	if err != nil {
		return "", nil, true, httpx.BadRequest(e, "Invalid managed runtime specification: "+err.Error(), nil)
	}
	if lifetime := normalized.RunLifetime; lifetime != nil {
		if !h.deploymentMode.IsSaaS() || lifetime.Validate() != nil {
			return "", nil, true, httpx.BadRequest(e, "Invalid managed run_lifetime", nil)
		}
		if request.Metadata == nil {
			request.Metadata = map[string]string{}
		}
		request.Metadata[vmlease.MetadataRunID] = lifetime.RunID
		request.Metadata[vmlease.MetadataRunTTL] = strconv.Itoa(lifetime.TTLSeconds)
	}

	request.ReplayOnly = normalized.ProviderReplayOnly
	delete(request.Metadata, monthlyruntime.MetadataKeyProviderPackage)
	delete(request.Metadata, monthlyruntime.MetadataKeyProviderExecutionOfferingID)
	if normalized.ProviderPackage != "" {
		if request.Metadata == nil {
			request.Metadata = map[string]string{}
		}
		request.Metadata[monthlyruntime.MetadataKeyProviderPackage] = normalized.ProviderPackage
	}
	if !stack.IdempotentReplay {
		preflight, ok := h.managedLeases.(jobs.ManagedLeaseAdmissionPreflighter)
		if !ok || preflight == nil {
			return "", nil, true, managedCreateUnavailable(e, stack.Id, "native_admission_preflight_unavailable", true, "Managed server availability could not be verified")
		}
		if err := preflight.PreflightCreateOrBindLease(e.Request.Context(), request); err != nil {
			return "", nil, true, h.writeManagedCreateAdmissionError(e, stack.Id, request, err, "preflight")
		}
	}
	result, err := h.managedLeases.CreateOrBindLease(e.Request.Context(), request)
	if err != nil {
		return "", nil, true, h.writeManagedCreateAdmissionError(e, stack.Id, request, err, "admission")
	}
	if result == nil || strings.TrimSpace(result.RuntimeServerID) == "" || strings.TrimSpace(result.LeaseID) == "" ||
		strings.TrimSpace(result.RuntimeSlotID) == "" || strings.TrimSpace(result.ResourceGenerationID) == "" ||
		strings.TrimSpace(result.OperationID) == "" || result.RuntimeSlotKey != request.RuntimeSlotKey ||
		result.RuntimeSlotGeneration != request.RuntimeSlotGeneration || result.Provider != request.Provider {
		return "", nil, true, managedCreateUnavailable(e, stack.Id, "native_admission_outcome_unconfirmed", true, "Native managed runtime admission has not been confirmed")
	}
	// Preserve the exact admitted provider intent for the durable provision job.
	// StackKit projection can legitimately enrich the later spec, but it must not
	// synthesize a different request for this already-admitted slot generation.
	if normalized.UserConfig != nil {
		normalized.UserConfig[jobs.PreparedManagedLeaseRequestPayloadKey] = jobs.ManagedLeaseRequestPayload(request)
	}
	return strings.TrimSpace(result.RuntimeServerID), &request, false, nil
}

func (h crudRouteHandlers) writeManagedCreateAdmissionError(e *httpx.Event, stackID string, request jobs.ManagedLeaseRequest, err error, phase string) error {
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	details := map[string]any{
		creationStackIDField: stackID,
		"admission_phase":    phase,
		"choices_retained":   true,
	}
	var policyDenial *monthlyruntime.CapacityPolicyDenialError
	if errors.As(err, &policyDenial) && policyDenial != nil &&
		policyDenial.TenantID == request.TenantID && policyDenial.OwnerSubjectID == request.OwnerID &&
		policyDenial.ProviderID == request.Provider {
		policyDetails := policyDenial.Details()
		policyDetails[creationStackIDField] = stackID
		policyDetails["admission_phase"] = phase
		policyDetails["refusal_class"] = unifier.RefusalClassEntitlement
		policyDetails["choices_retained"] = true
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, policyDenial.Error(), policyDetails)
	}
	var capacity *providercontrol.ManagedRuntimeCapacityExceededError
	if errors.As(err, &capacity) {
		h.enqueueManagedRuntimeCapacityNotification(e.Request.Context(), stackID, request, capacity)
		details["refusal_class"] = unifier.RefusalClassUnavailableProvider
		return writeManagedRuntimeCapacityDenial(e, request.Provider, capacity, details)
	}
	var abuse *providercontrol.ManagedRuntimeAbuseGuardrailError
	if errors.As(err, &abuse) && abuse != nil {
		return writeManagedRuntimeAbuseGuardrailDenial(e, abuse, details)
	}
	var protection providercontrol.CreateProtectionError
	if errors.As(err, &protection) {
		details["reason_code"] = protection.Protection.ReasonCode
		details["refusal_class"] = unifier.RefusalClassUnavailableProvider
		details["retryable"] = protection.Protection.State == "paused"
		details["create_protection"] = protection.Protection
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "New VM creation is temporarily protected", details)
	}
	var createBlocked providercontrol.ProviderCreateBlockedError
	if errors.As(err, &createBlocked) {
		details["reason_code"] = createBlocked.ReasonCode
		details["refusal_class"] = unifier.RefusalClassUnavailableProvider
		details["retryable"] = createBlocked.LocationUnavailable()
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, createBlocked.PublicMessage(), details)
	}
	details["refusal_class"] = unifier.RefusalClassUnavailableProvider
	switch {
	case errors.Is(err, providercontrol.ErrMutationActivationBlocked):
		details["reason_code"] = "provider_control_not_activated"
		details["retryable"] = false
	case errors.Is(err, providercontrol.ErrManagedRuntimeUnclassifiedCustody):
		details["reason_code"] = "provider_custody_reconciliation_required"
		details["retryable"] = false
	case errors.Is(err, providercontrol.ErrNativeAdmissionConflict):
		details["reason_code"] = "native_admission_conflict"
		details["retryable"] = false
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Native managed runtime admission conflicts with the persisted operation", details)
	default:
		details["reason_code"] = "native_admission_outcome_unconfirmed"
		details["retryable"] = true
		// The response stays generic; the operator log names the cause, which
		// was otherwise lost for both the local and the remote execution custody.
		logger.Default().Warn("managed_create_admission_unclassified", "phase", phase, "stack_id", stackID,
			"provider", request.Provider, "error", err)
	}
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed server admission was not accepted", details)
}

// writeManagedRuntimeAbuseGuardrailDenial maps a section 6.1 abuse guardrail to
// 429 (daily creation limit), 403 (new-account ramp) or 503 (operator kill
// switch) with a Retry-After header when the end of the denial is known.
func writeManagedRuntimeAbuseGuardrailDenial(e *httpx.Event, abuse *providercontrol.ManagedRuntimeAbuseGuardrailError, details map[string]any) error {
	for key, value := range abuse.PublicDetails() {
		details[key] = value
	}
	details["refusal_class"] = unifier.RefusalClassUnavailableProvider
	status := abuse.StatusCode()
	code := ksapi.ErrCodeForbidden
	switch status {
	case http.StatusTooManyRequests:
		code = ksapi.ErrCodeRateLimited
	case http.StatusServiceUnavailable:
		code = ksapi.ErrCodeUnavailable
	}
	if seconds := abuse.RetryAfterSeconds(); seconds > 0 {
		e.Response.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	return httpx.Error(e, status, code, abuse.PublicMessage(), details)
}

func (h crudRouteHandlers) enqueueManagedRuntimeCapacityNotification(
	ctx context.Context,
	stackID string,
	request jobs.ManagedLeaseRequest,
	capacity *providercontrol.ManagedRuntimeCapacityExceededError,
) {
	if h.notificationOutbox == nil || capacity == nil {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(request.Provider))
	tenantID := strings.TrimSpace(request.TenantID)
	ownerID := strings.TrimSpace(request.OwnerID)
	if provider == "" || tenantID == "" || ownerID == "" {
		return
	}
	occurredAt := time.Now().UTC()
	key := fmt.Sprintf("homelab-managed-runtime-capacity:%s:%s:%s:%s", tenantID, provider, stackID, request.OperationKey)
	payload := map[string]any{
		"subject":     "Managed runtime capacity exhausted",
		"body":        "New managed servers cannot be deployed because the provider capacity is full.",
		"severity":    "critical",
		"reason_code": "managed_runtime_capacity_exceeded",
		"provider":    provider,
		"tenant_id":   tenantID,
		"held":        capacity.Held,
		"limit":       capacity.Limit,
		"occurred_at": occurredAt.Format(time.RFC3339Nano),
		"source_app":  managedRuntimeCapacitySource,
		"event_key":   "managed_runtime.capacity_exceeded",
		"link_url":    "/dashboard",
	}
	for _, channel := range []string{"in_app", "email"} {
		err := h.notificationOutbox.Enqueue(ctx, productnotifications.ProductEvent{
			Topic: managedRuntimeCapacityTopic, Channel: channel,
			Auth0UserID: ownerID, TenantID: tenantID,
			IdempotencyKey: key + ":" + channel, Payload: payload,
		})
		if err != nil {
			logger.Get().Warn("managed_runtime_capacity_notification_enqueue_failed",
				"tenant_id", tenantID, "provider", provider, "channel", channel, "error", err)
		}
	}
}

// writeManagedRuntimeCapacityDenial writes the shared client-error-envelope/v1
// (kombify-go-common/denial) for a full managed-server budget. The limit is the
// Gateway-signed cloud.runtime.credits#managed_servers value the admission
// enforced; held counts the owner's unreleased capacity reservations. The
// legacy "error" object stays for httpx clients that read error.details.
func writeManagedRuntimeCapacityDenial(
	e *httpx.Event,
	providerID string,
	capacity *providercontrol.ManagedRuntimeCapacityExceededError,
	details map[string]any,
) error {
	const reasonCode = "managed_runtime_capacity_exceeded"
	held, limit := capacity.Held, capacity.Limit
	env := denial.Envelope{
		ErrorCode:  "managed_runtime_budget_exhausted",
		ReasonCode: reasonCode,
		Capability: monthlyruntime.ManagedRuntimeCapability,
		ProviderID: strings.ToLower(strings.TrimSpace(providerID)),
		Retryable:  false,
		UserGuidance: denial.UserGuidance{
			Title: "All managed servers in your plan are in use",
			Body: fmt.Sprintf("Your account holds %d of %d managed servers included in its plan, so no additional managed server can be created.",
				held, limit),
			NextSteps: []string{
				"Remove a managed server you no longer need, then retry.",
				"Upgrade your plan to include more managed servers.",
			},
		},
		SupportContext: map[string]any{
			"budget_key": managedServersBudgetKey,
			"used":       held,
			"limit":      limit,
			"unit":       "server",
		},
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Managed server admission denial unavailable", nil)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Managed server admission denial unavailable", nil)
	}
	details["reason_code"] = reasonCode
	details["retryable"] = false
	details["held"] = held
	details["limit"] = limit
	payload["error"] = map[string]any{"code": ksapi.ErrCodeForbidden, "message": env.UserGuidance.Title, "details": details}
	return e.JSON(http.StatusForbidden, payload)
}

func managedCreateUnavailable(e *httpx.Event, stackID, reasonCode string, retryable bool, message string) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, message, map[string]any{
		creationStackIDField: stackID, "reason_code": reasonCode, "retryable": retryable,
	})
}

// applyCreateOwnerBootstrap applies the owner bootstrap side effects when the
// normalized request carries one; it returns nil (no-op) otherwise. Encapsulating
// the request lookup plus the apply call keeps createNormalizedStack flat.
func (h crudRouteHandlers) applyCreateOwnerBootstrap(e *httpx.Event, ownerID, tenantID string, stack *persistedStack, normalized normalizedCreateStackRequest) error {
	bootstrap, ok := ownerBootstrapFromRequest(normalized)
	if !ok {
		return nil
	}
	if err := h.applyOwnerBootstrap(e.Request.Context(), tenantID, ownerID, stack.Id, normalized.Name, bootstrap); err != nil {
		if denial := walletDenialOrNil(err); denial != nil {
			_ = denial.Write(e)
			return denial
		}
		return httpx.Reject(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to apply owner bootstrap", nil)
	}
	return nil
}

// issueCreateOwnerSpecAccess mints the owner-spec bootstrap access for the new
// stack when the request carries an owner bootstrap; it returns the zero value
// (no access) otherwise. A token-issue failure is surfaced as the same internal
// error the inline create flow returned.
func (h crudRouteHandlers) issueCreateOwnerSpecAccess(e *httpx.Event, stack *persistedStack, ownerID, tenantID string, normalized normalizedCreateStackRequest) (ownerSpecBootstrapAccess, error) {
	bootstrap, ok := ownerBootstrapFromRequest(normalized)
	if !ok || !ownerSourceSeedsPocketID(bootstrap.Source) {
		return ownerSpecBootstrapAccess{}, nil
	}
	access, tokenErr := h.issueOwnerSpecBootstrapAccessForTenant(e.Request.Context(), tenantID, stack.Id, ownerID, time.Now().UTC())
	if tokenErr != nil {
		return ownerSpecBootstrapAccess{}, httpx.Reject(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to issue owner bootstrap token", nil)
	}
	return access, nil
}

// dispatchCreateStack starts the provision job via the orchestrator when one is
// wired, otherwise persisting a canonical queued job.
func (h crudRouteHandlers) dispatchCreateStack(e *httpx.Event, dispatch createStackDispatch) error {
	if h.orch != nil {
		return h.startCreateStackWithOrchestrator(e, dispatch)
	}
	return h.startCreateStackQueued(e, dispatch)
}
