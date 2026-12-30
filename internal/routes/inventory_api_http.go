package routes

import (
	"context"
	"errors"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/api/toolmanifest"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"net/http"
	"strings"
)

func (h inventoryHandlers) httpServerSummary(e *httpx.Event) error {
	if err := rejectInventorySummaryScopeOverrides(e); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	action := InventoryActionRead
	if e.Request.URL.Path == "/v1/ril/servers/summary" {
		action = InventoryActionRILRead
	}
	result, err := h.app.serverSummary(e.Request.Context(), scope, action)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, max-age=60")
	return httpx.Success(e, http.StatusOK, result)
}

func serveToolManifest(e *httpx.Event) error {
	e.Response.Header().Set("Content-Type", "application/json; charset=utf-8")
	e.Response.Header().Set("Cache-Control", "public, max-age=300")
	return e.Blob(http.StatusOK, "application/json; charset=utf-8", toolmanifest.Raw)
}

func (h inventoryHandlers) httpListServers(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, map[string]bool{inventoryCursorField: true, inventoryLimitField: true}); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	// The fresh person's own Journey D read declares the correlation the
	// product's signed reader later binds its step receipts to.
	RecordJourneyDBinding(e.Request.Context(), h.journey, e.Request.Header, scope.tenantID, scope.ownerID)
	page, err := inventoryPageFromQuery(e.Request.URL.Query())
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	// The public RIL roster is the named companion of /v1/ril/servers/summary:
	// a principal that may read the RIL availability view (homelab.ril.read)
	// must also be able to name its own servers. Gating it on the broader
	// inventory-read entitlement left RIL-only principals with a count they
	// could not resolve to a server, so the Companion could never act.
	action := InventoryActionRead
	if e.Request.URL.Path == "/v1/ril/servers" {
		action = InventoryActionRILRead
	}
	result, err := h.app.listServersAs(e.Request.Context(), scope, page, action)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpServerHealth(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	result, err := h.app.serverHealth(e.Request.Context(), scope, e.Request.PathValue("serverId"))
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpServerPorts(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	result, err := h.app.serverPorts(e.Request.Context(), scope, e.Request.PathValue("serverId"))
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpListServices(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, map[string]bool{inventoryServerIDField: true, inventoryNameField: true, inventoryCursorField: true, inventoryLimitField: true}); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	page, err := inventoryPageFromQuery(e.Request.URL.Query())
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	result, err := h.app.listServices(e.Request.Context(), scope, e.Request.URL.Query().Get(inventoryServerIDField), page)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpServerAccessContext(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	serverID := e.Request.PathValue("serverId")
	result, err := h.app.serverAccessContext(e.Request.Context(), h.app.verifyServerOwner(e.Request.Context(), scope, serverID), serverID)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func inventoryScopeFromEvent(e *httpx.Event) (inventoryScope, error) {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return inventoryScope{}, &inventoryError{status: http.StatusUnauthorized, reasonCode: "authentication_required", message: "Authentication required"}
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.inventory.read")
	if tenantErr != nil || strings.TrimSpace(tenantID) == "" {
		return inventoryScope{}, &inventoryError{status: http.StatusForbidden, reasonCode: "tenant_context_missing", message: "Tenant context required"}
	}
	scope := inventoryScope{tenantID: strings.TrimSpace(tenantID), ownerID: strings.TrimSpace(ownerID)}
	if tenantguard.Active() {
		if household := householdOwnerFromEvent(e); household != "" && household != scope.ownerID {
			if !validHouseholdOwnerSubject(household) {
				return inventoryScope{}, &inventoryError{status: http.StatusBadRequest, reasonCode: "household_owner_invalid", message: "Household owner is invalid"}
			}
			scope.householdOwnerID = household
			scope.tenantID = householdOwnerTenantID(household)
		}
	}
	return scope, nil
}

// authorizeInventoryServerOperate is the shared fail-closed operate gate for
// server-scoped mutations that sit outside the inventory read API.
func authorizeInventoryServerOperate(ctx context.Context, policy InventoryPolicy, scope inventoryScope, serverID string) error {
	if policy == nil {
		return &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_policy_unavailable", message: "Inventory policy unavailable"}
	}
	_, err := (&inventoryApplication{policy: policy}).authorize(ctx, scope, InventoryActionOperate, controlplane.InventoryReadTargetServer, serverID)
	return err
}

// authorizeOwnerServerOperate is the operate gate for the server's own owner:
// when the owner-scoped store read confirms the authenticated subject owns the
// server in the tenant, the policy authorizes without a per-server relationship
// grant. Anyone else, including a household member naming an owner, takes the
// policy's grant path unchanged, and a server that is not the caller's is
// denied by that path.
func authorizeOwnerServerOperate(ctx context.Context, policy InventoryPolicy, servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}, scope inventoryScope, serverID string) error {
	if servers != nil && scope.householdOwnerID == "" {
		server, err := servers.GetServerRuntime(ctx, scope.tenantID, strings.TrimSpace(serverID))
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			if errors.Is(err, tenantdb.ErrContextMismatch) {
				return inventoryStoreError(err)
			}
			// An unread owner is neither a denial nor a missing plan.
			return &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_store_unavailable", message: "Inventory unavailable", cause: err}
		}
		if server != nil && serverRuntimeOwnedBy(*server, scope.ownerID) {
			scope.ownerVerified = true
		}
	}
	return authorizeInventoryServerOperate(ctx, policy, scope, serverID)
}

// authorizeOwnerServerWithoutPlan is the gate for what a server's own owner
// does without a plan: the backup, with its drives and the home they belong to
// (workspace D-2026-12-21-17), a security update, and undoing or closing a
// change. The owner in person needs nothing but the server. Everyone else,
// above all an agent, a delegated token or a tool key, and the shared demo
// account take the operate gate.
func authorizeOwnerServerWithoutPlan(ctx context.Context, policy InventoryPolicy, servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}, scope inventoryScope, serverID string) error {
	if servers != nil && scope.householdOwnerID == "" && (middleware.OwnerInPerson(ctx) || middleware.JobWithoutPlan(ctx)) && !preenrollment.AgentCall(ctx) &&
		!demoguard.IsDemoSubject(scope.tenantID, scope.ownerID) {
		if server, err := servers.GetServerRuntime(ctx, scope.tenantID, strings.TrimSpace(serverID)); err == nil && server != nil && serverRuntimeOwnedBy(*server, scope.ownerID) {
			return nil
		}
	}
	return authorizeOwnerServerOperate(ctx, policy, servers, scope, serverID)
}

func rejectInventoryScopeOverrides(e *httpx.Event, allowed map[string]bool) error {
	for key := range e.Request.URL.Query() {
		if allowed != nil && allowed[key] {
			continue
		}
		return &inventoryError{status: http.StatusBadRequest, reasonCode: "unsupported_query_parameter", message: "Unsupported inventory query parameter"}
	}
	return nil
}

func rejectInventorySummaryScopeOverrides(e *httpx.Event) error {
	for key, values := range e.Request.URL.Query() {
		if key != "tenant" || len(values) != 1 || strings.TrimSpace(values[0]) == "" {
			return &inventoryError{status: http.StatusBadRequest, reasonCode: "unsupported_query_parameter", message: "Unsupported inventory query parameter"}
		}
		if values[0] != requestExplicitTenantID(e) {
			return &inventoryError{status: http.StatusForbidden, reasonCode: "tenant_scope_mismatch", message: "Tenant scope does not match authenticated context"}
		}
	}
	return nil
}

func writeInventoryHTTPError(e *httpx.Event, err error) error {
	var inventoryErr *inventoryError
	if errors.As(err, &inventoryErr) && inventoryErr.cause != nil && inventoryErr.status >= http.StatusInternalServerError {
		// The answer is a deliberately generic "unavailable"; keep the cause the
		// store or the policy returned next to it.
		httpx.RecordDependencyFailure(e, "inventory."+inventoryErr.reasonCode, inventoryErr.cause)
	}
	if !errors.As(err, &inventoryErr) {
		return httpx.Reject(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Inventory unavailable", map[string]any{inventoryReasonCodeField: "inventory_unavailable"})
	}
	if inventoryErr.reasonCode == "tenant_context_missing" {
		// Full FEATURE-ENTITLEMENT-UX envelope; keeps reason_code stable.
		return tenantguard.Denial("homelab.inventory.read")
	}
	if errors.Is(err, tenantguard.ErrPlanRequired) || errors.Is(err, tenantguard.ErrOwnerDecides) {
		return tenantguard.ExecutionRefusal(err)
	}
	details := map[string]any{inventoryReasonCodeField: inventoryErr.reasonCode}
	if inventoryErr.reasonCode == "tenant_context_mismatch" {
		details["retryable"] = false
	}
	switch inventoryErr.status {
	case http.StatusUnauthorized:
		return httpx.Reject(e, inventoryErr.status, ksapi.ErrCodeUnauthorized, inventoryErr.message, details)
	case http.StatusForbidden:
		return httpx.Reject(e, inventoryErr.status, ksapi.ErrCodeForbidden, inventoryErr.message, details)
	case http.StatusNotFound:
		return httpx.Reject(e, inventoryErr.status, ksapi.ErrCodeNotFound, inventoryErr.message, details)
	case http.StatusBadRequest:
		return httpx.Reject(e, inventoryErr.status, ksapi.ErrCodeBadRequest, inventoryErr.message, details)
	case http.StatusServiceUnavailable:
		return httpx.Reject(e, inventoryErr.status, ksapi.ErrCodeInternal, "Inventory unavailable", details)
	default:
		return httpx.Reject(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Inventory unavailable", details)
	}
}
