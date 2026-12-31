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
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Backend applies the host effects of the allowlisted operations. It is the only
// privileged code; the Server in front of it decides what reaches it.
type Backend interface {
	Execute(ctx context.Context, command *agentpb.StackKitCommand, observe func(ProcessRef), sink func(*agentpb.LogEntry)) *agentpb.StackKitResult
	Capabilities(ctx context.Context) []string
	RuntimeDescribe(ctx context.Context) (RuntimeDescription, error)
	RuntimeInstall(ctx context.Context, params RuntimeInstallParams) (RuntimeEvidence, error)
	ProbeDocker(ctx context.Context, kind string) ([]byte, error)
	ProbeFile(ctx context.Context, path string) ([]byte, error)
	// UpdatePreflight refuses, from the signed manifest alone, a release this
	// host would refuse at UpdateStage, so its artifact is never downloaded.
	UpdatePreflight(ctx context.Context, params UpdatePreflightParams) error
	UpdateStage(ctx context.Context, params StageParams) (StageResult, error)
	UpdateCommit(ctx context.Context, params CommitParams) (CommitResult, error)
	// HostSecurityVerify, BackupStatus and HouseholdList are fixed, read-only
	// StackKits observations; none takes an argument for the CLI from the
	// request.
	HostSecurityVerify(ctx context.Context) (Observation, error)
	BackupStatus(ctx context.Context, params BackupStatusParams) (Observation, error)
	HouseholdList(ctx context.Context) (Observation, error)
	Status(ctx context.Context, syncOperations bool) Status
	// DenyMutations is true when a failed update left no admissible fallback:
	// every mutating request is then refused until an operator recovers the host.
	DenyMutations() bool
}

// ReplayStore makes one command ID runnable at most once at the privileged
// boundary, independent of the daemon's own journal.
type ReplayStore interface {
	// Claim records the ID and reports whether it was new.
	Claim(commandID string) (fresh bool, err error)
}

// Server serves one connection at a time per call. It owns every decision about
// what may reach the Backend.
type Server struct {
	Backend Backend
	Replay  ReplayStore
	// AllowPeer decides whether the connecting process may use the executor. A
	// nil AllowPeer refuses everyone.
	AllowPeer func(uid uint32) bool
	// Pins returns the binding keys this host pinned at pairing. Once any key
	// is pinned, every binding must carry a valid signature from one of them,
	// so a daemon that was taken over cannot mint its own authority. With no
	// pinned key, observations stay admissible and a mutation is refused
	// until the host is paired again. Nil skips the check.
	Pins func() ([]guardbinding.PinnedKey, error)
	// RotatePins replaces the pin set after VerifyPinRotation admitted it. Nil
	// refuses every rotation.
	RotatePins func([]guardbinding.PinnedKey) error
	// GuardIdentity reads only the server and worker captured by root when
	// it pinned the signing keys. The daemon cannot set either value.
	GuardIdentity func() (guardbinding.GuardIdentity, error)
	// KeepEnrollment records the enrollment named by a verified statement.
	KeepEnrollment func(guardbinding.GuardIdentity, int64) error
	RILIdentity    func() (nodeproof.Identity, error)
	Now            func() time.Time
	Log            *slog.Logger
}

// bindingPinState reads the same pin function the mutation check uses.
func (s *Server) bindingPinState() string {
	if s.Pins == nil {
		return ""
	}
	pins, err := s.Pins()
	if err != nil {
		return guardbinding.BindingPinUnreadable
	}
	if len(pins) == 0 {
		return guardbinding.BindingPinAbsent
	}
	return guardbinding.BindingPinPresent
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Serve handles one request on conn and closes it. The peer's uid is read from
// the kernel, never from the request. When the peer disconnects, the request's
// context is cancelled, which stops the executor's process group.
func (s *Server) Serve(ctx context.Context, conn net.Conn) error {
	defer func() { _ = conn.Close() }()
	out := &frameWriter{w: conn}
	uid, err := PeerUID(conn)
	if err != nil || s.AllowPeer == nil || !s.AllowPeer(uid) {
		s.log().Warn("guard_executor_peer_refused", "uid", uid)
		denied := out.deny(deny(CodePeerNotAllowed, "this process may not use the privileged executor"))
		drainRefused(conn)
		return denied
	}
	reader := bufio.NewReaderSize(conn, 64<<10)
	line, err := readLine(reader, MaxRequestBytes)
	if err != nil {
		return out.deny(deny(CodeInvalidRequest, "the request is missing or exceeds its bound"))
	}
	var request Request
	if err := decodeStrict(line, &request); err != nil || request.Version != ProtocolVersion {
		return out.deny(deny(CodeInvalidRequest, "the request is not a version %d request", ProtocolVersion))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// A closed connection means the daemon is gone or gave up: stop the work.
		_, _ = io.Copy(io.Discard, reader)
		cancel()
	}()
	if denial := s.dispatch(ctx, request, out); denial != nil {
		s.logDenial(request.Op, denial)
		return out.deny(denial)
	}
	return nil
}

// logDenial records what the executor answered with. An absent manifest is the
// normal answer of a host that has none of the candidate StackKits paths the
// daemon looks at, so it is not a warning; a failure inside the executor is.
func (s *Server) logDenial(op string, denial *Denial) {
	level := slog.LevelWarn
	switch denial.Code {
	case CodeNotFound:
		level = slog.LevelDebug
	case CodeFailed, CodeUnavailable:
		level = slog.LevelError
	}
	s.log().Log(context.Background(), level, "guard_executor_request_denied", "op", op, "code", denial.Code, "reason", denial.Message)
}

// mutationParams decodes the parameters of an operation that changes the host
// and refuses it while the host is in recovery.
func (s *Server) mutationParams(raw json.RawMessage, into any) *Denial {
	if s.Backend.DenyMutations() {
		return deny(CodeRecoveryNeeded, "a failed update left no admissible fallback; recover kombify Guard on this host")
	}
	if err := decodeStrict(raw, into); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	return nil
}

// resultOrFailure maps a backend error to a frame; a *Denial keeps its code.
func resultOrFailure(out *frameWriter, value any, err error) *Denial {
	if err != nil {
		var denial *Denial
		if errors.As(err, &denial) {
			return denial
		}
		return deny(CodeFailed, "%v", err)
	}
	return out.result(value)
}

// drainRefused lets a refused peer read its denial: closing a socket with unread
// request data would reset the connection and discard the answer.
func drainRefused(conn net.Conn) {
	if closer, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.Copy(io.Discard, io.LimitReader(conn, MaxRequestBytes))
}

// frameWriter serializes frames from the log sink and the handler.
type frameWriter struct {
	mu sync.Mutex
	w  io.Writer
	// closed is set once a terminal session wrote its result (final);
	// nothing is written after it.
	closed bool
}

func (f *frameWriter) frame(frame Frame) *Denial {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.frameLocked(frame)
}

func (f *frameWriter) frameLocked(frame Frame) *Denial {
	if f.closed {
		return deny(CodeUnavailable, "the session already delivered its result")
	}
	if err := writeRecord(f.w, frame); err != nil {
		return deny(CodeUnavailable, "the daemon went away: %v", err)
	}
	return nil
}

// final writes a terminal session's result as its last frame: every later
// frame is refused, whether or not this one was delivered.
func (f *frameWriter) final(value any) *Denial {
	payload, err := json.Marshal(value)
	if err != nil {
		return deny(CodeFailed, "the result cannot be encoded")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	denial := f.frameLocked(Frame{Type: FrameResult, Payload: payload})
	f.closed = true
	return denial
}

func (f *frameWriter) result(value any) *Denial {
	payload, err := json.Marshal(value)
	if err != nil {
		return deny(CodeFailed, "the result cannot be encoded")
	}
	return f.frame(Frame{Type: FrameResult, Payload: payload})
}

// deny answers the client with the structured denial. Refusing a request and
// telling the client why is the executor working as designed, so the handler
// returns nil and the socket-activated instance exits 0: a non-zero exit would
// leave a failed unit (and a degraded host) for every refused or not-found
// request. Only an answer that could not be delivered is a fault of this
// instance and is returned; the denial itself is logged by the caller.
func (f *frameWriter) deny(d *Denial) error {
	if err := f.frame(Frame{Type: FrameError, Code: d.Code, Message: d.Message}); err != nil {
		return fmt.Errorf("deliver the %s denial: %w", d.Code, err)
	}
	return nil
}

func (s *Server) hasConnectorPins() bool {
	if s.Pins == nil || s.GuardIdentity == nil {
		return false
	}
	id, err := s.GuardIdentity()
	if err != nil || !id.Valid() {
		return false
	}
	keys, err := s.Pins()
	return err == nil && len(keys) != 0
}

// hasHouseholdPin says the root-approved pairing also named the household.
func (s *Server) hasHouseholdPin() bool {
	if !s.hasConnectorPins() {
		return false
	}
	id, err := s.GuardIdentity()
	return err == nil && id.TenantID != ""
}

// Called after signature verification. Every connector operation,
// including a receipt read, needs signed authority for this exact host.
func (s *Server) checkConnectorBinding(binding guardbinding.Binding, command *agentpb.StackKitCommand) *Denial {
	if binding.ContractVersion != guardbinding.ContractVersion || binding.Signature == "" || s.Pins == nil || s.GuardIdentity == nil {
		return deny(CodeBindingMismatch, "a connector operation needs a signed server-bound Guard command")
	}
	id, err := s.GuardIdentity()
	if err != nil || !id.Valid() {
		return deny(CodeUnavailable, "this host needs server and worker identity from a root-approved Guard pairing")
	}
	if binding.WorkerID != id.WorkerID || binding.ServerID != id.ServerID ||
		binding.WorkerGeneration != binding.CurrentGeneration {
		return deny(CodeBindingMismatch, "the connector command differs from this Guard pairing")
	}
	request, err := stackkitcommand.DecodeConnectorRequest(command.ApplicationConnectorRequestJson)
	if err != nil || (request.Connector.ExpectedGuard != "" && request.Connector.ExpectedGuard != "guard:"+id.ServerID+"/"+id.WorkerID) {
		return deny(CodeBindingMismatch, "the reviewed connector differs from this Guard pairing")
	}
	return nil
}

// Called after signature verification. On the split executor,
// AGENT_LINK_INSTALL reuses the root-captured Guard identity only for a
// signed, current-generation server-bound command whose request names this
// exact server.
func (s *Server) checkAgentLinkInstallBinding(binding guardbinding.Binding, command *agentpb.StackKitCommand) *Denial {
	if binding.ContractVersion != guardbinding.ContractVersion || binding.Signature == "" ||
		binding.TenantID == "" || s.Pins == nil || s.GuardIdentity == nil {
		return deny(CodeBindingMismatch, "agent link install needs a signed server-bound Guard command")
	}
	id, err := s.GuardIdentity()
	if err != nil || !id.Valid() {
		return deny(CodeUnavailable, "this host needs server and worker identity from a root-approved Guard pairing")
	}
	if binding.WorkerID != id.WorkerID || binding.ServerID != id.ServerID ||
		binding.WorkerGeneration != binding.CurrentGeneration {
		return deny(CodeBindingMismatch, "the agent link install command differs from this Guard pairing")
	}
	serverID, _, err := stackkitcommand.AgentLinkRequestBindingIdentity(command.AgentLinkRequest)
	if err != nil || serverID != id.ServerID {
		return deny(CodeBindingMismatch, "the agent link request differs from this Guard pairing")
	}
	return nil
}

// rotatePins admits a signed pin rotation against this executor's own pins and
// replaces them. The daemon only carries the statement; it cannot choose keys.
func (s *Server) rotatePins(raw json.RawMessage, out *frameWriter) *Denial {
	var params BindingPinsRotateParams
	if err := decodeStrict(raw, &params); err != nil {
		return deny(CodeInvalidRequest, "%v", err)
	}
	if s.Pins == nil || s.RotatePins == nil {
		return deny(CodeNotAllowed, "this executor does not rotate binding keys")
	}
	current, err := s.Pins()
	if err != nil {
		return deny(CodeUnavailable, "pinned binding keys cannot be read")
	}
	if denial := guardbinding.VerifyPinRotation(current, params.Rotation, params.Keys); denial != nil {
		return deny(CodeBindingMismatch, "%s", denial.Message)
	}
	if err := s.RotatePins(params.Keys); err != nil {
		return deny(CodeFailed, "replace the pinned binding keys: %v", err)
	}
	s.log().Info("guard_binding_pins_rotated", "worker_id", params.Rotation.WorkerID, "keys", len(params.Keys))
	return out.result(struct{}{})
}
