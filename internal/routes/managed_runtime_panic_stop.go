package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Operator panic stop (D-2026-12-03-04 section 6.1). Staff only: the caller is
// the Ed25519-bound homelab-operations service identity with the exact scope of
// the route, never a customer session. The monthly runtime service owns every
// decision; the handlers only decode, authorize and map outcomes.
const (
	ManagedRuntimePanicStopPath    = "/api/v1/internal/managed-runtime/panic-stop"
	ManagedRuntimePanicReleasePath = "/api/v1/internal/managed-runtime/panic-stop/release"

	ManagedRuntimePanicStopScope    = "homelab:managed-runtime-panic-stop"
	ManagedRuntimePanicReleaseScope = "homelab:managed-runtime-panic-release"

	ManagedRuntimePanicStaffCaller = SupportReplacementStaffCaller
)

// ManagedRuntimePanicController is the monthly runtime service's panic surface.
type ManagedRuntimePanicController interface {
	PanicStop(context.Context, monthlyruntime.PanicStopRequest) (monthlyruntime.PanicStopResult, error)
	ReleaseQuarantine(context.Context, monthlyruntime.ReleaseQuarantineRequest) (monthlyruntime.ReleaseQuarantineResult, error)
}

// ManagedRuntimePanicRouteConfig composes the panic routes.
type ManagedRuntimePanicRouteConfig struct {
	Controller ManagedRuntimePanicController
	// AuthConfig optionally overrides serviceauth.Apply for tests.
	AuthConfig *servicecall.Config
}

// RegisterManagedRuntimePanicRoutes registers the operator panic stop and its
// release. A nil controller registers nothing, so the surface does not exist
// on a composition that cannot honor it.
func RegisterManagedRuntimePanicRoutes(r *httpx.Router, cfg ManagedRuntimePanicRouteConfig) {
	if r == nil || cfg.Controller == nil {
		return
	}
	authorized := func(scope string, next func(http.ResponseWriter, *http.Request, ManagedRuntimePanicRouteConfig, *servicecall.Caller)) func(*httpx.Event) error {
		return staffServiceCallHandler(true, cfg.AuthConfig, "managed runtime panic stop", scope,
			[]string{ManagedRuntimePanicStaffCaller}, 4096,
			func(w http.ResponseWriter, request *http.Request, claims *servicecall.Caller) {
				next(w, request, cfg, claims)
			})
	}
	r.POST(ManagedRuntimePanicStopPath, authorized(ManagedRuntimePanicStopScope, serveManagedRuntimePanicStop))
	r.POST(ManagedRuntimePanicReleasePath, authorized(ManagedRuntimePanicReleaseScope, serveManagedRuntimePanicRelease))
}

// panicOperator is the identity journaled for the call: the signed on-behalf-of
// staff subject when present, otherwise the authenticated staff service.
func panicOperator(claims *servicecall.Caller) string {
	if claims.OnBehalfOf != nil && strings.TrimSpace(claims.OnBehalfOf.Sub) != "" {
		return strings.TrimSpace(claims.OnBehalfOf.Sub)
	}
	return claims.Service
}

func serveManagedRuntimePanicStop(w http.ResponseWriter, request *http.Request, cfg ManagedRuntimePanicRouteConfig, claims *servicecall.Caller) {
	if claims.Service != ManagedRuntimePanicStaffCaller {
		http.Error(w, "staff caller required", http.StatusForbidden)
		return
	}
	var body struct {
		TenantID       string `json:"tenantId"`
		LeaseID        string `json:"leaseId"`
		OwnerSubjectID string `json:"ownerSubjectId"`
		Reason         string `json:"reason"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 4096, &body) {
		return
	}
	result, err := cfg.Controller.PanicStop(request.Context(), monthlyruntime.PanicStopRequest{
		TenantID: body.TenantID, LeaseID: vmlease.LeaseID(strings.TrimSpace(body.LeaseID)),
		OwnerSubjectID: body.OwnerSubjectID, Operator: panicOperator(claims), Reason: body.Reason,
	})
	if err != nil {
		writePanicStopError(w, err)
		return
	}
	status := http.StatusOK
	if !result.OK() {
		// A partial panic stop is never reported as success; the body names
		// each server's outcome and a repeat call resumes the unfinished steps.
		status = http.StatusMultiStatus
	}
	writeSupportReplacementJSON(w, status, map[string]any{"ok": result.OK(), "result": result})
}

func serveManagedRuntimePanicRelease(w http.ResponseWriter, request *http.Request, cfg ManagedRuntimePanicRouteConfig, claims *servicecall.Caller) {
	if claims.Service != ManagedRuntimePanicStaffCaller {
		http.Error(w, "staff caller required", http.StatusForbidden)
		return
	}
	var body struct {
		TenantID string `json:"tenantId"`
		LeaseID  string `json:"leaseId"`
		Reason   string `json:"reason"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 4096, &body) {
		return
	}
	result, err := cfg.Controller.ReleaseQuarantine(request.Context(), monthlyruntime.ReleaseQuarantineRequest{
		TenantID: body.TenantID, LeaseID: vmlease.LeaseID(strings.TrimSpace(body.LeaseID)),
		Operator: panicOperator(claims), Reason: body.Reason,
	})
	if err != nil {
		writePanicStopError(w, err)
		return
	}
	writeSupportReplacementJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func writePanicStopError(w http.ResponseWriter, err error) {
	status, message := http.StatusInternalServerError, "panic stop failed"
	switch {
	case errors.Is(err, monthlyruntime.ErrPanicStopInvalid):
		status, message = http.StatusBadRequest, "invalid panic stop request"
	case errors.Is(err, monthlyruntime.ErrPanicStopUnavailable):
		status, message = http.StatusServiceUnavailable, "panic stop is unavailable"
	}
	// The body carries only the stable message and reason code: no provider,
	// node or database text crosses this boundary.
	writeSupportReplacementJSON(w, status, map[string]any{
		"ok": false, "error": message, "reason_code": monthlyruntime.PanicStopReasonCode(err),
	})
}
