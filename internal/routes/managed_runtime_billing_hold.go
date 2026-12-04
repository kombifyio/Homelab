package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Billing suspension of managed servers (D-2026-12-03-04 section 6.5). Cloud
// owns the billing facts and calls these routes as service identity "cloud";
// staff may call them as homelab-operations. Both are Ed25519-bound and
// scope-bound; no customer session reaches them. The monthly runtime service
// owns every decision.
const (
	ManagedRuntimeBillingSuspendPath   = "/api/v1/internal/managed-runtime/billing-suspension"
	ManagedRuntimeBillingReinstatePath = "/api/v1/internal/managed-runtime/billing-suspension/reinstate"

	ManagedRuntimeBillingSuspendScope   = "homelab:managed-runtime-billing-suspend"
	ManagedRuntimeBillingReinstateScope = "homelab:managed-runtime-billing-reinstate"

	ManagedRuntimeBillingCloudCaller = "cloud"
	ManagedRuntimeBillingStaffCaller = SupportReplacementStaffCaller
)

// ManagedRuntimeBillingController is the monthly runtime service's billing
// surface.
type ManagedRuntimeBillingController interface {
	SuspendForBilling(context.Context, monthlyruntime.BillingSuspendRequest) (monthlyruntime.BillingResult, error)
	ReinstateBilling(context.Context, monthlyruntime.BillingReinstateRequest) (monthlyruntime.BillingResult, error)
}

// ManagedRuntimeBillingRouteConfig composes the billing routes.
type ManagedRuntimeBillingRouteConfig struct {
	Controller ManagedRuntimeBillingController
	// AuthConfig optionally overrides serviceauth.Apply for tests.
	AuthConfig *servicecall.Config
}

// RegisterManagedRuntimeBillingRoutes registers billing suspension and
// reinstatement. A nil controller registers nothing.
func RegisterManagedRuntimeBillingRoutes(r *httpx.Router, cfg ManagedRuntimeBillingRouteConfig) {
	if r == nil || cfg.Controller == nil {
		return
	}
	callers := []string{ManagedRuntimeBillingCloudCaller, ManagedRuntimeBillingStaffCaller}
	authorized := func(scope string, next func(http.ResponseWriter, *http.Request, ManagedRuntimeBillingRouteConfig, *servicecall.Caller)) func(*httpx.Event) error {
		return staffServiceCallHandler(true, cfg.AuthConfig, "managed runtime billing suspension", scope, callers, 4096,
			func(w http.ResponseWriter, request *http.Request, claims *servicecall.Caller) {
				if claims.Service != ManagedRuntimeBillingCloudCaller && claims.Service != ManagedRuntimeBillingStaffCaller {
					http.Error(w, "billing caller required", http.StatusForbidden)
					return
				}
				next(w, request, cfg, claims)
			})
	}
	r.POST(ManagedRuntimeBillingSuspendPath, authorized(ManagedRuntimeBillingSuspendScope, serveManagedRuntimeBillingSuspend))
	r.POST(ManagedRuntimeBillingReinstatePath, authorized(ManagedRuntimeBillingReinstateScope, serveManagedRuntimeBillingReinstate))
}

func serveManagedRuntimeBillingSuspend(w http.ResponseWriter, request *http.Request, cfg ManagedRuntimeBillingRouteConfig, claims *servicecall.Caller) {
	var body struct {
		TenantID       string `json:"tenantId"`
		LeaseID        string `json:"leaseId"`
		OwnerSubjectID string `json:"ownerSubjectId"`
		Reason         string `json:"reason"`
		EndedAt        string `json:"endedAt"`
		Reference      string `json:"reference"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 4096, &body) {
		return
	}
	var endedAt time.Time
	if value := strings.TrimSpace(body.EndedAt); value != "" {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil || parsed.IsZero() {
			// A zero time would read as "now" downstream; an explicit end must
			// be a real date.
			writeBillingHoldError(w, monthlyruntime.ErrBillingHoldInvalid)
			return
		}
		endedAt = parsed
	}
	result, err := cfg.Controller.SuspendForBilling(request.Context(), monthlyruntime.BillingSuspendRequest{
		TenantID: body.TenantID, LeaseID: vmlease.LeaseID(strings.TrimSpace(body.LeaseID)),
		OwnerSubjectID: body.OwnerSubjectID, Reason: body.Reason, EndedAt: endedAt,
		Reference: body.Reference, Operator: panicOperator(claims),
	})
	writeBillingResult(w, result, err)
}

func serveManagedRuntimeBillingReinstate(w http.ResponseWriter, request *http.Request, cfg ManagedRuntimeBillingRouteConfig, claims *servicecall.Caller) {
	var body struct {
		TenantID       string `json:"tenantId"`
		LeaseID        string `json:"leaseId"`
		OwnerSubjectID string `json:"ownerSubjectId"`
		Reference      string `json:"reference"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 4096, &body) {
		return
	}
	result, err := cfg.Controller.ReinstateBilling(request.Context(), monthlyruntime.BillingReinstateRequest{
		TenantID: body.TenantID, LeaseID: vmlease.LeaseID(strings.TrimSpace(body.LeaseID)),
		OwnerSubjectID: body.OwnerSubjectID, Reference: body.Reference, Operator: panicOperator(claims),
	})
	writeBillingResult(w, result, err)
}

func writeBillingResult(w http.ResponseWriter, result monthlyruntime.BillingResult, err error) {
	if err != nil {
		writeBillingHoldError(w, err)
		return
	}
	status := http.StatusOK
	if !result.OK() {
		// A partial call is never reported as success; the body names each
		// server's outcome and a repeat call converges.
		status = http.StatusMultiStatus
	}
	writeSupportReplacementJSON(w, status, map[string]any{"ok": result.OK(), "result": result})
}

func writeBillingHoldError(w http.ResponseWriter, err error) {
	status, message := http.StatusInternalServerError, "billing suspension failed"
	switch {
	case errors.Is(err, monthlyruntime.ErrBillingHoldInvalid):
		status, message = http.StatusBadRequest, "invalid billing suspension request"
	case errors.Is(err, monthlyruntime.ErrBillingHoldUnavailable):
		status, message = http.StatusServiceUnavailable, "billing suspension is unavailable"
	}
	writeSupportReplacementJSON(w, status, map[string]any{
		"ok": false, "error": message, "reason_code": monthlyruntime.BillingHoldReasonCode(err),
	})
}
