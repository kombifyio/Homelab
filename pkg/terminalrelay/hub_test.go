package terminalrelay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// fakeGuard is the Guard end of one relay WebSocket.
type fakeGuard struct {
	t      *testing.T
	conn   *websocket.Conn
	frames chan Frame
}

func (g *fakeGuard) send(frame Frame) {
	g.t.Helper()
	if err := g.conn.WriteJSON(frame); err != nil {
		g.t.Fatalf("guard write: %v", err)
	}
}

// next returns the next frame of the given type, skipping others.
func (g *fakeGuard) next(kind string) Frame {
	g.t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame, ok := <-g.frames:
			if !ok {
				g.t.Fatalf("relay closed while waiting for %s", kind)
			}
			if frame.Type == kind {
				return frame
			}
		case <-deadline:
			g.t.Fatalf("no %s frame", kind)
		}
	}
}

func (g *fakeGuard) closed() bool {
	select {
	case _, ok := <-g.frames:
		return !ok
	case <-time.After(2 * time.Second):
		return false
	}
}

// connectGuard serves one Guard identity on hub over a loopback WebSocket.
func connectGuard(t *testing.T, hub *Hub, identity AgentIdentity) *fakeGuard {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		hub.ServeAgent(context.Background(), identity, conn)
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	guard := &fakeGuard{t: t, conn: conn, frames: make(chan Frame, 256)}
	go func() {
		defer close(guard.frames)
		for {
			var frame Frame
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			guard.frames <- frame
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !hub.IsConnected(identity.TenantID, identity.ServerID, identity.WorkerID) {
		if time.Now().After(deadline) {
			t.Fatal("guard did not register")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return guard
}

// recordingSink is a browser: it records output, or fails each write.
type recordingSink struct {
	mu     sync.Mutex
	chunks [][]byte
	fail   error
	block  chan struct{}
}

func (s *recordingSink) WriteOutput(chunk []byte, _ time.Time) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.chunks = append(s.chunks, append([]byte(nil), chunk...))
	return nil
}

func (s *recordingSink) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.chunks {
		n += len(c)
	}
	return n
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

var testIdentity = AgentIdentity{TenantID: "tenant-1", WorkerID: "worker-1", ServerID: "server-1"}

func openRequest(id string, sink OutputSink) OpenRequest {
	return OpenRequest{
		TenantID: testIdentity.TenantID, ServerID: testIdentity.ServerID, WorkerID: testIdentity.WorkerID, SessionID: id,
		Intent:     json.RawMessage(`{"schema":"` + guardbinding.TerminalIntentSchema + `","session_id":"` + id + `"}`),
		Binding:    guardbinding.Binding{CommandID: guardbinding.TerminalCommandID(id), Operation: guardbinding.TerminalSessionOperation, Signature: "sig"},
		Sink:       sink,
		StillBound: func(context.Context) (bool, error) { return true, nil },
	}
}

// open opens a session and answers the open as the Guard.
func open(t *testing.T, hub *Hub, guard *fakeGuard, id string, sink OutputSink) *Session {
	t.Helper()
	type result struct {
		s   *Session
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := hub.OpenSession(context.Background(), openRequest(id, sink))
		done <- result{s, err}
	}()
	frame := guard.next(FrameOpen)
	if frame.SessionID != id || len(frame.Intent) == 0 || frame.Binding == nil || frame.Credit != CreditWindow || frame.Binding.CommandID != guardbinding.TerminalCommandID(id) {
		t.Fatalf("open frame %+v", frame)
	}
	guard.send(Frame{Type: FrameOpened, SessionID: id})
	r := <-done
	if r.err != nil {
		t.Fatalf("open %s: %v", id, r.err)
	}
	return r.s
}

func output(n int) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", n)))
}

func waitClosed(t *testing.T, s *Session) string {
	t.Helper()
	select {
	case reason := <-s.Closed():
		return reason
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end")
	}
	return ""
}

// A29: the protocol has no host shell. An open without a signed intent, a
// binding or a sink is refused before anything reaches the Guard.
func TestHubRefusesOpenWithoutIntent(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	for name, mutate := range map[string]func(*OpenRequest){
		"no intent":        func(r *OpenRequest) { r.Intent = nil },
		"intent not JSON":  func(r *OpenRequest) { r.Intent = json.RawMessage("container") },
		"unsigned binding": func(r *OpenRequest) { r.Binding.Signature = "" },
		"no command":       func(r *OpenRequest) { r.Binding.CommandID = "" },
		"no output sink":   func(r *OpenRequest) { r.Sink = nil },
		"no session":       func(r *OpenRequest) { r.SessionID = "" },
		"no binding check": func(r *OpenRequest) { r.StillBound = nil },
	} {
		req := openRequest("0b7c4f0e-1d2a-4c3b-9e8f-112233445566", &recordingSink{})
		mutate(&req)
		if _, err := hub.OpenSession(context.Background(), req); !errors.Is(err, ErrInvalidOpen) {
			t.Errorf("%s: %v", name, err)
		}
	}
	select {
	case frame := <-guard.frames:
		t.Fatalf("a refused open reached the Guard: %+v", frame)
	case <-time.After(50 * time.Millisecond):
	}
}

// Lookup isolation: a session opens only on the Guard bound to the same
// tenant and server, and a third session on one Guard is refused.
func TestHubLookupIsolationAndCap(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	for name, req := range map[string]OpenRequest{
		"other tenant": func() OpenRequest { r := openRequest("s-x", &recordingSink{}); r.TenantID = "tenant-2"; return r }(),
		"other server": func() OpenRequest { r := openRequest("s-y", &recordingSink{}); r.ServerID = "server-2"; return r }(),
		"other worker": func() OpenRequest {
			r := openRequest("s-z", &recordingSink{})
			r.WorkerID = "worker-2"
			r.ServerID = ""
			return r
		}(),
	} {
		if _, err := hub.OpenSession(context.Background(), req); !errors.Is(err, ErrAgentNotConnected) {
			t.Errorf("%s: %v", name, err)
		}
	}
	open(t, hub, guard, "s1", &recordingSink{})
	open(t, hub, guard, "s2", &recordingSink{})
	if _, err := hub.OpenSession(context.Background(), openRequest("s3", &recordingSink{})); !errors.Is(err, ErrTooManySessions) {
		t.Errorf("A23 third session: %v", err)
	}
}

// F09 and F11: output flows only within the credit window; the hub grants
// credit for every chunk written to the browser; output beyond the credit
// ends the session as a protocol violation.
func TestHubCreditAndProtocolViolation(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	sink := &recordingSink{}
	s := open(t, hub, guard, "s1", sink)
	guard.send(Frame{Type: FrameOutput, SessionID: "s1", DataB64: output(MaxChunkBytes)})
	if credit := guard.next(FrameCredit); credit.Credit != MaxChunkBytes || credit.SessionID != "s1" {
		t.Fatalf("credit after a write %+v", credit)
	}
	if sink.total() != MaxChunkBytes {
		t.Fatalf("browser got %d bytes", sink.total())
	}

	// A browser that is not written to holds credit back: the Guard may send
	// the window and no more.
	blocked := &recordingSink{block: make(chan struct{})}
	stalled := open(t, hub, guard, "s2", blocked)
	for sent := 0; sent < CreditWindow; sent += MaxChunkBytes {
		guard.send(Frame{Type: FrameOutput, SessionID: "s2", DataB64: output(MaxChunkBytes)})
	}
	time.Sleep(50 * time.Millisecond)
	stalled.mu.Lock()
	held := stalled.queued + stalled.credit
	stalled.mu.Unlock()
	if held > CreditWindow {
		t.Fatalf("queue %d beyond the window", held)
	}
	guard.send(Frame{Type: FrameOutput, SessionID: "s2", DataB64: output(1)})
	if reason := waitClosed(t, stalled); reason != EndProtocolViolation {
		t.Fatalf("F11 output beyond credit: %q", reason)
	}
	if closeFrame := guard.next(FrameClose); closeFrame.SessionID != "s2" || closeFrame.Reason != EndProtocolViolation {
		t.Fatalf("the Guard was not told to close: %+v", closeFrame)
	}
	close(blocked.block)

	for name, data := range map[string]string{"empty": "", "not base64": "@@@", "oversized": output(MaxChunkBytes + 1)} {
		sid := "bad-" + strings.ReplaceAll(name, " ", "-")
		bad := open(t, hub, guard, sid, &recordingSink{})
		guard.send(Frame{Type: FrameOutput, SessionID: sid, DataB64: data})
		if reason := waitClosed(t, bad); reason != EndProtocolViolation {
			t.Errorf("%s output: %q", name, reason)
		}
	}
	s.Close(EndClientClosed)
}

// F10 and F19: a browser write that times out (nothing accepted, or a full
// send buffer) ends only that session with output_stalled; the other session
// of the Guard keeps flowing.
func TestHubOutputStalled(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	stalledSink := &recordingSink{fail: timeoutError{}}
	stalled := open(t, hub, guard, "s1", stalledSink)
	healthySink := &recordingSink{}
	open(t, hub, guard, "s2", healthySink)
	guard.send(Frame{Type: FrameOutput, SessionID: "s1", DataB64: output(10)})
	if reason := waitClosed(t, stalled); reason != EndOutputStalled {
		t.Fatalf("stalled browser: %q", reason)
	}
	guard.send(Frame{Type: FrameOutput, SessionID: "s2", DataB64: output(10)})
	if credit := guard.next(FrameCredit); credit.SessionID != "s2" {
		t.Fatalf("the other session stopped: %+v", credit)
	}
	if healthySink.total() != 10 {
		t.Fatal("the other session lost output")
	}
}

// F07: a relay frame over 64 KiB from the Guard closes the relay and ends
// every session; WriteInput never sends a frame over the chunk bound.
func TestHubFrameBounds(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	s := open(t, hub, guard, "s1", &recordingSink{})
	if err := s.WriteInput([]byte(strings.Repeat("p", 40<<10))); err != nil {
		t.Fatal(err)
	}
	total := 0
	for total < 40<<10 {
		frame := guard.next(FrameInput)
		raw, err := base64.StdEncoding.DecodeString(frame.DataB64)
		if err != nil || len(raw) > MaxChunkBytes {
			t.Fatalf("F01 input frame of %d bytes", len(raw))
		}
		total += len(raw)
	}
	guard.send(Frame{Type: FrameOutput, SessionID: "s1", DataB64: strings.Repeat("A", MaxFrameBytes)})
	if reason := waitClosed(t, s); reason != EndProtocolViolation {
		t.Fatalf("F07 oversized relay frame: %q", reason)
	}
	if !guard.closed() {
		t.Fatal("F07 the relay stayed open")
	}
	if hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID) {
		t.Fatal("F07 the Guard stayed registered")
	}
}

// DisconnectWorker ends the relay and every session with identity_revoked;
// CloseServerSessions ends the server's sessions with its reason, tells the
// Guard, and keeps the relay.
func TestHubDisconnectAndCloseServerSessions(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	s1 := open(t, hub, guard, "s1", &recordingSink{})
	_ = hub.CloseServerSessions(testIdentity.TenantID, "server-other", "", EndTurnedOff)
	_ = hub.CloseServerSessions("tenant-2", testIdentity.ServerID, testIdentity.WorkerID, EndTurnedOff)
	select {
	case reason := <-s1.Closed():
		t.Fatalf("another server's or tenant's toggle ended the session: %q", reason)
	case <-time.After(50 * time.Millisecond):
	}
	if err := hub.CloseServerSessions(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID, EndTurnedOff); err != nil {
		t.Fatalf("close: %v", err)
	}
	if reason := waitClosed(t, s1); reason != EndTurnedOff {
		t.Fatalf("turned off: %q", reason)
	}
	if frame := guard.next(FrameClose); frame.SessionID != "s1" || frame.Reason != EndTurnedOff {
		t.Fatalf("the Guard was not told: %+v", frame)
	}
	if !hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID) {
		t.Fatal("turning a server off closed the relay")
	}

	s2 := open(t, hub, guard, "s2", &recordingSink{})
	hub.DisconnectWorker("tenant-2", testIdentity.WorkerID)
	if !hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID) {
		t.Fatal("another tenant's revocation closed the relay")
	}
	hub.DisconnectWorker(testIdentity.TenantID, testIdentity.WorkerID)
	if reason := waitClosed(t, s2); reason != EndIdentityRevoked {
		t.Fatalf("revocation: %q", reason)
	}
	if hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID) || !guard.closed() {
		t.Fatal("the revoked Guard's relay stayed open")
	}
}

// The Guard's closed frame carries the host's cleanup verdict; an error
// frame before opened refuses the open with the host's code.
func TestHubClosedAndRefusedOpen(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	s := open(t, hub, guard, "s1", &recordingSink{})
	guard.send(Frame{Type: FrameClosed, SessionID: "s1", Reason: EndProcessExited, Cleanup: "incomplete"})
	if reason := waitClosed(t, s); reason != EndProcessExited || s.Cleanup() != "incomplete" {
		t.Fatalf("closed %q cleanup %q", reason, s.Cleanup())
	}
	done := make(chan error, 1)
	go func() {
		_, err := hub.OpenSession(context.Background(), openRequest("s2", &recordingSink{}))
		done <- err
	}()
	guard.next(FrameOpen)
	guard.send(Frame{Type: FrameError, SessionID: "s2", Reason: "container_not_eligible"})
	if err := <-done; err == nil || err.Error() != "container_not_eligible" {
		t.Fatalf("refused open: %v", err)
	}
}

// bindingFake is the control plane's answer to the binding recheck.
type bindingFake struct {
	mu     sync.Mutex
	bound  bool
	err    error
	checks int
	// script, when set, answers the checks in order before bound and err.
	script []error
}

func (b *bindingFake) check(context.Context) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checks++
	if len(b.script) > 0 {
		err := b.script[0]
		b.script = b.script[1:]
		return err == nil, err
	}
	return b.bound, b.err
}

func (b *bindingFake) set(bound bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bound, b.err = bound, err
}

func (b *bindingFake) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.checks
}

// A30, tenant rebind (design 5.4): the hub rechecks that a live session's
// server still belongs to its tenant and worker binding at the open and then
// every interval. A mismatch ends the session with identity_revoked and tells
// the Guard; a check that cannot be made is retried, and the third
// consecutive one ends the session; a successful check resets the count.
func TestHubBindingRecheck(t *testing.T) {
	hub := NewHub()
	hub.checkEvery = 20 * time.Millisecond
	guard := connectGuard(t, hub, testIdentity)

	unbound := &bindingFake{}
	req := openRequest("s0", &recordingSink{})
	req.StillBound = unbound.check
	if _, err := hub.OpenSession(context.Background(), req); err == nil || err.Error() != EndIdentityRevoked {
		t.Fatalf("an open for an unbound server: %v", err)
	}
	// A check that cannot be made at the open fails closed too.
	unverified := &bindingFake{bound: true, err: errors.New("store unavailable")}
	req = openRequest("s0b", &recordingSink{})
	req.StillBound = unverified.check
	if _, err := hub.OpenSession(context.Background(), req); err == nil || err.Error() != EndIdentityRevoked {
		t.Fatalf("an open whose binding cannot be checked: %v", err)
	}
	select {
	case frame := <-guard.frames:
		t.Fatalf("an unbound or unverified open reached the Guard: %+v", frame)
	case <-time.After(50 * time.Millisecond):
	}

	openWith := func(id string, binding *bindingFake) *Session {
		t.Helper()
		done := make(chan *Session, 1)
		go func() {
			r := openRequest(id, &recordingSink{})
			r.StillBound = binding.check
			s, err := hub.OpenSession(context.Background(), r)
			if err != nil {
				t.Errorf("open %s: %v", id, err)
			}
			done <- s
		}()
		guard.next(FrameOpen)
		guard.send(Frame{Type: FrameOpened, SessionID: id})
		return <-done
	}

	rebound := &bindingFake{bound: true}
	s1 := openWith("s1", rebound)
	time.Sleep(70 * time.Millisecond)
	select {
	case reason := <-s1.Closed():
		t.Fatalf("a bound session ended: %q", reason)
	default:
	}
	if rebound.count() < 2 {
		t.Fatalf("the binding was checked %d times", rebound.count())
	}
	rebound.set(false, nil) // the operator committed a tenant rebind
	if reason := waitClosed(t, s1); reason != EndIdentityRevoked {
		t.Fatalf("rebind mid-session: %q", reason)
	}
	if frame := guard.next(FrameClose); frame.SessionID != "s1" || frame.Reason != EndIdentityRevoked {
		t.Fatalf("the Guard was not told: %+v", frame)
	}

	// The open's check, then two failures, a success that resets the count,
	// two failures again: the session lives. Then every check fails, and the
	// third in a row ends it.
	unavailable := errors.New("store unavailable")
	flaky := &bindingFake{bound: true, script: []error{nil, unavailable, unavailable, nil, unavailable, unavailable, nil}}
	s2 := openWith("s2", flaky)
	for flaky.count() < 7 {
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case reason := <-s2.Closed():
		t.Fatalf("checks that failed twice in a row ended the session: %q", reason)
	default:
	}
	flaky.set(true, unavailable)
	if reason := waitClosed(t, s2); reason != EndIdentityRevoked {
		t.Fatalf("three failed checks in a row: %q", reason)
	}
}

// CloseServerSessions finds a relay that registered without a server ID by
// its worker, as an open does; and when the Guard cannot be told to end a
// session, it says so and closes the relay, which ends every session there.
func TestHubCloseServerSessionsByWorkerAndUndelivered(t *testing.T) {
	hub := NewHub()
	workerOnly := AgentIdentity{TenantID: testIdentity.TenantID, WorkerID: testIdentity.WorkerID}
	guard := connectGuard(t, hub, workerOnly)
	s1 := open(t, hub, guard, "s1", &recordingSink{})
	if err := hub.CloseServerSessions(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID, EndTurnedOff); err != nil {
		t.Fatalf("close: %v", err)
	}
	if reason := waitClosed(t, s1); reason != EndTurnedOff {
		t.Fatalf("a worker-keyed relay kept its session: %q", reason)
	}

	s2 := open(t, hub, guard, "s2", &recordingSink{})
	hub.mu.RLock()
	agent := hub.lookupLocked(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID)
	hub.mu.RUnlock()
	tcp, ok := agent.conn.UnderlyingConn().(*net.TCPConn)
	if !ok {
		t.Fatal("loopback relay is not TCP")
	}
	_ = tcp.CloseWrite()
	if err := hub.CloseServerSessions(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID, EndTurnedOff); !errors.Is(err, ErrCloseUndelivered) {
		t.Fatalf("an undelivered close was not reported: %v", err)
	}
	if reason := waitClosed(t, s2); reason != EndTurnedOff {
		t.Fatalf("session: %q", reason)
	}
	for deadline := time.Now().Add(2 * time.Second); hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the relay stayed open after an undelivered close")
		}
	}
}

// Design 6.9: a binding check that answers ErrTurnedOff (the owner's stored
// switch is off, possibly stored through another replica) refuses the open
// and ends a live session with turned_off at the next recheck, without the
// three tries a check that cannot be made gets.
func TestHubBindingTurnedOff(t *testing.T) {
	hub := NewHub(WithBindingCheckInterval(20 * time.Millisecond))
	guard := connectGuard(t, hub, testIdentity)
	off := &bindingFake{bound: false, err: ErrTurnedOff}
	req := openRequest("s0", &recordingSink{})
	req.StillBound = off.check
	if _, err := hub.OpenSession(context.Background(), req); !errors.Is(err, ErrTurnedOff) {
		t.Fatalf("an open with the switch off: %v", err)
	}
	live := &bindingFake{bound: true}
	s1 := func() *Session {
		done := make(chan *Session, 1)
		go func() {
			r := openRequest("s1", &recordingSink{})
			r.StillBound = live.check
			s, err := hub.OpenSession(context.Background(), r)
			if err != nil {
				t.Errorf("open: %v", err)
			}
			done <- s
		}()
		guard.next(FrameOpen)
		guard.send(Frame{Type: FrameOpened, SessionID: "s1"})
		return <-done
	}()
	live.set(false, ErrTurnedOff)
	if reason := waitClosed(t, s1); reason != EndTurnedOff {
		t.Fatalf("a live session after the switch: %q", reason)
	}
	if frame := guard.next(FrameClose); frame.SessionID != "s1" || frame.Reason != EndTurnedOff {
		t.Fatalf("the Guard was not told: %+v", frame)
	}
	if live.count() > 3 {
		t.Fatalf("ended after %d checks, not at the first that saw off", live.count())
	}
}

// Closing one session whose close the Guard cannot be told of closes the
// relay, so the Guard ends it.
func TestHubCloseUndeliveredClosesRelay(t *testing.T) {
	hub := NewHub()
	guard := connectGuard(t, hub, testIdentity)
	s1 := open(t, hub, guard, "s1", &recordingSink{})
	hub.mu.RLock()
	agent := hub.lookupLocked(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID)
	hub.mu.RUnlock()
	tcp, ok := agent.conn.UnderlyingConn().(*net.TCPConn)
	if !ok {
		t.Fatal("loopback relay is not TCP")
	}
	_ = tcp.CloseWrite()
	s1.Close(EndTurnedOff)
	for deadline := time.Now().Add(2 * time.Second); hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the relay stayed open after an undelivered close")
		}
	}
}

// R2 of the slice 4 review: a binding recheck that ends a session goes
// through Close. When the Guard cannot be told (a stalled write path on this
// replica), the relay is closed so the Guard ends the session at once,
// instead of at the relay's ping timeout.
func TestHubBindingRecheckUndeliveredClosesRelay(t *testing.T) {
	for name, verdict := range map[string]struct {
		bound  bool
		err    error
		reason string
	}{
		"turned off":   {err: ErrTurnedOff, reason: EndTurnedOff},
		"binding gone": {bound: false, reason: EndIdentityRevoked},
		// Three consecutive checks that cannot be made (F5 of the flag-on
		// review).
		"three failed checks": {err: errors.New("store unavailable"), reason: EndIdentityRevoked},
	} {
		t.Run(name, func(t *testing.T) {
			hub := NewHub(WithBindingCheckInterval(20 * time.Millisecond))
			guard := connectGuard(t, hub, testIdentity)
			live := &bindingFake{bound: true}
			done := make(chan *Session, 1)
			go func() {
				r := openRequest("s1", &recordingSink{})
				r.StillBound = live.check
				s, err := hub.OpenSession(context.Background(), r)
				if err != nil {
					t.Errorf("open: %v", err)
				}
				done <- s
			}()
			guard.next(FrameOpen)
			guard.send(Frame{Type: FrameOpened, SessionID: "s1"})
			s1 := <-done
			if s1 == nil {
				t.FailNow()
			}
			hub.mu.RLock()
			agent := hub.lookupLocked(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID)
			hub.mu.RUnlock()
			tcp, ok := agent.conn.UnderlyingConn().(*net.TCPConn)
			if !ok {
				t.Fatal("loopback relay is not TCP")
			}
			_ = tcp.CloseWrite()
			live.set(verdict.bound, verdict.err)
			if reason := waitClosed(t, s1); reason != verdict.reason {
				t.Fatalf("session: %q, want %q", reason, verdict.reason)
			}
			for deadline := time.Now().Add(2 * time.Second); hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the relay stayed open after an undelivered close")
				}
			}
		})
	}
}

// F3 of the flag-on review: whichever path ends a session first, a close the
// Guard cannot be told of closes the relay. Here the browser write fails or
// the Guard breaks the protocol on a relay whose write path is stalled, and
// the owner's off that follows finds nothing left to end: the relay is
// closed all the same, so the Guard ends the session at once.
func TestHubUndeliveredCloseOnAnyEndClosesRelay(t *testing.T) {
	for name, tc := range map[string]struct {
		sink   *recordingSink
		data   string
		reason string
	}{
		"browser write fails": {sink: &recordingSink{fail: errors.New("browser gone")}, data: output(16), reason: "websocket_write_failed"},
		"protocol violation":  {sink: &recordingSink{}, data: "@@@", reason: EndProtocolViolation},
		// The output reaches the browser, the credit back to the Guard fails.
		"credit write fails": {sink: &recordingSink{}, data: output(16), reason: EndGuardDisconnected},
	} {
		t.Run(name, func(t *testing.T) {
			hub := NewHub()
			guard := connectGuard(t, hub, testIdentity)
			s1 := open(t, hub, guard, "s1", tc.sink)
			hub.mu.RLock()
			agent := hub.lookupLocked(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID)
			hub.mu.RUnlock()
			tcp, ok := agent.conn.UnderlyingConn().(*net.TCPConn)
			if !ok {
				t.Fatal("loopback relay is not TCP")
			}
			_ = tcp.CloseWrite()
			guard.send(Frame{Type: FrameOutput, SessionID: "s1", DataB64: tc.data})
			if reason := waitClosed(t, s1); reason != tc.reason {
				t.Fatalf("session: %q, want %q", reason, tc.reason)
			}
			_ = hub.CloseServerSessions(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID, EndTurnedOff)
			for deadline := time.Now().Add(2 * time.Second); hub.IsConnected(testIdentity.TenantID, testIdentity.ServerID, testIdentity.WorkerID); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the relay stayed open after an undelivered close")
				}
			}
		})
	}
}
