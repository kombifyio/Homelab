package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

const serverMaintenanceWindowRequestMaxSize = 2048

type serverMaintenanceWindowRequest struct {
	// EndsAt is an RFC 3339 instant in the future, at most 7 days from now.
	EndsAt string `json:"ends_at"`
	Reason string `json:"reason,omitempty"`
}

type serverMaintenanceWindowResponse struct {
	ServerID    string                   `json:"server_id"`
	Maintenance serverRuntimeMaintenance `json:"maintenance"`
}

// maintenanceWindowSet serves PUT /api/v1/servers/{serverId}/maintenance-window.
// The window starts now. Only the server's owner can declare planned
// maintenance; a window that is still running is closed at now and recorded
// as planned time before the new one replaces it.
func (h serverRuntimeHandlers) maintenanceWindowSet(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.maintenance-window.set")
	if err != nil || server == nil {
		return err
	}
	if controlplane.ServerHiddenFromCurrentInventory(*server) {
		return httpx.NotFound(e, "Server not found")
	}
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, serverMaintenanceWindowRequestMaxSize+1))
	if readErr != nil || len(raw) > serverMaintenanceWindowRequestMaxSize {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	var request serverMaintenanceWindowRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return httpx.BadRequest(e, "Send ends_at as an RFC 3339 time and an optional reason", nil)
	}
	endsAt, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(request.EndsAt))
	if parseErr != nil {
		return httpx.BadRequest(e, "ends_at must be an RFC 3339 time", nil)
	}
	now := h.now().UTC()
	window := controlplane.ServerMaintenanceWindow{EndsAt: endsAt.UTC(), Reason: strings.TrimSpace(request.Reason)}
	if validErr := controlplane.ValidateServerMaintenanceWindow(window, now); validErr != nil {
		return httpx.BadRequest(e, strings.TrimPrefix(validErr.Error(), "controlplane: invalid maintenance window: "), nil)
	}
	ownerID, _, _ := authenticatedUser(e)
	return h.writeMaintenanceWindow(e, server, ownerID, &window, now)
}

// maintenanceWindowEnd serves DELETE /api/v1/servers/{serverId}/maintenance-window:
// it ends the window now, and answers the same when none is active.
func (h serverRuntimeHandlers) maintenanceWindowEnd(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.maintenance-window.end")
	if err != nil || server == nil {
		return err
	}
	if controlplane.ServerHiddenFromCurrentInventory(*server) {
		return httpx.NotFound(e, "Server not found")
	}
	ownerID, _, _ := authenticatedUser(e)
	return h.writeMaintenanceWindow(e, server, ownerID, nil, h.now().UTC())
}

func (h serverRuntimeHandlers) writeMaintenanceWindow(e *httpx.Event, server *controlplane.ServerRuntime, ownerID string, window *controlplane.ServerMaintenanceWindow, now time.Time) error {
	updated, setErr := h.maintenanceWindows.SetServerMaintenanceWindow(e.Request.Context(), server.TenantID, ownerID, server.ID, window, now)
	switch {
	case errors.Is(setErr, controlplane.ErrNotFound):
		return httpx.NotFound(e, "Server not found")
	case errors.Is(setErr, controlplane.ErrServerMaintenanceWindow):
		return httpx.BadRequest(e, "The maintenance window is not valid", nil)
	case setErr != nil:
		httpx.RecordDependencyFailure(e, "servers.maintenance_window", setErr)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The maintenance window could not be saved", nil)
	}
	slog.Info("server_maintenance_window", "tenant_id", server.TenantID, "server_id", server.ID, "ended", window == nil, "actor", ownerID)
	return httpx.Success(e, http.StatusOK, serverMaintenanceWindowResponse{
		ServerID: updated.ID, Maintenance: serverMaintenanceView(*updated, now),
	})
}
