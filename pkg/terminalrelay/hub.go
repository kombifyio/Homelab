package terminalrelay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

const (
	agentPingInterval = 25 * time.Second
	agentPongWait     = 60 * time.Second
	agentWriteTimeout = 10 * time.Second
	// BrowserWriteTimeout is how long one output write to the browser may
	// take; a browser that accepts nothing for this long ends its session
	// with output_stalled (design 4.9).
	BrowserWriteTimeout = 30 * time.Second
	// BindingCheckInterval is how often the hub rechecks that a live
	// session's server still belongs to its tenant and worker binding.
	BindingCheckInterval = 30 * time.Second
	// BindingCheckTimeout bounds one recheck.
	BindingCheckTimeout = 5 * time.Second
	// BindingCheckFailures is how many consecutive rechecks that cannot be
	// made end a session.
	BindingCheckFailures = 3
)

var (
	ErrAgentNotConnected = errors.New("guard terminal relay agent is not connected")
	ErrTooManySessions   = errors.New("guard terminal relay session limit reached")
	ErrSessionClosed     = errors.New("guard terminal relay session closed")
	ErrInvalidOpen       = errors.New("guard terminal relay open needs a session, a signed intent, an output sink and a binding check")
)

// AgentIdentity binds a connected Guard relay WebSocket to its verified
// tenant, worker, and optional server identity.
type AgentIdentity struct {
	TenantID string
	WorkerID string
	ServerID string
}

// OutputSink receives one session's output in order. WriteOutput must return
// by the deadline; a timeout ends the session with output_stalled.
type OutputSink interface {
	WriteOutput(chunk []byte, deadline time.Time) error
}

// BindingCheck reports whether the session's server still belongs to the
// session's tenant and worker binding. An error means the check could not be
// made.
type BindingCheck func(ctx context.Context) (bool, error)

// ErrTurnedOff is what a BindingCheck returns when the owner turned the
// server's terminals off (design 6.9): the open is refused and a live session
// ends with turned_off, at once.
var ErrTurnedOff = errors.New(EndTurnedOff)

// OpenRequest asks the hub to open one container terminal session on the
// Guard bound to TenantID + ServerID / WorkerID. Intent is the exact JSON the
// binding's payload digest names; the Guard's executor verifies both.
// StillBound is checked at the open and then every BindingCheckInterval
// while the session lives (design 5.4, tenant rebind).
type OpenRequest struct {
	TenantID   string
	ServerID   string
	WorkerID   string
	SessionID  string
	Intent     json.RawMessage
	Binding    guardbinding.Binding
	Sink       OutputSink
	StillBound BindingCheck
}

// Session is one relayed container terminal session. Output reaches the sink
// through the session's own bounded queue and pump, never through the agent
// read loop, so one slow browser stalls only its own session.
type Session struct {
	id    string
	agent *agentConn
	sink  OutputSink

	mu sync.Mutex
	// credit is the output the Guard may still send: granted minus received.
	credit int
	// queue holds received output the pump has not written yet. credit plus
	// queued plus the chunk being written never exceeds CreditWindow.
	queue   [][]byte
	queued  int
	cleanup string
	reason  string

	wake     chan struct{}
	openedCh chan error
	closed   chan string
	done     chan struct{}

	openedOnce sync.Once
	endOnce    sync.Once
}

// Closed delivers the single end reason once the session has ended, whoever
// ended it.
func (s *Session) Closed() <-chan string { return s.closed }

// Cleanup is the host's cleanup verdict from the closed frame (complete or
// incomplete), empty when the Guard reported none.
func (s *Session) Cleanup() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanup
}

// WriteInput sends user input to the Guard in frames of at most
// MaxChunkBytes decoded, in order.
func (s *Session) WriteInput(data []byte) error {
	for len(data) > 0 {
		select {
		case <-s.done:
			return ErrSessionClosed
		default:
		}
		n := min(len(data), MaxChunkBytes)
		if err := s.agent.sendFrame(Frame{Type: FrameInput, SessionID: s.id, DataB64: base64.StdEncoding.EncodeToString(data[:n])}); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Resize requests a window size change; the size is clamped to the
// executor's bounds.
func (s *Session) Resize(cols, rows int) error {
	select {
	case <-s.done:
		return ErrSessionClosed
	default:
	}
	cols, rows = ClampSize(cols, rows)
	return s.agent.sendFrame(Frame{Type: FrameResize, SessionID: s.id, Cols: cols, Rows: rows})
}

// Close ends the session and asks the Guard to end it with reason.
// When the Guard cannot be told, the relay is closed, which ends every
// session there.
func (s *Session) Close(reason string) {
	_ = s.finish(reason, true)
}

// end ends the session once: local state goes, the Guard is told when
// tellGuard is set, and Closed delivers the reason.
func (s *Session) end(reason string, tellGuard bool) {
	_ = s.finish(reason, tellGuard)
}

// finish ends the session once and returns whether telling the Guard
// failed; a session that had already ended reports nothing. A close the
// Guard cannot be told of closes the relay, whichever path ended the
// session first, so the Guard ends it at once instead of at the relay's
// ping timeout.
func (s *Session) finish(reason string, tellGuard bool) error {
	var sendErr error
	s.endOnce.Do(func() {
		s.mu.Lock()
		s.reason = reason
		s.queue, s.queued = nil, 0
		s.mu.Unlock()
		close(s.done)
		s.agent.removeSession(s.id)
		if tellGuard {
			sendErr = s.agent.sendFrame(Frame{Type: FrameClose, SessionID: s.id, Reason: reason})
			if sendErr != nil {
				_ = s.agent.conn.Close()
			}
		}
		s.notifyOpened(errors.New(reason))
		s.closed <- reason
	})
	return sendErr
}

func (s *Session) notifyOpened(err error) {
	s.openedOnce.Do(func() {
		s.openedCh <- err
	})
}

// receive takes one output chunk from the agent read loop. It never blocks:
// output beyond the credit, an empty or oversized chunk, or one that is not
// base64 is a protocol violation and ends the session.
func (s *Session) receive(dataB64 string) {
	raw, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil || len(raw) == 0 || len(raw) > MaxChunkBytes {
		s.end(EndProtocolViolation, true)
		return
	}
	s.mu.Lock()
	if s.reason != "" {
		s.mu.Unlock()
		return
	}
	if len(raw) > s.credit || s.queued+len(raw) > CreditWindow {
		s.mu.Unlock()
		s.end(EndProtocolViolation, true)
		return
	}
	s.credit -= len(raw)
	s.queue = append(s.queue, raw)
	s.queued += len(raw)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// pump writes queued output to the sink, one chunk at a time with a fresh
// deadline, and grants the Guard credit for every chunk written.
func (s *Session) pump() {
	for {
		select {
		case <-s.done:
			return
		case <-s.wake:
		}
		for {
			s.mu.Lock()
			if len(s.queue) == 0 || s.reason != "" {
				s.mu.Unlock()
				break
			}
			chunk := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			if err := s.sink.WriteOutput(chunk, time.Now().Add(BrowserWriteTimeout)); err != nil {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() || errors.Is(err, context.DeadlineExceeded) {
					s.end(EndOutputStalled, true)
				} else {
					s.end("websocket_write_failed", true)
				}
				return
			}
			s.mu.Lock()
			if s.reason != "" {
				s.mu.Unlock()
				return
			}
			s.queued -= len(chunk)
			s.credit += len(chunk)
			s.mu.Unlock()
			if err := s.agent.sendFrame(Frame{Type: FrameCredit, SessionID: s.id, Credit: len(chunk)}); err != nil {
				s.end(EndGuardDisconnected, false)
				return
			}
		}
	}
}

type agentConn struct {
	identity AgentIdentity
	conn     *websocket.Conn

	writeMu sync.Mutex

	mu       sync.Mutex
	closed   bool
	sessions map[string]*Session
}

// sendFrame writes one frame to the relay. A WebSocket cannot be written
// again after a failed write, so a failure closes the relay: the Guard then
// ends every session there at once instead of at the ping timeout, whichever
// frame (credit, input, resize, open or close) failed.
func (a *agentConn) sendFrame(frame Frame) error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	_ = a.conn.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
	err := a.conn.WriteJSON(frame)
	if err != nil {
		_ = a.conn.Close()
	}
	return err
}

func (a *agentConn) sendPing() error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	return a.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(agentWriteTimeout))
}

func (a *agentConn) addSession(s *Session) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return ErrAgentNotConnected
	}
	if _, exists := a.sessions[s.id]; exists {
		return ErrInvalidOpen
	}
	if len(a.sessions) >= MaxSessionsPerAgent {
		return ErrTooManySessions
	}
	a.sessions[s.id] = s
	return nil
}

func (a *agentConn) getSession(id string) *Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id]
}

func (a *agentConn) removeSession(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, id)
}

func (a *agentConn) snapshot() []*Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	sessions := make([]*Session, 0, len(a.sessions))
	for _, s := range a.sessions {
		sessions = append(sessions, s)
	}
	return sessions
}

// closeAll ends every session with reason and closes the relay.
func (a *agentConn) closeAll(reason string) {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	for _, s := range a.snapshot() {
		s.end(reason, false)
	}
	_ = a.conn.Close()
}

// Hub tracks live outbound Guard terminal relay WebSockets and routes
// authorized browser terminal sessions to the matching Guard agent.
type Hub struct {
	mu       sync.RWMutex
	byWorker map[string]*agentConn
	byServer map[string]*agentConn
	// checkEvery is BindingCheckInterval; tests shorten it.
	checkEvery time.Duration
}

// HubOption adjusts a hub at construction.
type HubOption func(*Hub)

// WithBindingCheckInterval sets how often live sessions are rechecked
// (BindingCheckInterval by default).
func WithBindingCheckInterval(every time.Duration) HubOption {
	return func(h *Hub) {
		if every > 0 {
			h.checkEvery = every
		}
	}
}

// NewHub constructs an empty terminal relay hub.
func NewHub(options ...HubOption) *Hub {
	h := &Hub{
		byWorker:   map[string]*agentConn{},
		byServer:   map[string]*agentConn{},
		checkEvery: BindingCheckInterval,
	}
	for _, option := range options {
		option(h)
	}
	return h
}

func workerLookupKey(tenantID, workerID string) string {
	return strings.TrimSpace(tenantID) + "\x00" + strings.TrimSpace(workerID)
}

func serverLookupKey(tenantID, serverID string) string {
	return strings.TrimSpace(tenantID) + "\x00" + strings.TrimSpace(serverID)
}

func (h *Hub) lookupLocked(tenantID, serverID, workerID string) *agentConn {
	tenantID = strings.TrimSpace(tenantID)
	serverID = strings.TrimSpace(serverID)
	workerID = strings.TrimSpace(workerID)
	if tenantID == "" {
		return nil
	}
	if workerID != "" {
		if agent := h.byWorker[workerLookupKey(tenantID, workerID)]; agent != nil {
			// If both the server row and the authenticated agent bind a server_id,
			// they must match strictly.
			if serverID != "" && agent.identity.ServerID != "" && agent.identity.ServerID != serverID {
				return nil
			}
			return agent
		}
	}
	if serverID != "" {
		if agent := h.byServer[serverLookupKey(tenantID, serverID)]; agent != nil {
			if workerID != "" && agent.identity.WorkerID != "" && agent.identity.WorkerID != workerID {
				return nil
			}
			return agent
		}
	}
	return nil
}

// IsConnected reports whether a Guard agent matching the verified tenant,
// server, and worker currently holds an active terminal relay channel.
func (h *Hub) IsConnected(tenantID, serverID, workerID string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.lookupLocked(tenantID, serverID, workerID) != nil
}

// unregisterLocked drops agent from the lookups that still point at it.
func (h *Hub) unregisterLocked(agent *agentConn) {
	wKey := workerLookupKey(agent.identity.TenantID, agent.identity.WorkerID)
	if h.byWorker[wKey] == agent {
		delete(h.byWorker, wKey)
	}
	if agent.identity.ServerID != "" {
		sKey := serverLookupKey(agent.identity.TenantID, agent.identity.ServerID)
		if h.byServer[sKey] == agent {
			delete(h.byServer, sKey)
		}
	}
}

// DisconnectWorker closes the worker's relay and ends every session on it
// with identity_revoked. Every path that revokes or replaces a Guard's
// identity calls it; the Guard's next request is refused.
func (h *Hub) DisconnectWorker(tenantID, workerID string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	agent := h.byWorker[workerLookupKey(tenantID, workerID)]
	if agent != nil {
		h.unregisterLocked(agent)
	}
	h.mu.Unlock()
	if agent != nil {
		agent.closeAll(EndIdentityRevoked)
	}
}

// ErrCloseUndelivered reports that the Guard could not be told to end a
// session; the hub then closed the relay, which ends every session there.
var ErrCloseUndelivered = errors.New("terminal relay: close not delivered to the Guard")

// CloseServerSessions ends every session of the server with reason and tells
// the Guard to end each; the relay itself stays connected. The relay is found
// by the server's worker as well as by the server, as an open finds it. When
// the Guard cannot be told, the relay is closed, so the Guard ends every
// session itself, and ErrCloseUndelivered is returned.
func (h *Hub) CloseServerSessions(tenantID, serverID, workerID, reason string) error {
	if h == nil || (strings.TrimSpace(serverID) == "" && strings.TrimSpace(workerID) == "") {
		return nil
	}
	h.mu.RLock()
	agent := h.lookupLocked(tenantID, serverID, workerID)
	h.mu.RUnlock()
	if agent == nil {
		return nil
	}
	undelivered := false
	for _, s := range agent.snapshot() {
		if err := s.finish(reason, true); err != nil {
			undelivered = true
		}
	}
	if undelivered {
		_ = agent.conn.Close()
		return ErrCloseUndelivered
	}
	return nil
}

// ServeAgent registers conn for identity and pumps frames until disconnect or
// ctx cancellation. Any older connection for the same worker is superseded.
// The read loop only hands frames to their sessions; it never waits on a
// browser.
func (h *Hub) ServeAgent(ctx context.Context, identity AgentIdentity, conn *websocket.Conn) {
	if h == nil || conn == nil || strings.TrimSpace(identity.TenantID) == "" || strings.TrimSpace(identity.WorkerID) == "" {
		if conn != nil {
			_ = conn.Close()
		}
		return
	}
	identity.TenantID = strings.TrimSpace(identity.TenantID)
	identity.WorkerID = strings.TrimSpace(identity.WorkerID)
	identity.ServerID = strings.TrimSpace(identity.ServerID)

	agent := &agentConn{
		identity: identity,
		conn:     conn,
		sessions: map[string]*Session{},
	}

	var superseded *agentConn
	h.mu.Lock()
	if prev := h.byWorker[workerLookupKey(identity.TenantID, identity.WorkerID)]; prev != nil {
		superseded = prev
		h.unregisterLocked(prev)
	}
	h.byWorker[workerLookupKey(identity.TenantID, identity.WorkerID)] = agent
	if identity.ServerID != "" {
		h.byServer[serverLookupKey(identity.TenantID, identity.ServerID)] = agent
	}
	h.mu.Unlock()
	if superseded != nil {
		superseded.closeAll(EndGuardDisconnected)
	}

	endReason := EndGuardDisconnected
	defer func() {
		h.mu.Lock()
		h.unregisterLocked(agent)
		h.mu.Unlock()
		agent.closeAll(endReason)
	}()

	conn.SetReadLimit(MaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(agentPongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(agentPongWait))
		return nil
	})

	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		ticker := time.NewTicker(agentPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-stopPing:
				return
			case <-ticker.C:
				if err := agent.sendPing(); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	for {
		var frame Frame
		if err := conn.ReadJSON(&frame); err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				endReason = EndProtocolViolation
			}
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(agentPongWait))
		handleAgentFrame(agent, frame)
	}
}

func handleAgentFrame(agent *agentConn, frame Frame) {
	if frame.SessionID == "" {
		return
	}
	session := agent.getSession(frame.SessionID)
	if session == nil {
		// A frame for a session that already ended is normal at its end.
		return
	}
	switch frame.Type {
	case FrameOpened:
		session.notifyOpened(nil)
	case FrameOutput:
		session.receive(frame.DataB64)
	case FrameError:
		session.end(firstNonEmpty(frame.Reason, EndExecutorEnded), false)
	case FrameClosed:
		session.mu.Lock()
		switch frame.Cleanup {
		case "complete", "incomplete":
			session.cleanup = frame.Cleanup
		}
		session.mu.Unlock()
		session.end(firstNonEmpty(frame.Reason, EndExecutorEnded), false)
	}
}

// OpenSession opens one container terminal session on the matching Guard
// with the initial credit window and waits for the Guard's opened frame. It
// refuses an open without a signed intent: the protocol has no host shell.
func (h *Hub) OpenSession(ctx context.Context, req OpenRequest) (*Session, error) {
	if h == nil {
		return nil, ErrAgentNotConnected
	}
	if strings.TrimSpace(req.SessionID) == "" || len(req.Intent) == 0 || !json.Valid(req.Intent) ||
		req.Binding.CommandID == "" || req.Binding.Signature == "" || req.Sink == nil || req.StillBound == nil {
		return nil, ErrInvalidOpen
	}
	// The binding is checked at the open and the open fails closed: a server
	// no longer bound to this tenant and worker, or a check that cannot be
	// made, opens nothing. The retry rule applies only to rechecks of a live
	// session.
	checkCtx, cancelCheck := context.WithTimeout(ctx, BindingCheckTimeout)
	bound, checkErr := req.StillBound(checkCtx)
	cancelCheck()
	if errors.Is(checkErr, ErrTurnedOff) {
		return nil, ErrTurnedOff
	}
	if checkErr != nil || !bound {
		return nil, errors.New(EndIdentityRevoked)
	}
	h.mu.RLock()
	agent := h.lookupLocked(req.TenantID, req.ServerID, req.WorkerID)
	h.mu.RUnlock()
	if agent == nil {
		return nil, ErrAgentNotConnected
	}
	binding := req.Binding
	session := &Session{
		id: req.SessionID, agent: agent, sink: req.Sink, credit: CreditWindow,
		wake: make(chan struct{}, 1), openedCh: make(chan error, 1), closed: make(chan string, 1), done: make(chan struct{}),
	}
	if err := agent.addSession(session); err != nil {
		return nil, err
	}
	if err := agent.sendFrame(Frame{Type: FrameOpen, SessionID: req.SessionID, Intent: req.Intent, Binding: &binding, Credit: CreditWindow}); err != nil {
		session.end(EndGuardDisconnected, false)
		return nil, err
	}
	go session.pump()

	openCtx, cancel := context.WithTimeout(ctx, OpenSessionTimeout)
	defer cancel()
	select {
	case err := <-session.openedCh:
		if err != nil {
			session.end(err.Error(), false)
			return nil, err
		}
		go h.watchBinding(ctx, session, req.StillBound)
		return session, nil
	case <-openCtx.Done():
		session.Close("open_timeout")
		return nil, openCtx.Err()
	}
}

// watchBinding rechecks the session's binding every checkEvery until the
// session or the stream that opened it ends. A server that no longer belongs to the session's tenant and
// worker binding (a tenant rebind commit made by the operator process, which
// has no hub) ends the session with identity_revoked. A check that cannot be
// made is retried at the next tick; the third consecutive one that cannot be
// made ends the session the same way, because the binding is no longer
// confirmed. A check that answers ErrTurnedOff (the owner turned the
// server's terminals off, possibly through another control-plane replica)
// ends it with turned_off. Each end goes through Close: the Guard is told,
// and when it cannot be, the relay is closed so the Guard ends the session.
func (h *Hub) watchBinding(ctx context.Context, s *Session, stillBound BindingCheck) {
	failures := 0
	every := h.checkEvery
	if every <= 0 {
		every = BindingCheckInterval
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ctx.Done():
			// The stream that opened the session ended; it ends the session.
			return
		case <-ticker.C:
		}
		checkCtx, cancel := context.WithTimeout(ctx, BindingCheckTimeout)
		bound, err := stillBound(checkCtx)
		cancel()
		switch {
		case errors.Is(err, ErrTurnedOff):
			s.Close(EndTurnedOff)
			return
		case err != nil:
			failures++
			if failures >= BindingCheckFailures {
				s.Close(EndIdentityRevoked)
				return
			}
		case !bound:
			s.Close(EndIdentityRevoked)
			return
		default:
			failures = 0
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
