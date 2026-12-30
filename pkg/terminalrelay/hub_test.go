package terminalrelay

import (
	"context"
	"encoding/json"
	"errors"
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
