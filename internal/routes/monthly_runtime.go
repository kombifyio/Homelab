package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

type managedRuntimeRecreator interface {
	Execute(*httpx.Event, ManagedRuntimeExpansionRequest) (*ManagedRuntimeExpansionResult, error)
}

func RegisterMonthlyRuntimeRoutes(r *httpx.Router, mode config.DeploymentMode, svc *monthlyruntime.Service, recreators ...managedRuntimeRecreator) {
	if r == nil || svc == nil {
		return
	}
	r.GET("/api/v1/monthly-runtimes/offerings", monthlyRuntimeOfferingsHandler(svc, !mode.IsSaaS()))
	r.GET("/api/v1/monthly-runtimes/{id}", monthlyRuntimeActionHandler(svc, serverruntime.RuntimeActionStatus))
	r.POST("/api/v1/monthly-runtimes/{id}/start", monthlyRuntimeActionHandler(svc, serverruntime.RuntimeActionStart))
	r.POST("/api/v1/monthly-runtimes/{id}/stop", monthlyRuntimeActionHandler(svc, serverruntime.RuntimeActionStop))
	r.POST("/api/v1/monthly-runtimes/{id}/enable-ssh", monthlyRuntimeActionHandler(svc, serverruntime.RuntimeActionEnableSSH))
	r.POST("/api/v1/monthly-runtimes/{id}/disable-ssh", monthlyRuntimeActionHandler(svc, serverruntime.RuntimeActionDisableSSH))
	r.POST("/api/v1/monthly-runtimes/{id}/decommission", monthlyRuntimeDecommissionHandler(svc))
	r.POST("/api/v1/monthly-runtimes/{id}/resolve-custody", monthlyRuntimeResolveCustodyHandler(svc))
	r.POST("/api/v1/monthly-runtimes/{id}/reconnect", monthlyRuntimeReconnectHandler(svc))
	r.GET("/api/v1/monthly-runtimes/{id}/ssh", monthlyRuntimeActionHandler(svc, serverruntime.RuntimeActionSSHInfo))
	r.GET("/api/v1/monthly-runtimes/{id}/operations", monthlyRuntimeOperationsHandler(svc))
	r.GET("/api/v1/monthly-runtimes/{id}/cleanup-readback", monthlyRuntimeCleanupReadbackHandler(svc))
	r.GET("/api/v1/monthly-runtimes/{id}/export-window", monthlyRuntimeExportWindowHandler(svc, false))
	r.POST("/api/v1/monthly-runtimes/{id}/export", monthlyRuntimeExportWindowHandler(svc, true))
	var recreator managedRuntimeRecreator
	if len(recreators) > 0 {
		recreator = recreators[0]
	}
	r.POST("/api/v1/monthly-runtimes/{id}/recreate", monthlyRuntimeRecreateHandler(svc, recreator))
}

type monthlyRuntimeRecreateInput struct {
	Confirmed bool `json:"confirmed"`
}

func monthlyRuntimeRecreateHandler(svc *monthlyruntime.Service, recreator managedRuntimeRecreator) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes.recreate")
		if tenantErr != nil {
			return tenantErr
		}
		if recreator == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"Managed runtime recreate is temporarily unavailable", nil)
		}
		var input monthlyRuntimeRecreateInput
		decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			return httpx.BadRequest(e, "Invalid recreate request")
		}
		idempotencyKey, err := readManagedRuntimeIdempotencyKey(e.Request)
		if err != nil {
			return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
				"Exactly one valid Idempotency-Key header is required", map[string]any{
					managedRuntimeDetailsReasonCodeKey: "idempotency_key_invalid",
				})
		}
		intent, err := svc.PrepareRecreate(e.Request.Context(), monthlyruntime.RecreateRequest{
			TenantID: tenantID, UserID: userID,
			LeaseID: vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id"))), Confirmed: input.Confirmed,
		})
		if err != nil {
			return monthlyRuntimeError(e, err)
		}
		result, err := recreator.Execute(e, ManagedRuntimeExpansionRequest{
			StackID: intent.StackID, IdempotencyKey: idempotencyKey,
			RuntimeSlotKey: intent.RuntimeSlotKey, NodeRole: intent.NodeRole,
			RuntimeOfferingID: intent.RuntimeOfferingID, ProviderID: intent.ProviderID,
			ProviderRegion: intent.ProviderRegion, IONOSDatacenter: intent.ProviderRegion,
			StackKit: intent.StackKit, Services: intent.Services,
			recreateProviderPackage:      intent.ProviderPackage,
			RecreateExpectedGeneration:   intent.PreviousGenerationOrdinal + 1,
			RecreateRequiresReleasedSlot: true,
		})
		if err != nil {
			return err
		}
		if result == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"Managed runtime recreate did not return an accepted generation", nil)
		}
		return httpx.Success(e, http.StatusAccepted, result)
	}
}

// monthlyRuntimeCleanupReadbackHandler exposes only owner-scoped, redacted
// provider-control completion facts. It does not invoke a provider or agent.
func monthlyRuntimeCleanupReadbackHandler(svc *monthlyruntime.Service) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes.cleanup.read")
		if tenantErr != nil {
			return tenantErr
		}
		response, err := svc.CleanupStatus(e.Request.Context(), tenantID, userID,
			vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id"))))
		if err != nil {
			return monthlyRuntimeError(e, err)
		}
		return httpx.Success(e, http.StatusOK, response)
	}
}

// monthlyRuntimeExportWindowHandler serves the owner's terms 17.2 export
// window (read) and export request (request true). Both are owner-scoped and
// need no managed-runtime entitlement, which a suspended or ended account has
// lost. Neither returns archive bytes: the bundle parts are delivered from
// object storage or stay at the provider (Render download prohibition).
func monthlyRuntimeExportWindowHandler(svc *monthlyruntime.Service, request bool) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		scope := "homelab.monthly-runtimes.export-window.read"
		if request {
			scope = "homelab.monthly-runtimes.export.request"
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, scope)
		if tenantErr != nil {
			return tenantErr
		}
		leaseID := vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id")))
		if !request {
			response, err := svc.ExportWindow(e.Request.Context(), tenantID, userID, leaseID)
			if err != nil {
				return monthlyRuntimeError(e, err)
			}
			return httpx.Success(e, http.StatusOK, response)
		}
		page, err := decodeMonthlyRuntimeExportRequest(e)
		if err != nil {
			return httpx.BadRequest(e, "Invalid export request")
		}
		response, err := svc.RequestExport(e.Request.Context(), tenantID, userID, leaseID, page)
		if err != nil {
			if errors.Is(err, monthlyruntime.ErrExportPageInvalid) {
				return httpx.BadRequest(e, "Invalid export request")
			}
			return monthlyRuntimeError(e, err)
		}
		return httpx.Success(e, http.StatusAccepted, response)
	}
}

// monthlyRuntimeExportRequestInput pages the backup download links of an
// export request. The body is optional: no body or {} returns the first page.
type monthlyRuntimeExportRequestInput struct {
	ContinuationToken string `json:"continuation_token,omitempty"`
	MaxKeys           int32  `json:"max_keys,omitempty"`
}

const monthlyRuntimeExportRequestMaxBytes = 16 << 10

// decodeMonthlyRuntimeExportRequest reads the optional, bounded, strict JSON
// body of an export request and validates its page fields.
func decodeMonthlyRuntimeExportRequest(e *httpx.Event) (monthlyruntime.ExportPageRequest, error) {
	if e.Request.Body == nil {
		return monthlyruntime.ExportPageRequest{}, nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, monthlyRuntimeExportRequestMaxBytes))
	if err != nil {
		return monthlyruntime.ExportPageRequest{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return monthlyruntime.ExportPageRequest{}, nil
	}
	if trimmed[0] != '{' {
		// Only a JSON object is a request; a literal null, array, string or
		// number would otherwise decode silently into the default page.
		return monthlyruntime.ExportPageRequest{}, errors.New("export request: body is not a JSON object")
	}
	var input monthlyRuntimeExportRequestInput
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return monthlyruntime.ExportPageRequest{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return monthlyruntime.ExportPageRequest{}, errors.New("export request: trailing data")
	}
	// max_keys 0 or absent is the default page size.
	return monthlyruntime.ExportPageRequest{ContinuationToken: input.ContinuationToken, MaxKeys: input.MaxKeys}.Normalize()
}

type monthlyRuntimeResolveCustodyInput struct {
	ProviderCleanupConfirmed bool `json:"provider_cleanup_confirmed"`
}

func monthlyRuntimeResolveCustodyHandler(svc *monthlyruntime.Service) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes.custody.resolve")
		if tenantErr != nil {
			return tenantErr
		}
		var input monthlyRuntimeResolveCustodyInput
		decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			return httpx.BadRequest(e, "Invalid custody resolution request")
		}
		resp, err := svc.ResolveCustody(e.Request.Context(), monthlyruntime.CustodyResolutionRequest{
			TenantID: tenantID, UserID: userID,
			LeaseID:                  vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id"))),
			ProviderCleanupConfirmed: input.ProviderCleanupConfirmed,
		})
		if err != nil {
			return monthlyRuntimeError(e, err)
		}
		return httpx.Success(e, http.StatusOK, resp)
	}
}

// monthlyRuntimeOfferingsHandler offers an account with EU residency the
// locations inside the EU only.
func monthlyRuntimeOfferingsHandler(svc *monthlyruntime.Service, selfHosted bool) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		if _, ok := authenticatedUserID(e); !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		offerings := svc.Offerings()
		if middleware.EUResidencyOnly(e.Request.Context(), selfHosted) {
			for i := range offerings {
				offerings[i].Locations = monthlyruntime.Locations(true)
			}
		}
		return httpx.Success(e, http.StatusOK, offerings)
	}
}

func monthlyRuntimeActionHandler(svc *monthlyruntime.Service, action serverruntime.RuntimeAction) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes."+string(action))
		if tenantErr != nil {
			return tenantErr
		}
		resp, err := svc.Action(e.Request.Context(), monthlyruntime.ActionRequest{
			TenantID: tenantID,
			UserID:   userID,
			LeaseID:  vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id"))),
			Action:   action,
		})
		if err != nil {
			return monthlyRuntimeError(e, err)
		}
		status := http.StatusOK
		if resp != nil && resp.Power != nil && resp.Power.Status == "pending" &&
			(action == serverruntime.RuntimeActionStart || action == serverruntime.RuntimeActionStop) {
			// The ledgered power reconcile is durable but not yet converged;
			// accepted is the honest outcome until provider readback proves it.
			status = http.StatusAccepted
		}
		return httpx.Success(e, status, resp)
	}
}

// monthlyRuntimeDecommissionHandler decommissions a managed runtime. It accepts
// an optional {"force": true} body or ?force=true query param: force cancels the
// lease and reconciles the provider resource out-of-band even when the runtime
// is unreachable. Without force, an unreachable runtime yields 409 + a structured
// force offer instead of a bare failure.
func monthlyRuntimeDecommissionHandler(svc *monthlyruntime.Service) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes.decommission")
		if tenantErr != nil {
			return tenantErr
		}
		leaseID := strings.TrimSpace(e.Request.PathValue("id"))
		decommission, parseErr := monthlyRuntimeDecommissionRequested(e)
		if parseErr != nil {
			return httpx.BadRequest(e, "Invalid decommission request")
		}
		resp, err := svc.Action(e.Request.Context(), monthlyruntime.ActionRequest{
			TenantID:                         tenantID,
			UserID:                           userID,
			LeaseID:                          vmlease.LeaseID(leaseID),
			Action:                           serverruntime.RuntimeActionDecommission,
			Force:                            decommission.Force,
			ExpectedResourceGenerationDigest: decommission.ExpectedResourceGenerationDigest,
		})
		if err != nil {
			return monthlyRuntimeDecommissionError(e, svc, err, leaseID)
		}
		status := http.StatusOK
		if resp != nil && resp.ObservedState == "reconciliation_pending" {
			// Native decommission only establishes durable provider-reconciliation
			// custody here. It is not a provider teardown receipt, so the honest
			// HTTP outcome is accepted/pending until the exact generation-bound
			// job seals provider-native absence evidence.
			status = http.StatusAccepted
		}
		return httpx.Success(e, status, resp)
	}
}

// monthlyRuntimeReconnectHandler re-runs enrollment for a stalled managed
// runtime, converging it back toward enrolled.
func monthlyRuntimeReconnectHandler(svc *monthlyruntime.Service) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes.reconnect")
		if tenantErr != nil {
			return tenantErr
		}
		resp, err := svc.Reconnect(e.Request.Context(), monthlyruntime.ActionRequest{
			TenantID: tenantID,
			UserID:   userID,
			LeaseID:  vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id"))),
		})
		if err != nil {
			return monthlyRuntimeError(e, err)
		}
		return httpx.Success(e, http.StatusOK, resp)
	}
}

// monthlyRuntimeDecommissionRequested parses the optional force/generation
// request. A missing or empty body keeps force=false for backward-compatible
// bodyless requests; malformed, ambiguous, oversized, or unknown JSON is
// rejected rather than silently downgraded to a non-force action.
type monthlyRuntimeDecommissionInput struct {
	Force                            bool   `json:"force"`
	ExpectedResourceGenerationDigest string `json:"expected_resource_generation_digest"`
}

func monthlyRuntimeDecommissionRequested(e *httpx.Event) (monthlyRuntimeDecommissionInput, error) {
	var input monthlyRuntimeDecommissionInput
	if e == nil || e.Request == nil {
		return input, errors.New("monthly runtime decommission request is unavailable")
	}
	if e.Request.Body != nil {
		raw, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, 4096))
		if err != nil {
			return input, err
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) > 0 {
			if raw[0] != '{' {
				return input, errors.New("monthly runtime decommission body must be a JSON object")
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&input); err != nil {
				return input, err
			}
			var trailing any
			if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
				return input, errors.New("monthly runtime decommission body must contain one JSON object")
			}
		}
	}
	input.ExpectedResourceGenerationDigest = strings.TrimSpace(input.ExpectedResourceGenerationDigest)
	if raw := strings.TrimSpace(e.Request.URL.Query().Get("force")); raw != "" {
		force, err := strconv.ParseBool(raw)
		if err != nil {
			return input, err
		}
		input.Force = force
	}
	return input, nil
}

// monthlyRuntimeDecommissionError maps decommission-specific service errors to
// structured HTTP responses, falling back to the generic mapper.
func monthlyRuntimeDecommissionError(e *httpx.Event, svc *monthlyruntime.Service, err error, leaseID string) error {
	switch {
	case errors.Is(err, monthlyruntime.ErrDecommissionBlockedProtected):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This server is protected and cannot be decommissioned",
			monthlyruntime.DecommissionProtectedDetails(monthlyruntime.DecommissionBlockedProviderID(err), leaseID))
	case errors.Is(err, monthlyruntime.ErrDecommissionBlockedUnreachable):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Cannot reach the server to decommission it",
			monthlyruntime.DecommissionUnreachableDetails(monthlyruntime.DecommissionBlockedProviderID(err), leaseID, svc.ForceDecommissionReady()))
	case errors.Is(err, monthlyruntime.ErrReconciliationUnavailable):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Force decommission is temporarily unavailable", nil)
	case errors.Is(err, monthlyruntime.ErrDecommissionRefused):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The provider has not removed the server yet",
			monthlyruntime.DecommissionRefusedDetails(monthlyruntime.DecommissionBlockedProviderID(err), leaseID, err))
	case errors.Is(err, monthlyruntime.ErrAddressDeregistrationFailed):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The server's kombify.me addresses could not be removed, so decommission was not started. Retry shortly.",
			map[string]any{"reason_code": "managed_address_deregistration_failed", "retryable": true})
	case errors.Is(err, vmleases.ErrResourceGenerationSuperseded):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The server resource generation changed; refresh and retry", nil)
	case errors.Is(err, vmleases.ErrResourceGenerationDigest):
		return httpx.BadRequest(e, "expected_resource_generation_digest must be a lowercase SHA-256 digest")
	default:
		return monthlyRuntimeError(e, err)
	}
}

func monthlyRuntimeOperationsHandler(svc *monthlyruntime.Service) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		userID, ok := authenticatedUserID(e)
		if !ok {
			return httpx.Unauthorized(e, "Authentication required")
		}
		tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), userID, "homelab.monthly-runtimes.operations.read")
		if tenantErr != nil {
			return tenantErr
		}
		limit := 50
		if raw := strings.TrimSpace(e.Request.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 {
				return httpx.BadRequest(e, "limit must be a positive integer")
			}
			limit = parsed
		}
		events, err := svc.Operations(e.Request.Context(), monthlyruntime.OperationsRequest{
			TenantID: tenantID,
			UserID:   userID,
			LeaseID:  vmlease.LeaseID(strings.TrimSpace(e.Request.PathValue("id"))),
			Limit:    limit,
		})
		if err != nil {
			return monthlyRuntimeError(e, err)
		}
		return httpx.Success(e, http.StatusOK, events)
	}
}

// monthlyRuntimeDay2Details is the structured denial envelope for Day-2
// operations: a stable reason, retryability and actionable guidance.
func monthlyRuntimeDay2Details(reasonCode string, retryable bool, title, body, nextStep string) map[string]any {
	return map[string]any{
		"error_code":  "managed_runtime_day2_denied",
		"reason_code": reasonCode,
		"retryable":   retryable,
		"user_guidance": map[string]any{
			"title": title, "body": body, "next_steps": []string{nextStep},
		},
	}
}

func monthlyRuntimeError(e *httpx.Event, err error) error {
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	switch {
	case errors.Is(err, monthlyruntime.ErrForbidden):
		return httpx.Forbidden(e, "Forbidden")
	case errors.Is(err, tenantdb.ErrContextMismatch):
		// The request's Edge-signed database context names another subject or
		// organization than the tenant it asks for: a refusal of the caller's
		// reach, never a provider or runtime failure.
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This request cannot reach the named tenant", map[string]any{
				"reason_code": "tenant_context_mismatch", "retryable": false,
			})
	case errors.Is(err, monthlyruntime.ErrDemoRestricted):
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This action is disabled on the kombify demo account", demoRestrictedDetails("runtime_ssh"))
	case errors.Is(err, monthlyruntime.ErrDecommissionBlockedProtected):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This server is protected and cannot be decommissioned",
			monthlyruntime.DecommissionProtectedDetails(monthlyruntime.DecommissionBlockedProviderID(err), ""))
	case errors.Is(err, monthlyruntime.ErrFeatureDisabled):
		var disabled *monthlyruntime.FeatureDisabledError
		missing := []string{}
		providerID := ""
		if errors.As(err, &disabled) && disabled != nil {
			providerID = disabled.ProviderID
			if strings.TrimSpace(disabled.FeatureKey) != "" {
				missing = append(missing, disabled.FeatureKey)
			}
		}
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Monthly Runtime is disabled",
			monthlyruntime.ManagedRuntimeEntitlementDenialDetails(providerID, monthlyruntime.EntitlementReasonFeatureDisabled, nil, missing))
	case errors.Is(err, monthlyruntime.ErrPowerTransitionInProgress):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Another start or stop of this managed server is still converging", monthlyRuntimeDay2Details(
				"managed_power_transition_in_progress", true,
				"A power change is still in progress",
				"Homelab Runtime is still converging the previous start or stop. No new provider action was dispatched.",
				"Wait until the server reports running or stopped, then retry."))
	case errors.Is(err, monthlyruntime.ErrPowerNotAdmitted):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This managed server cannot be started or stopped in its current state", monthlyRuntimeDay2Details(
				"managed_power_not_admitted", false,
				"Start or stop is not possible right now",
				"The server must be active under provider control with a pausable catalog profile. No provider action was dispatched.",
				"Refresh the server state; decommission is the only way to remove a server that cannot be started."))
	case errors.Is(err, monthlyruntime.ErrNodeChannelUnavailable):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The managed server could not be reached over its management channel", monthlyRuntimeDay2Details(
				"managed_node_channel_unavailable", true,
				"The server is not reachable right now",
				"Homelab Runtime could not open its management channel to the server, so no node change was made.",
				"Check that the server is running, then retry. If it stays unreachable, use reconnect."))
	case errors.Is(err, monthlyruntime.ErrBillingSuspended):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This managed server is suspended for billing and cannot be started", monthlyRuntimeDay2Details(
				"managed_runtime_billing_suspended", false,
				"This server is suspended",
				"The subscription for this server ended or its payment is disputed, so the server was stopped. Its data is kept for the export window.",
				"Settle the subscription to start it again, or request your export before the window ends."))
	case errors.Is(err, monthlyruntime.ErrExportWindowNotOpen):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"No export window is open for this server", monthlyRuntimeDay2Details(
				"managed_runtime_export_window_not_open", false,
				"No export window",
				"An export window opens only when the subscription for this server ends.",
				"Use backups to copy data from a running server."))
	case errors.Is(err, monthlyruntime.ErrExportWindowClosed):
		return httpx.Error(e, http.StatusGone, ksapi.ErrCodeNotFound,
			"The export window for this server has ended", monthlyRuntimeDay2Details(
				"managed_runtime_export_window_closed", false,
				"The export window has ended",
				"The 30-day export window after the end of the subscription is over.",
				"Contact kombify support if you need help."))
	case errors.Is(err, monthlyruntime.ErrBillingHoldUnavailable):
		// A billing hold that cannot be read refuses the start and the
		// export request; no store text crosses this boundary.
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The managed server's billing state could not be checked", monthlyRuntimeDay2Details(
				"managed_runtime_billing_hold_unavailable", true,
				"This action is not available right now",
				"Homelab Runtime could not confirm the billing state of this server. Nothing was changed.",
				"Retry in a moment. If it persists, contact kombify support."))
	case errors.Is(err, monthlyruntime.ErrEgressQuarantineHeld):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This managed server was stopped by kombify and cannot be started yet", monthlyRuntimeDay2Details(
				"managed_runtime_operator_hold", false,
				"This server is on hold",
				"kombify stopped this server while it reviews unusual activity. No provider action was dispatched.",
				"Contact kombify support to have the hold reviewed."))
	case errors.Is(err, monthlyruntime.ErrPanicStopUnavailable):
		// An operator hold that cannot be read refuses the start; no store or
		// node text crosses this boundary.
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The managed server's hold state could not be checked", monthlyRuntimeDay2Details(
				"managed_runtime_hold_unavailable", true,
				"The server cannot be started right now",
				"Homelab Runtime could not confirm whether kombify holds this server. No provider action was dispatched.",
				"Retry in a moment. If it persists, contact kombify support."))
	case errors.Is(err, monthlyruntime.ErrRuntimeStopped):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The managed server is stopped", monthlyRuntimeDay2Details(
				"managed_runtime_stopped", false,
				"The server is stopped",
				"This action needs a running server. No node change was made.",
				"Start the server first, then retry."))
	case errors.Is(err, monthlyruntime.ErrInvalidLease):
		return httpx.BadRequest(e, "Lease is not a monthly runtime lease")
	case errors.Is(err, monthlyruntime.ErrEnrollmentPending):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Monthly Runtime enrollment is not complete", nil)
	case errors.Is(err, monthlyruntime.ErrCustodyResolutionConfirmation):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Confirm that the provider resource was removed before resolving custody", nil)
	case errors.Is(err, monthlyruntime.ErrCustodyResolutionProviderManaged):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Provider-managed custody must be decommissioned through the managed lifecycle", nil)
	case errors.Is(err, monthlyruntime.ErrRuntimeClient):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Monthly Runtime runtime client is not configured", nil)
	case errors.Is(err, monthlyruntime.ErrCleanupReadbackUnavailable):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Managed runtime cleanup readback is temporarily unavailable", nil)
	case errors.Is(err, monthlyruntime.ErrRecreateConfirmationRequired):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Confirm that recreating provisions a new managed server generation", nil)
	case errors.Is(err, monthlyruntime.ErrRecreateNotReady):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Recreate becomes available after provider absence and capacity release are verified", nil)
	case errors.Is(err, monthlyruntime.ErrRecreateIntentInvalid):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The released generation does not contain a complete immutable recreate intent", nil)
	case errors.Is(err, monthlyruntime.ErrExecutionAuthorityInactive):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Managed runtime is not under active provider-control custody",
			// Shared by every monthly-runtime route, so it states the fact and no
			// route-specific next step.
			map[string]any{"reason_code": "managed_runtime_not_active", "retryable": false})
	case errors.Is(err, monthlyruntime.ErrNativeRuntimeActionUnsupported):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Managed runtime action is not supported by the active provider lifecycle",
			monthlyruntime.NativeRuntimeActionUnsupportedDetails(err))
	case errors.Is(err, vmleases.ErrNotFound):
		return httpx.NotFound(e, "Lease not found")
	case errors.Is(err, vmleases.ErrTenantRequired):
		return httpx.BadRequest(e, "tenant_id required")
	case errors.Is(err, vmleases.ErrResourceGenerationSuperseded):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Lease resource generation changed", nil)
	case errors.Is(err, vmleases.ErrResourceGenerationDigest):
		return httpx.BadRequest(e, "expected_resource_generation_digest must be a lowercase SHA-256 digest")
	default:
		// The edge replaces 5xx bodies, so the cause must also reach the logs.
		slog.Warn("monthly_runtime_operation_failed",
			"method", e.Request.Method, "path", e.Request.URL.Path, "error", err.Error())
		return httpx.Error(e, http.StatusBadGateway, ksapi.ErrCodeUnavailable, "Monthly Runtime operation failed", map[string]any{
			"reason_code": "monthly_runtime_operation_failed",
			"cause":       err.Error(),
		})
	}
}
