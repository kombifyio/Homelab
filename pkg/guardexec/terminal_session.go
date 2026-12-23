package guardexec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// Timing and bounds of a session. They are constants of the executor; tests
// shorten them through TerminalServer.
const (
	terminalIdleLimit      = 10 * time.Minute
	terminalInspectPoll    = 20 * time.Millisecond
	terminalInspectBudget  = 2 * time.Second
	terminalStdinDeadline  = 10 * time.Second
	terminalResultDeadline = 2 * time.Second
	terminalUTF8Flush      = 50 * time.Millisecond
	terminalOutputRate     = 1 << 20
	terminalOutputBurst    = 4 << 20
	terminalInputQueue     = 64
	terminalResizeInterval = 100 * time.Millisecond
	// terminalOutputDrain bounds how long the output pump may still block on
	// a daemon that stopped reading once the session ended.
	terminalOutputDrain = time.Second
)

// TerminalCreditWindow is the most output credit outstanding at any time: the
// initial window the control plane grants with the open (design 4.9). A
// grant that would exceed it ends the session as a protocol violation.
const TerminalCreditWindow = 256 << 10

// TerminalServer serves one terminal session per connection. It is the body
// of the terminal executor unit (guard-executor terminal-serve) and owns every
// decision about what reaches the engine.
type TerminalServer struct {
	Admission TerminalAdmission
	Engine    terminalEngine
	Procs     terminalProcs
	Records   terminalRecords
	// Instance is this unit's instance name (HOMELAB_GUARD_TERMINAL_INSTANCE).
	Instance string
	// SwitchOn re-reads the root-owned host switch after the preliminary
	// record is written.
	SwitchOn      func() bool
	Workspaces    []string
	DockerGroupID string
	// PeerAllowed decides from the kernel's peer credentials; nil refuses.
	PeerAllowed func(net.Conn) bool
	// TerminalOff fires when `homelab guard terminal off` signals this
	// instance (SIGUSR1).
	TerminalOff <-chan os.Signal
	Now         func() time.Time
	Log         *slog.Logger

	// Zero values select the executor's constants.
	IdleLimit, InspectPoll, InspectBudget, StdinDeadline, ResultDeadline, UTF8Flush, EngineTimeout time.Duration
}

// engineCtx bounds one Engine API call.
func (s *TerminalServer) engineCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, durationOr(s.EngineTimeout, terminalEngineCallTimeout))
}

func (s *TerminalServer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *TerminalServer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func durationOr(v, fallback time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return fallback
}

// Serve handles one connection and closes it. A refusal is answered with an
// error frame; a session that opened ends with exactly one result frame.
func (s *TerminalServer) Serve(ctx context.Context, conn net.Conn) error {
	defer func() { _ = conn.Close() }()
	out := &frameWriter{w: conn}
	if s.PeerAllowed == nil || !s.PeerAllowed(conn) {
		s.log().Warn("guard_terminal_peer_refused")
		denied := out.deny(deny(CodePeerNotAllowed, "this process may not use the terminal executor"))
		drainRefused(conn)
		return denied
	}
	reader := bufio.NewReaderSize(conn, 64<<10)
	line, err := readLine(reader, MaxTerminalRecordBytes)
	if err != nil {
		return out.deny(deny(CodeInvalidRequest, "the request is missing or exceeds its bound"))
	}
	var request Request
	if err := decodeStrict(line, &request); err != nil || request.Version != ProtocolVersion {
		return out.deny(deny(CodeInvalidRequest, "the request is not a version %d request", ProtocolVersion))
	}
	if request.Op != OpTerminalContainerSession {
		return out.deny(deny(CodeUnknownOperation, "the terminal executor serves only %s", OpTerminalContainerSession))
	}
	var params TerminalSessionParams
	if err := decodeStrict(request.Params, &params); err != nil {
		return out.deny(deny(CodeInvalidRequest, "%v", err))
	}
	session, denial := s.open(ctx, params, conn, reader, out)
	if denial != nil {
		s.log().Warn("guard_executor_request_denied", "op", OpTerminalContainerSession, "code", denial.Code, "reason", denial.Message)
		return out.deny(denial)
	}
	return session.run(ctx)
}

// terminalSession is one opened session.
type terminalSession struct {
	s       *TerminalServer
	conn    net.Conn
	reader  *bufio.Reader
	out     *frameWriter
	attach  net.Conn
	rec     terminalRecord
	leader  terminalPidfd
	intent  guardbinding.TerminalIntent
	opened  time.Time
	credit  *terminalCredit
	input   chan []byte
	resize  chan [2]int
	done    chan struct{}
	endOnce sync.Once
	reason  string
	// ended is cancelled with done, for the waits that take a context.
	ended     context.Context
	cancelEnd context.CancelFunc
	// workers tracks every goroutine of the session; finish joins them all
	// before it returns.
	workers sync.WaitGroup

	bytesIn, bytesOut atomic.Int64
	lastActivity      atomic.Int64
}

// open runs every refusal before any effect, then starts the exec and
// verifies its leader. Only a fully verified session is returned.
func (s *TerminalServer) open(ctx context.Context, params TerminalSessionParams, conn net.Conn, reader *bufio.Reader, out *frameWriter) (*terminalSession, *Denial) {
	intent, denial := s.Admission.Admit(params)
	if denial != nil {
		return nil, denial
	}
	if s.Engine == nil || s.Procs == nil {
		return nil, deny(CodeUnavailable, "the terminal executor has no engine")
	}
	callCtx, cancel := s.engineCtx(ctx)
	rootless, err := s.Engine.Rootless(callCtx)
	cancel()
	if err != nil {
		return nil, deny(CodeUnavailable, "the container engine is not reachable")
	} else if rootless {
		return nil, deny(CodeEngineUnsupported, "rootless container engines are not supported")
	}
	id, facts, initPID, denial := s.eligible(ctx, intent.Container)
	if denial != nil {
		return nil, denial
	}
	if denial := s.Admission.Claim(intent); denial != nil {
		return nil, denial
	}
	return s.start(ctx, intent, id, facts, initPID, conn, reader, out)
}

// start creates the exec, records it, starts it and verifies its leader.
// Every refusal before it has passed.
func (s *TerminalServer) start(ctx context.Context, intent guardbinding.TerminalIntent, id string, facts TerminalContainerFacts, initPID int,
	conn net.Conn, reader *bufio.Reader, out *frameWriter) (*terminalSession, *Denial) {
	cols, rows := guardbinding.ClampTerminalSize(intent.Cols, intent.Rows)
	callCtx, cancel := s.engineCtx(ctx)
	execID, err := s.Engine.ExecCreate(callCtx, id, cols, rows)
	cancel()
	if err != nil {
		return nil, deny(CodeFailed, "the exec could not be created")
	}
	rec := terminalRecord{SessionID: intent.SessionID, ContainerID: id, ExecID: execID, ExecutorPID: os.Getpid()}
	if stat, statErr := s.Procs.Stat(rec.ExecutorPID); statErr == nil {
		rec.ExecutorStartTicks = stat.StartTicks
	}
	if writeErr := s.Records.write(s.Instance, rec); writeErr != nil {
		return nil, deny(CodeUnavailable, "the session record could not be written")
	}
	if s.SwitchOn == nil || !s.SwitchOn() {
		// The exec was created but never started: nothing runs.
		s.Records.remove(s.Instance)
		return nil, deny(CodeTerminalOff, "terminal access was turned off on this host")
	}
	callCtx, cancel = s.engineCtx(ctx)
	attach, err := s.Engine.ExecAttach(callCtx, execID)
	cancel()
	if err != nil {
		// The attach starts the exec. Only a failure that proves the start
		// request never took effect (errTerminalExecNotStarted: the engine
		// was never reached, or it answered without upgrading, which it does
		// only before it starts an exec) removes the preliminary record. On
		// any other failure, a timeout included, the exec may be running:
		// the record stays and terminal-reap ends it by exec ID.
		if errors.Is(err, errTerminalExecNotStarted) {
			s.Records.remove(s.Instance)
		}
		return nil, deny(CodeFailed, "the exec could not be attached")
	}
	session := &terminalSession{
		s: s, conn: conn, reader: reader, out: out, attach: attach, rec: rec, intent: intent,
		credit: newTerminalCredit(), input: make(chan []byte, terminalInputQueue), resize: make(chan [2]int, 1),
		done: make(chan struct{}),
	}
	session.ended, session.cancelEnd = context.WithCancel(context.Background())
	if denial := session.verifyLeader(ctx, facts, initPID); denial != nil {
		session.cancelEnd()
		_ = attach.Close()
		if session.leader != nil {
			killTerminalSession(s.Procs, session.rec, session.leader)
			_ = session.leader.Close()
		}
		s.Records.remove(s.Instance)
		return nil, denial
	}
	session.opened = s.now()
	session.lastActivity.Store(session.opened.UnixNano())
	callCtx, cancel = s.engineCtx(ctx)
	_ = s.Engine.ExecResize(callCtx, execID, cols, rows)
	cancel()
	payload, _ := json.Marshal(TerminalOpened{ContainerID: shortID(id)})
	if denial := out.frame(Frame{Type: FrameOpened, Payload: payload}); denial != nil {
		session.endWith(EndDaemonGone)
	}
	s.log().Info("guard_terminal_session_opened", "session_id", intent.SessionID, "command_id", guardbinding.TerminalCommandID(intent.SessionID),
		"audit_ref", intent.AuditRef, "container", intent.Container, "container_id", shortID(id))
	return session, nil
}

// eligible resolves the name to one container and applies the rule.
func (s *TerminalServer) eligible(parent context.Context, name string) (string, TerminalContainerFacts, int, *Denial) {
	ctx, cancel := s.engineCtx(parent)
	defer cancel()
	id, err := s.Engine.Resolve(ctx, name)
	switch {
	case errors.Is(err, errTerminalNotFound), errors.Is(err, errTerminalAmbiguous):
		return "", TerminalContainerFacts{}, 0, deny(CodeContainerNotEligible, "%s", err.Error())
	case err != nil:
		return "", TerminalContainerFacts{}, 0, deny(CodeUnavailable, "the container engine is not reachable")
	}
	factsCtx, cancelFacts := s.engineCtx(parent)
	defer cancelFacts()
	facts, initPID, err := s.Engine.Facts(factsCtx, id)
	var unresolved *terminalUnresolvedError
	if errors.As(err, &unresolved) {
		return "", TerminalContainerFacts{}, 0, deny(CodeContainerNotEligible, "%s: %s", TerminalReasonHostEquivalent, unresolved.Error())
	}
	if err != nil {
		return "", TerminalContainerFacts{}, 0, deny(CodeUnavailable, "the container could not be inspected")
	}
	host := TerminalHostFacts{Workspaces: s.Workspaces, DockerGroupID: s.DockerGroupID}
	if host.UnixSockets, err = s.Procs.UnixSockets(); err != nil {
		return "", TerminalContainerFacts{}, 0, deny(CodeUnavailable, "the host socket table could not be read")
	}
	holdersCtx, cancelHolders := s.engineCtx(parent)
	defer cancelHolders()
	if host.SocketHolderNetworks, err = s.Engine.SocketHolders(holdersCtx); err != nil {
		return "", TerminalContainerFacts{}, 0, deny(CodeUnavailable, "the container engine is not reachable")
	}
	if reason, detail := TerminalEligibility(facts, host); reason != "" {
		if detail != "" {
			reason += ": " + detail
		}
		return "", TerminalContainerFacts{}, 0, deny(CodeContainerNotEligible, "%s", reason)
	}
	return id, facts, initPID, nil
}

// verifyLeader waits for the exec's PID and checks it is the session leader
// in the container's own cgroup, opening the pidfd before reading /proc.
func (t *terminalSession) verifyLeader(ctx context.Context, facts TerminalContainerFacts, initPID int) *Denial {
	s := t.s
	state, denial := t.waitForExecPID(ctx)
	if denial != nil {
		return denial
	}
	initCgroup, err := s.Procs.Cgroup(initPID)
	if err != nil {
		return deny(CodeFailed, "the container's cgroup could not be read")
	}
	handle, err := s.Procs.Open(state.PID)
	if err != nil {
		return deny(CodeFailed, "the exec leader could not be opened")
	}
	stat, statErr := s.Procs.Stat(state.PID)
	cgroup, cgroupErr := s.Procs.Cgroup(state.PID)
	if statErr != nil || cgroupErr != nil || stat.Session != state.PID || !sameContainerCgroup(cgroup, initCgroup, facts.ID) {
		_ = handle.Close()
		return deny(CodeFailed, "the exec leader is not the container's session leader")
	}
	t.leader = handle
	t.rec.PID, t.rec.StartTicks, t.rec.Cgroup = state.PID, stat.StartTicks, cgroup
	if err := s.Records.write(s.Instance, t.rec); err != nil {
		return deny(CodeUnavailable, "the session record could not be written")
	}
	return nil
}

// waitForExecPID polls the engine until the exec has a PID: right after the
// attach the engine may not report one yet.
func (t *terminalSession) waitForExecPID(ctx context.Context) (terminalExecState, *Denial) {
	s := t.s
	deadline := s.now().Add(durationOr(s.InspectBudget, terminalInspectBudget))
	for {
		callCtx, cancel := s.engineCtx(ctx)
		state, err := s.Engine.ExecInspect(callCtx, t.rec.ExecID)
		cancel()
		switch {
		case err != nil:
			return state, deny(CodeFailed, "the exec could not be inspected")
		case state.PID > 0:
			return state, nil
		case !state.Running && (state.ExitCode == 126 || state.ExitCode == 127):
			return state, deny(CodeShellUnavailable, "this container has no shell")
		case !state.Running && state.ExitCode != 0:
			return state, deny(CodeFailed, "the shell exited before the session opened")
		case !s.now().Before(deadline):
			return state, deny(CodeFailed, "the exec did not start")
		}
		select {
		case <-ctx.Done():
			return state, deny(CodeFailed, "the exec did not start")
		case <-time.After(durationOr(s.InspectPoll, terminalInspectPoll)):
		}
	}
}

func (t *terminalSession) endWith(reason string) {
	t.endOnce.Do(func() {
		t.reason = reason
		close(t.done)
		t.cancelEnd()
	})
}

// ending reports whether the session already ended.
func (t *terminalSession) ending() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

// endFromProcess ends the session with the shell's or the engine's end,
// unless it already ended for another reason.
func (t *terminalSession) endFromProcess() {
	if !t.ending() {
		t.endWith(t.processEnd())
	}
}

func (t *terminalSession) touch() { t.lastActivity.Store(t.s.now().UnixNano()) }

// run drives the session until it ends, then runs the supervisor sequence.
func (t *terminalSession) run(ctx context.Context) error {
	for _, worker := range []func(){
		t.readSocket, t.writeStdin, t.pumpOutput, t.applyResizes, func() { t.watch(ctx) },
	} {
		t.workers.Add(1)
		go func() { defer t.workers.Done(); worker() }()
	}
	<-t.done
	return t.finish()
}

// readSocket reads the daemon's records. It never touches the container, so
// a blocked stdin write cannot keep it from seeing close or EOF.
func (t *terminalSession) readSocket() {
	for {
		line, err := readLine(t.reader, MaxTerminalRecordBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				t.endWith(EndDaemonGone)
			} else {
				t.endWith(EndProtocolViolation)
			}
			return
		}
		record, err := decodeTerminalRecord(line)
		if err != nil {
			t.endWith(EndProtocolViolation)
			return
		}
		if reason := t.handleRecord(record); reason != "" {
			t.endWith(reason)
			return
		}
	}
}

// handleRecord applies one record and returns an end reason, or "".
func (t *terminalSession) handleRecord(record TerminalRecord) string {
	switch record.Type {
	case TerminalRecordInput:
		if len(record.Data) == 0 || len(record.Data) > MaxTerminalInputChunk {
			return EndProtocolViolation
		}
		select {
		case t.input <- record.Data:
			return ""
		default:
			return EndInputOverrun
		}
	case TerminalRecordResize:
		cols, rows := guardbinding.ClampTerminalSize(record.Cols, record.Rows)
		select {
		case <-t.resize:
		default:
		}
		t.resize <- [2]int{cols, rows}
		return ""
	case TerminalRecordCredit:
		if record.N <= 0 || record.N > MaxTerminalCreditGrant || !t.credit.add(record.N, TerminalCreditWindow) {
			return EndProtocolViolation
		}
		return ""
	case TerminalRecordClose:
		return EndClientClosed
	default:
		return EndProtocolViolation
	}
}

// writeStdin writes queued input with a deadline per chunk.
func (t *terminalSession) writeStdin() {
	for {
		select {
		case <-t.done:
			return
		case chunk := <-t.input:
			_ = t.attach.SetWriteDeadline(t.s.now().Add(durationOr(t.s.StdinDeadline, terminalStdinDeadline)))
			if _, err := t.attach.Write(chunk); err != nil {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() {
					t.endWith(EndInputStalled)
				} else {
					t.endFromProcess()
				}
				return
			}
			t.bytesIn.Add(int64(len(chunk)))
			t.touch()
		}
	}
}

// pumpOutput reads the exec's output, cuts it at UTF-8 boundaries, and sends
// it only within the granted credit and the output rate.
func (t *terminalSession) pumpOutput() {
	limiter := rate.NewLimiter(rate.Limit(terminalOutputRate), terminalOutputBurst)
	buf := make([]byte, MaxTerminalOutputChunk)
	var carry []byte
	flush := durationOr(t.s.UTF8Flush, terminalUTF8Flush)
	for {
		if len(carry) > 0 {
			_ = t.attach.SetReadDeadline(t.s.now().Add(flush))
		} else {
			_ = t.attach.SetReadDeadline(time.Time{})
		}
		n, err := t.attach.Read(buf[:MaxTerminalOutputChunk-len(carry)])
		data := append(carry, buf[:n]...)
		carry = nil
		var timeout net.Error
		switch {
		case err != nil && errors.As(err, &timeout) && timeout.Timeout():
			// Flush a held prefix that no continuation completed.
		case err != nil:
			if len(data) > 0 {
				_ = t.emit(limiter, data)
			}
			t.endFromProcess()
			return
		default:
			if keep := incompleteUTF8Tail(data); keep > 0 {
				carry = append([]byte(nil), data[len(data)-keep:]...)
				data = data[:len(data)-keep]
			}
		}
		if len(data) > 0 && !t.emit(limiter, data) {
			return
		}
	}
}

// emit sends data as out frames within credit; false means the session ended.
// Nothing is sent once the session ended, and the frame writer refuses any
// frame after the result.
func (t *terminalSession) emit(limiter *rate.Limiter, data []byte) bool {
	for len(data) > 0 {
		allowed := t.credit.take(len(data), t.done)
		if allowed == 0 {
			return false
		}
		if err := limiter.WaitN(t.ended, allowed); err != nil || t.ending() {
			return false
		}
		payload, _ := json.Marshal(data[:allowed])
		if denial := t.out.frame(Frame{Type: FrameOut, Payload: payload}); denial != nil {
			t.endWith(EndDaemonGone)
			return false
		}
		t.bytesOut.Add(int64(allowed))
		t.touch()
		data = data[allowed:]
	}
	return true
}

// incompleteUTF8Tail returns how many trailing bytes start a UTF-8 sequence
// that is still incomplete (0 to 3); invalid bytes are never held.
func incompleteUTF8Tail(b []byte) int {
	for back := 1; back <= 3 && back <= len(b); back++ {
		c := b[len(b)-back]
		if c < 0x80 {
			return 0
		}
		if c >= 0xC0 { // a leading byte
			need := 0
			switch {
			case c >= 0xF0 && c <= 0xF4:
				need = 4
			case c >= 0xE0 && c <= 0xEF:
				need = 3
			case c >= 0xC2 && c <= 0xDF:
				need = 2
			default:
				return 0
			}
			if back < need {
				return back
			}
			return 0
		}
	}
	return 0
}

// applyResizes coalesces resizes. Its engine calls derive from the session's
// end, so a resize in flight on a stalled engine is cancelled when the session
// ends and never holds the join in finish.
func (t *terminalSession) applyResizes() {
	for {
		select {
		case <-t.done:
			return
		case size := <-t.resize:
			if t.ending() {
				return
			}
			callCtx, cancel := t.s.engineCtx(t.ended)
			_ = t.s.Engine.ExecResize(callCtx, t.rec.ExecID, size[0], size[1])
			cancel()
			select {
			case <-t.done:
				return
			case <-time.After(terminalResizeInterval):
			}
		}
	}
}

// watch ends the session at the idle limit, at the hard limit, on terminal
// off and when the unit stops (context cancelled).
func (t *terminalSession) watch(ctx context.Context) {
	idle := durationOr(t.s.IdleLimit, terminalIdleLimit)
	hard := SessionDeadline(t.intent, t.opened)
	tick := time.NewTicker(max(idle/20, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-ctx.Done():
			t.endWith(EndDaemonGone)
			return
		case <-t.s.TerminalOff:
			t.endWith(EndTerminalOff)
			return
		case <-tick.C:
			now := t.s.now()
			if !now.Before(hard) {
				t.endWith(EndHardLimit)
				return
			}
			if now.Sub(time.Unix(0, t.lastActivity.Load())) >= idle {
				t.endWith(EndIdleLimit)
				return
			}
		}
	}
}

// processEnd tells a shell or container that ended from an engine that went
// away.
func (t *terminalSession) processEnd() string {
	ctx, cancel := t.s.engineCtx(context.Background())
	defer cancel()
	state, err := t.s.Engine.ExecInspect(ctx, t.rec.ExecID)
	if err != nil || state.Running {
		return EndEngineEnded
	}
	return EndProcessExited
}

// finish is the supervisor sequence: close the attach stream, stop reading the
// daemon socket, join every goroutine of the session, kill the session, then
// deliver the result as the last frame before the socket closes.
func (t *terminalSession) finish() error {
	_ = t.attach.Close()
	if closer, ok := t.conn.(interface{ CloseRead() error }); ok {
		_ = closer.CloseRead()
	}
	// Each worker now stops in bounded time: the closed attach stream ends
	// the stdin writer and the pump's read, the read deadline the socket
	// reader, the write deadline a pump blocked on a daemon that stopped
	// reading, the engine deadline a resize, and done the rest.
	now := t.s.now()
	_ = t.conn.SetReadDeadline(now)
	_ = t.conn.SetWriteDeadline(now.Add(terminalOutputDrain))
	t.workers.Wait()
	complete := killTerminalSession(t.s.Procs, t.rec, t.leader)
	if t.leader != nil {
		_ = t.leader.Close()
	}
	ctx, cancel := t.s.engineCtx(context.Background())
	state, err := t.s.Engine.ExecInspect(ctx, t.rec.ExecID)
	cancel()
	if err != nil || state.Running {
		complete = false
	}
	cleanup := CleanupIncomplete
	if complete {
		cleanup = CleanupComplete
		t.s.Records.remove(t.s.Instance)
	}
	result := TerminalSessionResult{
		Reason: t.reason, DurationS: int64(t.s.now().Sub(t.opened).Seconds()),
		BytesIn: t.bytesIn.Load(), BytesOut: t.bytesOut.Load(), Cleanup: cleanup,
	}
	level := slog.LevelInfo
	if !complete {
		level = slog.LevelError
	}
	t.s.log().Log(context.Background(), level, "guard_terminal_session_ended", "session_id", t.intent.SessionID, "reason", result.Reason,
		"duration_s", result.DurationS, "bytes_in", result.BytesIn, "bytes_out", result.BytesOut, "cleanup", cleanup)
	_ = t.conn.SetWriteDeadline(t.s.now().Add(durationOr(t.s.ResultDeadline, terminalResultDeadline)))
	if denial := t.out.final(result); denial != nil {
		// The daemon went away (a Guard restart stops it, and PartOf stops
		// this unit). With the session cleaned up that is an orderly end and
		// the instance exits 0; only an incomplete cleanup fails the unit.
		if complete {
			return nil
		}
		return errors.New(denial.Message)
	}
	return nil
}

// terminalCredit is the output credit the control plane grants, in decoded
// output bytes.
type terminalCredit struct {
	mu    sync.Mutex
	avail int
	more  chan struct{}
}

func newTerminalCredit() *terminalCredit { return &terminalCredit{more: make(chan struct{}, 1)} }

// add grants n more bytes; false, granting nothing, when the outstanding
// credit would exceed window.
func (c *terminalCredit) add(n, window int) bool {
	c.mu.Lock()
	if n > window-c.avail {
		c.mu.Unlock()
		return false
	}
	c.avail += n
	c.mu.Unlock()
	select {
	case c.more <- struct{}{}:
	default:
	}
	return true
}

// take waits for credit and returns up to want bytes of it, or 0 when done
// closes first.
func (c *terminalCredit) take(want int, done <-chan struct{}) int {
	for {
		c.mu.Lock()
		if c.avail > 0 {
			n := min(want, c.avail)
			c.avail -= n
			c.mu.Unlock()
			return n
		}
		c.mu.Unlock()
		select {
		case <-c.more:
		case <-done:
			return 0
		}
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// terminalRecordFields are the fields each daemon record may carry.
var terminalRecordFields = map[string][]string{
	TerminalRecordInput:  {"t", "d"},
	TerminalRecordResize: {"t", "cols", "rows"},
	TerminalRecordCredit: {"t", "n"},
	TerminalRecordClose:  {"t"},
}

// decodeTerminalRecord decodes one record line strictly: one JSON object,
// nothing after it, known fields only, and only the fields of its own type.
func decodeTerminalRecord(line []byte) (TerminalRecord, error) {
	var record TerminalRecord
	if err := decodeStrict(line, &record); err != nil {
		return record, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return record, err
	}
	allowed, known := terminalRecordFields[record.Type]
	if !known {
		return record, fmt.Errorf("unknown record type %q", record.Type)
	}
	for field := range fields {
		if !slices.Contains(allowed, field) {
			return record, fmt.Errorf("record %q carries field %q", record.Type, field)
		}
	}
	return record, nil
}
