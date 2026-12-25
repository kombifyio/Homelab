package routes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

const (
	// terminalRelayAttachWindow is how long a relayed session may wait for its
	// stream after the step-up that created it (design 5.2).
	terminalRelayAttachWindow = 2 * time.Minute
	// terminalBrowserReadLimit bounds one browser message of a relayed
	// session; a larger one ends the stream as a protocol violation (4.8).
	terminalBrowserReadLimit = 64 << 10
	// terminalBrowserControlTimeout bounds a status or error write.
	terminalBrowserControlTimeout = 10 * time.Second

	terminalWorkerTypeSubstrate = "substrate"
	terminalMessageError        = "error"
	terminalMessageStatus       = "status"
	terminalStatusConnected     = "connected"
	terminalStatusClosed        = "closed"
	terminalDetailReason        = "reason"
	// terminalReasonGuardUnavailable is the reason a Guard server cannot
	// open a terminal now.
	terminalReasonGuardUnavailable = "guard_terminal_unavailable"
)

// terminalFeatures decides the owner's guard_terminal_relay flag.
type terminalFeatures interface {
	IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
}

// relayEndReasonPattern bounds a reason the Guard reports before it reaches
// the browser and the audit: one closed-vocabulary code.
var relayEndReasonPattern = regexp.MustCompile(`^[a-z][a-z_]{0,63}$`)

func firstPositiveDuration(values ...time.Duration) time.Duration {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

// terminalBindingSigner is the per-worker binding signer the worker routes
// use: the native custody factory when configured, else a key derived from
// the encryption key base. Without either no open can be signed.
func terminalBindingSigner(factory WorkerBindingSignerFactory) WorkerBindingSignerFactory {
	if factory != nil {
		return factory
	}
	if _, err := auth.ConfiguredEncryptor(); err != nil {
		if errors.Is(err, auth.ErrKeyTooShort) {
			slog.Error("server_terminal_binding_signer_misconfigured", "error", err)
		}
		return nil
	}
	base := []byte(os.Getenv(auth.EncryptionKeyEnvVar))
	return func(_ context.Context, tenantID, workerID string) (WorkerBindingSigner, error) {
		return guardbinding.DeriveWorkerSigner(base, tenantID, workerID)
	}
}

// relayEnabled reports the owner's guard_terminal_relay flag. Off, and
// without a flag service, the Guard relay is never offered.
func (h *serverTerminalHandlers) relayEnabled(ctx context.Context, ownerID string) bool {
	if h.features == nil {
		return false
	}
	enabled, err := h.features.IsEnabled(ctx, features.GuardTerminalRelay, ownerID)
	return err == nil && enabled
}

// relayWorkerGeneration reloads the server's worker and returns the
// credential generation a signed open binds to. The worker must be an
// active, non-substrate Guard that last proved its host key with a bound
// identity, advertise the relay and report posture available.
func (h *serverTerminalHandlers) relayWorkerGeneration(ctx context.Context, server controlplane.ServerRuntime) (int64, bool) {
	workerID := strings.TrimSpace(server.WorkerID)
	if h.workers == nil || h.identities == nil || workerID == "" {
		return -1, false
	}
	worker, err := h.workers.GetWorker(ctx, server.TenantID, workerID)
	if err != nil || worker == nil || !terminalRelayWorkerReady(*worker, server.TenantID, workerID) {
		return -1, false
	}
	identity, err := h.identities.GetWorkerIdentity(ctx, worker.TenantID, worker.ID)
	if err != nil || !controlplane.WorkerProvedHostKey(*worker, identity) {
		return -1, false
	}
	generation, admitted := controlplane.CommandAuthorityGeneration(*worker, func() (*controlplane.WorkerIdentity, error) { return identity, nil })
	return generation, admitted && generation >= 0
}

// terminalRelayWorkerReady reports an active, non-substrate Guard worker of
// this tenant that advertises the relay with posture available.
func terminalRelayWorkerReady(worker controlplane.Worker, tenantID, workerID string) bool {
	if worker.ID != workerID || worker.TenantID != tenantID || worker.Type == terminalWorkerTypeSubstrate ||
		strings.EqualFold(worker.Status, workerStatusRevoked) || strings.EqualFold(worker.Status, managedRuntimeStatusRejected) ||
		!workerAdvertisesTerminalRelay(worker) {
		return false
	}
	posture, _ := worker.Capabilities["guard_posture"].(map[string]any)
	terminal, _ := posture["terminal"].(string)
	return terminal == guardbinding.PostureTerminalAvailable
}

// mintTerminalOpen signs the open of a relayed session when its stream
// attaches (design 5.2): the worker is reloaded and must still be admitted
// at the generation the session was created under. The intent names the
// session, server, worker and container, the default window size, a session
// end at the session's hard limit and the started event; the binding's
// authority lasts the issue window.
func (h *serverTerminalHandlers) mintTerminalOpen(ctx context.Context, terminal *serverTerminalSession) (json.RawMessage, guardbinding.Binding, bool) {
	server := controlplane.ServerRuntime{ID: terminal.serverID, TenantID: terminal.tenantID, WorkerID: terminal.workerID}
	generation, admitted := h.relayWorkerGeneration(ctx, server)
	if !admitted || generation != terminal.workerGeneration || h.signer == nil || terminal.auditRef == "" {
		return nil, guardbinding.Binding{}, false
	}
	signer, err := h.signer(ctx, terminal.tenantID, terminal.workerID)
	if err != nil || signer == nil {
		return nil, guardbinding.Binding{}, false
	}
	now := h.now().UTC()
	notAfter := terminal.expiresAt.UTC()
	if limit := now.Add(guardbinding.TerminalMaxSession); notAfter.After(limit) {
		notAfter = limit
	}
	if !notAfter.After(now) {
		return nil, guardbinding.Binding{}, false
	}
	intent, err := json.Marshal(guardbinding.TerminalIntent{
		Schema: guardbinding.TerminalIntentSchema, SessionID: terminal.id, ServerID: terminal.serverID, WorkerID: terminal.workerID,
		Container: terminal.container, Cols: terminalrelay.DefaultCols, Rows: terminalrelay.DefaultRows,
		IssuedAt: now, NotAfter: notAfter, AuditRef: terminal.auditRef,
	})
	if err != nil {
		return nil, guardbinding.Binding{}, false
	}
	digest, err := guardbinding.CanonicalDigest(intent)
	if err != nil {
		return nil, guardbinding.Binding{}, false
	}
	binding := guardbinding.Binding{
		CommandID: guardbinding.TerminalCommandID(terminal.id), TenantID: terminal.tenantID, WorkerID: terminal.workerID,
		ServerID: terminal.serverID, Operation: guardbinding.TerminalSessionOperation, PayloadDigest: digest,
		WorkerGeneration: generation, CurrentGeneration: generation, AuthorityExpiresAt: now.Add(guardbinding.TerminalIssueWindow),
		ContractVersion: guardbinding.ContractVersion,
	}
	if err := signer.Sign(&binding); err != nil {
		return nil, guardbinding.Binding{}, false
	}
	return intent, binding, true
}

// relayStillBound is the hub's binding recheck of one relayed session
// (design 5.4): the session's server still exists in the session's tenant
// with the session's worker, and that worker still exists there and is not
// revoked. A row that moved to another tenant (a tenant rebind commit) reads
// as not found, which is a mismatch; any other store error is a check that
// could not be made. A server whose stored terminal switch is off answers
// terminalrelay.ErrTurnedOff, which ends the session with turned_off.
func (h *serverTerminalHandlers) relayStillBound(terminal *serverTerminalSession) terminalrelay.BindingCheck {
	return func(ctx context.Context) (bool, error) {
		server, err := h.servers.GetServerRuntime(ctx, terminal.tenantID, terminal.serverID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if server == nil || server.TenantID != terminal.tenantID || strings.TrimSpace(server.WorkerID) != terminal.workerID || h.workers == nil {
			return false, nil
		}
		worker, err := h.workers.GetWorker(ctx, terminal.tenantID, terminal.workerID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		bound := worker != nil && worker.TenantID == terminal.tenantID && worker.ID == terminal.workerID &&
			!strings.EqualFold(worker.Status, workerStatusRevoked) && !strings.EqualFold(worker.Status, managedRuntimeStatusRejected)
		if bound && storedTurnedOff(*server) {
			// The owner turned the server's terminals off, possibly through
			// another replica (design 6.9).
			return false, terminalrelay.ErrTurnedOff
		}
		return bound, nil
	}
}

// browserSink writes to a relayed session's browser WebSocket. The hub's
// pump writes output with its own deadline; status and error messages share
// the write lock.
type browserSink struct {
	mu       sync.Mutex
	conn     *websocket.Conn
	terminal *serverTerminalSession
	// output signals written output, which resets the idle limit.
	output chan struct{}
}

func (b *browserSink) WriteOutput(chunk []byte, deadline time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	_ = b.conn.SetWriteDeadline(deadline)
	if err := b.conn.WriteJSON(terminalWireMessage{Type: "output", Data: string(chunk)}); err != nil {
		return err
	}
	b.terminal.bytesOut.Add(int64(len(chunk)))
	select {
	case b.output <- struct{}{}:
	default:
	}
	return nil
}

func (b *browserSink) send(message terminalWireMessage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_ = b.conn.SetWriteDeadline(time.Now().Add(terminalBrowserControlTimeout))
	_ = b.conn.WriteJSON(message)
}

// relayOpenFailure maps an open that did not succeed to the reason the
// browser and the audit see.
func relayOpenFailure(err error) string {
	switch {
	case errors.Is(err, terminalrelay.ErrTooManySessions):
		return terminalrelay.EndTerminalBusy
	case errors.Is(err, terminalrelay.ErrAgentNotConnected):
		return "guard_not_connected"
	case errors.Is(err, context.DeadlineExceeded):
		return "open_timeout"
	case err != nil && relayEndReasonPattern.MatchString(err.Error()):
		return err.Error()
	}
	return terminalrelay.EndExecutorEnded
}

// runGuardRelayedTerminal mints the open at attach, opens the session on the
// Guard and relays the browser stream. Output reaches the browser through
// the hub's per-session pump, which grants credit after each write; input is
// chunked to the frame bound. Idle and hard limits are enforced here as for
// managed SSH.
func (h *serverTerminalHandlers) runGuardRelayedTerminal(ctx context.Context, conn *websocket.Conn, terminal *serverTerminalSession) string {
	sink := &browserSink{conn: conn, terminal: terminal, output: make(chan struct{}, 1)}
	if h.relay == nil {
		sink.send(terminalWireMessage{Type: terminalMessageError, Reason: "guard_relay_unavailable"})
		return "guard_relay_unavailable"
	}
	// The flag is read again at attach: turned off during the attach window,
	// nothing is minted.
	if !h.relayEnabled(ctx, terminal.ownerID) {
		sink.send(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonGuardUnavailable})
		return terminalReasonGuardUnavailable
	}
	// The owner may have turned terminal access off during the attach
	// window (design 6.9); nothing is minted then, nor when the row cannot be
	// read.
	if h.storedOff(ctx, terminal.tenantID, terminal.serverID) {
		sink.send(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonTurnedOff})
		return terminalReasonTurnedOff
	}
	intent, binding, minted := h.mintTerminalOpen(ctx, terminal)
	if !minted {
		sink.send(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonGuardUnavailable})
		return terminalReasonGuardUnavailable
	}
	relaySession, err := h.relay.OpenSession(ctx, terminalrelay.OpenRequest{
		TenantID: terminal.tenantID, ServerID: terminal.serverID, WorkerID: terminal.workerID,
		SessionID: terminal.id, Intent: intent, Binding: binding, Sink: sink, StillBound: h.relayStillBound(terminal),
	})
	if err != nil {
		reason := relayOpenFailure(err)
		sink.send(terminalWireMessage{Type: terminalMessageError, Reason: reason})
		return reason
	}
	// The session is registered in the hub now, where the owner switch ends
	// sessions: a switch turned off since the check above either ended it or
	// is seen here.
	if h.storedOff(ctx, terminal.tenantID, terminal.serverID) {
		relaySession.Close(terminalReasonTurnedOff)
		terminal.hostCleanup = relaySession.Cleanup()
		sink.send(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalReasonTurnedOff})
		return terminalReasonTurnedOff
	}
	return h.relayStream(ctx, conn, terminal, sink, relaySession)
}

// relayStream relays one opened session until it ends and returns the end
// reason the audit records.
func (h *serverTerminalHandlers) relayStream(ctx context.Context, conn *websocket.Conn, terminal *serverTerminalSession, sink *browserSink, relaySession *terminalrelay.Session) string {
	end := func(reason string) string {
		relaySession.Close(reason)
		terminal.hostCleanup = relaySession.Cleanup()
		return reason
	}

	sink.send(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusConnected})
	conn.SetReadLimit(terminalBrowserReadLimit)
	done := make(chan struct{})
	defer close(done)
	incoming, readErr := readBrowserMessages(conn, done)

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
	// The host session ends first; the status write may wait on a stalled
	// browser.
	closed := func(reason string) string {
		end(reason)
		sink.send(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: reason})
		return reason
	}

	for {
		select {
		case <-ctx.Done():
			return end("request_cancelled")
		case <-hard.C:
			return closed(terminalrelay.EndHardLimit)
		case <-idle.C:
			return closed(terminalrelay.EndIdleLimit)
		case <-sink.output:
			resetIdle()
		case message := <-incoming:
			resetIdle()
			if reason := relayBrowserMessage(message, terminal, relaySession); reason != "" {
				return end(reason)
			}
		case reason := <-relaySession.Closed():
			if !relayEndReasonPattern.MatchString(reason) {
				reason = terminalrelay.EndExecutorEnded
			}
			terminal.hostCleanup = relaySession.Cleanup()
			sink.send(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: reason})
			return reason
		case err := <-readErr:
			if errors.Is(err, websocket.ErrReadLimit) {
				return closed(terminalrelay.EndProtocolViolation)
			}
			return end("websocket_closed")
		}
	}
}

// relayBrowserMessage forwards one browser message and returns the end reason
// when it ends the session.
func relayBrowserMessage(message terminalWireMessage, terminal *serverTerminalSession, relaySession *terminalrelay.Session) string {
	switch message.Type {
	case "input":
		raw := []byte(message.Data)
		terminal.bytesIn.Add(int64(len(raw)))
		if err := relaySession.WriteInput(raw); err != nil {
			return "guard_write_failed"
		}
	case "resize":
		_ = relaySession.Resize(message.Cols, message.Rows)
	case "close":
		return terminalrelay.EndClientClosed
	}
	return ""
}

// readBrowserMessages reads browser messages until the stream fails or done
// closes; the error channel receives that failure once. A message read after
// done is dropped, so the reader never waits on a session that ended; it
// returns at the next read once the stream handler closes the connection.
func readBrowserMessages(conn *websocket.Conn, done <-chan struct{}) (<-chan terminalWireMessage, <-chan error) {
	incoming := make(chan terminalWireMessage, 8)
	readErr := make(chan error, 1)
	go func() {
		for {
			var message terminalWireMessage
			if err := conn.ReadJSON(&message); err != nil {
				readErr <- err
				return
			}
			select {
			case incoming <- message:
			case <-done:
				return
			}
		}
	}()
	return incoming, readErr
}
