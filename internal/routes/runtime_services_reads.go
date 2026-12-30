package routes

import (
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func (h *serviceRuntimeHandlers) list(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.list")
	if tenantErr != nil {
		return tenantErr
	}
	if err := checkCreationScope(e, tenantID, ownerID); err != nil {
		return err
	}
	stackID := strings.TrimSpace(e.Request.URL.Query().Get("kit_deployment_id"))
	serverID := strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	page := h.readPage(e, tenantID, stackID)
	ownedStacks, err := h.ownedStackIDs(e, page, tenantID, ownerID, isInstanceOwner)
	if err != nil {
		return err
	}
	if stackID != "" && !ownedStacks[stackID] {
		return httpx.NotFound(e, "Stack not found")
	}
	rows, err := h.pageRuntimes(e, page, tenantID, stackID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.list.runtimes", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	servers, serverMapErr := h.serverMap(e, page, tenantID, stackID)
	if serverMapErr != nil {
		httpx.RecordDependencyFailure(e, "services.list.server_map", serverMapErr)
		// The server aggregate is the placement authority. Returning an empty
		// map here would turn a tenant/FGA/store outage into a false offline
		// service fleet, so preserve it as a typed unavailable state instead.
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	rows = projectDeclaredServiceControls(rows, servers)
	items := make([]serviceRuntimeResponse, 0, len(rows))
	response := h.responseForRequest(h.withStackedRows(withOwnApplicationNames(authenticatedRequestContext(e), rows), rows))
	for _, row := range rows {
		if !ownedStacks[row.StackID] || serviceLeftOutOfLists(row) {
			continue
		}
		server := servers[row.ServerID]
		if serviceregistry.NormalizePlacement(row.ServerID, row.Placement).TargetKind == serviceregistry.TargetKindServer &&
			(server == nil || controlplane.ServerHiddenFromCurrentInventory(*server)) {
			continue
		}
		canonicalID := row.ServerID
		if server != nil {
			canonicalID = server.ID
		}
		if serverID != "" && canonicalID != serverID {
			continue
		}
		items = append(items, response(row, server))
	}
	validator := make([]serviceRuntimeResponse, len(items))
	for i, item := range items {
		validator[i] = item.withoutElapsedCounters()
	}
	return httpx.ConditionalSuccess(e, items, validator)
}

// withoutElapsedCounters clears `placement.freshness.age_seconds`, the clock
// minus a timestamp the response also carries (`health.observed_at`, or
// `placement.observed_at` for a managed workload). It is served as-is but
// excluded from the response validator, because it changes every second and
// would make a conditional read of an unchanged service never match.
func (r serviceRuntimeResponse) withoutElapsedCounters() serviceRuntimeResponse {
	r.Placement.Freshness.AgeSeconds = nil
	return r
}

func (h *serviceRuntimeHandlers) get(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	if serviceID == "" {
		return httpx.BadRequest(e, "Service ID is required", nil)
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.read")
	if tenantErr != nil {
		return tenantErr
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.get.runtime", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && !isInstanceOwner && stack.OwnerSubjectID != ownerID) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.get.stack", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service authorization is unavailable", nil)
	}
	var server *controlplane.ServerRuntime
	if serviceregistry.NormalizePlacement(service.ServerID, service.Placement).TargetKind == serviceregistry.TargetKindServer {
		server, err = h.servers.GetServerRuntime(e.Request.Context(), tenantID, service.ServerID)
		if err != nil || server == nil {
			// A server-bound service without readable server authority is not an
			// offline service. Keep the API honest about the unavailable inventory.
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service server inventory is unavailable", nil)
		}
	}
	item := h.responseForRequest(withAdoptedRecoveryCheck(withAdoptedIncident(authenticatedRequestContext(e))))(*service, server)
	return httpx.ConditionalSuccess(e, item, item.withoutElapsedCounters())
}

// readPage reads the whole list in one transaction. After a failure the caller
// reads part by part, as without a page reader, and answers as those reads do.
func (h *serviceRuntimeHandlers) readPage(e *httpx.Event, tenantID, stackID string) *controlplane.ServicePage {
	if h.page == nil || h.pagePause.active() {
		return nil
	}
	page, err := h.page.ReadServicePage(e.Request.Context(), tenantID, stackID)
	if err != nil {
		h.pagePause.note(err)
		httpx.RecordDependencyFailure(e, "services.list.page", err)
		return nil
	}
	return page
}

func (h *serviceRuntimeHandlers) pageRuntimes(e *httpx.Event, page *controlplane.ServicePage, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
	if page != nil {
		return page.Runtimes, nil
	}
	return h.store.ListServiceRuntimes(e.Request.Context(), tenantID, stackID, "")
}

func (h *serviceRuntimeHandlers) ownedStackIDs(e *httpx.Event, page *controlplane.ServicePage, tenantID, ownerID string, isInstanceOwner bool) (map[string]bool, error) {
	var stacks []controlplane.Stack
	if page != nil {
		stacks = page.Stacks
	} else {
		var err error
		if stacks, err = h.stacks.ListStacksByTenant(e.Request.Context(), tenantID); err != nil {
			httpx.RecordDependencyFailure(e, "services.owned_stacks", err)
			return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service authorization is unavailable", nil)
		}
	}
	result := make(map[string]bool, len(stacks))
	for _, stack := range stacks {
		if isInstanceOwner || stack.OwnerSubjectID == ownerID {
			result[stack.ID] = true
		}
	}
	return result, nil
}

func (h *serviceRuntimeHandlers) serverMap(e *httpx.Event, page *controlplane.ServicePage, tenantID, stackID string) (map[string]*controlplane.ServerRuntime, error) {
	var rows []controlplane.ServerRuntime
	if page != nil {
		rows = page.Servers
	} else {
		var err error
		if rows, err = h.servers.ListServerRuntimesByTenant(e.Request.Context(), tenantID, stackID); err != nil {
			return nil, err
		}
	}
	result := make(map[string]*controlplane.ServerRuntime, len(rows))
	for i := range rows {
		result[rows[i].ID] = &rows[i]
		if rows[i].NodeID != "" {
			result[rows[i].NodeID] = &rows[i]
		}
	}
	return result, nil
}
