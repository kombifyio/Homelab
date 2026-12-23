package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

// The daemon side of the Guard terminal relay (design 4.4, 4.8, 4.9 and 10):
// it pre-checks each open, holds the host's session cap, carries bytes to the
// terminal executor's stream under the control plane's credit, bounds input,
// and reports an executor that ended without a result.

// fakeStream is one session on the terminal executor socket.
type fakeStream struct {
	events  chan TerminalEvent
	mu      sync.Mutex
	records []string
	// inputGate, when set, holds every SendInput until it is closed.
	inputGate chan struct{}
	closed    chan struct{}
	once      sync.Once
}

func newFakeStream() *fakeStream {
	return &fakeStream{events: make(chan TerminalEvent, 16), closed: make(chan struct{})}
}

func (s *fakeStream) ReadEvent() (TerminalEvent, error) {
	select {
	case event, ok := <-s.events:
		if !ok {
			return TerminalEvent{}, io.EOF
		}
		return event, nil
	case <-s.closed:
		return TerminalEvent{}, io.EOF
	}
}

func (s *fakeStream) record(r string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, r)
}

func (s *fakeStream) SendInput(data []byte) error {
	if s.inputGate != nil {
		<-s.inputGate
	}
	s.record("in:" + string(data[:min(len(data), 8)]))
	return nil
}
func (s *fakeStream) SendResize(cols, rows int) error { s.record("resize"); return nil }
func (s *fakeStream) SendCredit(n int) error {
	s.record("credit:" + itoa(n))
	return nil
}
func (s *fakeStream) SendClose() error { s.record("close"); return nil }
func (s *fakeStream) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func (s *fakeStream) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.records...)
}

func (s *fakeStream) waitRecord(t *testing.T, want string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, r := range s.recorded() {
			if r == want {
				return
			}
		}
	}
	t.Fatalf("the executor never got %q: %v", want, s.recorded())
}

func itoa(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

// relayHarness is the control plane end of the daemon's relay WebSocket.
type relayHarness struct {
	t       *testing.T
	conn    *websocket.Conn
	frames  chan terminalrelay.Frame
	mu      sync.Mutex
	streams map[string]*fakeStream
	opened  int
	nextIn  func() *fakeStream
}

func newRelayHarness(t *testing.T) *relayHarness {
	t.Helper()
	h := &relayHarness{t: t, frames: make(chan terminalrelay.Frame, 64), streams: map[string]*fakeStream{}}
	connected := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		connected <- conn
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	relay, err := NewTerminalRelay(TerminalRelayConfig{
		RelayURL: server.URL, AgentToken: "test-token",
		OpenStream: func(_ context.Context, intent json.RawMessage, _ guardbinding.Binding) (TerminalStream, error) {
			decoded, err := guardbinding.DecodeTerminalIntent(intent)
			if err != nil {
				return nil, err
			}
			stream := newFakeStream()
			if h.nextIn != nil {
				stream = h.nextIn()
			}
			h.mu.Lock()
			h.streams[decoded.SessionID] = stream
			h.opened++
			h.mu.Unlock()
			return stream, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = relay.Run(ctx) }()
	select {
	case h.conn = <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("the relay did not connect")
	}
	go func() {
		for {
			var frame terminalrelay.Frame
			if err := h.conn.ReadJSON(&frame); err != nil {
				return
			}
			h.frames <- frame
		}
	}()
	return h
}

func (h *relayHarness) send(frame terminalrelay.Frame) {
	h.t.Helper()
	if err := h.conn.WriteJSON(frame); err != nil {
		h.t.Fatal(err)
	}
}

func (h *relayHarness) next() terminalrelay.Frame {
	h.t.Helper()
	select {
	case frame := <-h.frames:
		return frame
	case <-time.After(2 * time.Second):
		h.t.Fatal("no frame from the daemon")
	}
	return terminalrelay.Frame{}
}

func (h *relayHarness) stream(id string) *fakeStream {
	h.t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h.mu.Lock()
		s := h.streams[id]
		h.mu.Unlock()
		if s != nil {
			return s
		}
	}
	h.t.Fatalf("no executor stream for %s", id)
	return nil
}

func sessionID(n int) string {
	return "0b7c4f0e-1d2a-4c3b-9e8f-1122334455" + strings.Repeat("0", 2-len(itoa(n))) + itoa(n)
}

func openFrame(t *testing.T, id string, credit int) terminalrelay.Frame {
	t.Helper()
	intent, err := json.Marshal(guardbinding.TerminalIntent{
		Schema: guardbinding.TerminalIntentSchema, SessionID: id, ServerID: "srv-1", WorkerID: "wrk-1",
		Container: "stackkit-media-main-jellyfin-1", Cols: 120, Rows: 40,
		IssuedAt: time.Now().UTC(), NotAfter: time.Now().UTC().Add(time.Hour), AuditRef: "evt-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return terminalrelay.Frame{Type: terminalrelay.FrameOpen, SessionID: id, Intent: intent, Credit: credit,
		Binding: &guardbinding.Binding{CommandID: guardbinding.TerminalCommandID(id), Operation: guardbinding.TerminalSessionOperation, Signature: "sig"}}
}

func out(n int) TerminalEvent {
	return TerminalEvent{Type: TerminalEventOut, Data: []byte(strings.Repeat("o", n))}
}

// The pre-check answers invalid_request and never reaches the executor.
func TestTerminalRelayPreCheck(t *testing.T) {
	h := newRelayHarness(t)
	id := sessionID(1)
	cases := map[string]func(*terminalrelay.Frame){
		"intent not decodable": func(f *terminalrelay.Frame) { f.Intent = json.RawMessage(`{"schema":"x"}`) },
		"intent of another session": func(f *terminalrelay.Frame) {
			other := openFrame(t, sessionID(2), terminalrelay.CreditWindow)
			f.Intent = other.Intent
		},
		"no binding":             func(f *terminalrelay.Frame) { f.Binding = nil },
		"binding for another op": func(f *terminalrelay.Frame) { f.Binding.Operation = "stackkit.execute" },
		"binding for another id": func(f *terminalrelay.Frame) { f.Binding.CommandID = "terminal-other" },
		"no initial credit":      func(f *terminalrelay.Frame) { f.Credit = 0 },
		"credit beyond window":   func(f *terminalrelay.Frame) { f.Credit = terminalrelay.CreditWindow + 1 },
	}
	for name, mutate := range cases {
		frame := openFrame(t, id, terminalrelay.CreditWindow)
		mutate(&frame)
		h.send(frame)
		if got := h.next(); got.Type != terminalrelay.FrameError || got.SessionID != id || got.Reason != "invalid_request" {
			t.Errorf("%s: %+v", name, got)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.opened != 0 {
		t.Fatalf("a refused open reached the executor %d times", h.opened)
	}
}

// The host's cap: a third session answers terminal_busy while two run.
func TestTerminalRelaySessionCap(t *testing.T) {
	h := newRelayHarness(t)
	h.send(openFrame(t, sessionID(1), terminalrelay.CreditWindow))
	h.send(openFrame(t, sessionID(2), terminalrelay.CreditWindow))
	h.stream(sessionID(1))
	h.stream(sessionID(2))
	h.send(openFrame(t, sessionID(3), terminalrelay.CreditWindow))
	if got := h.next(); got.Type != terminalrelay.FrameError || got.SessionID != sessionID(3) || got.Reason != terminalrelay.EndTerminalBusy {
		t.Fatalf("third session: %+v", got)
	}
}

// The initial window reaches the executor as its first credit record after
// opened; output flows within the credit; output beyond it ends the session
// as a protocol violation, reported with the executor's result.
func TestTerminalRelayCredit(t *testing.T) {
	h := newRelayHarness(t)
	id := sessionID(1)
	h.send(openFrame(t, id, 100))
	stream := h.stream(id)
	stream.events <- TerminalEvent{Type: TerminalEventOpened}
	if got := h.next(); got.Type != terminalrelay.FrameOpened {
		t.Fatalf("opened: %+v", got)
	}
	stream.waitRecord(t, "credit:100")
	if first := stream.recorded()[0]; first != "credit:100" {
		t.Fatalf("the first record is %q, not the initial credit", first)
	}
	stream.events <- out(60)
	if got := h.next(); got.Type != terminalrelay.FrameOutput || got.DataB64 != base64.StdEncoding.EncodeToString([]byte(strings.Repeat("o", 60))) {
		t.Fatalf("output: %+v", got)
	}
	h.send(terminalrelay.Frame{Type: terminalrelay.FrameCredit, SessionID: id, Credit: 60})
	stream.waitRecord(t, "credit:60")
	stream.events <- out(101) // 100 granted: 40 left plus 60 returned
	stream.waitRecord(t, "close")
	stream.events <- TerminalEvent{Type: TerminalEventResult, Reason: "client_closed", Cleanup: "complete"}
	if got := h.next(); got.Type != terminalrelay.FrameClosed || got.Reason != terminalrelay.EndProtocolViolation || got.Cleanup != "complete" {
		t.Fatalf("output beyond credit: %+v", got)
	}
}

// A credit frame beyond the window is a protocol violation too.
func TestTerminalRelayCreditBeyondWindow(t *testing.T) {
	h := newRelayHarness(t)
	id := sessionID(1)
	h.send(openFrame(t, id, terminalrelay.CreditWindow))
	stream := h.stream(id)
	stream.events <- TerminalEvent{Type: TerminalEventOpened}
	h.next()
	// A grant so large that a naive sum would wrap is refused the same way.
	h.send(terminalrelay.Frame{Type: terminalrelay.FrameCredit, SessionID: id, Credit: math.MaxInt})
	stream.waitRecord(t, "close")
	stream.events <- TerminalEvent{Type: TerminalEventResult, Reason: "client_closed", Cleanup: "complete"}
	if got := h.next(); got.Type != terminalrelay.FrameClosed || got.Reason != terminalrelay.EndProtocolViolation {
		t.Fatalf("credit beyond the window: %+v", got)
	}
}

// Input to an executor that stops taking it ends the session with
// input_overrun once the 1 MiB queue is full; the WebSocket reader never
// waits on it.
func TestTerminalRelayInputOverrun(t *testing.T) {
	h := newRelayHarness(t)
	gate := make(chan struct{})
	h.nextIn = func() *fakeStream { s := newFakeStream(); s.inputGate = gate; return s }
	id := sessionID(1)
	h.send(openFrame(t, id, terminalrelay.CreditWindow))
	stream := h.stream(id)
	stream.events <- TerminalEvent{Type: TerminalEventOpened}
	h.next()
	chunk := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", terminalrelay.MaxChunkBytes)))
	for range (relayInputQueueBytes / terminalrelay.MaxChunkBytes) + 4 {
		h.send(terminalrelay.Frame{Type: terminalrelay.FrameInput, SessionID: id, DataB64: chunk})
	}
	// The reader stayed free: a second session still opens meanwhile.
	h.send(openFrame(t, sessionID(2), terminalrelay.CreditWindow))
	h.stream(sessionID(2))
	close(gate)
	stream.waitRecord(t, "close")
	stream.events <- TerminalEvent{Type: TerminalEventResult, Reason: "client_closed", Cleanup: "complete"}
	for {
		got := h.next()
		if got.SessionID == id && got.Type == terminalrelay.FrameClosed {
			if got.Reason != terminalrelay.EndInputOverrun {
				t.Fatalf("overrun: %+v", got)
			}
			return
		}
	}
}

// An executor that ends without a result is executor_ended: closed after
// opened, error before it.
func TestTerminalRelayExecutorEnded(t *testing.T) {
	h := newRelayHarness(t)
	h.send(openFrame(t, sessionID(1), terminalrelay.CreditWindow))
	opened := h.stream(sessionID(1))
	opened.events <- TerminalEvent{Type: TerminalEventOpened}
	h.next()
	close(opened.events)
	if got := h.next(); got.Type != terminalrelay.FrameClosed || got.Reason != terminalrelay.EndExecutorEnded {
		t.Fatalf("EOF after opened: %+v", got)
	}
	h.send(openFrame(t, sessionID(2), terminalrelay.CreditWindow))
	close(h.stream(sessionID(2)).events)
	if got := h.next(); got.Type != terminalrelay.FrameError || got.Reason != terminalrelay.EndExecutorEnded {
		t.Fatalf("EOF before opened: %+v", got)
	}
	h.send(openFrame(t, sessionID(3), terminalrelay.CreditWindow))
	refused := h.stream(sessionID(3))
	refused.events <- TerminalEvent{Type: TerminalEventError, Code: "container_not_eligible"}
	if got := h.next(); got.Type != terminalrelay.FrameError || got.Reason != "container_not_eligible" {
		t.Fatalf("executor refusal: %+v", got)
	}
}
