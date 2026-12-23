//go:build linux

package guardexec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// These tests drive real terminal sessions through the executor's session
// code with a fake container engine and a fake process table: the daemon side
// is one end of an in-memory connection, the container's TTY the other end of
// another. They cover the stream, flow-control, end and cleanup rows of the
// design's case matrix that need no real host.

const testContainerID = "4f1c9a7e2b3d4c5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6"

var testCgroup = "/system.slice/docker-" + testContainerID + ".scope"

// fakeProc is one process of the fake table.
type fakeProc struct {
	stat     procStat
	cgroup   string
	alive    bool
	ignoreUp bool  // ignores SIGHUP
	hupErr   error // returned for SIGHUP, which then does nothing
	signals  []syscall.Signal
}

type fakeProcs struct {
	mu      sync.Mutex
	procs   map[int]*fakeProc
	sockets []string
}

func newFakeProcs() *fakeProcs {
	p := &fakeProcs{procs: map[int]*fakeProc{
		100: {stat: procStat{StartTicks: 10, Session: 100}, cgroup: testCgroup, alive: true},   // container init
		200: {stat: procStat{StartTicks: 5000, Session: 200}, cgroup: testCgroup, alive: true}, // exec leader
		201: {stat: procStat{StartTicks: 5001, Session: 200}, cgroup: testCgroup, alive: true}, // sleep 300 &
		300: {stat: procStat{StartTicks: 20, Session: 300}, cgroup: testCgroup, alive: true},   // the application
	}}
	return p
}

type fakePidfd struct {
	p   *fakeProcs
	pid int
}

func (p *fakeProcs) Open(pid int) (terminalPidfd, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	proc, ok := p.procs[pid]
	if !ok || !proc.alive {
		return nil, errProcessGone
	}
	return &fakePidfd{p: p, pid: pid}, nil
}

func (f *fakePidfd) Signal(sig syscall.Signal) error {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	proc := f.p.procs[f.pid]
	if proc == nil || !proc.alive {
		return errProcessGone
	}
	proc.signals = append(proc.signals, sig)
	if sig == syscall.SIGHUP && proc.hupErr != nil {
		return proc.hupErr
	}
	if sig == syscall.SIGKILL || (sig == syscall.SIGHUP && !proc.ignoreUp) {
		proc.alive = false
	}
	return nil
}

func (f *fakePidfd) WaitExit(time.Duration) bool {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	return !f.p.procs[f.pid].alive
}

func (f *fakePidfd) Close() error { return nil }

func (p *fakeProcs) Stat(pid int) (procStat, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if proc, ok := p.procs[pid]; ok && proc.alive {
		return proc.stat, nil
	}
	return procStat{}, errProcessGone
}

func (p *fakeProcs) Cgroup(pid int) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if proc, ok := p.procs[pid]; ok && proc.alive {
		return proc.cgroup, nil
	}
	return "", errProcessGone
}

func (p *fakeProcs) PIDs() ([]int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var pids []int
	for pid, proc := range p.procs {
		if proc.alive {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func (p *fakeProcs) UnixSockets() ([]string, error) { return p.sockets, nil }

func (p *fakeProcs) signals(pid int) []syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]syscall.Signal(nil), p.procs[pid].signals...)
}

// fakeEngine is the container engine of the tests.
type fakeEngine struct {
	mu        sync.Mutex
	procs     *fakeProcs
	rootless  bool
	facts     TerminalContainerFacts
	holders   map[string][]string
	inspects  []terminalExecState // returned in order, the last repeats
	created   int
	resizes   [][2]int
	container net.Conn // the container's TTY side
	// factsErr fails Facts; inspectErr fails ExecInspect; blockInspect and
	// blockResize hold those calls until their context ends, closing
	// resizeDone when the held resize returns.
	factsErr     error
	attachErr    error
	inspectErr   error
	blockInspect bool
	blockResize  bool
	resizeDone   chan struct{}
}

func (e *fakeEngine) Rootless(context.Context) (bool, error) { return e.rootless, nil }

func (e *fakeEngine) Resolve(_ context.Context, name string) (string, error) {
	if name == e.facts.Name {
		return e.facts.ID, nil
	}
	return "", errTerminalNotFound
}

func (e *fakeEngine) Facts(context.Context, string) (TerminalContainerFacts, int, error) {
	return e.facts, 100, e.factsErr
}

func (e *fakeEngine) SocketHolders(context.Context) (map[string][]string, error) {
	return e.holders, nil
}

func (e *fakeEngine) ExecCreate(context.Context, string, int, int) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.created++
	return "exec-1", nil
}

func (e *fakeEngine) ExecAttach(context.Context, string) (net.Conn, error) {
	if e.attachErr != nil {
		return nil, e.attachErr
	}
	server, container := net.Pipe()
	e.mu.Lock()
	e.container = container
	e.mu.Unlock()
	return server, nil
}

func (e *fakeEngine) ExecInspect(ctx context.Context, _ string) (terminalExecState, error) {
	e.mu.Lock()
	if e.blockInspect {
		e.mu.Unlock()
		<-ctx.Done()
		return terminalExecState{}, ctx.Err()
	}
	defer e.mu.Unlock()
	if e.inspectErr != nil {
		return terminalExecState{}, e.inspectErr
	}
	if len(e.inspects) > 1 {
		state := e.inspects[0]
		e.inspects = e.inspects[1:]
		return state, nil
	}
	state := e.inspects[0]
	// Once the leader is gone, the exec reports not running.
	if e.procs != nil {
		if _, err := e.procs.Stat(200); err != nil {
			state.Running = false
		}
	}
	return state, nil
}

func (e *fakeEngine) ExecResize(ctx context.Context, _ string, cols, rows int) error {
	e.mu.Lock()
	if e.blockResize {
		done := e.resizeDone
		e.mu.Unlock()
		<-ctx.Done()
		close(done)
		return ctx.Err()
	}
	defer e.mu.Unlock()
	e.resizes = append(e.resizes, [2]int{cols, rows})
	return nil
}

func (e *fakeEngine) set(change func(*fakeEngine)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(e)
}

func (e *fakeEngine) tty() net.Conn {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.container
}

// harness is one server, its daemon-side connection and its fakes.
type harness struct {
	t       *testing.T
	f       *terminalFixture
	procs   *fakeProcs
	engine  *fakeEngine
	server  *TerminalServer
	daemon  net.Conn
	frames  *bufio.Reader
	served  chan error
	switchO func() bool
	off     chan os.Signal
}

func eligibleFacts() TerminalContainerFacts {
	return TerminalContainerFacts{
		ID: testContainerID, Name: "stackkit-media-main-jellyfin-1", Running: true,
		Labels:   map[string]string{"com.docker.compose.project": "stackkit-media-main", "io.stackkit.lifecycle": "daemon"},
		Mounts:   []TerminalMount{{Type: "volume", Driver: "local", RW: true}},
		Networks: []string{"stackkit-basement-core"},
	}
}

func newHarness(t *testing.T, mutate func(*harness)) *harness {
	t.Helper()
	f := newTerminalFixture(t)
	f.now = time.Now().UTC()
	procs := newFakeProcs()
	h := &harness{
		t: t, f: f, procs: procs,
		engine: &fakeEngine{procs: procs, facts: eligibleFacts(), inspects: []terminalExecState{{Running: true, PID: 200}}},
		off:    make(chan os.Signal, 1),
	}
	h.switchO = func() bool { return true }
	h.server = &TerminalServer{
		Admission: f.admission(func(a *TerminalAdmission) { a.Now = nil }),
		Engine:    h.engine, Procs: procs, Records: terminalRecords{dir: t.TempDir()}, Instance: "1-200-0",
		SwitchOn: func() bool { return h.switchO() }, Workspaces: TerminalWorkspaces,
		PeerAllowed: func(net.Conn) bool { return true }, TerminalOff: h.off,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdleLimit: time.Minute, InspectPoll: time.Millisecond, InspectBudget: 200 * time.Millisecond,
		StdinDeadline: 200 * time.Millisecond, ResultDeadline: time.Second, UTF8Flush: 20 * time.Millisecond,
	}
	if mutate != nil {
		mutate(h)
	}
	return h
}

// start opens a session with intent and reads the first frame.
func (h *harness) start(intent guardbinding.TerminalIntent) Frame {
	h.t.Helper()
	server, daemon := net.Pipe()
	h.daemon, h.frames, h.served = daemon, bufio.NewReader(daemon), make(chan error, 1)
	go func() { h.served <- h.server.Serve(context.Background(), server) }()
	params := h.f.open(h.t, intent, nil)
	raw, err := json.Marshal(params)
	if err != nil {
		h.t.Fatal(err)
	}
	request, _ := json.Marshal(Request{Version: ProtocolVersion, Op: OpTerminalContainerSession, Params: raw})
	go func() { _, _ = daemon.Write(append(request, '\n')) }()
	return h.next()
}

func (h *harness) next() Frame {
	h.t.Helper()
	_ = h.daemon.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := h.frames.ReadBytes('\n')
	if err != nil {
		h.t.Fatalf("reading a frame: %v", err)
	}
	var frame Frame
	if err := json.Unmarshal(line, &frame); err != nil {
		h.t.Fatal(err)
	}
	return frame
}

func (h *harness) send(record TerminalRecord) {
	h.t.Helper()
	raw, _ := json.Marshal(record)
	go func() { _, _ = h.daemon.Write(append(raw, '\n')) }()
}

// result reads frames until the result and decodes it.
func (h *harness) result() TerminalSessionResult {
	h.t.Helper()
	for {
		frame := h.next()
		if frame.Type == FrameResult {
			var result TerminalSessionResult
			if err := json.Unmarshal(frame.Payload, &result); err != nil {
				h.t.Fatal(err)
			}
			return result
		}
	}
}

func outBytes(t *testing.T, frame Frame) []byte {
	t.Helper()
	if frame.Type != FrameOut {
		t.Fatalf("frame %s, want out", frame.Type)
	}
	var data []byte
	if err := json.Unmarshal(frame.Payload, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

// A01, F17, X01, X05, X20: a session on the systemd cgroup driver opens, moves
// bytes both ways within credit, applies a resize, and on close ends the
// leader and its background job, leaves the application alone, removes its
// record and delivers the result before the connection closes.
func TestTerminalSessionOpensAndEndsCleanly(t *testing.T) {
	h := newHarness(t, nil)
	if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
		t.Fatalf("first frame %s %s %s", frame.Type, frame.Code, frame.Message)
	}
	if _, err := h.server.Records.read(h.server.Instance); err != nil {
		t.Fatalf("an open session has a record: %v", err)
	}
	tty := h.engine.tty()
	h.send(TerminalRecord{Type: TerminalRecordCredit, N: 1024})
	go func() { _, _ = tty.Write([]byte("hello")) }()
	if got := outBytes(t, h.next()); string(got) != "hello" {
		t.Fatalf("output %q", got)
	}
	h.send(TerminalRecord{Type: TerminalRecordInput, Data: []byte("ls\n")})
	buf := make([]byte, 16)
	_ = tty.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := tty.Read(buf); err != nil || string(buf[:n]) != "ls\n" {
		t.Fatalf("container read %q, %v", buf[:n], err)
	}
	h.send(TerminalRecord{Type: TerminalRecordResize, Cols: 5000, Rows: 2})
	clamped := [2]int{guardbinding.TerminalMaxCols, guardbinding.TerminalMinRows}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		h.engine.mu.Lock()
		applied := len(h.engine.resizes) > 0 && h.engine.resizes[len(h.engine.resizes)-1] == clamped
		h.engine.mu.Unlock()
		if applied {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the out-of-range resize was not applied clamped")
		}
	}
	h.send(TerminalRecord{Type: TerminalRecordClose})
	result := h.result()
	if result.Reason != EndClientClosed || result.Cleanup != CleanupComplete || result.BytesIn != 3 || result.BytesOut != 5 {
		t.Fatalf("result %+v", result)
	}
	if got := h.procs.signals(200); len(got) != 1 || got[0] != syscall.SIGHUP {
		t.Fatalf("leader signals %v, want SIGHUP", got)
	}
	if got := h.procs.signals(201); len(got) != 1 || got[0] != syscall.SIGKILL {
		t.Fatalf("background job signals %v, want SIGKILL", got)
	}
	if got := h.procs.signals(300); len(got) != 0 {
		t.Fatalf("the application was signaled: %v", got)
	}
	if _, err := h.server.Records.read(h.server.Instance); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("record left after a clean end: %v", err)
	}
	if err := <-h.served; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

// Refusals before any effect, and refusals after the exec exists that leave
// nothing behind.
func TestTerminalSessionRefusals(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*harness)
		code   string
		exec   bool // whether an exec may have been created
		claims bool // whether the ID was claimed
	}{
		{"E20 unmanaged container", func(h *harness) { delete(h.engine.facts.Labels, "io.stackkit.lifecycle") }, CodeContainerNotEligible, false, false},
		{"E25 container not on this host", func(h *harness) { h.engine.facts.Name = "other" }, CodeContainerNotEligible, false, false},
		{"A27 rootless engine", func(h *harness) { h.engine.rootless = true }, CodeEngineUnsupported, false, false},
		{"E17 peer of an engine-socket holder", func(h *harness) {
			h.engine.holders = map[string][]string{"stackkit-basement-core": {"proxy"}}
		}, CodeContainerNotEligible, false, false},
		{"E24 image without a shell", func(h *harness) {
			h.engine.inspects = []terminalExecState{{Running: false, ExitCode: 127}}
		}, CodeShellUnavailable, true, true},
		{"leader outside the container's cgroup", func(h *harness) {
			h.procs.procs[200].cgroup = "/system.slice/other.scope"
		}, CodeFailed, true, true},
		{"leader is not a session leader", func(h *harness) { h.procs.procs[200].stat.Session = 1 }, CodeFailed, true, true},
		{"unresolvable bind source or device path", func(h *harness) {
			h.engine.factsErr = &terminalUnresolvedError{path: "/srv/gone"}
		}, CodeContainerNotEligible, false, false},
		{"peer not allowed", func(h *harness) {
			h.server.PeerAllowed = func(net.Conn) bool { return false }
		}, CodePeerNotAllowed, false, false},
		{"X22 switch turned off after the record", func(h *harness) {
			calls := 0
			h.switchO = func() bool { calls++; return calls == 0 }
		}, CodeTerminalOff, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.setup)
			frame := h.start(h.f.intent())
			if frame.Type != FrameError || frame.Code != tc.code {
				t.Fatalf("frame %s %s (%s), want error %s", frame.Type, frame.Code, frame.Message, tc.code)
			}
			if !tc.exec && h.engine.created != 0 {
				t.Fatal("an exec was created before every refusal was behind")
			}
			fresh, err := h.f.replay.Claim(guardbinding.TerminalCommandID(h.f.intent().SessionID))
			if err != nil || fresh == tc.claims {
				t.Fatalf("claim state: fresh=%v err=%v, want claimed=%v", fresh, err, tc.claims)
			}
			if _, err := h.server.Records.read(h.server.Instance); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused session left a record: %v", err)
			}
			if got := h.procs.signals(300); len(got) != 0 {
				t.Fatal("the application was signaled")
			}
		})
	}
}

// X11: the engine reports no PID right after attach; the session waits for it.
func TestTerminalSessionWaitsForTheExecPID(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		h.engine.inspects = []terminalExecState{{Running: false}, {Running: true}, {Running: true, PID: 200}}
	})
	if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
		t.Fatalf("frame %s %s", frame.Type, frame.Message)
	}
	h.send(TerminalRecord{Type: TerminalRecordClose})
	if r := h.result(); r.Reason != EndClientClosed {
		t.Fatalf("result %+v", r)
	}
}

// F09, F12, F13: output moves only within credit; a multibyte character split
// across reads stays whole; an incomplete prefix at a prompt is flushed.
func TestTerminalSessionOutputFlowControl(t *testing.T) {
	h := newHarness(t, nil)
	if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
		t.Fatal(frame.Message)
	}
	tty := h.engine.tty()
	wrote := make(chan struct{})
	go func() { _, _ = tty.Write([]byte("abcdefgh")); close(wrote) }()
	<-wrote
	h.send(TerminalRecord{Type: TerminalRecordCredit, N: 4})
	if got := outBytes(t, h.next()); string(got) != "abcd" {
		t.Fatalf("with 4 bytes of credit got %q", got)
	}
	h.send(TerminalRecord{Type: TerminalRecordCredit, N: 1 << 16})
	if got := outBytes(t, h.next()); string(got) != "efgh" {
		t.Fatalf("rest %q", got)
	}
	e := []byte("é") // 0xC3 0xA9
	go func() { _, _ = tty.Write(e[:1]); time.Sleep(5 * time.Millisecond); _, _ = tty.Write(e[1:]) }()
	if got := outBytes(t, h.next()); !bytes.Equal(got, e) {
		t.Fatalf("split character arrived as %x", got)
	}
	go func() { _, _ = tty.Write([]byte{0xE2, 0x82}) }() // a prompt ending in an incomplete prefix
	if got := outBytes(t, h.next()); !bytes.Equal(got, []byte{0xE2, 0x82}) {
		t.Fatalf("held prefix %x", got)
	}
	h.send(TerminalRecord{Type: TerminalRecordClose})
	if r := h.result(); r.Reason != EndClientClosed || r.BytesOut != 12 {
		t.Fatalf("result %+v", r)
	}
}

// F01, F03, F04, F06 and the credit bound: input arrives in order in bounded
// records; a container that stops reading ends the session without blocking
// teardown; malformed records end it as protocol violations.
func TestTerminalSessionInputPaths(t *testing.T) {
	t.Run("F01 40 KiB paste in 16 KiB records", func(t *testing.T) {
		h := newHarness(t, nil)
		if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
			t.Fatal(frame.Message)
		}
		paste := bytes.Repeat([]byte("0123456789abcdef"), 40<<10/16)
		go func() {
			for chunk := paste; len(chunk) > 0; {
				n := min(len(chunk), MaxTerminalInputChunk)
				raw, _ := json.Marshal(TerminalRecord{Type: TerminalRecordInput, Data: chunk[:n]})
				_, _ = h.daemon.Write(append(raw, '\n'))
				chunk = chunk[n:]
			}
		}()
		got := make([]byte, 0, len(paste))
		buf := make([]byte, 8192)
		tty := h.engine.tty()
		_ = tty.SetReadDeadline(time.Now().Add(5 * time.Second))
		for len(got) < len(paste) {
			n, err := tty.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, buf[:n]...)
		}
		if !bytes.Equal(got, paste) {
			t.Fatal("the paste arrived out of order or changed")
		}
		h.send(TerminalRecord{Type: TerminalRecordClose})
		if r := h.result(); r.Reason != EndClientClosed || r.BytesIn != int64(len(paste)) {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("F03 container stops reading stdin", func(t *testing.T) {
		h := newHarness(t, nil)
		if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
			t.Fatal(frame.Message)
		}
		h.send(TerminalRecord{Type: TerminalRecordInput, Data: []byte("never read")})
		started := time.Now()
		r := h.result()
		if r.Reason != EndInputStalled || time.Since(started) > 3*time.Second {
			t.Fatalf("result %+v after %v", r, time.Since(started))
		}
	})
	t.Run("F04 close while the stdin writer is blocked", func(t *testing.T) {
		h := newHarness(t, func(h *harness) { h.server.StdinDeadline = time.Minute })
		if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
			t.Fatal(frame.Message)
		}
		h.send(TerminalRecord{Type: TerminalRecordInput, Data: []byte("blocked")})
		time.Sleep(50 * time.Millisecond)
		h.send(TerminalRecord{Type: TerminalRecordClose})
		started := time.Now()
		if r := h.result(); r.Reason != EndClientClosed || time.Since(started) > 3*time.Second {
			t.Fatalf("result %+v after %v", r, time.Since(started))
		}
	})
	for name, line := range map[string]string{
		"F06 record over 64 KiB":           `{"t":"in","d":"` + strings.Repeat("A", MaxTerminalRecordBytes) + `"}`,
		"F06 unknown record":               `{"t":"exec","d":"bHM="}`,
		"F06 unknown field":                `{"t":"in","d":"bHM=","user":"root"}`,
		"F06 input over 16 KiB":            mustRecord(TerminalRecord{Type: TerminalRecordInput, Data: make([]byte, MaxTerminalInputChunk+1)}),
		"credit beyond a grant":            mustRecord(TerminalRecord{Type: TerminalRecordCredit, N: MaxTerminalCreditGrant + 1}),
		"F06 trailing data":                `{"t":"close"} {"t":"close"}`,
		"F06 field of another record type": `{"t":"close","n":1}`,
		"F06 input with a size":            `{"t":"in","d":"bHM=","cols":80}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
				t.Fatal(frame.Message)
			}
			go func() { _, _ = h.daemon.Write([]byte(line + "\n")) }()
			if r := h.result(); r.Reason != EndProtocolViolation || r.Cleanup != CleanupComplete {
				t.Fatalf("result %+v", r)
			}
		})
	}
}

// F11 for grants: credit is capped at the window. Two grants that together
// exceed it end the session as a protocol violation.
func TestTerminalSessionCreditWindow(t *testing.T) {
	h := newHarness(t, nil)
	if frame := h.start(h.f.intent()); frame.Type != FrameOpened {
		t.Fatal(frame.Message)
	}
	h.send(TerminalRecord{Type: TerminalRecordCredit, N: TerminalCreditWindow})
	h.send(TerminalRecord{Type: TerminalRecordCredit, N: 1})
	if r := h.result(); r.Reason != EndProtocolViolation || r.Cleanup != CleanupComplete {
		t.Fatalf("result %+v", r)
	}
	credit := newTerminalCredit()
	if !credit.add(TerminalCreditWindow, TerminalCreditWindow) || credit.add(1, TerminalCreditWindow) {
		t.Fatal("the window admits exactly its size")
	}
	if got := credit.take(100, nil); got != 100 || !credit.add(100, TerminalCreditWindow) {
		t.Fatal("credit spent on output may be granted again")
	}
}

// The result is the last frame: the writer refuses every frame after it,
// also when the result itself could not be delivered.
func TestTerminalResultIsTheLastFrame(t *testing.T) {
	var buf bytes.Buffer
	out := &frameWriter{w: &buf}
	if denial := out.final(TerminalSessionResult{Reason: EndClientClosed}); denial != nil {
		t.Fatal(denial)
	}
	written := buf.Len()
	if denial := out.frame(Frame{Type: FrameOut, Payload: json.RawMessage(`"eA=="`)}); denial == nil || buf.Len() != written {
		t.Fatal("a frame was written after the result")
	}
}

func mustRecord(r TerminalRecord) string {
	raw, _ := json.Marshal(r)
	return string(raw)
}

// X02, X03, X17 and the daemon going away: every other end also runs the kill
// sequence and reports its reason.
func TestTerminalSessionEnds(t *testing.T) {
	t.Run("X02 idle limit", func(t *testing.T) {
		h := newHarness(t, func(h *harness) { h.server.IdleLimit = 300 * time.Millisecond })
		h.start(h.f.intent())
		if r := h.result(); r.Reason != EndIdleLimit || r.Cleanup != CleanupComplete {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("X03 hard limit at not-after", func(t *testing.T) {
		h := newHarness(t, nil)
		intent := h.f.intent()
		intent.NotAfter = h.f.now.Add(400 * time.Millisecond)
		h.server.IdleLimit = 2 * time.Second
		h.start(intent)
		if r := h.result(); r.Reason != EndHardLimit {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("X17 terminal off", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(h.f.intent())
		h.off <- syscall.SIGUSR1
		if r := h.result(); r.Reason != EndTerminalOff {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("X04 shell exits", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(h.f.intent())
		h.procs.mu.Lock()
		h.procs.procs[200].alive = false
		h.procs.mu.Unlock()
		_ = h.engine.tty().Close()
		if r := h.result(); r.Reason != EndProcessExited {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("daemon gone", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(h.f.intent())
		_ = h.daemon.Close()
		select {
		case <-h.served:
		case <-time.After(5 * time.Second):
			t.Fatal("the session did not end when the daemon went away")
		}
		if got := h.procs.signals(200); len(got) == 0 {
			t.Fatal("the leader was not signaled after the daemon went away")
		}
	})
	t.Run("daemon gone, cleanup complete: the instance exits 0", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(h.f.intent())
		_ = h.daemon.Close()
		if err := <-h.served; err != nil {
			t.Fatalf("serve: %v", err)
		}
	})
	t.Run("daemon gone, cleanup incomplete: the instance fails", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(h.f.intent())
		h.engine.set(func(e *fakeEngine) { e.inspectErr = errors.New("engine gone") })
		_ = h.daemon.Close()
		if err := <-h.served; err == nil {
			t.Fatal("an undelivered result with incomplete cleanup must fail the instance")
		}
	})
	t.Run("leader ignores SIGHUP", func(t *testing.T) {
		h := newHarness(t, func(h *harness) { h.procs.procs[200].ignoreUp = true })
		h.start(h.f.intent())
		h.send(TerminalRecord{Type: TerminalRecordClose})
		if r := h.result(); r.Reason != EndClientClosed || r.Cleanup != CleanupComplete {
			t.Fatalf("result %+v", r)
		}
		if got := h.procs.signals(200); len(got) != 2 || got[0] != syscall.SIGHUP || got[1] != syscall.SIGKILL {
			t.Fatalf("leader signals %v, want SIGHUP then SIGKILL", got)
		}
	})
	t.Run("engine ended", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(h.f.intent())
		h.engine.set(func(e *fakeEngine) { e.inspectErr = errors.New("engine gone") })
		_ = h.engine.tty().Close()
		if r := h.result(); r.Reason != EndEngineEnded || r.Cleanup != CleanupIncomplete {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("stalled engine does not hold teardown", func(t *testing.T) {
		h := newHarness(t, func(h *harness) { h.server.EngineTimeout = 100 * time.Millisecond })
		h.start(h.f.intent())
		h.engine.set(func(e *fakeEngine) { e.blockInspect = true })
		started := time.Now()
		h.send(TerminalRecord{Type: TerminalRecordClose})
		if r := h.result(); r.Reason != EndClientClosed || r.Cleanup != CleanupIncomplete || time.Since(started) > 3*time.Second {
			t.Fatalf("result %+v after %v", r, time.Since(started))
		}
	})
	t.Run("a resize in flight on a stalled engine is cancelled and joined at the end", func(t *testing.T) {
		// The engine deadline is far beyond the test's bound: only the
		// session's end can release the held resize.
		h := newHarness(t, func(h *harness) { h.server.EngineTimeout = time.Minute })
		h.start(h.f.intent())
		resized := make(chan struct{})
		h.engine.set(func(e *fakeEngine) { e.blockResize, e.resizeDone = true, resized })
		h.send(TerminalRecord{Type: TerminalRecordResize, Cols: 100, Rows: 30})
		time.Sleep(50 * time.Millisecond)
		started := time.Now()
		h.send(TerminalRecord{Type: TerminalRecordClose})
		if r := h.result(); r.Reason != EndClientClosed || time.Since(started) > 2*time.Second {
			t.Fatalf("result %+v after %v", r, time.Since(started))
		}
		if err := <-h.served; err != nil {
			t.Fatal(err)
		}
		select {
		case <-resized:
		default:
			t.Fatal("the session ended while a resize was still running")
		}
	})
}

// The attach starts the exec. A failure that proves it never started removes
// the preliminary record; any other failure, a timeout included, keeps it
// for terminal-reap.
func TestTerminalSessionAttachFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		record bool
	}{
		{"engine never reached", fmt.Errorf("%w: %w", errTerminalExecNotStarted, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), false},
		{"attach timed out", context.DeadlineExceeded, true},
		{"connection lost after the start request", io.ErrUnexpectedEOF, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(h *harness) { h.engine.attachErr = tc.err })
			if frame := h.start(h.f.intent()); frame.Type != FrameError || frame.Code != CodeFailed {
				t.Fatalf("frame %s %s", frame.Type, frame.Code)
			}
			_, err := h.server.Records.read(h.server.Instance)
			if kept := err == nil; kept != tc.record {
				t.Fatalf("record kept=%v (%v), want %v", kept, err, tc.record)
			}
		})
	}
	for _, tc := range []struct {
		err   error
		never bool
	}{
		{fmt.Errorf("cannot connect to the Docker daemon: %w", &net.OpError{Op: "dial", Err: syscall.ENOENT}), true},
		{errors.New("unable to upgrade to tcp, received 409"), true},
		{&net.OpError{Op: "read", Err: syscall.ECONNRESET}, false},
		{context.DeadlineExceeded, false},
	} {
		if got := terminalAttachNeverStarted(tc.err); got != tc.never {
			t.Errorf("%v: never started = %v, want %v", tc.err, got, tc.never)
		}
	}
}

// The kill sequence treats only a vanished leader as gone: any other SIGHUP
// failure continues to SIGKILL.
func TestTerminalLeaderSIGHUPFailure(t *testing.T) {
	procs := newFakeProcs()
	procs.procs[200].hupErr = syscall.EPERM
	if !endTerminalLeader(&fakePidfd{p: procs, pid: 200}) {
		t.Fatal("the leader was not ended")
	}
	if got := procs.signals(200); len(got) != 2 || got[1] != syscall.SIGKILL {
		t.Fatalf("leader signals %v, want SIGHUP then SIGKILL", got)
	}
}

// X09, X10, X21: the reaper returns at once without a record and without an
// engine; it never signals a reused PID; it completes a preliminary record
// from the engine and ends the exec.
func TestTerminalReaper(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	if err := RunTerminalReap(context.Background(), "1-200-0", dir, log); err != nil {
		t.Fatalf("X09 no record: %v", err)
	}
	records := terminalRecords{dir: dir}

	procs := newFakeProcs()
	engine := &fakeEngine{procs: procs, facts: eligibleFacts(), inspects: []terminalExecState{{Running: true, PID: 200}}}
	if err := records.write("reused", terminalRecord{ExecID: "exec-1", ContainerID: testContainerID, PID: 200, StartTicks: 4999, Cgroup: testCgroup}); err != nil {
		t.Fatal(err)
	}
	if err := reapTerminalInstance(context.Background(), "reused", records, engine, procs, log); err != nil {
		t.Fatal(err)
	}
	if got := procs.signals(200); len(got) != 0 {
		t.Fatalf("X10 a reused PID was signaled: %v", got)
	}
	if got := procs.signals(201); len(got) != 0 {
		t.Fatalf("X10 the member scan ran for a reused PID: %v", got)
	}
	if _, err := records.read("reused"); err != nil {
		t.Fatal("X10 the record of an incomplete reap must stay for inspection")
	}

	procs = newFakeProcs()
	engine = &fakeEngine{procs: procs, facts: eligibleFacts(), inspects: []terminalExecState{{Running: true, PID: 200}}}
	if err := records.write("prelim", terminalRecord{ExecID: "exec-1", ContainerID: testContainerID}); err != nil {
		t.Fatal(err)
	}
	if err := reapTerminalInstance(context.Background(), "prelim", records, engine, procs, log); err != nil {
		t.Fatal(err)
	}
	if got := procs.signals(200); len(got) == 0 || got[0] != syscall.SIGHUP {
		t.Fatalf("X21 leader of a preliminary record: %v", got)
	}
	if _, err := records.read("prelim"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("X21 record left after a complete reap")
	}

	procs = newFakeProcs()
	engine = &fakeEngine{procs: procs, facts: eligibleFacts(), inspects: []terminalExecState{{Running: true, PID: 200}}, inspectErr: errors.New("engine gone")}
	if err := records.write("noengine", terminalRecord{ExecID: "exec-1", ContainerID: testContainerID, PID: 200, StartTicks: 5000, Cgroup: testCgroup}); err != nil {
		t.Fatal(err)
	}
	if err := reapTerminalInstance(context.Background(), "noengine", records, engine, procs, log); err != nil {
		t.Fatal(err)
	}
	if got := procs.signals(200); len(got) == 0 || got[0] != syscall.SIGHUP {
		t.Fatalf("the leader was not ended: %v", got)
	}
	if _, err := records.read("noengine"); err != nil {
		t.Fatal("an engine that cannot be asked proves nothing: the record must stay")
	}

	torn := filepath.Join(dir, "torn.json")
	if err := os.WriteFile(torn, []byte(`{"session_id":"x","pid":2`), 0o600); err != nil {
		t.Fatal(err)
	}
	procs = newFakeProcs()
	if err := reapTerminalInstance(context.Background(), "torn", records, engine, procs, log); err == nil {
		t.Fatal("a torn record must be reported")
	}
	if got := procs.signals(200); len(got) != 0 {
		t.Fatalf("a torn record signaled %v", got)
	}
	if _, err := os.Stat(torn); err != nil {
		t.Fatal("a torn record stays for inspection")
	}
}

// The host switch file and the off signal: other lines survive, the last
// assignment wins, and only instances whose start ticks match are signaled.
func TestTerminalSwitch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "executor.env")
	if !TerminalSwitchOn(path) {
		t.Fatal("a missing file means on")
	}
	if err := os.WriteFile(path, []byte("HOMELAB_GUARD_EXECUTOR_POWER=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetTerminalSwitch(path, false); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path) // #nosec G304 -- a test temp file.
	if string(raw) != "HOMELAB_GUARD_EXECUTOR_POWER=1\nHOMELAB_GUARD_EXECUTOR_TERMINAL=0\n" || TerminalSwitchOn(path) {
		t.Fatalf("off wrote %q", raw)
	}
	if err := SetTerminalSwitch(path, true); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); /* #nosec G304 -- a test temp file. */ string(raw) != "HOMELAB_GUARD_EXECUTOR_POWER=1\n" || !TerminalSwitchOn(path) {
		t.Fatalf("on wrote %q", raw)
	}

	procs := newFakeProcs()
	procs.procs[700] = &fakeProc{stat: procStat{StartTicks: 77}, alive: true}
	procs.procs[701] = &fakeProc{stat: procStat{StartTicks: 78}, alive: true}
	records := terminalRecords{dir: t.TempDir()}
	_ = records.write("a", terminalRecord{ExecutorPID: 700, ExecutorStartTicks: 77})
	_ = records.write("b", terminalRecord{ExecutorPID: 701, ExecutorStartTicks: 1}) // reused PID
	if n := signalTerminalInstances(records, procs); n != 1 {
		t.Fatalf("signaled %d instances, want 1", n)
	}
	if got := procs.signals(700); len(got) != 1 || got[0] != syscall.SIGUSR1 {
		t.Fatalf("instance signals %v", got)
	}
	if got := procs.signals(701); len(got) != 0 {
		t.Fatal("a reused executor PID was signaled")
	}
}

// The parsers the kill sequence and the socket check depend on.
func TestTerminalProcParsers(t *testing.T) {
	stat, err := parseProcStat("200 (sh (a) b) S 1 200 200 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 5000 0 0")
	if err != nil || stat.Session != 200 || stat.StartTicks != 5000 {
		t.Fatalf("stat %+v %v", stat, err)
	}
	if got, _ := parseProcCgroup("12:pids:/docker/x\n0::" + testCgroup + "\n"); got != testCgroup {
		t.Fatalf("cgroup v2 %q", got)
	}
	if got, _ := parseProcCgroup("12:pids:/docker/" + testContainerID + "\n"); got != "/docker/"+testContainerID {
		t.Fatalf("cgroup v1 %q", got)
	}
	for _, tc := range []struct {
		cgroup string
		want   bool
	}{
		{testCgroup, true},
		{"/docker/" + testContainerID, true},
		{"/system.slice/docker-other.scope", false},
	} {
		if got := sameContainerCgroup(tc.cgroup, tc.cgroup, testContainerID); got != tc.want {
			t.Errorf("X20 %s: %v", tc.cgroup, got)
		}
	}
	if sameContainerCgroup(testCgroup, "/system.slice/elsewhere", testContainerID) {
		t.Error("a cgroup other than the init process's must not match")
	}

	dir := t.TempDir()
	real := filepath.Join(dir, "run")
	if mkErr := os.Mkdir(real, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	if linkErr := os.Symlink(real, filepath.Join(dir, "varrun")); linkErr != nil {
		t.Fatal(linkErr)
	}
	table := "Num       RefCount Protocol Flags    Type St Inode Path\n" +
		"0000000000000000: 00000002 00000000 00010000 0001 01 1001 " + filepath.Join(dir, "varrun", "a.sock") + "\n" +
		"0000000000000000: 00000002 00000000 00000000 0002 01 1002 /srv/dgram.sock\n" +
		"0000000000000000: 00000002 00000000 00000000 0001 01 1003 @abstract\n" +
		"0000000000000000: 00000002 00000000 00000000 0001 01 1004\n" +
		"0000000000000000: 00000002 00000000 00010000 0001 01 1005 /srv/my apps/agent.sock\n"
	paths, err := parseProcNetUnix(strings.NewReader(table))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 || paths[0] != filepath.Join(real, "a.sock") || paths[1] != "/srv/dgram.sock" || paths[2] != "/srv/my apps/agent.sock" {
		t.Fatalf("E31 socket paths %v", paths)
	}

	// An unresolvable bind source or device path refuses the container;
	// device paths are resolved like bind sources.
	inspect := func(source, device string) container.InspectResponse {
		c := container.InspectResponse{
			ID: testContainerID, Name: "/x", State: &container.State{Running: true},
			Config: &container.Config{}, HostConfig: &container.HostConfig{},
			Mounts: []container.MountPoint{{Type: mount.TypeBind, Source: source}},
		}
		if device != "" {
			c.HostConfig.Devices = []container.DeviceMapping{{PathOnHost: device}}
		}
		return c
	}
	var unresolved *terminalUnresolvedError
	if _, factsErr := terminalFactsFromInspect(inspect(filepath.Join(dir, "gone"), "")); !errors.As(factsErr, &unresolved) {
		t.Fatalf("unresolvable bind source: %v", factsErr)
	}
	if _, factsErr := terminalFactsFromInspect(inspect(real, filepath.Join(dir, "no-device"))); !errors.As(factsErr, &unresolved) {
		t.Fatalf("unresolvable device path: %v", factsErr)
	}
	devLink := filepath.Join(dir, "dri-link")
	if linkErr := os.Symlink(real, devLink); linkErr != nil {
		t.Fatal(linkErr)
	}
	facts, err := terminalFactsFromInspect(inspect(filepath.Join(dir, "varrun"), devLink))
	if err != nil || facts.Mounts[0].Source != real || facts.Devices[0] != real {
		t.Fatalf("resolved facts %+v %v", facts, err)
	}

	for _, tc := range []struct {
		in   []byte
		want int
	}{
		{[]byte("abc"), 0}, {[]byte{'a', 0xC3}, 1}, {[]byte{0xE2, 0x82}, 2}, {[]byte{0xF0, 0x9F, 0x98}, 3},
		{[]byte("é"), 0}, {[]byte{0x80}, 0}, {[]byte{0xFF}, 0},
	} {
		if got := incompleteUTF8Tail(tc.in); got != tc.want {
			t.Errorf("tail of %x = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The daemon's Stream client (OpenTerminalStream) against the terminal
// executor over a real Unix socket: the request line, opened, credit-bound
// output, input, close and the result arrive in the daemon's events; a
// refusal before anything started is an error event with the host's code.
func TestOpenTerminalStream(t *testing.T) {
	h := newHarness(t, nil)
	socket := filepath.Join(t.TempDir(), "terminal.sock")
	listener, listenErr := net.Listen("unix", socket)
	if listenErr != nil {
		t.Fatal(listenErr)
	}
	t.Cleanup(func() { _ = listener.Close() })
	served := make(chan error, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { served <- h.server.Serve(context.Background(), conn) }()
		}
	}()
	ctx := context.Background()
	params := h.f.open(t, h.f.intent(), nil)
	stream, openErr := OpenTerminalStream(ctx, socket, params.Intent, params.Binding)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer func() { _ = stream.Close() }()
	if event, err := stream.ReadEvent(); err != nil || event.Type != agentpkg.TerminalEventOpened {
		t.Fatalf("first event %+v, %v", event, err)
	}
	tty := h.engine.tty()
	if err := stream.SendCredit(1024); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = tty.Write([]byte("hello")) }()
	if event, err := stream.ReadEvent(); err != nil || event.Type != agentpkg.TerminalEventOut || string(event.Data) != "hello" {
		t.Fatalf("output event %+v, %v", event, err)
	}
	if err := stream.SendInput([]byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_ = tty.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := tty.Read(buf); err != nil || string(buf[:n]) != "ls\n" {
		t.Fatalf("container read %q, %v", buf[:n], err)
	}
	if err := stream.SendResize(80, 24); err != nil {
		t.Fatal(err)
	}
	if err := stream.SendClose(); err != nil {
		t.Fatal(err)
	}
	for {
		event, err := stream.ReadEvent()
		if err != nil {
			t.Fatalf("no result: %v", err)
		}
		if event.Type == agentpkg.TerminalEventResult {
			if event.Reason != EndClientClosed || event.Cleanup != CleanupComplete {
				t.Fatalf("result %+v", event)
			}
			break
		}
	}
	if err := <-served; err != nil {
		t.Fatalf("serve: %v", err)
	}

	// The same open again is a replay: refused before anything starts.
	again, againErr := OpenTerminalStream(ctx, socket, params.Intent, params.Binding)
	if againErr != nil {
		t.Fatal(againErr)
	}
	defer func() { _ = again.Close() }()
	if event, err := again.ReadEvent(); err != nil || event.Type != agentpkg.TerminalEventError || event.Code != CodeReplayed {
		t.Fatalf("replayed open %+v, %v", event, err)
	}
}
