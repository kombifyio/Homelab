package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// Hold decisions never enqueue a service operation. Only the original job
// owner who still operates this placement can release its failed attempt.
func (h *serviceRuntimeHandlers) updateHolds(e *httpx.Event) error {
	ctx := e.Request.Context()
	owner, ok := authenticatedUserID(e)
	actor := identity.FromContext(ctx)
	if !ok || actor == nil || !actor.IsAuthenticated() || actor.UserID != owner {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.services.update-holds")
	if err != nil {
		return err
	}
	if actor.OrgID != tenant {
		return httpx.NotFound(e, "Service not found")
	}
	if h.holds.DB == nil {
		return holdsUnavailable(e)
	}
	id := strings.TrimSpace(e.Request.PathValue("serviceId"))
	// Only persisted services can own an automatic update claim.
	service, err := h.store.GetServiceRuntime(ctx, tenant, id)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return holdsUnavailable(e)
	}
	if service == nil || service.ID != id || service.ServerID == "" {
		return httpx.NotFound(e, "Service not found")
	}
	stack, err := h.stacks.GetStack(ctx, tenant, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (stack == nil || stack.OwnerSubjectID != owner)) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return holdsUnavailable(e)
	}
	server, err := h.servers.GetServerRuntime(ctx, tenant, service.ServerID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (server == nil || server.StackID != service.StackID || !serverRuntimeOwnedBy(*server, owner))) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return holdsUnavailable(e)
	}
	if err := rejectServiceOffPinnedServer(e, service, e.Request.URL.Query().Get("expected_server_id")); err != nil {
		return err
	}
	scope := appupdateauthority.HoldScope{TenantID: tenant, ServerID: service.ServerID, ServiceID: id}
	if e.Request.Method == http.MethodGet {
		holds, err := h.holds.ApplicationHolds(ctx, scope)
		if err != nil {
			return holdsUnavailable(e)
		}
		e.Response.Header().Set("Cache-Control", "no-store")
		return httpx.Success(e, http.StatusOK, holds)
	}
	if err := authorizeInventoryServerOperate(ctx, h.policy, inventoryScope{tenantID: tenant, ownerID: owner, ownerVerified: true}, service.ServerID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	var req struct {
		ClaimID string `json:"claim_id"`
		Digest  string `json:"digest"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF || strings.TrimSpace(req.ClaimID) == "" || len(req.ClaimID) > 256 || strings.ContainsRune(req.ClaimID, 0) || !appupdateauthority.ValidHoldDigest(req.Digest) {
		return httpx.BadRequest(e, "Specify the failed update and its digest", nil)
	}
	err = h.holds.ReleaseApplicationHold(ctx, scope, req.ClaimID, req.Digest)
	if errors.Is(err, appupdateauthority.ErrNotAuthorized) {
		return httpx.NotFound(e, "Releasable update hold not found")
	}
	if err != nil {
		return holdsUnavailable(e)
	}
	return httpx.Success(e, http.StatusOK, map[string]bool{"released": true})
}

func holdsUnavailable(e *httpx.Event) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Automatic update history is unavailable", nil)
}
