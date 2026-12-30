package routes

import (
	"errors"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/workerauth"
	"strings"
	"time"
)

// authenticateRuntimeAgentCredential authenticates the worker's bearer
// credential only. It does not apply the host-key policy: callers that serve
// normal worker endpoints use authenticateRuntimeAgent, and only the identity
// token and bind endpoints authenticate the credential on its own.
func (h workerRouteHandlers) authenticateRuntimeAgentCredential(e *httpx.Event, id string, req workerInventoryRequest) (runtimeAgentAuthContext, bool) {
	var out runtimeAgentAuthContext
	token := bearerToken(e.Request)
	if token == "" {
		_ = httpx.Unauthorized(e, "Missing runtime agent token")
		return out, false
	}
	var authCtx runtimeAgentAuthContext
	var authenticated bool
	if claims, err := workerauth.Verify(workerauth.SecretFromEnv(), token, time.Now().UTC()); err == nil {
		authCtx, authenticated = h.authenticateSignedRuntimeAgent(e, id, req, token, claims)
	} else {
		authCtx, authenticated = h.authenticateOpaqueOrLegacyRuntimeAgent(e, id, req, token)
	}
	if !authenticated {
		return authCtx, false
	}
	if authCtx.Worker == nil {
		refusal := tenantguard.ExecutionRefusal(releasechannel.ErrTenantNotOwned)
		_ = httpx.Error(e, refusal.Status, refusal.Code, refusal.Message, refusal.Details)
		return out, false
	}
	return authCtx, true
}

func (h workerRouteHandlers) authenticateSignedRuntimeAgent(e *httpx.Event, id string, req workerInventoryRequest, token string, claims workerauth.Claims) (runtimeAgentAuthContext, bool) {
	var out runtimeAgentAuthContext
	if !validateRuntimeAgentClaims(e, id, req, claims) {
		return out, false
	}
	if h.wst == nil {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	}
	worker, getErr := h.wst.GetWorker(e.Request.Context(), claims.TenantID, id)
	switch {
	case errors.Is(getErr, controlplane.ErrNotFound), getErr == nil && worker == nil:
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	case getErr != nil:
		denyGuard(e, guardidentity.CodeIdentityUnavailable, "")
		return out, false
	}
	if !h.workerStatusAllowsAuthentication(e, *worker) {
		return out, false
	}
	if !validateRuntimeAgentWorkerBinding(e, *worker, claims, workerauth.SHA256Hex(token)) {
		return out, false
	}
	return runtimeAgentAuthContext{
		TenantID:       claims.TenantID,
		OwnerID:        claims.OwnerID,
		StackID:        claims.StackID,
		LeaseID:        claims.LeaseID,
		ServerID:       claims.ServerID,
		RuntimeAgentID: claims.RuntimeAgentID,
		Worker:         worker,
	}, true
}

func (h workerRouteHandlers) authenticateOpaqueOrLegacyRuntimeAgent(e *httpx.Event, id string, req workerInventoryRequest, token string) (runtimeAgentAuthContext, bool) {
	var out runtimeAgentAuthContext
	// A token that declares the signed wire format must never fall through to
	// the stateful hash path. Otherwise expiry or a signing-secret rotation can
	// be bypassed whenever the exact old token hash still exists on the worker.
	if workerauth.IsSignedToken(token) {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	}
	// Reject malformed tokens in our reserved namespace. Only well-formed
	// opaque credentials and explicit pre-tsra legacy credentials may use the
	// exact-hash compatibility path below.
	if strings.HasPrefix(strings.TrimSpace(token), "tsra.") && !workerauth.IsOpaqueToken(token) {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	}
	if h.wst == nil {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	}
	tenantID := firstNonEmpty(req.TenantID, runtimeAgentTenantIDFromRequest(e))
	if tenantID == "" {
		_ = httpx.Unauthorized(e, "Runtime agent tenant is required")
		return out, false
	}
	worker, err := h.wst.GetWorker(e.Request.Context(), tenantID, id)
	switch {
	case errors.Is(err, controlplane.ErrNotFound), err == nil && worker == nil:
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	case err != nil:
		denyGuard(e, guardidentity.CodeIdentityUnavailable, "")
		return out, false
	}
	tokenHash := workerauth.SHA256Hex(token)
	if !workerAcceptsRuntimeAgentToken(*worker, tokenHash) {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return out, false
	}
	if !h.workerStatusAllowsAuthentication(e, *worker) {
		return out, false
	}
	return runtimeAgentAuthContext{
		TenantID:       worker.TenantID,
		OwnerID:        worker.OwnerSubjectID,
		StackID:        worker.StackID,
		LeaseID:        runtimeLeaseIDFromMetadata(worker.Capabilities),
		ServerID:       stringFromAny(worker.Capabilities[workerFieldServerID]),
		RuntimeAgentID: worker.ID,
		Worker:         worker,
	}, true
}

func validateRuntimeAgentWorkerBinding(e *httpx.Event, worker controlplane.Worker, claims workerauth.Claims, tokenHash string) bool {
	if worker.ID != claims.RuntimeAgentID || worker.TenantID != claims.TenantID {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return false
	}
	if worker.OwnerSubjectID != "" && worker.OwnerSubjectID != claims.OwnerID {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return false
	}
	if worker.StackID != claims.StackID {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return false
	}
	if storedHash := stringFromAny(worker.Resources["agent_token_sha256"]); storedHash != "" && storedHash != tokenHash {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return false
	}
	if leaseID := runtimeLeaseIDFromMetadata(worker.Capabilities); leaseID != "" && leaseID != claims.LeaseID {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return false
	}
	if serverID := stringFromAny(worker.Capabilities["server_id"]); serverID != "" && serverID != claims.ServerID {
		_ = httpx.Unauthorized(e, "Invalid runtime agent token")
		return false
	}
	return true
}

func validateRuntimeAgentClaims(e *httpx.Event, id string, req workerInventoryRequest, claims workerauth.Claims) bool {
	if claims.RuntimeAgentID != id || (req.RuntimeAgentID != "" && req.RuntimeAgentID != id) {
		_ = httpx.Forbidden(e, "Runtime agent token does not match worker")
		return false
	}
	if claims.LeaseID != "" && (claims.OwnerID == "" || claims.StackID == "" || claims.ServerID != runtimeidentity.LeaseServerID(claims.LeaseID)) {
		_ = httpx.Forbidden(e, "Runtime agent token has an invalid managed lease binding")
		return false
	}
	if req.TenantID != "" && req.TenantID != claims.TenantID {
		_ = httpx.Forbidden(e, "Runtime agent token does not match tenant")
		return false
	}
	if req.OwnerID != "" && req.OwnerID != claims.OwnerID {
		_ = httpx.Forbidden(e, "Runtime agent token does not match owner")
		return false
	}
	return validateRuntimeAgentPlacementClaims(e, req, claims)
}

func validateRuntimeAgentPlacementClaims(e *httpx.Event, req workerInventoryRequest, claims workerauth.Claims) bool {
	if req.StackID != "" && req.StackID != claims.StackID {
		_ = httpx.Forbidden(e, "Runtime agent token does not match stack")
		return false
	}
	if req.LeaseID != "" && req.LeaseID != claims.LeaseID {
		_ = httpx.Forbidden(e, "Runtime agent token does not match lease")
		return false
	}
	if req.ServerID != "" && req.ServerID != claims.ServerID {
		_ = httpx.Forbidden(e, "Runtime agent token does not match server")
		return false
	}
	return true
}

// bindInventoryToRuntimeAuthority removes request-controlled placement fields
// once authentication has succeeded. Service inventory belongs to the signed
// agent's stack; an agent must never move a service by submitting owner_stack.
// guardInventoryConflictReason reduces an admission conflict to the bounded,
// secret-free invariant name the store reported. The store never puts observed
// values into these messages, only the binding or position that disagreed, so
// the reason is safe to hand back to the runtime agent that caused it.
func guardInventoryConflictReason(err error) string {
	if err == nil {
		return ""
	}
	reason := err.Error()
	if _, remainder, found := strings.Cut(reason, ": "); found {
		reason = remainder
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > 200 {
		reason = reason[:200]
	}
	return reason
}

func bindInventoryToRuntimeAuthority(req *workerInventoryRequest, authCtx runtimeAgentAuthContext) {
	if req == nil {
		return
	}
	req.TenantID = authCtx.TenantID
	req.OwnerID = authCtx.OwnerID
	req.StackID = authCtx.StackID
	req.LeaseID = authCtx.LeaseID
	req.ServerID = authCtx.ServerID
	req.RuntimeAgentID = authCtx.RuntimeAgentID
	for index := range req.Services {
		req.Services[index].OwnerStack = authCtx.StackID
	}
}

func runtimeAgentTenantIDFromRequest(e *httpx.Event) string {
	if e == nil || e.Request == nil {
		return ""
	}
	return firstNonEmpty(
		e.Request.Header.Get("X-Kombify-Tenant-ID"),
		e.Request.Header.Get("X-Homelab-Tenant-ID"),
		e.Request.URL.Query().Get("tenant_id"),
	)
}

func workerAcceptsRuntimeAgentToken(worker controlplane.Worker, tokenHash string) bool {
	if tokenHash == "" {
		return false
	}
	// Once a worker has a dedicated runtime-agent credential, it is the sole
	// authority. Worker.TokenHash is the redeemed pairing-token hash; falling
	// back to it here would keep a used or expired one-time secret valid and
	// would also bypass an agent-credential rotation.
	if agentHash := strings.TrimSpace(stringFromAny(worker.Resources["agent_token_sha256"])); agentHash != "" {
		return agentHash == tokenHash
	}
	// Compatibility for workers created before dedicated agent credentials were
	// persisted. New registrations always populate agent_token_sha256.
	return strings.TrimSpace(worker.TokenHash) == tokenHash
}
