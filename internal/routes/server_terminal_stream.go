package routes

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kombifyio/homelab/internal/executionchannel"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"golang.org/x/crypto/ssh"
)

// terminalStreamCallerAllowed admits the stream's caller (blocker (d)).
// Through the Gateway only the edge-signed person may attach: the session's
// tenant, a user principal without an agent (ownerBrowserSession); the
// session's owner is checked by the caller. On the Homelab itself a browser
// cannot send a bearer token, so a bearer or MCP caller is refused, and a
// caller that names a tenant must name the session's.
func terminalStreamCallerAllowed(e *httpx.Event, session *serverTerminalSession) bool {
	caller := terminalSwitchCallerOf(e, controlplane.ServerRuntime{TenantID: session.tenantID}, session.ownerID)
	if caller.edge {
		return caller.ownerBrowserSession(session.tenantID)
	}
	return !caller.bearer && !caller.mcpOrigin && (caller.tenant == "" || caller.tenant == session.tenantID)
}

// terminalGatewayStreamBase keeps a configured Gateway stream base only as a
// wss:// URL without query or fragment.
func terminalGatewayStreamBase(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "wss" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return ""
	}
	return strings.TrimRight(parsed.String(), "/")
}

// streamURL answers where the browser attaches (blocker (b)): a session
// created through the Gateway attaches through it, so the upgrade carries
// the signed identity and decision; any other request keeps its own origin.
func (h *serverTerminalHandlers) streamURL(request *http.Request, sessionID string) string {
	if h.gatewayStreamBase != "" && middleware.IsEdgeAuthenticated(request.Context()) {
		return h.gatewayStreamBase + "/terminal-sessions/" + url.PathEscape(sessionID) + "/stream"
	}
	return terminalStreamURL(request, sessionID)
}

func terminalStreamURL(request *http.Request, sessionID string) string {
	host := firstNonEmptyString(strings.TrimSpace(request.Header.Get("X-Forwarded-Host")), request.Host)
	defaultProto := "http"
	if request.TLS != nil {
		defaultProto = "https"
	}
	proto := strings.ToLower(firstNonEmptyString(strings.TrimSpace(request.Header.Get("X-Forwarded-Proto")), defaultProto))
	// The page that opens the stream is the authority on its own scheme. A
	// proxy chain that drops X-Forwarded-Proto would otherwise hand an https
	// page (for instance Homelab framed in the kombify Cloud dashboard) a
	// ws:// URL, which the browser blocks as mixed content.
	if origin, err := url.Parse(strings.TrimSpace(request.Header.Get("Origin"))); err == nil &&
		strings.EqualFold(origin.Host, host) && (origin.Scheme == "https" || origin.Scheme == "http") {
		proto = origin.Scheme
	}
	scheme := "wss"
	if proto == "http" {
		scheme = "ws"
	}
	return scheme + "://" + host + "/api/v1/terminal-sessions/" + url.PathEscape(sessionID) + "/stream"
}

func (h *serverTerminalHandlers) stream(e *httpx.Event) error {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	sessionID := strings.TrimSpace(e.Request.PathValue("sessionId"))
	h.mu.Lock()
	session := h.sessions[sessionID]
	if session == nil || session.ownerID != ownerID || session.attached || !session.live(h.now()) {
		h.mu.Unlock()
		return httpx.NotFound(e, "Terminal session not found")
	}
	// Refused before the session is taken: the owner's own browser can still
	// attach it within its window.
	if !terminalStreamCallerAllowed(e, session) {
		h.mu.Unlock()
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The terminal opens only in the owner's browser", map[string]any{terminalDetailReason: terminalReasonOwnerSessionRequired})
	}
	session.attached = true
	h.mu.Unlock()
	upgrader := websocket.Upgrader{CheckOrigin: h.originAllowed, Subprotocols: []string{terminalSubprotocol}, EnableCompression: false}
	e.MarkResponseStreamed()
	conn, err := upgrader.Upgrade(e.Response, e.Request, nil)
	if err != nil {
		h.finish(session, "upgrade_failed")
		return nil
	}
	defer conn.Close()
	reason := h.runTerminal(e.Request.Context(), conn, session)
	h.finish(session, reason)
	return nil
}

func (h *serverTerminalHandlers) runTerminal(ctx context.Context, conn *websocket.Conn, terminal *serverTerminalSession) string {
	if terminal.transport == terminalTransportGuardRelay {
		return h.runGuardRelayedTerminal(ctx, conn, terminal)
	}
	// say sends the browser the message that ends the stream, bounded so a
	// browser that accepts nothing never holds the end.
	say := func(message terminalWireMessage) string {
		_ = conn.SetWriteDeadline(time.Now().Add(terminalBrowserControlTimeout))
		_ = conn.WriteJSON(message)
		return message.Reason
	}
	// Turned off before the stream attached: no SSH connection is made. The
	// row is read again, and a row that cannot be read opens nothing.
	select {
	case reason := <-terminal.stop:
		return say(terminalWireMessage{Type: terminalMessageError, Reason: reason})
	default:
	}
	if h.storedOff(ctx, terminal.tenantID, terminal.serverID) {
		return say(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonTurnedOff})
	}
	client, sshSession, stdin, stdout, err := openPinnedSSH(ctx, terminal.target, terminal.hostKeyFingerprint)
	if err != nil {
		return say(terminalWireMessage{Type: terminalMessageError, Reason: "ssh_connection_failed"})
	}
	defer client.Close()
	defer sshSession.Close()
	// end closes the SSH session first, then tells the browser: a stalled
	// browser never keeps the remote shell alive.
	end := func(message terminalWireMessage) string {
		_ = sshSession.Close()
		_ = client.Close()
		return say(message)
	}
	if err := sshSession.RequestPty("xterm-256color", 40, 120, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
		return end(terminalWireMessage{Type: terminalMessageError, Reason: "pty_unavailable"})
	}
	if terminal.container != "" {
		// The container name matched a managed service of this server and
		// Docker's name grammar before the session existed.
		if err := sshSession.Start(containerShellCommand(terminal.container)); err != nil {
			return end(terminalWireMessage{Type: terminalMessageError, Reason: "container_shell_unavailable"})
		}
	} else if err := sshSession.Shell(); err != nil {
		return end(terminalWireMessage{Type: terminalMessageError, Reason: "shell_unavailable"})
	}
	// Dialing and starting the shell take up to the dial timeout; an off
	// stored meanwhile, here or through another replica, ends the session
	// before it is reported connected.
	select {
	case reason := <-terminal.stop:
		return end(terminalWireMessage{Type: terminalMessageError, Reason: reason})
	default:
	}
	if h.storedOff(ctx, terminal.tenantID, terminal.serverID) {
		return end(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonTurnedOff})
	}
	_ = conn.WriteJSON(terminalWireMessage{Type: "status", Data: "connected"})
	incoming := make(chan terminalWireMessage, 8)
	readErr := make(chan error, 1)
	go func() {
		for {
			var message terminalWireMessage
			if err := conn.ReadJSON(&message); err != nil {
				readErr <- err
				return
			}
			incoming <- message
		}
	}()
	output := make(chan []byte, 16)
	outputErr := make(chan error, 2)
	go func() {
		buffer := make([]byte, 32*1024)
		for {
			count, err := stdout.Read(buffer)
			if count > 0 {
				output <- append([]byte(nil), buffer[:count]...)
			}
			if err != nil {
				outputErr <- err
				return
			}
		}
	}()
	go func() { outputErr <- sshSession.Wait() }()
	idle := time.NewTimer(terminalIdleLimit)
	defer idle.Stop()
	hard := time.NewTimer(time.Until(terminal.expiresAt))
	defer hard.Stop()
	resetIdle := func() {
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(terminalIdleLimit)
	}
	// The stored switch is reread as the hub rechecks relayed sessions: an
	// off stored through another replica ends this session at the next tick
	// (turned_off), a server that is gone at once (identity_revoked), and the
	// third consecutive read that fails as an outage (control_plane_gone).
	// Each read is bounded, so a hanging store holds this loop for one
	// timeout at most.
	recheck := time.NewTicker(firstPositiveDuration(h.recheckEvery, terminalrelay.BindingCheckInterval))
	defer recheck.Stop()
	readFailures := 0
	for {
		select {
		case <-recheck.C:
			off, err := h.readStoredSwitch(ctx, terminal.tenantID, terminal.serverID)
			switch {
			case errors.Is(err, controlplane.ErrNotFound):
				// The server is gone or bound to another tenant, as the hub
				// reads an unbound relayed session.
				return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalrelay.EndIdentityRevoked})
			case err != nil:
				readFailures++
				if readFailures < terminalrelay.BindingCheckFailures {
					continue
				}
				// The switch could not be confirmed: an outage, not the
				// owner's off.
				return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalrelay.EndControlPlaneGone})
			case off:
				return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalReasonTurnedOff})
			}
			readFailures = 0
		case <-ctx.Done():
			return "request_cancelled"
		case <-hard.C:
			return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: "hard_limit"})
		case <-idle.C:
			return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: "idle_limit"})
		case message := <-incoming:
			resetIdle()
			switch message.Type {
			case "input":
				count, writeErr := io.WriteString(stdin, message.Data)
				terminal.bytesIn.Add(int64(count))
				if writeErr != nil {
					return "ssh_write_failed"
				}
			case "resize":
				if message.Cols >= 20 && message.Cols <= 1000 && message.Rows >= 5 && message.Rows <= 500 {
					_ = sshSession.WindowChange(message.Rows, message.Cols)
				}
			case "close":
				return "client_closed"
			}
		case bytes := <-output:
			resetIdle()
			terminal.bytesOut.Add(int64(len(bytes)))
			if err := conn.WriteJSON(terminalWireMessage{Type: "output", Data: string(bytes)}); err != nil {
				return "websocket_write_failed"
			}
		case <-readErr:
			return "websocket_closed"
		case <-outputErr:
			return "ssh_closed"
		case reason := <-terminal.stop:
			return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: reason})
		}
	}
}

// containerShellCommand is the remote command of a container terminal: an
// interactive bash in the container when it has one, else sh.
func containerShellCommand(container string) string {
	return "docker exec -it '" + container + "' sh -c 'command -v bash >/dev/null && exec bash || exec sh'"
}

// originAllowed is the stream's Origin check (blocker (e)). An upgrade that
// arrived through the Gateway (a verified edge hop) is cross-origin by
// design: only the configured hosted app origin is admitted there, never
// a raw Origin and X-Forwarded-Host pair. Any other upgrade must come from
// the page on its own host.
func (h *serverTerminalHandlers) originAllowed(request *http.Request) bool {
	origin := strings.TrimSpace(request.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return false
	}
	if middleware.IsEdgeAuthenticated(request.Context()) {
		// Only the canonical origin itself: no path, query, fragment or user.
		canonical := config.SanitizeOrigin(origin)
		return h.appOrigin != "" && canonical != "" && strings.EqualFold(origin, canonical) &&
			strings.EqualFold(canonical, h.appOrigin)
	}
	host := firstNonEmptyString(strings.TrimSpace(request.Header.Get("X-Forwarded-Host")), request.Host)
	return strings.EqualFold(parsed.Host, host)
}

func openPinnedSSH(ctx context.Context, target *jobs.ManagedRuntimeTarget, fingerprint string) (*ssh.Client, *ssh.Session, io.WriteCloser, io.Reader, error) {
	client, err := executionchannel.Dial(ctx, target, fingerprint)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	session, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, nil, nil, nil, err
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		client.Close()
		return nil, nil, nil, nil, err
	}
	stdout, outputWriter := io.Pipe()
	session.Stdout, session.Stderr = outputWriter, outputWriter
	return client, session, stdin, stdout, nil
}
