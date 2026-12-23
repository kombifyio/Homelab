package routes

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/gorilla/websocket"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

// workerTerminalRelay upgrades an authenticated outbound Guard connection to a
// multiplexed terminal relay WebSocket. Only host-key bound non-substrate Guard
// agents are admitted; browser origin checks do not apply because the caller
// authenticates with a per-request DPoP proof rather than browser cookies.
func (h workerRouteHandlers) workerTerminalRelay(e *httpx.Event) error {
	if h.terminalRelay == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Guard terminal relay is unavailable", nil)
	}
	id := strings.TrimSpace(e.Request.PathValue("id"))
	if id == "" {
		return httpx.BadRequest(e, "Runtime agent id is required", nil)
	}
	authCtx, ok := h.authenticateRuntimeAgent(e, id, workerInventoryRequest{RuntimeAgentID: id})
	if !ok {
		return nil
	}
	if !requireKeyBoundWorker(e, authCtx) {
		return nil
	}
	if authCtx.Worker != nil && authCtx.Worker.Type == "substrate" {
		return httpx.Forbidden(e, "Substrate workers do not accept interactive terminal sessions")
	}
	// Only a Guard that advertises guard.terminal.v2 relays: its executor can
	// open container terminal sessions. The never-advertised v1 is refused.
	if authCtx.Worker == nil || !workerAdvertisesTerminalRelay(*authCtx.Worker) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This Guard does not advertise the terminal relay", map[string]any{terminalDetailReason: "guard_update_required"})
	}

	upgrader := websocket.Upgrader{
		CheckOrigin:       func(*http.Request) bool { return true },
		EnableCompression: false,
	}
	e.MarkResponseStreamed()
	conn, err := upgrader.Upgrade(e.Response, e.Request, nil)
	if err != nil {
		slog.Warn("guard_terminal_relay_upgrade_failed", "tenant_id", authCtx.TenantID, "worker_id", authCtx.RuntimeAgentID, "error", err.Error())
		return nil
	}
	h.terminalRelay.ServeAgent(e.Request.Context(), terminalrelay.AgentIdentity{
		TenantID: authCtx.TenantID,
		WorkerID: authCtx.RuntimeAgentID,
		ServerID: authCtx.ServerID,
	}, conn)
	return nil
}

// workerAdvertisesTerminalRelay reports whether the worker's Guard reported
// guard.terminal.v2 with its capabilities, as its last heartbeat stored them
// (stackkit_capabilities). Only a daemon that runs the v2 relay reports it; a
// Guard from before it, or with only the earlier relay, never does.
func workerAdvertisesTerminalRelay(worker controlplane.Worker) bool {
	var reported []string
	return roundTrip(worker.Capabilities["stackkit_capabilities"], &reported) && slices.Contains(reported, terminalrelay.Capability)
}
