package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/privatechannel"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

const (
	relayDialTimeout  = 15 * time.Second
	relayWriteTimeout = 10 * time.Second
	relayPongWait     = 60 * time.Second
	relayMinBackoff   = 1 * time.Second
	relayMaxBackoff   = 30 * time.Second
	// relayInputQueueBytes bounds one session's input on its way to the
	// executor (design 4.8); a fuller queue ends it with input_overrun.
	relayInputQueueBytes = 1 << 20
	// relayRecordQueue bounds the records waiting for one session's writer.
	relayRecordQueue = 128
)

// TerminalRelayConfig configures the outbound Guard terminal relay client.
type TerminalRelayConfig struct {
	// RelayURL is the control-plane terminal relay URL (https:// or wss://;
	// plain http:// or ws:// is admitted only for loopback targets).
	RelayURL string
	// AgentToken is the fallback bearer token when AuthorizeHeaders returns no headers.
	AgentToken string
	// AuthorizeHeaders returns key-bound DPoP headers (`Authorization: Guard ...`
	// and `X-Kombify-Guard-Proof`) for the HTTP equivalent of the WS URL.
	// When forceRefresh is true, any cached access token is exchanged anew.
	AuthorizeHeaders func(ctx context.Context, method, httpURL string, forceRefresh bool) (http.Header, error)
	// AuthorityRevoked stops the relay immediately when the Guard's identity has
	// been revoked by the control plane.
	AuthorityRevoked func() bool
	// HTTPClient provides TLS and proxy configuration for the WebSocket dialer.
	HTTPClient *http.Client
	// OpenStream connects one session to the privileged terminal executor.
	OpenStream TerminalStreamOpener
	Logger     *slog.Logger
}

// TerminalRelay maintains an outbound authenticated WebSocket to the Homelab
// control plane and carries container terminal sessions between it and the
// privileged terminal executor, one executor stream per session. It execs
// nothing itself, and the protocol cannot express a host shell. It logs only
// content-free session metadata, never terminal input or output.
type TerminalRelay struct {
	wsURL   string
	httpURL string
	cfg     TerminalRelayConfig
	log     *slog.Logger
}

// NewTerminalRelay validates cfg and constructs a Guard terminal relay client.
func NewTerminalRelay(cfg TerminalRelayConfig) (*TerminalRelay, error) {
	if cfg.OpenStream == nil {
		return nil, errors.New("guard terminal relay requires the terminal executor")
	}
	wsURL, httpURL, err := normalizeTerminalRelayURL(cfg.RelayURL)
	if err != nil {
		return nil, err
	}
	cfg.AgentToken = strings.TrimSpace(cfg.AgentToken)
	if cfg.AgentToken == "" && cfg.AuthorizeHeaders == nil {
		return nil, errors.New("guard terminal relay requires agent credentials")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &TerminalRelay{
		wsURL:   wsURL,
		httpURL: httpURL,
		cfg:     cfg,
		log:     logger.With("component", "guard-terminal-relay"),
	}, nil
}

func normalizeTerminalRelayURL(raw string) (wsURL, httpURL string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("terminal relay URL is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", "", fmt.Errorf("invalid terminal relay URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https", "wss":
		wsCopy := *parsed
		wsCopy.Scheme = "wss"
		httpCopy := *parsed
		httpCopy.Scheme = "https"
		return wsCopy.String(), httpCopy.String(), nil
	case "http", "ws":
		host := strings.ToLower(parsed.Hostname())
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", "", errors.New("terminal relay URL must use HTTPS/WSS for remote hosts")
		}
		wsCopy := *parsed
		wsCopy.Scheme = "ws"
		httpCopy := *parsed
		httpCopy.Scheme = "http"
		return wsCopy.String(), httpCopy.String(), nil
	default:
		return "", "", fmt.Errorf("unsupported terminal relay URL scheme %q", parsed.Scheme)
	}
}

// Run maintains the outbound terminal relay connection until ctx is cancelled
// or the Guard's identity is revoked.
func (r *TerminalRelay) Run(ctx context.Context) error {
	backoff := relayMinBackoff
	for ctx.Err() == nil {
		if r.cfg.AuthorityRevoked != nil && r.cfg.AuthorityRevoked() {
			r.log.Warn("guard_terminal_relay_revoked")
			return nil
		}
		startedAt := time.Now()
		err := r.connectAndServe(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if r.cfg.AuthorityRevoked != nil && r.cfg.AuthorityRevoked() {
			r.log.Warn("guard_terminal_relay_revoked")
			return nil
		}
		// Reset backoff if the connection stayed healthy for at least 30s.
		if time.Since(startedAt) >= 30*time.Second {
			backoff = relayMinBackoff
		}
		if err != nil {
			r.log.Warn("guard_terminal_relay_disconnected", "error", err.Error(), "retry_in", backoff.String())
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, relayMaxBackoff)
	}
	return nil
}

func (r *TerminalRelay) dialer() *websocket.Dialer {
	d := &websocket.Dialer{
		HandshakeTimeout:  relayDialTimeout,
		EnableCompression: false,
	}
	if r.cfg.HTTPClient != nil {
		if transport, ok := r.cfg.HTTPClient.Transport.(*http.Transport); ok && transport != nil {
			d.TLSClientConfig = transport.TLSClientConfig
			d.Proxy = transport.Proxy
		}
	}
	if target, err := url.Parse(r.httpURL); err == nil && d.TLSClientConfig == nil {
		// The pin of a local homelab lives in the process transport, which a
		// WebSocket does not use.
		d.TLSClientConfig = privatechannel.PinnedTLSConfigFor(http.DefaultTransport, target)
	}
	return d
}

func (r *TerminalRelay) connectAndServe(ctx context.Context) error {
	var conn *websocket.Conn
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		headers := http.Header{}
		if r.cfg.AuthorizeHeaders != nil {
			authHeaders, authErr := r.cfg.AuthorizeHeaders(ctx, http.MethodGet, r.httpURL, attempt > 0)
			if authErr != nil {
				return fmt.Errorf("authorize relay handshake: %w", authErr)
			}
			for k, values := range authHeaders {
				for _, v := range values {
					headers.Add(k, v)
				}
			}
		}
		if headers.Get("Authorization") == "" && r.cfg.AgentToken != "" {
			headers.Set("Authorization", "Bearer "+r.cfg.AgentToken)
		}

		dialCtx, cancelDial := context.WithTimeout(ctx, relayDialTimeout)
		var resp *http.Response
		conn, resp, err = r.dialer().DialContext(dialCtx, r.wsURL, headers)
		cancelDial()
		statusCode := 0
		if resp != nil {
			statusCode = resp.StatusCode
			if resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
		}
		if err == nil {
			break
		}
		if attempt == 0 && r.cfg.AuthorizeHeaders != nil && (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden) {
			continue
		}
		return err
	}
	if err != nil {
		return err
	}

	r.log.Info("guard_terminal_relay_connected")
	return r.serveConn(ctx, conn)
}

// relayRecord is one record waiting for a session's writer.
type relayRecord struct {
	kind       string
	data       []byte
	cols, rows int
	n          int
}

// relaySession is one container terminal session: the relay frames of one
// session ID and its executor stream. The WebSocket reader only enqueues;
// the session's writer and reader goroutines talk to the executor.
type relaySession struct {
	id      string
	records chan relayRecord
	// queued is the input bytes in records; credit the output the executor
	// may still send (granted minus received).
	mu       sync.Mutex
	queued   int
	credit   int
	override string
	done     chan struct{}
	stop     sync.Once
}

// violate ends the session with reason as soon as the executor reports its
// result: the executor is told to close, and the relay sees reason.
func (s *relaySession) violate(reason string) {
	s.mu.Lock()
	if s.override == "" {
		s.override = reason
	}
	s.mu.Unlock()
	s.stop.Do(func() { close(s.done) })
}

// enqueue hands a record to the writer without blocking. Input beyond the
// byte bound or a full queue ends the session with input_overrun.
func (s *relaySession) enqueue(record relayRecord) {
	s.mu.Lock()
	if record.kind == "in" {
		if s.queued+len(record.data) > relayInputQueueBytes {
			s.mu.Unlock()
			s.violate(terminalrelay.EndInputOverrun)
			return
		}
		s.queued += len(record.data)
	}
	s.mu.Unlock()
	select {
	case s.records <- record:
	default:
		s.violate(terminalrelay.EndInputOverrun)
	}
}

type relaySessions struct {
	mu       sync.Mutex
	sessions map[string]*relaySession
}

func (r *relaySessions) get(id string) *relaySession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[id]
}

func (r *relaySessions) remove(id string, s *relaySession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[id] == s {
		delete(r.sessions, id)
	}
}

func (r *relaySessions) all() []*relaySession {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := make([]*relaySession, 0, len(r.sessions))
	for _, s := range r.sessions {
		list = append(list, s)
	}
	return list
}

func (r *TerminalRelay) serveConn(ctx context.Context, conn *websocket.Conn) error {
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	var writeMu sync.Mutex
	sendFrame := func(frame terminalrelay.Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(relayWriteTimeout))
		return conn.WriteJSON(frame)
	}

	sessions := &relaySessions{sessions: map[string]*relaySession{}}
	defer func() {
		// The relay is gone: every session is told to close; the executor
		// runs its kill sequence.
		for _, s := range sessions.all() {
			s.violate(terminalrelay.EndControlPlaneGone)
		}
		_ = conn.Close()
	}()

	conn.SetReadLimit(terminalrelay.MaxFrameBytes)
	_ = conn.SetReadDeadline(time.Now().Add(relayPongWait))
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(relayPongWait))
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(relayWriteTimeout))
	})

	go func() {
		<-connCtx.Done()
		_ = conn.Close()
	}()

	for {
		var frame terminalrelay.Frame
		if err := conn.ReadJSON(&frame); err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(relayPongWait))
		if r.cfg.AuthorityRevoked != nil && r.cfg.AuthorityRevoked() {
			for _, s := range sessions.all() {
				s.violate(terminalrelay.EndIdentityRevoked)
			}
			return errors.New("guard identity revoked")
		}
		if frame.Type == terminalrelay.FrameOpen {
			r.handleOpen(connCtx, frame, sessions, sendFrame)
			continue
		}
		s := sessions.get(frame.SessionID)
		if s == nil {
			continue
		}
		switch frame.Type {
		case terminalrelay.FrameInput:
			raw, err := base64.StdEncoding.DecodeString(frame.DataB64)
			if err != nil || len(raw) == 0 || len(raw) > terminalrelay.MaxChunkBytes {
				s.violate(terminalrelay.EndProtocolViolation)
				continue
			}
			s.enqueue(relayRecord{kind: "in", data: raw})
		case terminalrelay.FrameResize:
			cols, rows := terminalrelay.ClampSize(frame.Cols, frame.Rows)
			s.enqueue(relayRecord{kind: "resize", cols: cols, rows: rows})
		case terminalrelay.FrameCredit:
			s.mu.Lock()
			ok := frame.Credit > 0 && frame.Credit <= terminalrelay.CreditWindow-s.credit
			if ok {
				s.credit += frame.Credit
			}
			s.mu.Unlock()
			if !ok {
				s.violate(terminalrelay.EndProtocolViolation)
				continue
			}
			s.enqueue(relayRecord{kind: "credit", n: frame.Credit})
		case terminalrelay.FrameClose:
			s.violate(firstNonEmptyReason(frame.Reason, terminalrelay.EndClientClosed))
		}
	}
}

// handleOpen pre-checks an open, admits it under the host's session cap and
// starts its executor stream. The executor verifies the signature, the
// identity and the container; the daemon checks only what it can: a
// well-formed intent for this session and a binding for this operation.
func (r *TerminalRelay) handleOpen(connCtx context.Context, frame terminalrelay.Frame, sessions *relaySessions, sendFrame func(terminalrelay.Frame) error) {
	id := strings.TrimSpace(frame.SessionID)
	if id == "" {
		return
	}
	refuse := func(reason string) {
		_ = sendFrame(terminalrelay.Frame{Type: terminalrelay.FrameError, SessionID: id, Reason: reason})
	}
	intent, err := guardbinding.DecodeTerminalIntent(frame.Intent)
	if err != nil || intent.SessionID != id || frame.Binding == nil ||
		frame.Binding.CommandID != guardbinding.TerminalCommandID(id) || frame.Binding.Operation != guardbinding.TerminalSessionOperation ||
		frame.Credit <= 0 || frame.Credit > terminalrelay.CreditWindow {
		refuse("invalid_request")
		return
	}
	s := &relaySession{id: id, records: make(chan relayRecord, relayRecordQueue), done: make(chan struct{})}
	sessions.mu.Lock()
	if _, exists := sessions.sessions[id]; exists {
		sessions.mu.Unlock()
		refuse("invalid_request")
		return
	}
	if len(sessions.sessions) >= terminalrelay.MaxSessionsPerAgent {
		sessions.mu.Unlock()
		refuse(terminalrelay.EndTerminalBusy)
		return
	}
	sessions.sessions[id] = s
	sessions.mu.Unlock()
	go r.runSession(connCtx, s, frame.Intent, *frame.Binding, frame.Credit, sessions, sendFrame)
}

// runSession carries one session between the relay and its executor stream
// until the executor's result, or EOF without one (executor_ended).
func (r *TerminalRelay) runSession(ctx context.Context, s *relaySession, intent json.RawMessage, binding guardbinding.Binding, initialCredit int,
	sessions *relaySessions, sendFrame func(terminalrelay.Frame) error,
) {
	defer sessions.remove(s.id, s)
	stream, err := r.cfg.OpenStream(ctx, intent, binding)
	if err != nil {
		r.log.Warn("guard_terminal_executor_unavailable", "session_id", s.id, "error", err.Error())
		_ = sendFrame(terminalrelay.Frame{Type: terminalrelay.FrameError, SessionID: s.id, Reason: "executor_unavailable"})
		return
	}
	defer func() { _ = stream.Close() }()

	// The writer is the only goroutine that writes to the executor. A done
	// session sends close once and then stops.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			// An ended session closes at once instead of draining input first.
			select {
			case <-s.done:
				_ = stream.SendClose()
				return
			default:
			}
			select {
			case <-s.done:
				_ = stream.SendClose()
				return
			case record := <-s.records:
				var err error
				switch record.kind {
				case "in":
					err = stream.SendInput(record.data)
					s.mu.Lock()
					s.queued -= len(record.data)
					s.mu.Unlock()
				case "resize":
					err = stream.SendResize(record.cols, record.rows)
				case "credit":
					err = stream.SendCredit(record.n)
				}
				if err != nil {
					s.violate(terminalrelay.EndInputStalled)
				}
			}
		}
	}()
	defer func() {
		s.stop.Do(func() { close(s.done) })
		<-writerDone
	}()

	opened := false
	for {
		event, err := stream.ReadEvent()
		if err != nil {
			reason := terminalrelay.EndExecutorEnded
			kind := terminalrelay.FrameError
			if opened {
				kind = terminalrelay.FrameClosed
			}
			_ = sendFrame(terminalrelay.Frame{Type: kind, SessionID: s.id, Reason: reason})
			r.log.Info("guard_terminal_session_ended", "session_id", s.id, "reason", reason)
			return
		}
		if event.Type == TerminalEventOpened {
			opened = true
		}
		if r.handleEvent(s, event, initialCredit, sendFrame) {
			return
		}
	}
}

// handleEvent forwards one executor event to the relay and reports whether
// it was the session's last. Output beyond the credit the control plane
// granted is a protocol violation: the executor is told to close.
func (r *TerminalRelay) handleEvent(s *relaySession, event TerminalEvent, initialCredit int, sendFrame func(terminalrelay.Frame) error) bool {
	switch event.Type {
	case TerminalEventError:
		_ = sendFrame(terminalrelay.Frame{Type: terminalrelay.FrameError, SessionID: s.id, Reason: firstNonEmptyReason(event.Code, terminalrelay.EndExecutorEnded)})
		return true
	case TerminalEventOpened:
		s.mu.Lock()
		s.credit = initialCredit
		s.mu.Unlock()
		// The initial window reaches the executor as its first credit record
		// (design Appendix C, slice 1, item 5).
		s.enqueue(relayRecord{kind: "credit", n: initialCredit})
		if err := sendFrame(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: s.id}); err != nil {
			s.violate(terminalrelay.EndControlPlaneGone)
		}
		r.log.Info("guard_terminal_session_opened", "session_id", s.id)
	case TerminalEventOut:
		s.mu.Lock()
		within := len(event.Data) <= s.credit
		if within {
			s.credit -= len(event.Data)
		}
		s.mu.Unlock()
		if !within {
			s.violate(terminalrelay.EndProtocolViolation)
			return false
		}
		if err := sendFrame(terminalrelay.Frame{Type: terminalrelay.FrameOutput, SessionID: s.id, DataB64: base64.StdEncoding.EncodeToString(event.Data)}); err != nil {
			s.violate(terminalrelay.EndControlPlaneGone)
		}
	case TerminalEventResult:
		s.mu.Lock()
		reason := firstNonEmptyReason(s.override, event.Reason)
		s.mu.Unlock()
		_ = sendFrame(terminalrelay.Frame{Type: terminalrelay.FrameClosed, SessionID: s.id, Reason: reason, Cleanup: event.Cleanup})
		r.log.Info("guard_terminal_session_ended", "session_id", s.id, "reason", reason, "cleanup", event.Cleanup)
		return true
	}
	return false
}

func firstNonEmptyReason(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return terminalrelay.EndExecutorEnded
}
