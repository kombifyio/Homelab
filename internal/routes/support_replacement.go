package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

const (
	SupportReplacementAuthorizePath = "/api/v1/internal/managed-runtime/support-replacements/authorize"
	SupportReplacementWithdrawPath  = "/api/v1/internal/managed-runtime/support-replacements/withdraw"
	SupportReplacementCountsPath    = "/api/v1/internal/managed-runtime/support-replacements/counts"
	SupportReplacementRunPath       = "/api/v1/internal/managed-runtime/support-replacements/run"
	SupportReplacementListPath      = "/api/v1/internal/managed-runtime/support-replacements"

	SupportReplacementAuthorizeScope = "homelab:support-replacement-authorize"
	SupportReplacementOperateScope   = "homelab:support-replacement-operate"
	SupportReplacementReadScope      = "homelab:support-replacement-read"

	SupportReplacementStaffCaller = "homelab-operations"

	supportReplacementNotOpen = "memory_upgrade_not_open"
	supportReplacementReport  = 7 * 24 * time.Hour
)

type SupportReplacementController interface {
	Authorize(ctx context.Context, req providercontrol.AuthorizeSupportReplacementRequest) (providercontrol.SupportReplacementRecord, error)
	Withdraw(ctx context.Context, tenantID, replacementID string) (providercontrol.SupportReplacementRecord, error)
	Counts(ctx context.Context, from, to time.Time) (providercontrol.SupportReplacementCounts, error)
	Get(ctx context.Context, tenantID, replacementID string) (providercontrol.SupportReplacementRecord, error)
	List(ctx context.Context, tenantID, phase string) ([]providercontrol.SupportReplacementRecord, error)
	EnqueueRun(ctx context.Context, tenantID, ownerID, stackID, replacementID, idempotencyKey string, forcePreWriteRollback bool, reason string) (string, error)
	ReconcileConflict(ctx context.Context, tenantID, replacementID, targetPhase, reason string) (providercontrol.SupportReplacementRecord, error)
}

type SupportReplacementRouteConfig struct {
	Controller SupportReplacementController
	// Open admits new offers and runs; a signed service call carries no flag
	// decision, so these are opened by the deployment. Reads, withdrawals and
	// recovery of a started move never need it.
	Open bool
	// AuthConfig optionally overrides serviceauth.Apply for tests.
	AuthConfig *servicecall.Config
}

func RegisterSupportReplacementRoutes(r *httpx.Router, cfg SupportReplacementRouteConfig) {
	if r == nil {
		return
	}
	staff := []string{SupportReplacementStaffCaller}
	r.POST(SupportReplacementAuthorizePath, supportReplacementAuthorizedHandler(cfg, SupportReplacementAuthorizeScope, staff, 8192, serveSupportReplacementAuthorize))
	r.POST(SupportReplacementWithdrawPath, supportReplacementAuthorizedHandler(cfg, SupportReplacementOperateScope, staff, 4096, serveSupportReplacementWithdraw))
	r.POST(SupportReplacementRunPath, supportReplacementAuthorizedHandler(cfg, SupportReplacementOperateScope, staff, 4096, serveSupportReplacementRun))
	r.GET(SupportReplacementListPath, supportReplacementAuthorizedHandler(cfg, SupportReplacementReadScope, staff, 1024, serveSupportReplacementList))
	r.GET(SupportReplacementCountsPath, supportReplacementAuthorizedHandler(cfg, SupportReplacementReadScope, staff, 1024, serveSupportReplacementCounts))
}

func supportReplacementAuthorizedHandler(
	cfg SupportReplacementRouteConfig,
	scope string,
	callers []string,
	maxBody int64,
	next func(http.ResponseWriter, *http.Request, SupportReplacementRouteConfig, *servicecall.Caller),
) func(*httpx.Event) error {
	return staffServiceCallHandler(cfg.Controller != nil, cfg.AuthConfig, "support replacement", scope, callers, maxBody,
		func(w http.ResponseWriter, request *http.Request, claims *servicecall.Caller) {
			next(w, request, cfg, claims)
		})
}

// staffServiceCallHandler is the Ed25519-bound, scope-bound, short-lived
// service-call guard of the private operator routes. available false answers
// 503 before any authentication; authOverride replaces serviceauth.Apply in
// tests. label names the surface in the 503 text.
func staffServiceCallHandler(
	available bool,
	authOverride *servicecall.Config,
	label string,
	scope string,
	callers []string,
	maxBody int64,
	next func(http.ResponseWriter, *http.Request, *servicecall.Caller),
) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		if !available {
			http.Error(e.Response, label+" route unavailable", http.StatusServiceUnavailable)
			return nil
		}
		var auth servicecall.Config
		if authOverride != nil {
			auth = *authOverride
		} else {
			applied, err := serviceauth.Apply(servicecall.Config{
				ServiceName:    "homelab",
				Enabled:        true,
				RequireEd25519: true,
				AllowedCallers: callers,
			})
			if err != nil {
				http.Error(e.Response, label+" auth unavailable", http.StatusServiceUnavailable)
				return nil
			}
			auth = applied
		}
		auth.ServiceName = "homelab"
		auth.Enabled = true
		auth.RequireEd25519 = true
		auth.AllowedCallers = callers
		auth.Secret, auth.SecretNext = "", ""

		servicecall.RequireBoundServiceAuth(servicecall.BoundRequestConfig{
			Config:        auth,
			RequiredScope: scope,
			MaxBodyBytes:  maxBody,
		})(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			claims := servicecall.FromContext(request.Context())
			if claims == nil || claims.ExpiresAt.Sub(claims.IssuedAt) <= 0 || claims.ExpiresAt.Sub(claims.IssuedAt) > time.Minute {
				http.Error(w, "identity denied", http.StatusForbidden)
				return
			}
			next(w, request, claims)
		})).ServeHTTP(e.Response, e.Request)
		return nil
	}
}

func serveSupportReplacementAuthorize(w http.ResponseWriter, request *http.Request, cfg SupportReplacementRouteConfig, claims *servicecall.Caller) {
	if claims.Service != SupportReplacementStaffCaller {
		http.Error(w, "staff caller required", http.StatusForbidden)
		return
	}
	if !cfg.Open {
		writeSupportReplacementNotOpen(w)
		return
	}
	var body struct {
		TenantID               string `json:"tenantId"`
		ReplacementID          string `json:"replacementId"`
		OwnerSubjectID         string `json:"ownerSubjectId"`
		StackID                string `json:"stackId"`
		SourceLeaseID          string `json:"sourceLeaseId"`
		CaseRef                string `json:"caseRef"`
		Reason                 string `json:"reason"`
		ReasonCategory         string `json:"reasonCategory"`
		OwnerDecisionRef       string `json:"ownerDecisionRef"`
		AuthorizedBy           string `json:"authorizedBy"`
		EvidenceRef            string `json:"evidenceRef"`
		IdempotencyKey         string `json:"idempotencyKey"`
		NoChargeConfirmed      bool   `json:"noChargeConfirmed"`
		TargetProvider         string `json:"targetProvider"`
		TargetPackageID        string `json:"targetPackageId"`
		TargetVariantName      string `json:"targetVariantName"`
		TargetProductSlug      string `json:"targetProductSlug"`
		TargetExecutionProfile string `json:"targetExecutionProfile"`
		TargetProviderProfile  string `json:"targetProviderProfile"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 8192, &body) {
		return
	}
	rec, err := cfg.Controller.Authorize(request.Context(), providercontrol.AuthorizeSupportReplacementRequest{
		TenantID:               body.TenantID,
		ReplacementID:          body.ReplacementID,
		OwnerSubjectID:         body.OwnerSubjectID,
		StackID:                body.StackID,
		SourceLeaseID:          body.SourceLeaseID,
		CaseRef:                body.CaseRef,
		Reason:                 body.Reason,
		ReasonCategory:         body.ReasonCategory,
		OwnerDecisionRef:       body.OwnerDecisionRef,
		AuthorizedBy:           body.AuthorizedBy,
		EvidenceRef:            body.EvidenceRef,
		IdempotencyKey:         body.IdempotencyKey,
		NoChargeConfirmed:      body.NoChargeConfirmed,
		TargetProvider:         body.TargetProvider,
		TargetPackageID:        body.TargetPackageID,
		TargetVariantName:      body.TargetVariantName,
		TargetProductSlug:      body.TargetProductSlug,
		TargetExecutionProfile: body.TargetExecutionProfile,
		TargetProviderProfile:  body.TargetProviderProfile,
	})
	if err != nil {
		writeSupportReplacementError(w, err)
		return
	}
	status := http.StatusOK
	if rec.Created {
		status = http.StatusCreated
	}
	writeSupportReplacementJSON(w, status, map[string]any{"ok": true, "replacement": rec})
}

func serveSupportReplacementWithdraw(w http.ResponseWriter, request *http.Request, cfg SupportReplacementRouteConfig, _ *servicecall.Caller) {
	var body struct {
		TenantID      string `json:"tenantId"`
		ReplacementID string `json:"replacementId"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 4096, &body) {
		return
	}
	rec, err := cfg.Controller.Withdraw(request.Context(), body.TenantID, body.ReplacementID)
	if err != nil {
		writeSupportReplacementError(w, err)
		return
	}
	writeSupportReplacementJSON(w, http.StatusOK, map[string]any{"ok": true, "replacement": rec})
}

func serveSupportReplacementCounts(w http.ResponseWriter, request *http.Request, cfg SupportReplacementRouteConfig, _ *servicecall.Caller) {
	to := time.Now().UTC()
	from := to.Add(-supportReplacementReport)
	for name, at := range map[string]*time.Time{"from": &from, "to": &to} {
		if raw := request.URL.Query().Get(name); raw != "" {
			parsed, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				http.Error(w, name+" must be an RFC 3339 time", http.StatusBadRequest)
				return
			}
			*at = parsed
		}
	}
	counts, err := cfg.Controller.Counts(request.Context(), from, to)
	if err != nil {
		writeSupportReplacementError(w, err)
		return
	}
	writeSupportReplacementJSON(w, http.StatusOK, map[string]any{"ok": true, "counts": counts})
}

func serveSupportReplacementRun(w http.ResponseWriter, request *http.Request, cfg SupportReplacementRouteConfig, claims *servicecall.Caller) {
	if claims.Service != SupportReplacementStaffCaller {
		http.Error(w, "staff caller required", http.StatusForbidden)
		return
	}
	var body struct {
		TenantID              string `json:"tenantId"`
		ReplacementID         string `json:"replacementId"`
		OwnerSubjectID        string `json:"ownerSubjectId"`
		IdempotencyKey        string `json:"idempotencyKey"`
		ForcePreWriteRollback bool   `json:"forcePreWriteRollback"`
		ReconcilePhase        string `json:"reconcilePhase"`
		Reason                string `json:"reason"`
	}
	if !decodeStrictSupportJSON(w, request.Body, 4096, &body) {
		return
	}
	if strings.TrimSpace(body.ReconcilePhase) != "" {
		rec, err := cfg.Controller.ReconcileConflict(request.Context(), body.TenantID, body.ReplacementID, body.ReconcilePhase, body.Reason)
		if err != nil {
			writeSupportReplacementError(w, err)
			return
		}
		writeSupportReplacementJSON(w, http.StatusOK, map[string]any{"ok": true, "replacement": rec})
		return
	}
	if !cfg.Open && !body.ForcePreWriteRollback {
		writeSupportReplacementNotOpen(w)
		return
	}
	if strings.TrimSpace(body.IdempotencyKey) == "" {
		http.Error(w, "idempotencyKey is required", http.StatusBadRequest)
		return
	}
	rec, err := cfg.Controller.Get(request.Context(), body.TenantID, body.ReplacementID)
	if err != nil {
		writeSupportReplacementError(w, err)
		return
	}
	if owner := strings.TrimSpace(body.OwnerSubjectID); owner != "" && owner != rec.OwnerSubjectID {
		http.Error(w, "owner mismatch", http.StatusConflict)
		return
	}
	jobID, err := cfg.Controller.EnqueueRun(
		request.Context(), rec.TenantID, rec.OwnerSubjectID, rec.StackID,
		rec.ReplacementID, body.IdempotencyKey, body.ForcePreWriteRollback, body.Reason,
	)
	if err != nil {
		writeSupportReplacementError(w, err)
		return
	}
	writeSupportReplacementJSON(w, http.StatusAccepted, map[string]any{"ok": true, "job_id": jobID, "replacement": rec})
}

func serveSupportReplacementList(w http.ResponseWriter, request *http.Request, cfg SupportReplacementRouteConfig, _ *servicecall.Caller) {
	q := request.URL.Query()
	tenantID := strings.TrimSpace(q.Get("tenantId"))
	replacementID := strings.TrimSpace(q.Get("replacementId"))
	phase := strings.TrimSpace(q.Get("phase"))
	if tenantID == "" {
		http.Error(w, "tenantId query parameter is required", http.StatusBadRequest)
		return
	}
	if replacementID != "" {
		rec, err := cfg.Controller.Get(request.Context(), tenantID, replacementID)
		if err != nil {
			writeSupportReplacementError(w, err)
			return
		}
		writeSupportReplacementJSON(w, http.StatusOK, map[string]any{"ok": true, "replacement": rec})
		return
	}
	items, err := cfg.Controller.List(request.Context(), tenantID, phase)
	if err != nil {
		writeSupportReplacementError(w, err)
		return
	}
	writeSupportReplacementJSON(w, http.StatusOK, map[string]any{"ok": true, "replacements": items})
}

func decodeStrictSupportJSON(w http.ResponseWriter, body io.Reader, maxBytes int64, dst any) bool {
	decoder := json.NewDecoder(io.LimitReader(body, maxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

func writeSupportReplacementError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, providercontrol.ErrInvalidRequest):
		status = http.StatusBadRequest
	case errors.Is(err, providercontrol.ErrOperationNotFound):
		status = http.StatusNotFound
	case errors.Is(err, providercontrol.ErrNativeAdmissionConflict):
		status = http.StatusConflict
	case errors.Is(err, providercontrol.ErrProfileUnavailable):
		status = http.StatusServiceUnavailable
	}
	body := map[string]any{"ok": false, "error": err.Error()}
	var refusal *providercontrol.SupportReplacementRefusal
	if errors.As(err, &refusal) {
		body["code"] = refusal.Code
	}
	writeSupportReplacementJSON(w, status, body)
}

func writeSupportReplacementNotOpen(w http.ResponseWriter) {
	writeSupportReplacementJSON(w, http.StatusConflict, map[string]any{
		"ok": false, "code": supportReplacementNotOpen, "error": "memory upgrades are not open in this deployment",
	})
}

func writeSupportReplacementJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
