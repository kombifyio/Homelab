package routes

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
)

func (h *serverTerminalHandlers) createSession(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.terminal")
	if err != nil || server == nil {
		return err
	}
	if serverTerminalDemoRestricted(e.Request.Context(), server.TenantID, ownerID) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This action is disabled on the kombify demo account", demoRestrictedDetails("runtime_ssh"))
	}
	var request createTerminalSessionRequest
	if e.Request.Body != nil && e.Request.ContentLength != 0 {
		if bindErr := e.BindBody(&request); bindErr != nil {
			return httpx.BadRequest(e, "Invalid terminal session request", nil)
		}
	}
	container := strings.TrimSpace(request.Container)
	timestamp := firstNonEmptyWallet(request.ReauthTimestamp, e.Request.Header.Get("X-Kombify-Reauth-Timestamp"), e.Request.Header.Get("X-Homelab-Reauth-Timestamp"))
	signature := firstNonEmptyWallet(request.ReauthSignature, e.Request.Header.Get("X-Kombify-Reauth-Signature"), e.Request.Header.Get("X-Homelab-Reauth-Signature"))
	// A request that arrived through the Gateway is decided by its signed
	// sign-in time alone. An HMAC or session proof never stands in for it, or
	// an agent, a delegated user, a v2 envelope or an old sign-in could open
	// a terminal with an assertion the hop carried along.
	reauthenticated := false
	if middleware.IsEdgeAuthenticated(e.Request.Context()) {
		reauthenticated = h.edgeSignInFresh(e, *server, ownerID)
	} else {
		reauthenticated = h.validReauth(e.Request.Context(), ownerID, server.ID, timestamp, signature)
	}
	if !reauthenticated {
		h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", terminalAuditDetails(auditContainer(container), map[string]any{"error_class": "reauth_required"}))
		return stepUpRequired(e, "Fresh server-terminal re-authentication required", serverAccessStepUpReason)
	}
	// The host shell opens by its fact, a container shell by the application
	// terminal fact (design 9.2). A server without a lease opens a container
	// shell only through its Guard, and only with the guard_terminal_relay
	// flag on; it never opens a host shell (row A29).
	leased := strings.TrimSpace(server.LeaseID) != ""
	access := h.resolveAccess(e.Request.Context(), *server, ownerID)
	fact := access.HostTerminal
	if container != "" {
		fact = access.ApplicationTerminal
	}
	if !fact.Available {
		if fact.Reason == terminalReasonTurnedOff || (!leased && h.relayEnabled(e.Request.Context(), ownerID)) {
			transport := terminalTransportSSH
			if !leased {
				transport = terminalTransportGuardRelay
			}
			details := map[string]any{"error_class": fact.Reason, "transport": transport}
			if containerNamePattern.MatchString(container) {
				details = terminalAuditDetails(container, details)
			}
			h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", details)
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Browser terminal is unavailable", map[string]any{terminalDetailReason: fact.Reason})
	}
	if container != "" && !h.managedContainer(e.Request.Context(), *server, ownerID, container) {
		// A name outside Docker's grammar is never echoed into the audit.
		if containerNamePattern.MatchString(container) {
			h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", terminalAuditDetails(container, map[string]any{"error_class": "container_not_managed"}))
		} else {
			h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", map[string]any{"error_class": "container_invalid"})
		}
		return httpx.NotFound(e, "Managed service container not found on this server")
	}
	var (
		transport       = terminalTransportSSH
		target          *jobs.ManagedRuntimeTarget
		relayGeneration int64
	)
	if leased {
		resolvedTarget, resolveErr := h.resolveTarget(e.Request.Context(), *server, ownerID)
		if resolveErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed server access is unavailable", nil)
		}
		target = resolvedTarget
	} else {
		// Only a container shell gets here: the host fact of a server
		// without a lease is never available.
		transport = terminalTransportGuardRelay
		generation, admitted := h.relayWorkerGeneration(e.Request.Context(), *server)
		if !admitted {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Browser terminal is unavailable", map[string]any{terminalDetailReason: terminalReasonRepairRequired})
		}
		relayGeneration = generation
	}
	now := h.now().UTC()
	key := terminalSessionKey(ownerID, server.ID, container)
	h.mu.Lock()
	if existingID := h.active[key]; existingID != "" {
		if existing := h.sessions[existingID]; existing != nil && existing.live(now) {
			h.mu.Unlock()
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A terminal session is already active for this server", nil)
		}
		delete(h.sessions, existingID)
	}
	session := &serverTerminalSession{
		id: uuid.NewString(), tenantID: server.TenantID, ownerID: ownerID, serverID: server.ID, stackID: server.StackID,
		workerID: server.WorkerID, transport: transport,
		container: container, target: target, hostKeyFingerprint: access.HostKeyFingerprint, createdAt: now, expiresAt: now.Add(terminalHardLimit),
	}
	if transport == terminalTransportGuardRelay {
		session.attachBy = now.Add(terminalRelayAttachWindow)
		session.workerGeneration = relayGeneration
	} else {
		session.stop = make(chan string, 1)
	}
	h.sessions[session.id], h.active[key] = session, session.id
	h.mu.Unlock()
	// Registered where the owner switch ends sessions: a switch turned off
	// since the facts were read either ended this session or is seen now.
	if h.storedOff(e.Request.Context(), server.TenantID, server.ID) {
		h.mu.Lock()
		delete(h.sessions, session.id)
		delete(h.active, key)
		h.mu.Unlock()
		h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", terminalAuditDetails(auditContainer(container), map[string]any{"error_class": terminalReasonTurnedOff, "transport": transport}))
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Browser terminal is unavailable", map[string]any{terminalDetailReason: terminalReasonTurnedOff})
	}
	time.AfterFunc(firstPositiveDuration(session.attachBy.Sub(now), terminalHardLimit), func() { h.expireUnattached(session.id) })
	auditRef := h.audit(e.Request.Context(), *server, ownerID, "server_terminal_started", "info", terminalAuditDetails(container, map[string]any{"transport": transport}))
	if transport == terminalTransportGuardRelay {
		// The signed open names the started event; without one no open is
		// minted.
		h.mu.Lock()
		session.auditRef = auditRef
		h.mu.Unlock()
		if auditRef == "" {
			h.finish(session, "audit_unavailable")
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Browser terminal is unavailable", nil)
		}
	}
	return httpx.Success(e, http.StatusCreated, createTerminalSessionResponse{
		SessionID: session.id, StreamURL: h.streamURL(e.Request, session.id),
		ExpiresAt: session.expiresAt, IdleLimitSeconds: int64(terminalIdleLimit.Seconds()),
	})
}

func (h *serverTerminalHandlers) finish(session *serverTerminalSession, reason string) {
	h.mu.Lock()
	delete(h.sessions, session.id)
	delete(h.active, terminalSessionKey(session.ownerID, session.serverID, session.container))
	h.mu.Unlock()
	h.audit(context.Background(), controlplane.ServerRuntime{ID: session.serverID, TenantID: session.tenantID, StackID: session.stackID}, session.ownerID, "server_terminal_ended", "info", terminalAuditDetails(session.container, withHostCleanup(map[string]any{
		"transport":        firstNonEmptyString(session.transport, terminalTransportSSH),
		"duration_seconds": int64(h.now().Sub(session.createdAt).Seconds()),
		"bytes_in":         session.bytesIn.Load(), "bytes_out": session.bytesOut.Load(), "error_class": reason,
	}, session.hostCleanup)))
}

// withHostCleanup adds the host's cleanup verdict of a relayed session.
func withHostCleanup(details map[string]any, cleanup string) map[string]any {
	if cleanup != "" {
		details["host_cleanup"] = cleanup
	}
	return details
}

// terminalSessionKey admits one live session per owner and target: the host
// shell of a server, or one container on it.
func terminalSessionKey(ownerID, serverID, container string) string {
	return ownerID + "\x00" + serverID + "\x00" + container
}

// terminalAuditDetails adds the container of a container terminal to an
// audit event's details.
func terminalAuditDetails(container string, details map[string]any) map[string]any {
	if container == "" {
		return details
	}
	if details == nil {
		details = map[string]any{}
	}
	details["container"] = container
	return details
}

// auditContainer is the requested container as an audit event may record
// it: only a name in Docker's grammar.
func auditContainer(container string) string {
	if !containerNamePattern.MatchString(container) {
		return ""
	}
	return container
}

func (h *serverTerminalHandlers) expireUnattached(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	session := h.sessions[sessionID]
	if session == nil || session.attached || session.live(h.now()) {
		return
	}
	delete(h.sessions, sessionID)
	delete(h.active, terminalSessionKey(session.ownerID, session.serverID, session.container))
}

// audit appends one content-free activity event and returns its ID, empty
// when it was not recorded.
func (h *serverTerminalHandlers) audit(ctx context.Context, server controlplane.ServerRuntime, ownerID, action, severity string, details map[string]any) string {
	if h.activity == nil {
		return ""
	}
	id := uuid.NewString()
	if _, err := h.activity.AppendActivity(ctx, controlplane.ActivityEvent{
		ID: id, TenantID: server.TenantID, StackID: server.StackID, ServerScopeKey: server.ID,
		ActorSubjectID: ownerID, Action: action, Category: "server_access", Severity: severity,
		Message: strings.ReplaceAll(action, "_", " "), Details: details, CreatedAt: h.now().UTC(),
	}); err != nil {
		return ""
	}
	return id
}
