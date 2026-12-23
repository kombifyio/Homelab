package routes

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// The owner monitoring reads of the Companion Monitoring and Homelab pages:
//
//	GET /api/v1/monitor/history?range=1h|24h|7d|30d[&server_id=]
//	GET /api/v1/monitor/events?limit=&server_id=&service_id=
//	GET /api/v1/monitor/backups[?server_id=]
//
// They serve the same projections as the private Cloud reads (history,
// events, backups) to the signed-in owner. Authorization is the owner's own
// server collection (ownerInventoryReadPolicy): the authenticated subject in
// its own tenant, read-only, with no household delegation and no dependence on
// the inventory entitlement or FGA grants, so an ordinary owner is never
// refused their own data. Nothing is derived or invented; an absent fact stays
// absent.

type ownerMonitorRequest struct {
	app       *inventoryApplication
	scope     inventoryScope
	readScope controlplane.InventoryReadScope
	reader    controlplane.InventoryMonitoringReader
}

// ownerMonitorAuthorize resolves the owner, tenant and owner-scoped read
// scope. It writes the response itself when it fails.
func (h inventoryHandlers) ownerMonitorAuthorize(e *httpx.Event, capability string) (ownerMonitorRequest, bool) {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		_ = httpx.Unauthorized(e, "Authentication required")
		return ownerMonitorRequest{}, false
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if tenantErr != nil || strings.TrimSpace(tenantID) == "" {
		if tenantErr == nil {
			tenantErr = &inventoryError{status: http.StatusForbidden, reasonCode: "tenant_context_missing", message: "Tenant context required"}
		}
		_ = writeInventoryHTTPError(e, tenantErr)
		return ownerMonitorRequest{}, false
	}
	owned := *h.app
	owned.policy = ownerInventoryReadPolicy{}
	reader, ok := owned.read.(controlplane.InventoryMonitoringReader)
	if !ok {
		_ = writeInventoryHTTPError(e, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "monitoring_unavailable", message: "Monitoring is unavailable"})
		return ownerMonitorRequest{}, false
	}
	scope := inventoryScope{tenantID: strings.TrimSpace(tenantID), ownerID: strings.TrimSpace(ownerID)}
	readScope, err := owned.authorize(e.Request.Context(), scope, InventoryActionRead, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		_ = writeInventoryHTTPError(e, err)
		return ownerMonitorRequest{}, false
	}
	return ownerMonitorRequest{app: &owned, scope: scope, readScope: readScope, reader: reader}, true
}

// GET /api/v1/monitor/history
func (h inventoryHandlers) httpMonitorHistory(e *httpx.Event) error {
	window, ok := controlplane.ParseMetricRange(e.Request.URL.Query().Get(runtimeHistoryQueryRange))
	if !ok {
		return httpx.BadRequest(e, "Range must be one of 1h, 24h, 7d, 30d", nil)
	}
	serverFilter := strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	req, ok := h.ownerMonitorAuthorize(e, "homelab.monitor.history")
	if !ok {
		return nil
	}
	now := req.app.now().UTC()
	series, err := req.reader.ListInventoryMetricHistory(e.Request.Context(), req.readScope, window, now)
	if err != nil {
		return writeInventoryHTTPError(e, inventoryStoreError(err))
	}
	response := runtimeHistory{
		runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(now),
		Range:                     window.Name, StepSeconds: int(window.Step / time.Second),
		Servers: make([]runtimeHistoryServer, 0, len(series)),
	}
	for _, item := range series {
		if serverFilter != "" && item.ServerID != serverFilter {
			continue
		}
		server := runtimeHistoryServer{ServerID: item.ServerID, Points: make([]runtimeHistoryPoint, 0, len(item.Points))}
		for _, point := range item.Points {
			server.Points = append(server.Points, runtimeHistoryPoint{
				T: point.At.UTC().Format(time.RFC3339), CPU: point.CPU, Memory: point.Memory, Disk: point.Disk,
			})
		}
		response.Servers = append(response.Servers, server)
	}
	if serverFilter != "" && len(response.Servers) == 0 {
		return httpx.NotFound(e, "Server not found")
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, response)
}

// GET /api/v1/monitor/events
func (h inventoryHandlers) httpMonitorEvents(e *httpx.Event) error {
	limit := controlplane.DefaultInventoryTransitionEvents
	if raw := e.Request.URL.Query().Get(runtimeEventsQueryLimit); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > controlplane.MaxInventoryTransitionEvents {
			return httpx.BadRequest(e, "Limit must be between 1 and "+strconv.Itoa(controlplane.MaxInventoryTransitionEvents), nil)
		}
		limit = parsed
	}
	filter := controlplane.OwnerMonitorEventFilter{
		ServerID:  strings.TrimSpace(e.Request.URL.Query().Get("server_id")),
		ServiceID: strings.TrimSpace(e.Request.URL.Query().Get("service_id")),
	}
	req, ok := h.ownerMonitorAuthorize(e, "homelab.monitor.events")
	if !ok {
		return nil
	}
	events, ok := req.app.read.(controlplane.OwnerMonitorEventReader)
	if !ok {
		return writeInventoryHTTPError(e, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "monitoring_unavailable", message: "Monitoring is unavailable"})
	}
	now := req.app.now().UTC()
	rows, err := events.ListOwnerMonitorEvents(e.Request.Context(), req.readScope, filter, now.Add(-controlplane.InventoryTransitionWindow), limit)
	if err != nil {
		return writeInventoryHTTPError(e, inventoryStoreError(err))
	}
	response := runtimeEvents{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(now), Events: make([]runtimeEvent, 0, len(rows))}
	for _, event := range rows {
		response.Events = append(response.Events, runtimeEvent{
			At: event.At.UTC().Format(time.RFC3339Nano), Kind: event.Kind, ID: event.ID,
			Name: safeLabel(event.Name, 256), ServerID: event.ServerID, Field: event.Field,
			From: safeState(event.From, monitoringStatusUnknown), To: safeState(event.To, monitoringStatusUnknown),
			ReasonCode: safeReasonToken(event.ReasonCode),
		})
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, response)
}

// GET /api/v1/monitor/backups
func (h inventoryHandlers) httpMonitorBackups(e *httpx.Event) error {
	serverID := strings.TrimSpace(e.Request.URL.Query().Get(inventoryServerIDField))
	if _, present := e.Request.URL.Query()[inventoryServerIDField]; present && serverID == "" {
		return httpx.BadRequest(e, "Server ID is required", nil)
	}
	req, ok := h.ownerMonitorAuthorize(e, "homelab.monitor.backups")
	if !ok {
		return nil
	}
	response, err := h.runtimeBackupsFor(e.Request.Context(), req.app, req.reader, req.readScope, req.scope, serverID)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	if serverID != "" && len(response.Servers) == 0 {
		return httpx.NotFound(e, "Server not found")
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, response)
}
