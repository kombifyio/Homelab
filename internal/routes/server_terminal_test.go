package routes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/apisurface"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth/edgeauthtest"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/crypto/ssh"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

// The application terminal through the Guard (design 5.2, 9.2 and section
// 12, rows A02 to A08, A11, A24 to A26, A28, A29 and F05): what the route
// admits, the two terminal facts it reports, what it signs at attach and what
// it refuses before anything is minted.

type terminalFlag struct {
	mu sync.Mutex
	on bool
	// err makes every lookup fail, as an unreachable flag service does.
	err error
}

func (f *terminalFlag) IsEnabled(_ context.Context, key, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	return f.on && key == features.GuardTerminalRelay, nil
}

func (f *terminalFlag) set(on bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.on, f.err = on, err
}

type terminalIdentities struct {
	mu       sync.Mutex
	identity *controlplane.WorkerIdentity
}

func (r *terminalIdentities) GetWorkerIdentity(context.Context, string, string) (*controlplane.WorkerIdentity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.identity, nil
}

// terminalHooks lets a test act inside a request: when the route lists the
// server's services (before a session is registered), when it asks for the
// binding signer (before the open is registered in the hub), or make the
// owner switch's store write or relay close fail.
type terminalHooks struct {
	mu        sync.Mutex
	onList    func()
	onSign    func()
	onWorker  func()
	failApply bool
	// hangServer makes each read of a server row wait for its context;
	// goneServer answers each read with ErrNotFound.
	hangServer bool
	goneServer bool
}

func (k *terminalHooks) take(hook *func()) func() {
	k.mu.Lock()
	defer k.mu.Unlock()
	run := *hook
	*hook = nil
	return run
}

func (k *terminalHooks) set(apply func(*terminalHooks)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	apply(k)
}

// hookedStore is the memory store with the hooks of terminalHooks.
type hookedStore struct {
	*controlplane.MemoryStore
	hooks *terminalHooks
}

func (s hookedStore) ListServiceRuntimes(ctx context.Context, tenantID, stackID, serverID string) ([]controlplane.ServiceRuntime, error) {
	if run := s.hooks.take(&s.hooks.onList); run != nil {
		run()
	}
	return s.MemoryStore.ListServiceRuntimes(ctx, tenantID, stackID, serverID)
}

func (s hookedStore) GetWorker(ctx context.Context, tenantID, workerID string) (*controlplane.Worker, error) {
	worker, err := s.MemoryStore.GetWorker(ctx, tenantID, workerID)
	if run := s.hooks.take(&s.hooks.onWorker); run != nil {
		run()
	}
	return worker, err
}

func (s hookedStore) GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error) {
	s.hooks.mu.Lock()
	hang, gone := s.hooks.hangServer, s.hooks.goneServer
	s.hooks.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if gone {
		return nil, controlplane.ErrNotFound
	}
	return s.MemoryStore.GetServerRuntime(ctx, tenantID, serverID)
}

func (s hookedStore) ApplyServerEvent(ctx context.Context, event controlplane.ServerEvent) (*controlplane.ServerEventResult, error) {
	s.hooks.mu.Lock()
	fail := s.hooks.failApply
	s.hooks.mu.Unlock()
	if fail {
		return nil, context.DeadlineExceeded
	}
	return s.MemoryStore.ApplyServerEvent(ctx, event)
}

type terminalFixture struct {
	hooks    *terminalHooks
	factory  WorkerBindingSignerFactory
	targets  jobs.ManagedRuntimeTargetResolver
	handlers *serverTerminalHandlers
	t        *testing.T
	ctx      context.Context
	store    *controlplane.MemoryStore
	hub      *terminalrelay.Hub
	flag     *terminalFlag
	signer   *guardbinding.Signer
	server   *httptest.Server
	guard    *websocket.Conn
	frames   chan terminalrelay.Frame
	mu       sync.Mutex
	clock    time.Time
	worker   controlplane.Worker
	identity *terminalIdentities
	// edges are the handlers of the fixture's edge replicas.
	edges []*serverTerminalHandlers
}

// sessionCount counts the open sessions of every replica of the fixture.
func (fx *terminalFixture) sessionCount() int {
	count := 0
	for _, h := range append([]*serverTerminalHandlers{fx.handlers}, fx.edges...) {
		h.mu.Lock()
		count += len(h.sessions)
		h.mu.Unlock()
	}
	return count
}

func (fx *terminalFixture) now() time.Time {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.clock
}

func (fx *terminalFixture) advance(d time.Duration) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.clock = fx.clock.Add(d)
}

func (fx *terminalFixture) setWorker(mutate func(*controlplane.Worker)) {
	fx.t.Helper()
	worker := fx.worker
	worker.Capabilities = cloneMapForTest(fx.worker.Capabilities)
	worker.Resources = cloneMapForTest(fx.worker.Resources)
	mutate(&worker)
	if _, err := fx.store.UpsertWorkerHeartbeat(fx.ctx, worker); err != nil {
		fx.t.Fatal(err)
	}
}

func cloneMapForTest(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newTerminalFixture(t *testing.T, signer bool) *terminalFixture {
	t.Helper()
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	fx := &terminalFixture{t: t, ctx: ctx, store: store, hub: terminalrelay.NewHub(terminalrelay.WithBindingCheckInterval(terminalTestRecheck)), flag: &terminalFlag{on: true},
		clock: time.Now().UTC(), frames: make(chan terminalrelay.Frame, 64), hooks: &terminalHooks{}}
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: "stack-local", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "home"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{
		ID: "srv-local", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local", WorkerID: "worker-local", ConnectionState: "connected",
	}); err != nil {
		t.Fatal(err)
	}
	observed := fx.clock
	if _, err := store.UpsertServiceRuntime(ctx, controlplane.ServiceRuntime{
		ID: "svc-managed", TenantID: "tenant-1", StackID: "stack-local", ServerID: "srv-local", ServiceKey: "immich", Name: "immich",
		ManagementState: "managed", DesiredState: "running", ObservedState: "running", ObservedAt: &observed,
		Metadata: map[string]any{"runtime_identity": map[string]any{"container_name": "immich-server"}},
	}); err != nil {
		t.Fatal(err)
	}
	fx.worker = controlplane.Worker{ID: "worker-local", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local", Status: "active",
		Capabilities: map[string]any{
			"stackkit_capabilities": []string{"stackkit", terminalrelay.Capability}, "identity_binding": controlplane.IdentityBindingHostKey,
			"guard_posture": map[string]any{"mode": guardbinding.PostureSplit, "terminal": guardbinding.PostureTerminalAvailable},
		}}
	fx.setWorker(func(*controlplane.Worker) {})
	fx.identity = &terminalIdentities{identity: &controlplane.WorkerIdentity{TenantID: "tenant-1", WorkerID: "worker-local", State: controlplane.WorkerIdentityBound}}

	var factory WorkerBindingSignerFactory
	if signer {
		derived, err := guardbinding.DeriveWorkerSigner([]byte("terminal-route-test-binding-base-0123456789"), "tenant-1", "worker-local")
		if err != nil {
			t.Fatal(err)
		}
		fx.signer = derived
		factory = func(context.Context, string, string) (WorkerBindingSigner, error) {
			if run := fx.hooks.take(&fx.hooks.onSign); run != nil {
				run()
			}
			return derived, nil
		}
	}
	fx.factory = factory
	fx.server, fx.handlers = fx.replica(fx.hub)
	return fx
}

// replica serves the terminal routes as one control-plane replica: its own
// hub and session map over the fixture's shared store, signer and flag.
func (fx *terminalFixture) replica(hub *terminalrelay.Hub) (*httptest.Server, *serverTerminalHandlers) {
	fx.t.Helper()
	router := httpx.NewRouter()
	hooked := hookedStore{MemoryStore: fx.store, hooks: fx.hooks}
	facts := &ServerTerminalFacts{}
	cfg := ServerTerminalRouteConfig{
		Servers: hooked, Services: hooked, Relay: hub, Activity: fx.store, Now: fx.now,
		Features: fx.flag, Workers: hooked, Identities: fx.identity, BindingSigner: fx.factory, Facts: facts,
	}
	if fx.targets != nil {
		cfg.Targets = fx.targets
	}
	RegisterServerTerminalRoutes(router, cfg)
	handlers := facts.handlers.Load()
	handlers.recheckEvery = terminalTestRecheck
	handlers.storeReadTimeout = terminalTestStoreRead
	mux := router.BuildMux()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner := r.Header.Get("X-Test-Owner")
		reqCtx := identity.NewContext(r.Context(), &identity.Identity{UserID: owner, OrgID: firstNonEmptyString(r.Header.Get("X-Test-Org"), "tenant-1")})
		// A Homelab browser session unless the test says otherwise.
		if r.Header.Get("X-Test-No-Session") == "" {
			reqCtx = authsession.WithClaims(reqCtx, &authsession.Claims{Subject: owner, TenantID: "tenant-1"})
		}
		if r.Header.Get("X-Test-Reauth") == "1" {
			resource := firstNonEmptyString(r.Header.Get("X-Test-Reauth-Resource"), "srv-local")
			reqCtx = authsession.WithClaims(reqCtx, &authsession.Claims{Subject: owner, ReauthPurpose: terminalReauthPurpose,
				ReauthResource: resource, AuthenticatedAt: fx.now().Add(-10 * time.Second).Unix()})
		}
		if agent := r.Header.Get("X-Test-Agent"); agent != "" {
			reqCtx = middleware.WithVerifiedStepUp(reqCtx, middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: agent})
		}
		if principal := r.Header.Get("X-Test-Principal"); principal != "" {
			reqCtx = middleware.WithVerifiedStepUp(reqCtx, middleware.StepUpClaims{PrincipalType: principal})
		}
		r.Header.Set("X-Tenant-ID", "tenant-1")
		mux.ServeHTTP(w, r.WithContext(reqCtx))
	}))
	fx.t.Cleanup(server.Close)
	return server, handlers
}

// terminalTestRecheck is the recheck interval of the fixture's replicas,
// terminalTestStoreRead the bound of each read of the stored switch.
const (
	terminalTestRecheck   = 100 * time.Millisecond
	terminalTestStoreRead = 500 * time.Millisecond
)

// connect attaches a fake Guard to the hub over a loopback WebSocket.
func (fx *terminalFixture) connect() {
	fx.t.Helper()
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		fx.hub.ServeAgent(context.Background(), terminalrelay.AgentIdentity{TenantID: "tenant-1", WorkerID: "worker-local", ServerID: "srv-local"}, conn)
	}))
	fx.t.Cleanup(agent.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(agent.URL, "http"), nil)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { _ = conn.Close() })
	fx.guard = conn
	go func() {
		for {
			var frame terminalrelay.Frame
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			fx.frames <- frame
		}
	}()
	for deadline := time.Now().Add(2 * time.Second); !fx.hub.IsConnected("tenant-1", "srv-local", "worker-local"); {
		if time.Now().After(deadline) {
			fx.t.Fatal("guard did not register")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (fx *terminalFixture) guardNext(kind string) terminalrelay.Frame {
	fx.t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case frame := <-fx.frames:
			if frame.Type == kind {
				return frame
			}
		case <-timeout:
			fx.t.Fatalf("the Guard got no %s frame", kind)
		}
	}
}

func (fx *terminalFixture) guardNothing() {
	fx.t.Helper()
	select {
	case frame := <-fx.frames:
		fx.t.Fatalf("the Guard got a frame although nothing may be minted: %+v", frame)
	case <-time.After(100 * time.Millisecond):
	}
}

func (fx *terminalFixture) guardSend(frame terminalrelay.Frame) {
	fx.t.Helper()
	if err := fx.guard.WriteJSON(frame); err != nil {
		fx.t.Fatal(err)
	}
}

func (fx *terminalFixture) request(method, path, owner string, body any, reauth bool) (int, string) {
	fx.t.Helper()
	return fx.requestTo(fx.server, method, path, owner, body, reauth)
}

// requestWith sends one request to the fixture's replica with extra headers,
// given as name and value pairs.
func (fx *terminalFixture) requestWith(method, path, owner string, body any, headers ...string) (int, string) {
	fx.t.Helper()
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(body)
	req, err := http.NewRequest(method, fx.server.URL+path, &buf)
	if err != nil {
		fx.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Owner", owner)
	for index := 0; index+1 < len(headers); index += 2 {
		req.Header.Set(headers[index], headers[index+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.String()
}

// requestTo sends one request to a replica.
func (fx *terminalFixture) requestTo(server *httptest.Server, method, path, owner string, body any, reauth bool) (int, string) {
	fx.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, err := http.NewRequest(method, server.URL+path, &buf)
	if err != nil {
		fx.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Owner", owner)
	if reauth {
		req.Header.Set("X-Test-Reauth", "1")
		if parts := strings.Split(path, "/"); len(parts) > 4 && parts[3] == "servers" {
			req.Header.Set("X-Test-Reauth-Resource", parts[4])
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.String()
}

// access reads the owner's access facts of one server.
func (fx *terminalFixture) access(serverID string) serverAccessResponse {
	fx.t.Helper()
	status, body := fx.request(http.MethodGet, "/api/v1/servers/"+serverID+"/access", "owner-1", nil, false)
	var env struct {
		Data serverAccessResponse `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil {
		fx.t.Fatalf("access %s: %d %s", serverID, status, body)
	}
	return env.Data
}

func (fx *terminalFixture) create(owner, container string, reauth bool) (int, string) {
	fx.t.Helper()
	status, body := fx.request(http.MethodPost, "/api/v1/servers/srv-local/terminal-sessions", owner, map[string]any{"container": container}, reauth)
	if status != http.StatusCreated {
		return status, body
	}
	var env struct {
		Data createTerminalSessionResponse `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil || env.Data.SessionID == "" {
		fx.t.Fatalf("create response %s", body)
	}
	return status, env.Data.SessionID
}

func (fx *terminalFixture) attach(owner, sessionID string) (*websocket.Conn, int) {
	fx.t.Helper()
	return fx.attachTo(fx.server, owner, sessionID)
}

// attachTo attaches a browser stream at a replica.
func (fx *terminalFixture) attachTo(server *httptest.Server, owner, sessionID string) (*websocket.Conn, int) {
	fx.t.Helper()
	header := http.Header{"Origin": {server.URL}, "X-Test-Owner": {owner}}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/v1/terminal-sessions/"+url.PathEscape(sessionID)+"/stream", header)
	if err != nil {
		if resp == nil {
			fx.t.Fatal(err)
		}
		return nil, resp.StatusCode
	}
	fx.t.Cleanup(func() { _ = conn.Close() })
	return conn, http.StatusSwitchingProtocols
}

func browserNext(t *testing.T, conn *websocket.Conn) terminalWireMessage {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var message terminalWireMessage
	if err := conn.ReadJSON(&message); err != nil {
		t.Fatalf("browser read: %v", err)
	}
	return message
}

func (fx *terminalFixture) startedEventID() string {
	fx.t.Helper()
	events, err := fx.store.ListActivity(fx.ctx, "tenant-1", "", 50)
	if err != nil {
		fx.t.Fatal(err)
	}
	for _, event := range events {
		if event.Action == "server_terminal_started" {
			return event.ID
		}
	}
	fx.t.Fatal("no started event")
	return ""
}

func (fx *terminalFixture) endedEvent() controlplane.ActivityEvent {
	fx.t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		events, _ := fx.store.ListActivity(fx.ctx, "tenant-1", "", 50)
		for _, event := range events {
			if event.Action == "server_terminal_ended" {
				return event
			}
		}
	}
	fx.t.Fatal("no ended event")
	return controlplane.ActivityEvent{}
}

// The happy path: the open is minted at attach, signed with the worker's own
// key over this intent, names the started event, and output reaches the
// browser under credit.
func TestServerTerminalRelayMintsAtAttach(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	// With the flag on, a converged Guard's server offers the application
	// terminal and never the host shell, which stays managed-SSH only.
	if access := fx.access("srv-local"); access.HostTerminal != refusedTerminal(terminalReasonManagedServersOnly) || access.ApplicationTerminal != availableTerminal() {
		t.Fatalf("flag on access: %+v", access)
	}
	status, sessionID := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, sessionID)
	}
	fx.guardNothing() // nothing is minted before the stream attaches
	browser, code := fx.attach("owner-1", sessionID)
	if browser == nil {
		t.Fatalf("attach: %d", code)
	}
	open := fx.guardNext(terminalrelay.FrameOpen)
	if open.Binding == nil || open.Credit != terminalrelay.CreditWindow || open.SessionID != sessionID {
		t.Fatalf("open frame %+v", open)
	}
	if err := open.Binding.VerifySignature(fx.signer.PublicKeys()); err != nil {
		t.Fatalf("the open is not signed with the worker's key: %v", err)
	}
	digest, err := guardbinding.CanonicalDigest(open.Intent)
	if err != nil || digest != open.Binding.PayloadDigest {
		t.Fatalf("the binding does not name this intent: %v", err)
	}
	intent, err := guardbinding.DecodeTerminalIntent(open.Intent)
	if err != nil {
		t.Fatal(err)
	}
	if intent.SessionID != sessionID || intent.ServerID != "srv-local" || intent.WorkerID != "worker-local" || intent.Container != "immich-server" ||
		intent.AuditRef != fx.startedEventID() || !intent.NotAfter.After(intent.IssuedAt) || intent.NotAfter.Sub(intent.IssuedAt) > guardbinding.TerminalMaxSession {
		t.Fatalf("intent %+v", intent)
	}
	b := open.Binding
	if b.CommandID != guardbinding.TerminalCommandID(sessionID) || b.Operation != guardbinding.TerminalSessionOperation ||
		b.AuthorityExpiresAt.Sub(intent.IssuedAt) != guardbinding.TerminalIssueWindow || b.WorkerGeneration != 0 || b.CurrentGeneration != 0 ||
		b.ServerID != "srv-local" || b.ContractVersion != guardbinding.ContractVersion {
		t.Fatalf("binding %+v", b)
	}

	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: sessionID})
	if m := browserNext(t, browser); m.Type != "status" || m.Data != "connected" {
		t.Fatalf("browser %+v", m)
	}
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOutput, SessionID: sessionID, DataB64: base64.StdEncoding.EncodeToString([]byte("hello"))})
	if m := browserNext(t, browser); m.Type != "output" || m.Data != "hello" {
		t.Fatalf("browser %+v", m)
	}
	if credit := fx.guardNext(terminalrelay.FrameCredit); credit.Credit != 5 {
		t.Fatalf("credit %+v", credit)
	}
	_ = browser.WriteJSON(terminalWireMessage{Type: "input", Data: "id\n"})
	if input := fx.guardNext(terminalrelay.FrameInput); input.DataB64 != base64.StdEncoding.EncodeToString([]byte("id\n")) {
		t.Fatalf("input %+v", input)
	}
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameClosed, SessionID: sessionID, Reason: terminalrelay.EndProcessExited, Cleanup: "complete"})
	if m := browserNext(t, browser); m.Type != "status" || m.Reason != terminalrelay.EndProcessExited {
		t.Fatalf("browser %+v", m)
	}
	ended := fx.endedEvent()
	if ended.Details["error_class"] != terminalrelay.EndProcessExited || ended.Details["host_cleanup"] != "complete" || ended.Details["transport"] != terminalTransportGuardRelay {
		t.Fatalf("ended audit %+v", ended.Details)
	}
}

// A02, A03, A07, A29 and the flag: refusals before anything is created.
// A11, A24 to A26 and the other server-level reasons of design 9.2: the
// access route reports the application terminal's closed reason, and a
// create refuses with the same reason.
func TestServerTerminalRelayCreateRefusals(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	for name, tc := range map[string]struct {
		owner, container string
		reauth           bool
		status           int
		body             string
	}{
		"A02 not the owner":             {"other-owner", "immich-server", true, http.StatusNotFound, ""},
		"A03 no fresh step-up":          {"owner-1", "immich-server", false, http.StatusForbidden, ""},
		"A07 unmanaged container":       {"owner-1", "unmanaged-box", true, http.StatusNotFound, ""},
		"A29 host shell over the relay": {"owner-1", "", true, http.StatusConflict, terminalReasonManagedServersOnly},
	} {
		if status, body := fx.create(tc.owner, tc.container, tc.reauth); status != tc.status || !strings.Contains(body, tc.body) {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	if denied := fx.deniedClasses(); !denied[terminalReasonManagedServersOnly] {
		t.Errorf("A29: the host shell attempt is not audited: %v", denied)
	}
	split := func(terminal, pin string) map[string]any {
		posture := map[string]any{"mode": guardbinding.PostureSplit, "terminal": terminal}
		if pin != "" {
			posture["binding_pin"] = pin
		}
		return posture
	}
	for name, tc := range map[string]struct {
		mutate func(*controlplane.Worker)
		reason string
	}{
		"A24 legacy bearer worker": {func(w *controlplane.Worker) { w.Capabilities["identity_binding"] = "legacy_bearer" }, terminalReasonIdentityUpgrade},
		"A25 v1 Guard (#5476, only the earlier flag)": {func(w *controlplane.Worker) {
			w.Capabilities["stackkit_capabilities"] = []string{"stackkit"}
			w.Capabilities["guard_terminal_relay"] = true
		}, terminalReasonGuardUpdateRequired},
		"A25 slice 3a Guard (posture available, no v2)": {func(w *controlplane.Worker) {
			w.Capabilities["stackkit_capabilities"] = []string{"stackkit"}
			w.Capabilities["guard_terminal_relay"] = true
			w.Capabilities["guard_posture"] = split(guardbinding.PostureTerminalAvailable, "")
		}, terminalReasonGuardUpdateRequired},
		"A25 Guard without the terminal posture": {func(w *controlplane.Worker) {
			w.Capabilities["guard_posture"] = map[string]any{"mode": guardbinding.PostureSplit}
		}, terminalReasonGuardUpdateRequired},
		"A25 Guard without any posture": {func(w *controlplane.Worker) { delete(w.Capabilities, "guard_posture") }, terminalReasonGuardUpdateRequired},
		"H04 units stale": {func(w *controlplane.Worker) {
			w.Capabilities["guard_posture"] = split(guardbinding.PostureTerminalUnitsStale, "")
		}, terminalReasonGuardUpdateRequired},
		"A26 legacy layout": {func(w *controlplane.Worker) {
			w.Capabilities["guard_posture"] = map[string]any{"mode": guardbinding.PostureLegacyRoot, "terminal": "unsupported"}
		}, terminalReasonGuardLayoutLegacy},
		"A11 no pinned binding key": {func(w *controlplane.Worker) {
			w.Capabilities["guard_posture"] = split(guardbinding.PostureTerminalAvailable, guardbinding.BindingPinAbsent)
		}, terminalReasonRepairRequired},
		"A22 host switch off": {func(w *controlplane.Worker) {
			w.Capabilities["guard_posture"] = split(guardbinding.PostureTerminalHostOff, guardbinding.BindingPinPresent)
		}, terminalReasonHostTurnedOff},
		"A27 rootless engine": {func(w *controlplane.Worker) {
			w.Capabilities["guard_posture"] = split(guardbinding.PostureTerminalEngineUnsupported, guardbinding.BindingPinPresent)
		}, terminalReasonEngineUnsupported},
		"substrate worker": {func(w *controlplane.Worker) { w.Type = "substrate" }, terminalReasonEngineUnsupported},
		"revoked worker":   {func(w *controlplane.Worker) { w.Status = "revoked" }, terminalReasonGuardNotConnected},
	} {
		fx.setWorker(tc.mutate)
		if access := fx.access("srv-local"); access.ApplicationTerminal != refusedTerminal(tc.reason) {
			t.Errorf("%s: access %+v", name, access.ApplicationTerminal)
		}
		if status, body := fx.create("owner-1", "immich-server", true); status != http.StatusConflict || !strings.Contains(body, `"reason":"`+tc.reason+`"`) {
			t.Errorf("%s: %d %s", name, status, body)
		}
		fx.setWorker(func(*controlplane.Worker) {})
	}
	if access := fx.access("srv-local"); access.ApplicationTerminal != availableTerminal() {
		t.Fatalf("restored worker: %+v", access.ApplicationTerminal)
	}
	fx.flag.mu.Lock()
	fx.flag.on = false
	fx.flag.mu.Unlock()
	// Off, a server without a lease answers exactly as on main: one fact,
	// guard_terminal_unavailable for a server with a Guard.
	if access := fx.access("srv-local"); access.ApplicationTerminal != refusedTerminal(terminalReasonGuardUnavailable) ||
		access.HostTerminal != refusedTerminal(terminalReasonGuardUnavailable) {
		t.Errorf("flag off access: %+v", access)
	}
	if status, body := fx.create("owner-1", "immich-server", true); status != http.StatusConflict || !strings.Contains(body, `"reason":"guard_terminal_unavailable"`) {
		t.Errorf("flag off create: %d %s", status, body)
	}
	fx.guardNothing()
}

// The relay itself must be connected, and the server online.
func TestServerTerminalRelayServerReasons(t *testing.T) {
	fx := newTerminalFixture(t, true)
	if access := fx.access("srv-local"); access.ApplicationTerminal != refusedTerminal(terminalReasonGuardNotConnected) {
		t.Errorf("no relay: %+v", access.ApplicationTerminal)
	}
	if _, err := fx.store.UpsertServerRuntime(fx.ctx, controlplane.ServerRuntime{
		ID: "srv-local", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local", WorkerID: "worker-local", ConnectionState: "offline",
	}); err != nil {
		t.Fatal(err)
	}
	if access := fx.access("srv-local"); access.ApplicationTerminal != refusedTerminal(terminalReasonServerOffline) {
		t.Errorf("offline server: %+v", access.ApplicationTerminal)
	}
}

// deniedClasses lists the error classes of the server_terminal_denied
// audit events so far.
func (fx *terminalFixture) deniedClasses() map[string]bool {
	fx.t.Helper()
	events, err := fx.store.ListActivity(fx.ctx, "tenant-1", "", 100)
	if err != nil {
		fx.t.Fatal(err)
	}
	classes := map[string]bool{}
	for _, event := range events {
		if event.Action == "server_terminal_denied" {
			if class, ok := event.Details["error_class"].(string); ok {
				classes[class] = true
			}
		}
	}
	return classes
}

// A28 (design 6.9): the owner's switch. Off, both facts read turned_off on
// both transports and a create refuses with it; a live relayed session ends
// with it, and an unattached one mints nothing. On restores the facts.
func TestServerTerminalAccessSwitch(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	if _, err := fx.store.UpsertServerRuntime(fx.ctx, controlplane.ServerRuntime{
		ID: "srv-managed", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local", WorkerID: "worker-managed",
		LeaseID: "lease-1", ConnectionState: "connected",
	}); err != nil {
		t.Fatal(err)
	}
	set := func(serverID, owner string, body any) (int, string) {
		return fx.request(http.MethodPut, "/api/v1/servers/"+serverID+"/terminal-access", owner, body, false)
	}
	if status, _ := set("srv-local", "other-owner", map[string]any{"enabled": false}); status != http.StatusNotFound {
		t.Fatalf("A02 another owner's switch: %d", status)
	}
	if status, _ := set("srv-local", "owner-1", map[string]any{}); status != http.StatusBadRequest {
		t.Fatalf("switch without enabled: %d", status)
	}
	// The allowlist (F1 of the slice 4 review): only the owner in a browser
	// session of the server's tenant; every other principal is refused.
	for name, headers := range map[string]map[string]string{
		"agent acting for the owner": {"X-Test-Agent": "agent-1"},
		"delegated user":             {"X-Test-Principal": middleware.PrincipalTypeDelegatedUser},
		"demo principal":             {"X-Test-Principal": "demo"},
		"machine principal":          {"X-Test-Principal": "machine"},
		"service principal":          {"X-Test-Principal": "service"},
		"API-key principal":          {"X-Test-Principal": "api_key"},
		"unknown principal kind":     {"X-Test-Principal": "robot"},
		"bearer token, no browser":   {"Authorization": "Bearer cli-session-token"},
		"no browser session":         {"X-Test-No-Session": "1"},
		"session of another tenant":  {"X-Test-Org": "tenant-2"},
	} {
		req, _ := http.NewRequest(http.MethodPut, fx.server.URL+"/api/v1/servers/srv-local/terminal-access", strings.NewReader(`{"enabled":false}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Owner", "owner-1")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		// Another tenant's session reads the server as not found.
		if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	if access := fx.access("srv-local"); access.ApplicationTerminal != availableTerminal() {
		t.Fatalf("a refused caller changed the switch: %+v", access.ApplicationTerminal)
	}

	// A live relayed session and an unattached one.
	_, live := fx.create("owner-1", "immich-server", true)
	browser, _ := fx.attach("owner-1", live)
	if browser == nil {
		t.Fatal("attach failed")
	}
	fx.guardNext(terminalrelay.FrameOpen)
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: live})
	browserNext(t, browser)
	if _, err := fx.store.UpsertServiceRuntime(fx.ctx, controlplane.ServiceRuntime{
		ID: "svc-second", TenantID: "tenant-1", StackID: "stack-local", ServerID: "srv-local", ServiceKey: "immich-ml", Name: "immich-ml",
		ManagementState: "managed", DesiredState: "running", ObservedState: "running",
		Metadata: map[string]any{"runtime_identity": map[string]any{"container_name": "immich-ml"}},
	}); err != nil {
		t.Fatal(err)
	}
	status, pending := fx.create("owner-1", "immich-ml", true)
	if status != http.StatusCreated {
		t.Fatalf("second session: %d %s", status, pending)
	}

	status, body := set("srv-local", "owner-1", map[string]any{"enabled": false})
	if status != http.StatusOK || !strings.Contains(body, `"application_terminal":{"available":false,"reason":"turned_off"}`) {
		t.Fatalf("switch off: %d %s", status, body)
	}
	if closeFrame := fx.guardNext(terminalrelay.FrameClose); closeFrame.SessionID != live || closeFrame.Reason != terminalReasonTurnedOff {
		t.Fatalf("X16 the Guard was not told to end the live session: %+v", closeFrame)
	}
	if m := browserNext(t, browser); m.Type != "status" || m.Data != "closed" || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("X16 browser %+v", m)
	}
	late, _ := fx.attach("owner-1", pending)
	if late == nil {
		t.Fatal("late attach failed")
	}
	if m := browserNext(t, late); m.Type != "error" || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("an unattached session attached after the switch: %+v", m)
	}
	fx.guardNothing()
	if access := fx.access("srv-local"); access.ApplicationTerminal != refusedTerminal(terminalReasonTurnedOff) {
		t.Errorf("off: %+v", access)
	}
	if status, body := fx.create("owner-1", "immich-server", true); status != http.StatusConflict || !strings.Contains(body, `"reason":"turned_off"`) {
		t.Errorf("A28 relay create after off: %d %s", status, body)
	}

	// The managed SSH transport: both facts and both creates.
	if status, _ := set("srv-managed", "owner-1", map[string]any{"enabled": false}); status != http.StatusOK {
		t.Fatalf("switch off managed: %d", status)
	}
	if access := fx.access("srv-managed"); access.HostTerminal != refusedTerminal(terminalReasonTurnedOff) || access.ApplicationTerminal != refusedTerminal(terminalReasonTurnedOff) {
		t.Errorf("managed off: %+v", access)
	}
	for _, container := range []string{"", "immich-server"} {
		status, body := fx.request(http.MethodPost, "/api/v1/servers/srv-managed/terminal-sessions", "owner-1", map[string]any{"container": container}, true)
		if status != http.StatusConflict || !strings.Contains(body, `"reason":"turned_off"`) {
			t.Errorf("A28 managed SSH create %q after off: %d %s", container, status, body)
		}
	}

	changes := 0
	events, _ := fx.store.ListActivity(fx.ctx, "tenant-1", "", 100)
	for _, event := range events {
		if event.Action == "server_terminal_access_changed" {
			changes++
			if event.Details["enabled"] != false {
				t.Errorf("audit %+v", event.Details)
			}
		}
	}
	if changes != 2 || !fx.deniedClasses()[terminalReasonTurnedOff] {
		t.Errorf("audit: %d changes, denied %v", changes, fx.deniedClasses())
	}

	if status, _ := set("srv-local", "owner-1", map[string]any{"enabled": true}); status != http.StatusOK {
		t.Fatalf("switch on: %d", status)
	}
	if access := fx.access("srv-local"); access.ApplicationTerminal != availableTerminal() {
		t.Errorf("on again: %+v", access)
	}
}

// A04, A05, A06: one live session per owner + server + container, one
// attach per session, and an unattached session expires after 2 minutes
// instead of blocking the next one for the hour.
func TestServerTerminalRelayAttachWindow(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	_, first := fx.create("owner-1", "immich-server", true)
	if status, _ := fx.create("owner-1", "immich-server", true); status != http.StatusConflict {
		t.Fatalf("A05 second create: %d", status)
	}
	fx.advance(terminalRelayAttachWindow + time.Second)
	if _, code := fx.attach("owner-1", first); code != http.StatusNotFound {
		t.Fatalf("A04 late attach: %d", code)
	}
	fx.guardNothing()
	status, second := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("an expired unattached session still blocks: %d %s", status, second)
	}
	browser, _ := fx.attach("owner-1", second)
	if browser == nil {
		t.Fatal("attach failed")
	}
	fx.guardNext(terminalrelay.FrameOpen)
	if _, code := fx.attach("owner-1", second); code != http.StatusNotFound {
		t.Fatalf("A06 second attach: %d", code)
	}
}

// A08 and A11: a worker revoked or rotated between create and attach, or a
// missing signing key, refuses the attach with nothing minted.
func TestServerTerminalRelayAttachRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		signer bool
		mutate func(*controlplane.Worker)
		ident  *controlplane.WorkerIdentity
	}{
		"A08 worker revoked":           {true, func(w *controlplane.Worker) { w.Status = "revoked" }, nil},
		"A08 credential rotated":       {true, nil, nil},
		"A08 identity no longer bound": {true, func(*controlplane.Worker) {}, &controlplane.WorkerIdentity{TenantID: "tenant-1", WorkerID: "worker-local", State: "revoked"}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newTerminalFixture(t, tc.signer)
			fx.connect()
			status, sessionID := fx.create("owner-1", "immich-server", true)
			if status != http.StatusCreated {
				t.Fatalf("create: %d %s", status, sessionID)
			}
			if tc.mutate != nil {
				fx.setWorker(tc.mutate)
			} else {
				// The owner rotated the runtime credential: generation 0 → 1.
				if _, err := fx.store.CompareAndSwapWorkerCredential(fx.ctx, controlplane.WorkerCredentialCAS{
					TenantID: "tenant-1", WorkerID: "worker-local",
					Next: controlplane.WorkerCredentialState{TokenSHA256: strings.Repeat("a", 64), Generation: 1, IdempotencySHA256: strings.Repeat("b", 64), RequestSHA256: strings.Repeat("c", 64)},
				}); err != nil {
					t.Fatalf("rotate: %v", err)
				}
			}
			if tc.ident != nil {
				fx.identity.mu.Lock()
				fx.identity.identity = tc.ident
				fx.identity.mu.Unlock()
			}
			browser, code := fx.attach("owner-1", sessionID)
			if browser == nil {
				t.Fatalf("attach: %d", code)
			}
			if m := browserNext(t, browser); m.Type != "error" || m.Reason != "guard_terminal_unavailable" {
				t.Fatalf("browser %+v", m)
			}
			fx.guardNothing()
		})
	}
}

// A11 on the control plane (F5 of the slice 4 review): without a binding
// signer no open can be signed, so the application terminal is not offered
// and a create is refused before anything is registered.
func TestServerTerminalRelayNoBindingSigner(t *testing.T) {
	fx := newTerminalFixture(t, false)
	fx.connect()
	if access := fx.access("srv-local"); access.ApplicationTerminal != refusedTerminal(terminalReasonGuardUnavailable) {
		t.Fatalf("access without a signer: %+v", access.ApplicationTerminal)
	}
	if status, body := fx.create("owner-1", "immich-server", true); status != http.StatusConflict || !strings.Contains(body, `"reason":"guard_terminal_unavailable"`) {
		t.Fatalf("create without a signer: %d %s", status, body)
	}
	fx.guardNothing()
}

// F05: a browser message over 64 KiB ends the stream as a protocol
// violation and the Guard is told to close.
func TestServerTerminalRelayBrowserMessageBound(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	_, sessionID := fx.create("owner-1", "immich-server", true)
	browser, _ := fx.attach("owner-1", sessionID)
	fx.guardNext(terminalrelay.FrameOpen)
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: sessionID})
	browserNext(t, browser)
	_ = browser.WriteJSON(terminalWireMessage{Type: "input", Data: strings.Repeat("p", terminalBrowserReadLimit+1)})
	if closeFrame := fx.guardNext(terminalrelay.FrameClose); closeFrame.Reason != terminalrelay.EndProtocolViolation {
		t.Fatalf("close %+v", closeFrame)
	}
	if ended := fx.endedEvent(); ended.Details["error_class"] != terminalrelay.EndProtocolViolation {
		t.Fatalf("ended audit %+v", ended.Details)
	}
}

// serverLookup overrides how one server row reads.
type serverLookup struct {
	controlplane.ServerRuntimeStore
	err error
}

func (s serverLookup) GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.ServerRuntimeStore.GetServerRuntime(ctx, tenantID, serverID)
}

// A30, tenant rebind (design 5.4): the binding recheck the route hands the
// hub. The server must still exist in the session's tenant with the
// session's worker, and the worker there unrevoked. A row that moved tenant
// reads as not found and is a mismatch; any other store error is a check
// that could not be made.
func TestServerTerminalRelayBindingCheck(t *testing.T) {
	fx := newTerminalFixture(t, true)
	terminal := &serverTerminalSession{id: "s", tenantID: "tenant-1", serverID: "srv-local", workerID: "worker-local"}
	check := func(servers controlplane.ServerRuntimeStore) (bool, error) {
		h := &serverTerminalHandlers{servers: servers, workers: fx.store}
		return h.relayStillBound(terminal)(fx.ctx)
	}
	if bound, err := check(fx.store); !bound || err != nil {
		t.Fatalf("bound session: %v %v", bound, err)
	}
	if bound, err := check(serverLookup{fx.store, controlplane.ErrNotFound}); bound || err != nil {
		t.Errorf("server moved to another tenant (rebind): %v %v", bound, err)
	}
	if bound, err := check(serverLookup{fx.store, context.DeadlineExceeded}); bound || err == nil {
		t.Errorf("store error must be a check not made: %v %v", bound, err)
	}
	if _, err := fx.store.UpsertServerRuntime(fx.ctx, controlplane.ServerRuntime{
		ID: "srv-local", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local", WorkerID: "worker-other", ConnectionState: "connected",
	}); err != nil {
		t.Fatal(err)
	}
	if bound, err := check(fx.store); bound || err != nil {
		t.Errorf("server bound to another worker: %v %v", bound, err)
	}
	if _, err := fx.store.UpsertServerRuntime(fx.ctx, controlplane.ServerRuntime{
		ID: "srv-local", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local", WorkerID: "worker-local", ConnectionState: "connected",
	}); err != nil {
		t.Fatal(err)
	}
	fx.setWorker(func(w *controlplane.Worker) { w.Status = "revoked" })
	if bound, err := check(fx.store); bound || err != nil {
		t.Errorf("revoked worker: %v %v", bound, err)
	}
}

// A25: only a Guard that reported guard.terminal.v2 with its capabilities
// (stored as stackkit_capabilities by its heartbeat) is taken for a v2 relay,
// at the relay endpoint and in the route. A Guard built from main (#5476's
// boolean and guard.terminal.relay.v1), from slice 1 or from slice 3a never
// reports it.
func TestServerTerminalRelayAdvertisement(t *testing.T) {
	for name, tc := range map[string]struct {
		capabilities map[string]any
		advertised   bool
	}{
		"v2 Guard":                 {map[string]any{"stackkit_capabilities": []any{"stackkit", "guard.terminal.v2"}}, true},
		"v1 Guard (#5476)":         {map[string]any{"guard_terminal_relay": true, "stackkit_capabilities": []any{"stackkit"}}, false},
		"v1 capability string":     {map[string]any{"stackkit_capabilities": []any{"guard.terminal.relay.v1"}}, false},
		"slice 3a Guard":           {map[string]any{"guard_terminal_relay": true, "guard_posture": map[string]any{"terminal": "available"}}, false},
		"no capabilities":          {nil, false},
		"malformed capability set": {map[string]any{"stackkit_capabilities": "guard.terminal.v2"}, false},
	} {
		if got := workerAdvertisesTerminalRelay(controlplane.Worker{Capabilities: tc.capabilities}); got != tc.advertised {
			t.Errorf("%s: advertised %v, want %v", name, got, tc.advertised)
		}
	}
}

// The flag is read again at attach: turned off during the attach window,
// nothing is minted.
func TestServerTerminalRelayFlagAtAttach(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	status, sessionID := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, sessionID)
	}
	fx.flag.mu.Lock()
	fx.flag.on = false
	fx.flag.mu.Unlock()
	browser, code := fx.attach("owner-1", sessionID)
	if browser == nil {
		t.Fatalf("attach: %d", code)
	}
	if m := browserNext(t, browser); m.Type != "error" || m.Reason != "guard_terminal_unavailable" {
		t.Fatalf("browser %+v", m)
	}
	fx.guardNothing()
}

// The browser reader never outlives its session: messages queued past the
// buffer when the session ends are dropped and the reader returns once the
// connection closes, instead of waiting forever on the full buffer.
func TestServerTerminalRelayBrowserReaderEnds(t *testing.T) {
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	t.Cleanup(server.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	conn := <-accepted
	baseline := runtime.NumGoroutine()
	done := make(chan struct{})
	_, readErr := readBrowserMessages(conn, done)
	for range 20 {
		if err := client.WriteJSON(terminalWireMessage{Type: "input", Data: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond) // the reader fills its buffer and waits
	close(done)
	_ = conn.Close()
	select {
	case <-readErr:
	case <-time.After(time.Second):
	}
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > baseline; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the browser reader outlived its session: %d goroutines, baseline %d", runtime.NumGoroutine(), baseline)
		}
	}
}

// Design 9.2, per-service reasons: a service's application terminal is the
// server's fact first, then its own. A leased server needs no Guard
// eligibility; a Guard server needs a fresh eligible verdict, and a refused
// one carries the Guard's reason.
func TestServiceTerminalFactReasons(t *testing.T) {
	guard := &controlplane.ServerRuntime{ID: "srv-local", WorkerID: "worker-local"}
	leased := &controlplane.ServerRuntime{ID: "srv-managed", LeaseID: "lease-1"}
	service := func(state, observed string, evidence map[string]any) controlplane.ServiceRuntime {
		metadata := map[string]any{"runtime_identity": map[string]any{"container_name": "immich-server"}}
		if evidence != nil {
			metadata[serviceTerminalEligibilityKey] = evidence
		}
		return controlplane.ServiceRuntime{ServerID: "srv-local", ManagementState: state, ObservedState: observed, Metadata: metadata}
	}
	eligible := map[string]any{"eligible": true}
	refused := func(reason string) map[string]any { return map[string]any{"eligible": false, "reason": reason} }
	for name, tc := range map[string]struct {
		service controlplane.ServiceRuntime
		server  *controlplane.ServerRuntime
		fact    terminalFact
		fresh   bool
		want    terminalFact
	}{
		"server reason first":             {service("managed", "running", eligible), guard, refusedTerminal(terminalReasonGuardUpdateRequired), true, refusedTerminal(terminalReasonGuardUpdateRequired)},
		"no server":                       {service("managed", "running", eligible), nil, availableTerminal(), true, refusedTerminal(terminalReasonServerOffline)},
		"not managed":                     {service("observed", "running", eligible), guard, availableTerminal(), true, refusedTerminal("not_managed")},
		"not running":                     {service("managed", "stopped", eligible), guard, availableTerminal(), true, refusedTerminal("not_running")},
		"stale inventory":                 {service("managed", "running", eligible), guard, availableTerminal(), false, refusedTerminal(terminalReasonEvidenceStale)},
		"no eligibility evidence":         {service("managed", "running", nil), guard, availableTerminal(), true, refusedTerminal(terminalReasonEvidenceStale)},
		"eligible":                        {service("managed", "running", eligible), guard, availableTerminal(), true, availableTerminal()},
		"E19 platform":                    {service("managed", "running", refused("platform")), guard, availableTerminal(), true, refusedTerminal("platform")},
		"E21 one-shot":                    {service("managed", "running", refused("one_shot")), guard, availableTerminal(), true, refusedTerminal("one_shot")},
		"E16 host-equivalent":             {service("managed", "running", refused("host_equivalent")), guard, availableTerminal(), true, refusedTerminal("host_equivalent")},
		"unknown verdict":                 {service("managed", "running", refused("ambiguous")), guard, availableTerminal(), true, refusedTerminal(terminalReasonEvidenceStale)},
		"leased server, no Guard verdict": {service("managed", "running", nil), leased, availableTerminal(), true, availableTerminal()},
	} {
		if got := serviceTerminalFact(tc.service, tc.server, tc.fact, tc.fresh); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// F1 of the slice 4 review, the cases a route test cannot build: through the
// Gateway only a verified user principal without an agent passes; an MCP
// tool call never does.
func TestTerminalSwitchCallerAllowlist(t *testing.T) {
	user := middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser}
	for name, tc := range map[string]struct {
		caller terminalSwitchCaller
		want   bool
	}{
		"Homelab browser session":              {terminalSwitchCaller{session: true, tenant: "tenant-1"}, true},
		"Gateway user principal":               {terminalSwitchCaller{edge: true, stepUp: user, stepUpVerified: true, tenant: "tenant-1"}, true},
		"Gateway envelope without a principal": {terminalSwitchCaller{edge: true, tenant: "tenant-1"}, false},
		"Gateway user carrying an agent":       {terminalSwitchCaller{edge: true, stepUp: middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeUser, AgentID: "a"}, stepUpVerified: true, tenant: "tenant-1"}, false},
		"Gateway agent":                        {terminalSwitchCaller{edge: true, stepUp: middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "a"}, stepUpVerified: true, tenant: "tenant-1"}, false},
		"Gateway machine":                      {terminalSwitchCaller{edge: true, stepUp: middleware.StepUpClaims{PrincipalType: "machine"}, stepUpVerified: true, tenant: "tenant-1"}, false},
		"Gateway service":                      {terminalSwitchCaller{edge: true, stepUp: middleware.StepUpClaims{PrincipalType: "service"}, stepUpVerified: true, tenant: "tenant-1"}, false},
		"Gateway API key":                      {terminalSwitchCaller{edge: true, stepUp: middleware.StepUpClaims{PrincipalType: "api_key"}, stepUpVerified: true, tenant: "tenant-1"}, false},
		"Gateway unknown kind":                 {terminalSwitchCaller{edge: true, stepUp: middleware.StepUpClaims{PrincipalType: "robot"}, stepUpVerified: true, tenant: "tenant-1"}, false},
		"MCP tool call of the user":            {terminalSwitchCaller{edge: true, stepUp: user, stepUpVerified: true, mcpOrigin: true, tenant: "tenant-1"}, false},
		"demo account":                         {terminalSwitchCaller{session: true, demo: true, tenant: "tenant-1"}, false},
		"bearer token":                         {terminalSwitchCaller{bearer: true, tenant: "tenant-1"}, false},
		"no session":                           {terminalSwitchCaller{tenant: "tenant-1"}, false},
		"session without a tenant":             {terminalSwitchCaller{session: true}, false},
		"session of another tenant":            {terminalSwitchCaller{session: true, tenant: "tenant-2"}, false},
	} {
		if got := tc.caller.ownerBrowserSession("tenant-1"); got != tc.want {
			t.Errorf("%s: admitted %v, want %v", name, got, tc.want)
		}
	}
}

// F2 of the slice 4 review: an open racing the switch either sees off or is
// ended by it. The switch is turned off inside the create, after the facts
// were read and before the session is registered; and inside the attach,
// after the pre-mint check and before the open is registered in the hub.
func TestServerTerminalAccessSwitchRaces(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	off := func() {
		if status, body := fx.request(http.MethodPut, "/api/v1/servers/srv-local/terminal-access", "owner-1", map[string]any{"enabled": false}, false); status != http.StatusOK {
			t.Errorf("switch off: %d %s", status, body)
		}
	}
	on := func() {
		if status, body := fx.request(http.MethodPut, "/api/v1/servers/srv-local/terminal-access", "owner-1", map[string]any{"enabled": true}, false); status != http.StatusOK {
			t.Fatalf("switch on: %d %s", status, body)
		}
	}

	fx.hooks.set(func(k *terminalHooks) { k.onList = off })
	if status, body := fx.create("owner-1", "immich-server", true); status != http.StatusConflict || !strings.Contains(body, `"reason":"turned_off"`) {
		t.Fatalf("a create racing the switch: %d %s", status, body)
	}
	fx.guardNothing()
	on()

	status, sessionID := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, sessionID)
	}
	// Off before the hub's open-time check: the open is refused there and
	// nothing reaches the Guard.
	fx.hooks.set(func(k *terminalHooks) { k.onSign = off })
	browser, _ := fx.attach("owner-1", sessionID)
	if browser == nil {
		t.Fatal("attach failed")
	}
	if m := browserNext(t, browser); m.Type != "error" || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("an attach after an off: %+v", m)
	}
	fx.guardNothing()
	on()

	// Off after the hub's open-time check and before the session is
	// registered: the switch finds nothing to end, and the attach's own
	// reread after registering ends the session.
	status, sessionID = fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, sessionID)
	}
	fx.hooks.set(func(k *terminalHooks) {
		k.onSign = func() { fx.hooks.set(func(k *terminalHooks) { k.onWorker = off }) }
	})
	browser, _ = fx.attach("owner-1", sessionID)
	if browser == nil {
		t.Fatal("attach failed")
	}
	open := fx.guardNext(terminalrelay.FrameOpen)
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: open.SessionID})
	if closeFrame := fx.guardNext(terminalrelay.FrameClose); closeFrame.SessionID != sessionID || closeFrame.Reason != terminalReasonTurnedOff {
		t.Fatalf("an attach racing the switch was not ended: %+v", closeFrame)
	}
	if m := browserNext(t, browser); m.Type != "status" || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("browser %+v", m)
	}
}

// Design 6.9, the stored state is the only truth: an off whose store write
// fails answers 503, claims nothing and ends nothing; the stored state and the
// live session stay as they were. On after off opens again.
func TestServerTerminalAccessSwitchFailures(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	status, sessionID := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, sessionID)
	}
	browser, _ := fx.attach("owner-1", sessionID)
	if browser == nil {
		t.Fatal("attach failed")
	}
	fx.guardNext(terminalrelay.FrameOpen)
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: sessionID})
	browserNext(t, browser)
	set := func(enabled bool) (int, string) {
		return fx.request(http.MethodPut, "/api/v1/servers/srv-local/terminal-access", "owner-1", map[string]any{"enabled": enabled}, false)
	}

	fx.hooks.set(func(k *terminalHooks) { k.failApply = true })
	status, body := set(false)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, `"reason":"terminal_access_not_saved"`) || strings.Contains(body, "application_terminal") {
		t.Fatalf("unsaved off: %d %s", status, body)
	}
	fx.guardNothing() // no session ended for an off that was not stored
	if server, _ := fx.store.GetServerRuntime(fx.ctx, "tenant-1", "srv-local"); server == nil || storedTurnedOff(*server) {
		t.Fatalf("the stored state changed: %+v", server)
	}
	if access := fx.access("srv-local"); access.ApplicationTerminal != availableTerminal() {
		t.Fatalf("an unsaved off reads as off: %+v", access.ApplicationTerminal)
	}
	_ = browser.WriteJSON(terminalWireMessage{Type: "input", Data: "id\n"})
	if input := fx.guardNext(terminalrelay.FrameInput); input.SessionID != sessionID {
		t.Fatalf("the live session did not stay: %+v", input)
	}

	fx.hooks.set(func(k *terminalHooks) { k.failApply = false })
	if status, body := set(false); status != http.StatusOK || !strings.Contains(body, `"reason":"turned_off"`) {
		t.Fatalf("stored off: %d %s", status, body)
	}
	if closeFrame := fx.guardNext(terminalrelay.FrameClose); closeFrame.SessionID != sessionID || closeFrame.Reason != terminalReasonTurnedOff {
		t.Fatalf("a stored off did not end the session at once: %+v", closeFrame)
	}
	if status, _ := set(true); status != http.StatusOK {
		t.Fatalf("on after off: %d", status)
	}
	if status, sessionID := fx.create("owner-1", "immich-server", true); status != http.StatusCreated {
		t.Fatalf("create after on: %d %s", status, sessionID)
	}
}

// Rule 3 of the switch: no flag lookup decides whether an open reads the
// stored state. A flag service that fails opens nothing through the relay,
// and an attach whose flag reads off (a stream without the Gateway's flag
// envelope) still refuses a stored off.
func TestServerTerminalSwitchWithoutFlag(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	fx.flag.set(true, context.DeadlineExceeded)
	if status, body := fx.create("owner-1", "immich-server", true); status != http.StatusConflict {
		t.Fatalf("create with the flag unknown: %d %s", status, body)
	}
	fx.flag.set(true, nil)
	status, sessionID := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, sessionID)
	}
	fx.flag.set(true, context.DeadlineExceeded)
	browser, _ := fx.attach("owner-1", sessionID)
	if browser == nil {
		t.Fatal("attach failed")
	}
	if m := browserNext(t, browser); m.Type != "error" {
		t.Fatalf("attach with the flag unknown: %+v", m)
	}
	fx.guardNothing()

	ssh := fx.managedSSH()
	fx.flag.set(true, nil)
	status, sessionID = fx.requestCreate(ssh.server, "srv-managed", "")
	if status != http.StatusCreated {
		t.Fatalf("managed SSH create: %d %s", status, sessionID)
	}
	fx.storeSwitch("srv-managed", terminalAccessOff) // through another replica
	fx.flag.set(false, nil)                          // no flag envelope on the stream
	conn, _ := fx.attachTo(ssh.server, "owner-1", sessionID)
	if conn == nil {
		t.Fatal("managed SSH attach failed")
	}
	if m := browserNext(t, conn); m.Type != "error" || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("a managed SSH attach without the flag ignored the stored off: %+v", m)
	}
	if ssh.sessions() != 0 {
		t.Fatalf("an SSH connection was made: %d", ssh.sessions())
	}
}

// Rule 4 of the switch: a session on another replica ends at its next
// recheck after an off stored through this one, relayed or managed SSH.
func TestServerTerminalAccessSwitchOtherReplica(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	ssh := fx.managedSSH()
	other, _ := fx.replica(terminalrelay.NewHub())

	status, relayed := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, relayed)
	}
	browser, _ := fx.attach("owner-1", relayed)
	if browser == nil {
		t.Fatal("attach failed")
	}
	fx.guardNext(terminalrelay.FrameOpen)
	fx.guardSend(terminalrelay.Frame{Type: terminalrelay.FrameOpened, SessionID: relayed})
	browserNext(t, browser)

	status, managed := fx.requestCreate(ssh.server, "srv-managed", "")
	if status != http.StatusCreated {
		t.Fatalf("managed SSH create: %d %s", status, managed)
	}
	terminal, _ := fx.attachTo(ssh.server, "owner-1", managed)
	if terminal == nil {
		t.Fatal("managed SSH attach failed")
	}
	if m := browserNext(t, terminal); m.Type != "status" || m.Data != "connected" {
		t.Fatalf("managed SSH: %+v", m)
	}

	for _, serverID := range []string{"srv-local", "srv-managed"} {
		if status, body := fx.requestTo(other, http.MethodPut, "/api/v1/servers/"+serverID+"/terminal-access", "owner-1", map[string]any{"enabled": false}, false); status != http.StatusOK {
			t.Fatalf("off through the other replica %s: %d %s", serverID, status, body)
		}
	}
	started := time.Now()
	if closeFrame := fx.guardNext(terminalrelay.FrameClose); closeFrame.SessionID != relayed || closeFrame.Reason != terminalReasonTurnedOff {
		t.Fatalf("the relayed session on this replica did not end: %+v", closeFrame)
	}
	if m := browserNext(t, browser); m.Reason != terminalReasonTurnedOff {
		t.Fatalf("relayed browser %+v", m)
	}
	if m := browserNext(t, terminal); m.Type != "status" || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("the managed SSH session on this replica did not end: %+v", m)
	}
	if elapsed := time.Since(started); elapsed > 4*terminalTestRecheck {
		t.Fatalf("ended after %s, more than one recheck", elapsed)
	}
}

// R1 of the slice 4 review, first half: an off stored while a managed SSH
// session dials (here, as the shell starts) ends it before it is reported
// connected, on whichever replica the off was stored.
func TestServerTerminalManagedSSHOffWhileDialing(t *testing.T) {
	fx := newTerminalFixture(t, true)
	ssh := fx.managedSSH()
	status, sessionID := fx.requestCreate(ssh.server, "srv-managed", "")
	if status != http.StatusCreated {
		t.Fatalf("managed SSH create: %d %s", status, sessionID)
	}
	stored := make(chan error, 1)
	ssh.mu.Lock()
	ssh.onShell = func() {
		current, err := fx.store.GetServerRuntime(fx.ctx, "tenant-1", "srv-managed")
		if err == nil {
			_, err = fx.store.ApplyServerEvent(fx.ctx, controlplane.ServerEvent{
				TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision, Generation: current.Generation,
				Authority: controlplane.ServerEventAuthorityControlPlane, Source: "test", SourceID: "test", ObservedAt: fx.now(),
				Runtime: controlplane.ServerRuntime{Metadata: map[string]any{terminalAccessMetadataKey: terminalAccessOff}},
			})
		}
		stored <- err
	}
	ssh.mu.Unlock()
	conn, _ := fx.attachTo(ssh.server, "owner-1", sessionID)
	if conn == nil {
		t.Fatal("managed SSH attach failed")
	}
	if m := browserNext(t, conn); m.Type != terminalMessageError || m.Reason != terminalReasonTurnedOff {
		t.Fatalf("an off stored while dialing: %+v", m)
	}
	if err := <-stored; err != nil {
		t.Fatal(err)
	}
	if ssh.sessions() != 1 {
		t.Fatalf("the shell was not reached: %d", ssh.sessions())
	}
}

// R1 of the slice 4 review, second half: each periodic read of the stored
// switch is bounded. A store that hangs holds the loop one bound per read,
// and the third read that does not answer ends the session as an outage
// (control_plane_gone), not as the owner's off (F4 of the flag-on review).
func TestServerTerminalManagedSSHHangingStore(t *testing.T) {
	fx := newTerminalFixture(t, true)
	ssh := fx.managedSSH()
	status, sessionID := fx.requestCreate(ssh.server, "srv-managed", "")
	if status != http.StatusCreated {
		t.Fatalf("managed SSH create: %d %s", status, sessionID)
	}
	conn, _ := fx.attachTo(ssh.server, "owner-1", sessionID)
	if conn == nil {
		t.Fatal("managed SSH attach failed")
	}
	if m := browserNext(t, conn); m.Type != "status" || m.Data != "connected" {
		t.Fatalf("managed SSH: %+v", m)
	}
	fx.hooks.set(func(k *terminalHooks) { k.hangServer = true })
	t.Cleanup(func() { fx.hooks.set(func(k *terminalHooks) { k.hangServer = false }) })
	started := time.Now()
	done := make(chan terminalWireMessage, 1)
	go func() {
		var m terminalWireMessage
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		_ = conn.ReadJSON(&m)
		done <- m
	}()
	m := <-done
	elapsed := time.Since(started)
	fx.hooks.set(func(k *terminalHooks) { k.hangServer = false })
	if m.Type != terminalMessageStatus || m.Reason != terminalrelay.EndControlPlaneGone {
		t.Fatalf("a session over a hanging store: %+v", m)
	}
	if bound := 3*(terminalTestRecheck+terminalTestStoreRead) + 2*time.Second; elapsed > bound {
		t.Fatalf("ended after %s, more than three bounded reads (%s)", elapsed, bound)
	}
	if elapsed < 3*terminalTestStoreRead {
		t.Fatalf("ended after %s, before three reads could time out", elapsed)
	}
}

// F4 of the flag-on review: a server that is gone (deleted, or bound to
// another tenant) ends a live managed SSH session at the next recheck with
// identity_revoked, as the hub ends an unbound relayed session, without the
// three tries a failing store gets.
func TestServerTerminalManagedSSHServerGone(t *testing.T) {
	fx := newTerminalFixture(t, true)
	ssh := fx.managedSSH()
	status, sessionID := fx.requestCreate(ssh.server, "srv-managed", "")
	if status != http.StatusCreated {
		t.Fatalf("managed SSH create: %d %s", status, sessionID)
	}
	conn, _ := fx.attachTo(ssh.server, "owner-1", sessionID)
	if conn == nil {
		t.Fatal("managed SSH attach failed")
	}
	if m := browserNext(t, conn); m.Type != "status" || m.Data != "connected" {
		t.Fatalf("managed SSH: %+v", m)
	}
	fx.hooks.set(func(k *terminalHooks) { k.goneServer = true })
	started := time.Now()
	m := browserNext(t, conn)
	elapsed := time.Since(started)
	fx.hooks.set(func(k *terminalHooks) { k.goneServer = false })
	if m.Type != terminalMessageStatus || m.Reason != terminalrelay.EndIdentityRevoked {
		t.Fatalf("a session of a server that is gone: %+v", m)
	}
	if elapsed > 2*terminalTestRecheck+time.Second {
		t.Fatalf("ended after %s, not at the first recheck", elapsed)
	}
}

// F8 of the slice 4 review: with the guard_terminal_relay flag off every
// answer is the one of main before slice 4 (09dbf031f3 resolveAccess and
// createSession): host and application facts both equal its
// terminal_enabled and reason and the switch route does not exist. A stored
// off, which only the flag on can write, is honored all the same.
func TestServerTerminalFlagOffMatchesBase(t *testing.T) {
	fx := newTerminalFixture(t, true)
	fx.connect()
	fx.flag.mu.Lock()
	fx.flag.on = false
	fx.flag.mu.Unlock()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "srv-offline", ConnectionState: "offline", LeaseID: "lease-1"},
		{ID: "srv-stale", ConnectionState: "stale", WorkerID: "worker-local"},
		{ID: "srv-no-guard", ConnectionState: "connected"},
		{ID: "srv-leased", ConnectionState: "connected", LeaseID: "lease-1"},
	} {
		server.TenantID, server.OwnerSubjectID, server.StackID = "tenant-1", "owner-1", "stack-local"
		if _, err := fx.store.UpsertServerRuntime(fx.ctx, server); err != nil {
			t.Fatal(err)
		}
	}
	// The base reasons, as main's resolveAccess derives them.
	for serverID, reason := range map[string]string{
		"srv-local":    "guard_terminal_unavailable",
		"srv-offline":  "server_offline",
		"srv-stale":    "server_stale",
		"srv-no-guard": "managed_access_unavailable",
		// No managed target resolver here.
		"srv-leased": "managed_access_unavailable",
	} {
		access := fx.access(serverID)
		if access.HostTerminal != refusedTerminal(reason) || access.ApplicationTerminal != access.HostTerminal {
			t.Errorf("%s: %+v, want %q in both facts", serverID, access, reason)
		}
		for _, container := range []string{"", "immich-server"} {
			status, body := fx.request(http.MethodPost, "/api/v1/servers/"+serverID+"/terminal-sessions", "owner-1", map[string]any{"container": container}, true)
			if status != http.StatusConflict || !strings.Contains(body, `"reason":"`+reason+`"`) {
				t.Errorf("%s create %q: %d %s", serverID, container, status, body)
			}
		}
	}
	if status, _ := fx.request(http.MethodPut, "/api/v1/servers/srv-local/terminal-access", "owner-1", map[string]any{"enabled": false}, false); status != http.StatusNotFound {
		t.Errorf("switch route with the flag off: %d", status)
	}
	if denied := fx.deniedClasses(); len(denied) != 0 {
		t.Errorf("flag off audited refusals main did not: %v", denied)
	}
	// A stored off, written while the flag was on, still holds: no flag
	// decides whether the stored state is read.
	fx.storeSwitch("srv-leased", terminalAccessOff)
	if access := fx.access("srv-leased"); access.HostTerminal != refusedTerminal(terminalReasonTurnedOff) || access.ApplicationTerminal != access.HostTerminal {
		t.Errorf("stored off with the flag off: %+v", access)
	}
	if status, body := fx.request(http.MethodPost, "/api/v1/servers/srv-leased/terminal-sessions", "owner-1", map[string]any{"container": ""}, true); status != http.StatusConflict || !strings.Contains(body, `"reason":"turned_off"`) {
		t.Errorf("create on a stored off with the flag off: %d %s", status, body)
	}
	// Its owner turns it back on without the flag; nothing else is offered
	// there: turning off and a malformed body answer 404, and the allowlist
	// still holds for turning on.
	put := func(body map[string]any, headers ...string) (int, string) {
		return fx.requestWith(http.MethodPut, "/api/v1/servers/srv-leased/terminal-access", "owner-1", body, headers...)
	}
	for name, body := range map[string]map[string]any{"off": {"enabled": false}, "malformed": {"enabled": "yes"}, "empty": {}} {
		if status, _ := put(body); status != http.StatusNotFound {
			t.Errorf("%s with the flag off: %d", name, status)
		}
	}
	if status, _ := put(map[string]any{"enabled": true}, "X-Test-Agent", "agent-1"); status != http.StatusForbidden {
		t.Errorf("an agent turning on with the flag off: %d", status)
	}
	if server, _ := fx.store.GetServerRuntime(fx.ctx, "tenant-1", "srv-leased"); server == nil || !storedTurnedOff(*server) {
		t.Fatalf("a refused request changed the stored state: %+v", server)
	}
	if status, body := put(map[string]any{"enabled": true}); status != http.StatusOK || !strings.Contains(body, `"reason":"managed_access_unavailable"`) || strings.Contains(body, `"reason":"turned_off"`) {
		t.Errorf("owner turning on with the flag off: %d %s", status, body)
	}
	if access := fx.access("srv-leased"); access.HostTerminal != refusedTerminal("managed_access_unavailable") || access.ApplicationTerminal != access.HostTerminal {
		t.Errorf("after on with the flag off: %+v, want the base fact", access)
	}
	// F5 of the flag-on review: a stored-off Guard server stays refused while
	// the flag is off, before and after its owner turns it back on; only the
	// owner's browser session reaches the switch.
	fx.storeSwitch("srv-local", terminalAccessOff)
	for _, container := range []string{"", "immich-server"} {
		if status, body := fx.request(http.MethodPost, "/api/v1/servers/srv-local/terminal-sessions", "owner-1", map[string]any{"container": container}, true); status != http.StatusConflict || !strings.Contains(body, `"reason":"turned_off"`) {
			t.Errorf("stored-off Guard server %q with the flag off: %d %s", container, status, body)
		}
	}
	putLocal := func(owner string, headers ...string) int {
		status, _ := fx.requestWith(http.MethodPut, "/api/v1/servers/srv-local/terminal-access", owner, map[string]any{"enabled": true}, headers...)
		return status
	}
	if status := putLocal("other-owner"); status != http.StatusNotFound {
		t.Errorf("another owner turning on with the flag off: %d", status)
	}
	if status := putLocal("owner-1", "X-Test-Principal", "demo"); status != http.StatusForbidden {
		t.Errorf("a demo principal turning on with the flag off: %d", status)
	}
	if server, _ := fx.store.GetServerRuntime(fx.ctx, "tenant-1", "srv-local"); server == nil || !storedTurnedOff(*server) {
		t.Fatalf("a refused request changed the stored state: %+v", server)
	}
	if status := putLocal("owner-1"); status != http.StatusOK {
		t.Errorf("owner turning the Guard server on with the flag off: %d", status)
	}
	for _, container := range []string{"", "immich-server"} {
		if status, body := fx.request(http.MethodPost, "/api/v1/servers/srv-local/terminal-sessions", "owner-1", map[string]any{"container": container}, true); status != http.StatusConflict || !strings.Contains(body, `"reason":"guard_terminal_unavailable"`) {
			t.Errorf("Guard server turned on with the flag off %q: %d %s", container, status, body)
		}
	}
	facts := &ServerTerminalFacts{}
	facts.handlers.Store(&serverTerminalHandlers{features: fx.flag})
	ctx := identity.NewContext(fx.ctx, &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"})
	read := (&serviceRuntimeHandlers{terminalFacts: facts, now: fx.now}).serviceTerminalForRequest(ctx)
	server, _ := fx.store.GetServerRuntime(fx.ctx, "tenant-1", "srv-local")
	if fact := read(controlplane.ServiceRuntime{ServerID: "srv-local"}, server); fact != nil {
		t.Errorf("service read carries terminal with the flag off: %+v", fact)
	}
}

// terminalSSH is an in-process SSH server standing in for a managed server:
// it accepts the target's password, grants a PTY and a shell, and counts the
// sessions it was asked for.
type terminalSSH struct {
	server *httptest.Server
	mu     sync.Mutex
	opened int
	// onShell runs once, when a shell or command is requested, before the
	// request is answered.
	onShell func()
}

func (s *terminalSSH) takeOnShell() func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.onShell
	s.onShell = nil
	return run
}

func (s *terminalSSH) sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened
}

type terminalTargets struct{ target jobs.ManagedRuntimeTarget }

func (r terminalTargets) ResolveManagedRuntimeTarget(context.Context, jobs.ManagedRuntimeTargetRequest) (*jobs.ManagedRuntimeTarget, error) {
	target := r.target
	return &target, nil
}

// managedSSH adds the leased server srv-managed behind an in-process SSH
// server and a replica that reaches it over managed SSH.
func (fx *terminalFixture) managedSSH() *terminalSSH {
	fx.t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		fx.t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(private)
	if err != nil {
		fx.t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if string(password) == "terminal-test" {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	config.AddHostKey(hostKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { _ = listener.Close() })
	stub := &terminalSSH{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, channels, requests, err := ssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					if incoming.ChannelType() != "session" {
						_ = incoming.Reject(ssh.UnknownChannelType, "session only")
						continue
					}
					channel, channelRequests, err := incoming.Accept()
					if err != nil {
						continue
					}
					stub.mu.Lock()
					stub.opened++
					stub.mu.Unlock()
					go func() {
						for request := range channelRequests {
							if request.Type == "shell" || request.Type == "exec" {
								if run := stub.takeOnShell(); run != nil {
									run()
								}
							}
							_ = request.Reply(true, nil)
						}
					}()
					go func() { _, _ = io.Copy(io.Discard, channel) }()
				}
			}()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	fx.targets = terminalTargets{target: jobs.ManagedRuntimeTarget{
		Host: "127.0.0.1", SSHPort: port, SSHUser: "kombify", SSHPassword: "terminal-test",
		SSHHostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey.PublicKey()))),
	}}
	if _, err := fx.store.UpsertServerRuntime(fx.ctx, controlplane.ServerRuntime{
		ID: "srv-managed", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-local",
		LeaseID: "lease-1", ConnectionState: "connected",
	}); err != nil {
		fx.t.Fatal(err)
	}
	stub.server, _ = fx.replica(fx.hub)
	return stub
}

// requestCreate creates a session on a replica and returns its ID, or the
// answer when it was refused.
func (fx *terminalFixture) requestCreate(server *httptest.Server, serverID, container string) (int, string) {
	fx.t.Helper()
	status, body := fx.requestTo(server, http.MethodPost, "/api/v1/servers/"+serverID+"/terminal-sessions", "owner-1", map[string]any{"container": container}, true)
	if status != http.StatusCreated {
		return status, body
	}
	var env struct {
		Data createTerminalSessionResponse `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		fx.t.Fatal(err)
	}
	return status, env.Data.SessionID
}

// storeSwitch writes a server's switch to the shared store, as another
// replica's owner switch does.
func (fx *terminalFixture) storeSwitch(serverID, value string) {
	fx.t.Helper()
	current, err := fx.store.GetServerRuntime(fx.ctx, "tenant-1", serverID)
	if err != nil {
		fx.t.Fatal(err)
	}
	if _, err := fx.store.ApplyServerEvent(fx.ctx, controlplane.ServerEvent{
		TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision, Generation: current.Generation,
		Authority: controlplane.ServerEventAuthorityControlPlane, Source: "test", SourceID: "test", ObservedAt: fx.now(),
		Runtime: controlplane.ServerRuntime{Metadata: map[string]any{terminalAccessMetadataKey: value}},
	}); err != nil {
		fx.t.Fatal(err)
	}
}

// The app terminal through the Gateway (platform-zfxjx0.6 blockers (a) to
// (e)): behind the hosted product's real edge identity middleware, the
// create admits only the edge-signed fresh sign-in of the owner as a person,
// the stream only the edge-signed owner from the app's own origin, and
// nothing unsigned ever counts.
const (
	terminalEdgeSecret  = "terminal-edge-secret-0123456789abcdef"
	terminalAppOrigin   = "https://homelab.kombify.io"
	terminalGatewayBase = "wss://api.kombify.io/v1/homelab"
	// edgeSignatureV2 binds no principal type and no step-up facts.
	edgeSignatureV2 = "v2"
)

// edgeCaller is what the Gateway signs for one request.
type edgeCaller struct {
	version, subject, tenant, principal, agent string
	authTime                                   time.Time
}

func personAt(authTime time.Time) edgeCaller {
	return edgeCaller{version: commonedgeauth.EdgeSignatureVersionV9, subject: "owner-1", tenant: "tenant-1", principal: middleware.PrincipalTypeUser, authTime: authTime}
}

// signEdge signs req as the Gateway's Homelab hop does.
func signEdge(t *testing.T, req *http.Request, caller edgeCaller) {
	t.Helper()
	req.Header.Set("X-Kombify-Edge-Auth", "auth0-jwt")
	req.Header.Set("X-Kombify-Edge-Service", "homelab")
	req.Header.Set("X-Kombify-Public-Prefix", "/v1/homelab")
	req.Header.Set("X-Forwarded-Host", "api.kombify.io")
	req.Header.Set(commonedgeauth.HeaderRequestID, "req-terminal")
	req.Header.Set("X-User-ID", caller.subject)
	req.Header.Set(commonedgeauth.HeaderOrgID, caller.tenant)
	if caller.principal != "" {
		req.Header.Set(commonedgeauth.HeaderPrincipalType, caller.principal)
	}
	if caller.agent != "" {
		req.Header.Set(commonedgeauth.HeaderAgentID, caller.agent)
	}
	if !caller.authTime.IsZero() {
		req.Header.Set(middleware.HeaderUserAuthTime, strconv.FormatInt(caller.authTime.Unix(), 10))
	}
	edgeauthtest.Sign(t, req, edgeauthtest.Config{Version: caller.version, Secret: terminalEdgeSecret, KeyID: "primary",
		At: time.Now(), Nonce: "terminal-" + uuid.NewString(), SignedPath: req.URL.RequestURI()})
}

// terminalEdgeFlagsSecret signs the Gateway's request-bound flag decisions.
const terminalEdgeFlagsSecret = "terminal-flags-secret-0123456789abcdef"

// signEdgeDecision adds the Gateway's request-bound v2 flag decision to a
// request signEdge signed.
func signEdgeDecision(t *testing.T, req *http.Request, flags map[string]bool) {
	t.Helper()
	headers, err := commonedgeauth.SignDecisionHeaders(commonedgeauth.DecisionSignInput{
		Secret: terminalEdgeFlagsSecret, KeyID: "primary", Method: req.Method, SignedPath: req.URL.RequestURI(),
		Audience: req.Header.Get("X-Kombify-Edge-Service"), PublicPrefix: req.Header.Get("X-Kombify-Public-Prefix"),
		SubjectID: req.Header.Get("X-User-ID"), TenantID: req.Header.Get(commonedgeauth.HeaderOrgID),
		RequestID: req.Header.Get(commonedgeauth.HeaderRequestID), EdgeKeyID: req.Header.Get(commonedgeauth.HeaderEdgeKeyID),
		EdgeTimestamp: req.Header.Get(commonedgeauth.HeaderEdgeTimestamp), EdgeNonce: req.Header.Get(commonedgeauth.HeaderEdgeNonce),
		EdgeSignature: req.Header.Get(commonedgeauth.HeaderEdgeSignature), Flags: flags,
	})
	if err != nil {
		t.Fatalf("SignDecisionHeaders: %v", err)
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Set(key, value)
		}
	}
}

// edgeReplica serves the terminal routes behind the hosted product's edge
// identity middleware, sharing the fixture's store, hub and flag.
func (fx *terminalFixture) edgeReplica(gatewayBase, appOrigin string) *httptest.Server {
	fx.t.Helper()
	return fx.edgeReplicaWith(middleware.EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret}, fx.flag, gatewayBase, appOrigin, nil)
}

// edgeReplicaWith is edgeReplica with its own edge configuration and flags;
// wrap, when set, wraps the replica's handler (a local identity).
func (fx *terminalFixture) edgeReplicaWith(edge middleware.EdgeIdentityConfig, flags terminalFeatures, gatewayBase, appOrigin string, wrap func(http.Handler) http.Handler) *httptest.Server {
	fx.t.Helper()
	router := httpx.NewRouter()
	router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(edge))
	hooked := hookedStore{MemoryStore: fx.store, hooks: fx.hooks}
	facts := &ServerTerminalFacts{}
	RegisterServerTerminalRoutes(router, ServerTerminalRouteConfig{
		Servers: hooked, Services: hooked, Relay: fx.hub, Activity: fx.store, Now: fx.now,
		Features: flags, Workers: hooked, Identities: fx.identity, BindingSigner: fx.factory,
		Facts: facts, GatewayStreamBase: gatewayBase, AppOrigin: appOrigin,
	})
	fx.edges = append(fx.edges, facts.handlers.Load())
	var handler http.Handler = router.BuildMux()
	if wrap != nil {
		handler = wrap(handler)
	}
	server := httptest.NewServer(handler)
	fx.t.Cleanup(server.Close)
	return server
}

// edgeCreate opens a container terminal through a replica; unsigned when
// caller is nil, with extra raw headers given as name and value pairs.
func (fx *terminalFixture) edgeCreate(server *httptest.Server, caller *edgeCaller, headers ...string) (int, createTerminalSessionResponse) {
	fx.t.Helper()
	return fx.edgeCreateBody(server, caller, `{"container":"immich-server"}`, headers...)
}

// edgeCreateBody is edgeCreate with its own request body.
func (fx *terminalFixture) edgeCreateBody(server *httptest.Server, caller *edgeCaller, body string, headers ...string) (int, createTerminalSessionResponse) {
	fx.t.Helper()
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/v1/servers/srv-local/terminal-sessions", strings.NewReader(body))
	if err != nil {
		fx.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for index := 0; index+1 < len(headers); index += 2 {
		req.Header.Set(headers[index], headers[index+1])
	}
	if caller != nil {
		signEdge(fx.t, req, *caller)
	}
	return fx.send(req)
}

// send sends a create request and reads its answer.
func (fx *terminalFixture) send(req *http.Request) (int, createTerminalSessionResponse) {
	fx.t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer resp.Body.Close()
	var env struct {
		Data createTerminalSessionResponse `json:"data"`
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusCreated && json.Unmarshal(body, &env) != nil {
		fx.t.Fatalf("create response %s", body)
	}
	return resp.StatusCode, env.Data
}

// edgeAttach attaches a stream through a replica, offering the subprotocols.
func (fx *terminalFixture) edgeAttach(server *httptest.Server, sessionID, origin string, caller edgeCaller, protocols ...string) (*websocket.Conn, int) {
	fx.t.Helper()
	target := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/terminal-sessions/" + url.PathEscape(sessionID) + "/stream"
	probe, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		fx.t.Fatal(err)
	}
	signEdge(fx.t, probe, caller)
	probe.Header.Set("Origin", origin)
	conn, resp, err := (&websocket.Dialer{Subprotocols: protocols, HandshakeTimeout: 2 * time.Second}).Dial(target, probe.Header)
	if err != nil {
		if resp == nil {
			fx.t.Fatal(err)
		}
		return nil, resp.StatusCode
	}
	fx.t.Cleanup(func() { _ = conn.Close() })
	return conn, http.StatusSwitchingProtocols
}

func TestServerTerminalThroughGatewayCreate(t *testing.T) {
	fresh := func(fx *terminalFixture) time.Time { return fx.now().Add(-30 * time.Second) }
	refused := map[string]func(*terminalFixture) edgeCaller{
		// C2: a v2 envelope binds no sign-in time or principal.
		"v2 envelope": func(*terminalFixture) edgeCaller {
			c := personAt(time.Time{})
			c.version, c.principal = edgeSignatureV2, ""
			return c
		},
		// C3 to C5: the signed sign-in time absent, stale or in the future.
		"sign-in time absent": func(*terminalFixture) edgeCaller { return personAt(time.Time{}) },
		"sign-in time stale": func(fx *terminalFixture) edgeCaller {
			return personAt(fx.now().Add(-walletReauthWindow - time.Second))
		},
		"sign-in time ahead": func(fx *terminalFixture) edgeCaller {
			return personAt(fx.now().Add(sessionReauthSkew + time.Minute))
		},
		// C7, C8: an agent or an agent acting for the person, with a fresh sign-in time.
		"agent principal": func(fx *terminalFixture) edgeCaller {
			c := personAt(fresh(fx))
			c.principal, c.agent = middleware.PrincipalTypeAgent, "companion-1"
			return c
		},
		"delegated user": func(fx *terminalFixture) edgeCaller {
			c := personAt(fresh(fx))
			c.principal, c.agent = middleware.PrincipalTypeDelegatedUser, "companion-1"
			return c
		},
		// C10: raw sign-in time and principal under an envelope that binds neither.
		"unsigned step-up headers": func(fx *terminalFixture) edgeCaller {
			c := personAt(fresh(fx))
			c.version = edgeSignatureV2
			return c
		},
	}
	for name, caller := range refused {
		t.Run(name, func(t *testing.T) {
			fx := newTerminalFixture(t, true)
			fx.connect()
			edge := fx.edgeReplica(terminalGatewayBase, terminalAppOrigin)
			c := caller(fx)
			if status, _ := fx.edgeCreate(edge, &c); status != http.StatusForbidden {
				t.Fatalf("create: %d, want 403", status)
			}
			if n := fx.sessionCount(); n != 0 {
				t.Fatalf("%d sessions created", n)
			}
		})
	}
	t.Run("C6 another tenant", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		c := personAt(fresh(fx))
		c.tenant = "tenant-2"
		if status, _ := fx.edgeCreate(fx.edgeReplica(terminalGatewayBase, terminalAppOrigin), &c); status != http.StatusNotFound && status != http.StatusForbidden {
			t.Fatalf("create in another tenant: %d", status)
		}
	})
	t.Run("C9 demo principal", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		c := personAt(fresh(fx))
		c.principal = "demo"
		if status, _ := fx.edgeCreate(fx.edgeReplica(terminalGatewayBase, terminalAppOrigin), &c); status != http.StatusForbidden {
			t.Fatalf("demo create: %d", status)
		}
	})
	t.Run("C11 unsigned identity", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		status, _ := fx.edgeCreate(fx.edgeReplica(terminalGatewayBase, terminalAppOrigin), nil,
			"X-User-ID", "owner-1", "X-Org-ID", "tenant-1", "X-Kombify-Principal-Type", "user",
			"X-User-Auth-Time", strconv.FormatInt(fresh(fx).Unix(), 10))
		if status != http.StatusUnauthorized {
			t.Fatalf("unsigned create: %d, want 401", status)
		}
	})
	t.Run("C1 fresh sign-in answers the Gateway stream", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		c := personAt(fresh(fx))
		status, session := fx.edgeCreate(fx.edgeReplica(terminalGatewayBase, terminalAppOrigin), &c)
		if status != http.StatusCreated {
			t.Fatalf("create: %d", status)
		}
		if want := terminalGatewayBase + "/terminal-sessions/" + session.SessionID + "/stream"; session.StreamURL != want {
			t.Fatalf("stream URL %q, want %q", session.StreamURL, want)
		}
	})
	t.Run("C15 no Gateway base keeps the own origin", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		c := personAt(fresh(fx))
		status, session := fx.edgeCreate(fx.edgeReplica("", terminalAppOrigin), &c)
		if status != http.StatusCreated || !strings.HasPrefix(session.StreamURL, "ws://api.kombify.io/api/v1/terminal-sessions/") {
			t.Fatalf("create: %d %q", status, session.StreamURL)
		}
	})
	t.Run("C12 same-origin session keeps the own origin", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		status, body := fx.request(http.MethodPost, "/api/v1/servers/srv-local/terminal-sessions", "owner-1", map[string]any{"container": "immich-server"}, true)
		host := strings.TrimPrefix(fx.server.URL, "http://")
		if status != http.StatusCreated || !strings.Contains(body, `"stream_url":"ws://`+host+`/api/v1/terminal-sessions/`) {
			t.Fatalf("create: %d %s", status, body)
		}
	})
}

func TestServerTerminalThroughGatewayStream(t *testing.T) {
	setup := func(t *testing.T, appOrigin string) (*terminalFixture, *httptest.Server, string) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		edge := fx.edgeReplica(terminalGatewayBase, appOrigin)
		c := personAt(fx.now().Add(-30 * time.Second))
		status, session := fx.edgeCreate(edge, &c)
		if status != http.StatusCreated {
			t.Fatalf("create: %d", status)
		}
		return fx, edge, session.SessionID
	}
	t.Run("S1 the owner's browser from the app origin", func(t *testing.T) {
		fx, edge, id := setup(t, terminalAppOrigin)
		conn, status := fx.edgeAttach(edge, id, terminalAppOrigin, personAt(time.Time{}), terminalSubprotocol)
		if status != http.StatusSwitchingProtocols {
			t.Fatalf("attach: %d", status)
		}
		if conn.Subprotocol() != terminalSubprotocol {
			t.Fatalf("subprotocol %q", conn.Subprotocol())
		}
		fx.guardNext(terminalrelay.FrameOpen)
	})
	callers := map[string]struct {
		mutate func(*edgeCaller)
		status int
	}{
		"S2 v2 envelope":      {func(c *edgeCaller) { c.version = edgeSignatureV2 }, http.StatusForbidden},
		"S3 agent":            {func(c *edgeCaller) { c.principal, c.agent = middleware.PrincipalTypeAgent, "companion-1" }, http.StatusForbidden},
		"S4 delegated user":   {func(c *edgeCaller) { c.principal, c.agent = middleware.PrincipalTypeDelegatedUser, "companion-1" }, http.StatusForbidden},
		"S5 another tenant":   {func(c *edgeCaller) { c.tenant = "tenant-2" }, http.StatusForbidden},
		"S6 another subject":  {func(c *edgeCaller) { c.subject = "owner-2" }, http.StatusNotFound},
		"S7 a foreign origin": {func(*edgeCaller) {}, http.StatusForbidden},
	}
	for name, tc := range callers {
		t.Run(name, func(t *testing.T) {
			fx, edge, id := setup(t, terminalAppOrigin)
			caller := personAt(time.Time{})
			tc.mutate(&caller)
			origin := terminalAppOrigin
			if strings.HasPrefix(name, "S7") {
				origin = "https://evil.example"
			}
			if _, status := fx.edgeAttach(edge, id, origin, caller, terminalSubprotocol); status != tc.status {
				t.Fatalf("attach: %d, want %d", status, tc.status)
			}
			fx.guardNothing()
			if strings.HasPrefix(name, "S7") {
				return // the refused upgrade ended the session
			}
			// Refused before it was taken: the owner's browser still attaches.
			if _, status := fx.edgeAttach(edge, id, terminalAppOrigin, personAt(time.Time{}), terminalSubprotocol); status != http.StatusSwitchingProtocols {
				t.Fatalf("owner attach after a refusal: %d", status)
			}
		})
	}
	t.Run("S9 no app origin configured", func(t *testing.T) {
		fx, edge, id := setup(t, "")
		if _, status := fx.edgeAttach(edge, id, terminalAppOrigin, personAt(time.Time{}), terminalSubprotocol); status != http.StatusForbidden {
			t.Fatalf("attach: %d", status)
		}
	})
	t.Run("S8 the app origin without a verified edge hop", func(t *testing.T) {
		h := &serverTerminalHandlers{appOrigin: terminalAppOrigin}
		req := httptest.NewRequest(http.MethodGet, "http://homelab.internal/api/v1/terminal-sessions/x/stream", nil)
		req.Header.Set("Origin", terminalAppOrigin)
		req.Header.Set("X-Forwarded-Host", "api.kombify.io")
		if h.originAllowed(req) {
			t.Fatal("a raw Origin and X-Forwarded-Host pair admitted the app origin")
		}
	})
	t.Run("S12 S13 S14 on the Homelab itself", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		status, id := fx.create("owner-1", "immich-server", true)
		if status != http.StatusCreated {
			t.Fatalf("create: %d", status)
		}
		target := "ws" + strings.TrimPrefix(fx.server.URL, "http") + "/api/v1/terminal-sessions/" + url.PathEscape(id) + "/stream"
		// S14: a bearer token is never a browser's.
		if _, resp, err := websocket.DefaultDialer.Dial(target, http.Header{"Origin": {fx.server.URL}, "X-Test-Owner": {"owner-1"}, "Authorization": {"Bearer token"}}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("bearer attach: %v %v", err, resp)
		}
		// S13: a bearer subprotocol reaching the Homelab is never echoed.
		conn, _, err := (&websocket.Dialer{Subprotocols: []string{"bearer.x", terminalSubprotocol}}).Dial(target, http.Header{"Origin": {fx.server.URL}, "X-Test-Owner": {"owner-1"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if conn.Subprotocol() != terminalSubprotocol {
			t.Fatalf("subprotocol %q", conn.Subprotocol())
		}
	})
}

// TestServerTerminalThroughGatewayIgnoresReauthProofs: a request through the
// Gateway is decided by its signed sign-in time alone (S1 of the review). An
// HMAC re-authentication assertion the hop carries along never admits a
// caller the sign-in time refuses.
func TestServerTerminalThroughGatewayIgnoresReauthProofs(t *testing.T) {
	reauthSecret := "terminal-reauth-" + uuid.NewString()
	t.Setenv("HOMELAB_REAUTH_SECRET", reauthSecret)
	proofBody := func(fx *terminalFixture, purpose string) string {
		timestamp := strconv.FormatInt(fx.now().Unix(), 10)
		signature := "sha256=" + hex.EncodeToString(signWalletAssertion(purpose, "owner-1", "srv-local", timestamp, reauthSecret))
		return `{"container":"immich-server","reauth_timestamp":"` + timestamp + `","reauth_signature":"` + signature + `"}`
	}
	fresh := func(fx *terminalFixture) time.Time { return fx.now().Add(-30 * time.Second) }
	callers := map[string]func(*terminalFixture) edgeCaller{
		"agent principal": func(fx *terminalFixture) edgeCaller {
			c := personAt(fresh(fx))
			c.principal, c.agent = middleware.PrincipalTypeAgent, "companion-1"
			return c
		},
		"delegated user": func(fx *terminalFixture) edgeCaller {
			c := personAt(fresh(fx))
			c.principal, c.agent = middleware.PrincipalTypeDelegatedUser, "companion-1"
			return c
		},
		"v2 envelope": func(fx *terminalFixture) edgeCaller {
			c := personAt(fresh(fx))
			c.version = edgeSignatureV2
			return c
		},
		"sign-in time stale": func(fx *terminalFixture) edgeCaller {
			return personAt(fx.now().Add(-walletReauthWindow - time.Second))
		},
	}
	for _, purpose := range []string{terminalReauthPurpose, walletPlatformReauthAssertionPurpose} {
		for name, caller := range callers {
			t.Run(purpose+"/"+name, func(t *testing.T) {
				fx := newTerminalFixture(t, true)
				fx.connect()
				// The assertion itself is valid: on the Homelab it admits the owner.
				var body map[string]any
				_ = json.Unmarshal([]byte(proofBody(fx, purpose)), &body)
				if status, out := fx.requestWith(http.MethodPost, "/api/v1/servers/srv-local/terminal-sessions", "owner-1", body); status != http.StatusCreated {
					t.Fatalf("control create with the assertion: %d %s", status, out)
				}
				before := fx.sessionCount()
				c := caller(fx)
				if status, _ := fx.edgeCreateBody(fx.edgeReplica(terminalGatewayBase, terminalAppOrigin), &c, proofBody(fx, purpose)); status != http.StatusForbidden {
					t.Fatalf("create through the Gateway with an assertion: %d, want 403", status)
				}
				if n := fx.sessionCount(); n != before {
					t.Fatalf("%d sessions after the refusal, want %d", n, before)
				}
			})
		}
	}
}

// TestServerTerminalThroughGatewayEdgeRefusals: a replayed envelope, the
// self-hosted edition (C14) and a signed flag decision that answers off
// (S3 of the review), each through the real edge identity middleware.
func TestServerTerminalThroughGatewayEdgeRefusals(t *testing.T) {
	fresh := func(fx *terminalFixture) edgeCaller { return personAt(fx.now().Add(-30 * time.Second)) }
	t.Run("replayed envelope", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		edge := fx.edgeReplica(terminalGatewayBase, terminalAppOrigin)
		first, err := http.NewRequest(http.MethodPost, edge.URL+"/api/v1/servers/srv-local/terminal-sessions", strings.NewReader(`{"container":"immich-server"}`))
		if err != nil {
			t.Fatal(err)
		}
		first.Header.Set("Content-Type", "application/json")
		signEdge(t, first, fresh(fx))
		replay := first.Clone(context.Background())
		replay.Body = io.NopCloser(strings.NewReader(`{"container":"immich-server"}`))
		if status, _ := fx.send(first); status != http.StatusCreated {
			t.Fatalf("first create: %d", status)
		}
		if status, _ := fx.send(replay); status != http.StatusUnauthorized {
			t.Fatalf("replayed create: %d, want 401", status)
		}
		if n := fx.sessionCount(); n != 1 {
			t.Fatalf("%d sessions, want 1", n)
		}
	})
	t.Run("C14 self-hosted", func(t *testing.T) {
		fx := newTerminalFixture(t, true)
		fx.connect()
		// The owner's local session; the Gateway base is set on purpose: the
		// edition, not the configuration, keeps the edge path off.
		local := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				claims := &authsession.Claims{Subject: "owner-1", TenantID: "tenant-1"}
				if r.Header.Get("X-Test-Reauth") == "1" {
					claims = &authsession.Claims{Subject: "owner-1", ReauthPurpose: terminalReauthPurpose,
						ReauthResource: "srv-local", AuthenticatedAt: fx.now().Add(-10 * time.Second).Unix()}
				}
				ctx := identity.NewContext(r.Context(), &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"})
				r.Header.Set("X-Tenant-ID", "tenant-1")
				next.ServeHTTP(w, r.WithContext(authsession.WithClaims(ctx, claims)))
			})
		}
		selfHosted := fx.edgeReplicaWith(middleware.EdgeIdentityConfig{Mode: config.ModeSelfHosted, EdgeAuthSecret: terminalEdgeSecret},
			fx.flag, terminalGatewayBase, terminalAppOrigin, local)
		c := fresh(fx)
		if status, _ := fx.edgeCreate(selfHosted, &c); status != http.StatusForbidden {
			t.Fatalf("signed sign-in time on a self-hosted Homelab: %d, want 403 step-up", status)
		}
		if n := fx.sessionCount(); n != 0 {
			t.Fatalf("%d sessions created", n)
		}
		status, session := fx.edgeCreate(selfHosted, nil, "X-Test-Reauth", "1")
		host := strings.TrimPrefix(selfHosted.URL, "http://")
		if status != http.StatusCreated || !strings.HasPrefix(session.StreamURL, "ws://"+host+"/api/v1/terminal-sessions/") {
			t.Fatalf("session re-authentication: %d %q", status, session.StreamURL)
		}
	})
	for name, flags := range map[string]map[string]bool{
		"signed flag off":    {"guard.terminal.relay": false},
		"signed flag absent": {"homelab.managed.runtime": true},
		"signed flag on":     {"guard.terminal.relay": true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newTerminalFixture(t, true)
			fx.connect()
			service, err := features.NewService(nil, features.ServiceConfig{Edition: config.EditionSaaSStandalone})
			if err != nil {
				t.Fatal(err)
			}
			edge := fx.edgeReplicaWith(middleware.EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret,
				EdgeFlagsSecret: terminalEdgeFlagsSecret, EdgeFlagsKeyID: "primary"}, service, terminalGatewayBase, terminalAppOrigin, nil)
			req, err := http.NewRequest(http.MethodPost, edge.URL+"/api/v1/servers/srv-local/terminal-sessions", strings.NewReader(`{"container":"immich-server"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			signEdge(t, req, fresh(fx))
			signEdgeDecision(t, req, flags)
			want := http.StatusConflict
			if flags["guard.terminal.relay"] {
				want = http.StatusCreated
			}
			if status, _ := fx.send(req); status != want {
				t.Fatalf("create: %d, want %d", status, want)
			}
		})
	}
}

// TestServerTerminalStreamOriginAndTenant: through the Gateway only the
// canonical app origin (S4 of the review); on the Homelab a caller that
// names another tenant is refused (S5).
func TestServerTerminalStreamOriginAndTenant(t *testing.T) {
	// The Origin check behind the real edge identity middleware.
	h := &serverTerminalHandlers{appOrigin: terminalAppOrigin}
	router := httpx.NewRouter()
	router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(middleware.EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret}))
	router.GET("/api/v1/terminal-sessions/{sessionId}/stream", func(e *httpx.Event) error {
		if !middleware.IsEdgeAuthenticated(e.Request.Context()) || !h.originAllowed(e.Request) {
			e.Response.WriteHeader(http.StatusForbidden)
			return nil
		}
		e.Response.WriteHeader(http.StatusNoContent)
		return nil
	})
	probe := httptest.NewServer(router.BuildMux())
	t.Cleanup(probe.Close)
	originAdmitted := func(origin string) bool {
		req, err := http.NewRequest(http.MethodGet, probe.URL+"/api/v1/terminal-sessions/x/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		signEdge(t, req, personAt(time.Now()))
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusNoContent
	}
	if !originAdmitted(terminalAppOrigin) {
		t.Fatal("the canonical app origin was refused")
	}
	for _, origin := range []string{
		terminalAppOrigin + "?x=1", terminalAppOrigin + "#y", terminalAppOrigin + "/",
		terminalAppOrigin + "/path", "https://user@homelab.kombify.io", "https://homelab.kombify.io:8443",
	} {
		if originAdmitted(origin) {
			t.Errorf("origin %q admitted", origin)
		}
	}

	fx := newTerminalFixture(t, true)
	fx.connect()
	status, id := fx.create("owner-1", "immich-server", true)
	if status != http.StatusCreated {
		t.Fatalf("create: %d", status)
	}
	target := "ws" + strings.TrimPrefix(fx.server.URL, "http") + "/api/v1/terminal-sessions/" + url.PathEscape(id) + "/stream"
	if _, resp, err := websocket.DefaultDialer.Dial(target, http.Header{"Origin": {fx.server.URL}, "X-Test-Owner": {"owner-1"}, "X-Test-Org": {"tenant-2"}}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("attach from another tenant: %v %v", err, resp)
	}
	fx.guardNothing()
	if _, status := fx.attach("owner-1", id); status != http.StatusSwitchingProtocols {
		t.Fatalf("owner attach after the refusal: %d", status)
	}
}

// agentActionStore can hide the server list, so the switch cannot be read.
type agentActionStore struct {
	*controlplane.MemoryStore
	failList bool
}

func (s *agentActionStore) ListServerRuntimesByTenant(ctx context.Context, tenantID, stackID string) ([]controlplane.ServerRuntime, error) {
	if s.failList {
		return nil, errors.New("database is away")
	}
	return s.MemoryStore.ListServerRuntimesByTenant(ctx, tenantID, stackID)
}

type agentActionCards map[string]string

func (c agentActionCards) Get(_ context.Context, _, _, cardID string) (*actions.GovernedCard, error) {
	serverID, ok := c[cardID]
	if !ok {
		return nil, actions.ErrCardNotFound
	}
	return &actions.GovernedCard{ID: cardID, ServerID: serverID}, nil
}

// agentActionFixture is a tenant with two servers of two homes behind the
// hosted edge identity and the gate. Every contract operation that is not the
// switch answers from a probe that counts what got through to a handler.
type agentActionFixture struct {
	t       *testing.T
	store   *agentActionStore
	gate    *AgentActionGate
	handler http.Handler
	mcp     httpx.HandlerFunc
	reached int
	body    string
}

func newAgentActionFixture(t *testing.T) *agentActionFixture {
	t.Helper()
	fx := &agentActionFixture{t: t, store: &agentActionStore{MemoryStore: controlplane.NewMemoryStore()}}
	for _, n := range []string{"1", "2"} {
		if _, err := fx.store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{ID: "server-" + n, TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			StackID: "stack-" + n, WorkerID: "worker-" + n, LeaseID: "lease-" + n, LifecycleState: "active", ConnectionState: "connected",
			Metadata: map[string]any{"private_ip": "192.168.7.1" + n, "public_ip": "2001:db8::1" + n}}); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.store.UpsertServiceRuntime(t.Context(), controlplane.ServiceRuntime{ID: "service-" + n, TenantID: "tenant-1", StackID: "stack-" + n,
			ServerID: "server-" + n, ServiceKey: "immich", Name: "immich"}); err != nil {
			t.Fatal(err)
		}
	}
	for id, serverID := range map[string]string{"service-unplaced": "", "service-stale": "server-gone"} {
		if _, err := fx.store.UpsertServiceRuntime(t.Context(), controlplane.ServiceRuntime{ID: id, TenantID: "tenant-1", StackID: "stack-2",
			ServerID: serverID, ServiceKey: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	gate, err := NewAgentActionGate(fx.store, fx.store, agentActionCards{"card-1": "server-1", "card-2": "server-2", "card-lost": "server-gone"})
	if err != nil {
		t.Fatal(err)
	}
	fx.gate = gate
	router := httpx.NewRouter()
	router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(middleware.EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret}))
	router.BindFunc(gate.Middleware)
	switches := serverRuntimeHandlers{store: fx.store, now: time.Now}
	router.GET("/api/v1/servers/{serverId}/agent-actions", switches.agentActionsRead)
	router.PUT("/api/v1/servers/{serverId}/agent-actions", switches.agentActionsSet)
	probe := func(e *httpx.Event) error {
		fx.reached++
		raw, _ := io.ReadAll(e.Request.Body)
		fx.body = string(raw)
		return httpx.Success(e, http.StatusOK, map[string]any{"ok": true})
	}
	contract, err := inventoryMCPSurface()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range contract.Operations {
		if !strings.HasSuffix(op.Path, "/agent-actions") {
			router.Route(op.Method, op.Path, probe)
		}
	}
	router.POST("/v1/ril/action-cards/{cardId}/approve", probe)
	fx.handler = router.BuildMux()
	fx.mcp = newInventoryMCPHandler(inventoryHandlers{
		app:     &inventoryApplication{read: fx.store, policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true}), now: time.Now},
		version: "test", agentActions: gate, maintenanceAction: probe, maintenanceImpact: probe,
	}, router.LeafHandler)
	return fx
}

func (fx *agentActionFixture) rest(caller *edgeCaller, method, path, body string) (int, string) {
	fx.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if caller != nil {
		signEdge(fx.t, req, *caller)
	} else {
		ctx := identity.NewContext(req.Context(), &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"})
		req = req.WithContext(authsession.WithClaims(ctx, &authsession.Claims{Subject: "owner-1", TenantID: "tenant-1"}))
	}
	recorder := httptest.NewRecorder()
	fx.handler.ServeHTTP(recorder, req)
	return recorder.Code, recorder.Body.String()
}

func (fx *agentActionFixture) tool(name string, arguments map[string]any) string {
	fx.t.Helper()
	event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "owner-1", "tenant-1", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
	setMCPTestHeaders(event.Request)
	event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(event.Request.Context(),
		InventoryEntitlementRead, InventoryEntitlementWrite, InventoryEntitlementOperate))
	if err := fx.mcp(event); err != nil {
		fx.t.Fatal(err)
	}
	return recorder.Body.String()
}

func (fx *agentActionFixture) set(server, value string) {
	fx.t.Helper()
	if _, err := persistServerMetadata(fx.t.Context(), fx.store, time.Now, controlplane.ServerRuntime{TenantID: "tenant-1", ID: server}, map[string]any{agentActionsMetadataKey: value}); err != nil {
		fx.t.Fatal(err)
	}
}

func agentCallers() map[string]edgeCaller {
	base := personAt(time.Now())
	agent, delegated, machine, unsigned := base, base, base, base
	agent.principal, agent.agent = middleware.PrincipalTypeAgent, "agent-x"
	delegated.principal, delegated.agent = middleware.PrincipalTypeDelegatedUser, "agent-x"
	machine.principal = "machine"
	unsigned.version, unsigned.principal, unsigned.authTime = edgeSignatureV2, "", time.Time{}
	userWithAgent := base
	userWithAgent.agent = "agent-x"
	return map[string]edgeCaller{"agent": agent, "delegated user": delegated, "machine": machine, "no signed principal": unsigned, "user carrying an agent": userWithAgent}
}

// Only the person sets the switch. An agent cannot turn itself back on over
// REST, and the MCP catalogue has no tool that could.
func TestAgentActionsSwitchIsTheOwnersOwn(t *testing.T) {
	fx := newAgentActionFixture(t)
	const path = "/api/v1/servers/server-1/agent-actions"
	person := personAt(time.Now())
	if code, body := fx.rest(&person, http.MethodGet, path, ""); code != http.StatusOK || !strings.Contains(body, `"enabled":true`) {
		t.Fatalf("an untouched server: %d %s", code, body)
	}
	for name, caller := range agentCallers() {
		for _, value := range []string{`{"enabled":true}`, `{"enabled":false}`} {
			if code, body := fx.rest(&caller, http.MethodPut, path, value); code != http.StatusForbidden || !strings.Contains(body, `"reason_code":"owner_session_required"`) {
				t.Errorf("%s sets %s while on: %d %s", name, value, code, body)
			}
		}
	}
	if code, body := fx.rest(&person, http.MethodPut, path, `{"enabled":false}`); code != http.StatusOK || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("the person turns agents off: %d %s", code, body)
	}
	for name, caller := range agentCallers() {
		if code, body := fx.rest(&caller, http.MethodPut, path, `{"enabled":true}`); code != http.StatusForbidden {
			t.Errorf("%s turned itself back on: %d %s", name, code, body)
		}
		if code, body := fx.rest(&caller, http.MethodGet, path, ""); code != http.StatusOK || !strings.Contains(body, `"enabled":false`) {
			t.Errorf("%s reads the switch: %d %s", name, code, body)
		}
	}
	for _, op := range fx.gate.operations {
		if op.OperationID == "setServerAgentActions" && op.MCP != nil {
			t.Error("the switch is an MCP tool")
		}
	}
	if body := fx.tool("set_server_agent_actions", map[string]any{"server_id": "server-1", "enabled": true}); strings.Contains(body, `"enabled":true`) {
		t.Errorf("a tool call set the switch: %s", body)
	}
	server, err := fx.store.GetServerRuntime(t.Context(), "tenant-1", "server-1")
	if err != nil || server.Metadata[agentActionsMetadataKey] != agentActionsOff {
		t.Fatalf("the switch moved: %v %v", server, err)
	}
	if code, body := fx.rest(&person, http.MethodPut, path, `{}`); code != http.StatusBadRequest {
		t.Errorf("no value: %d %s", code, body)
	}
	other := person
	other.subject = "owner-2"
	if code, _ := fx.rest(&other, http.MethodPut, path, `{"enabled":true}`); code != http.StatusNotFound {
		t.Errorf("another person: %d", code)
	}

	// On the Homelab itself: the browser session sets it, a bearer token,
	// which an agent may hold, only turns it off.
	for name, tc := range map[string]struct {
		bearer, enabled bool
		want            int
	}{"session on": {false, true, http.StatusOK}, "bearer off": {true, false, http.StatusOK}, "bearer on": {true, true, http.StatusForbidden}} {
		event, recorder := registryRouteStoreTestEvent(http.MethodPut, path, "owner-1", "tenant-1", map[string]any{"enabled": tc.enabled})
		event.Request.Header.Set("Content-Type", "application/json")
		event.Request.SetPathValue("serverId", "server-1")
		event.Request = event.Request.WithContext(authsession.WithClaims(event.Request.Context(), &authsession.Claims{Subject: "owner-1", TenantID: "tenant-1"}))
		if tc.bearer {
			event.Request.Header.Set("Authorization", "Bearer test-token")
		}
		_ = (serverRuntimeHandlers{store: fx.store, now: time.Now}).agentActionsSet(event)
		if recorder.Code != tc.want {
			t.Errorf("%s: %d %s", name, recorder.Code, recorder.Body.String())
		}
	}
}

// With the switch off, an agent's change is refused before its handler runs,
// over MCP and REST alike; reads, the person and other servers go on.
func TestAgentActionsOffRefusesAgentChangesOnly(t *testing.T) {
	fx := newAgentActionFixture(t)
	person, agent := personAt(time.Now()), agentCallers()["agent"]
	const action, unit = "/api/v1/servers/server-1/host/systemd-actions", `{"action":"restart","unit":"nginx.service"}`
	arguments := func(server string) map[string]any {
		return map[string]any{"server_id": server, "action": "restart", "unit": "nginx.service"}
	}
	through := func(name string, call func() string, want bool) {
		t.Helper()
		before := fx.reached
		body := call()
		if got := fx.reached > before; got != want {
			t.Errorf("%s: reached the handler %v, want %v: %s", name, got, want, body)
		}
		if !want && !strings.Contains(body, `"reason_code":"agent_actions_disabled"`) {
			t.Errorf("%s: refusal without its reason: %s", name, body)
		}
	}
	rest := func(caller *edgeCaller, method, path, body string) func() string {
		return func() string { _, answer := fx.rest(caller, method, path, body); return answer }
	}
	tool := func(name string, arguments map[string]any) func() string {
		return func() string { return fx.tool(name, arguments) }
	}

	through("default, MCP", tool("run_server_systemd_action", arguments("server-1")), true)
	through("default, REST", rest(&agent, http.MethodPost, action, unit), true)

	fx.set("server-1", agentActionsOff)
	through("off, MCP", tool("run_server_systemd_action", arguments("server-1")), false)
	through("off, REST", rest(&agent, http.MethodPost, action, unit), false)
	undo := map[string]any{"server_id": "server-1", "card_id": "card-1"}
	through("off, undo, MCP", tool("undo_server_host_action", undo), false)
	through("off, undo, REST", rest(&agent, http.MethodPost, "/api/v1/servers/server-1/host/action-undos", `{"card_id":"card-1"}`), false)
	through("off, undo of its card through another server", rest(&agent, http.MethodPost, "/api/v1/servers/server-2/host/action-undos", `{"card_id":"card-1"}`), false)
	through("off, undo by the person", rest(&person, http.MethodPost, "/api/v1/servers/server-1/host/action-undos", `{"card_id":"card-1"}`), true)
	through("off, undo elsewhere", tool("undo_server_host_action", map[string]any{"server_id": "server-2", "card_id": "card-2"}), true)
	through("off, other server", tool("run_server_systemd_action", arguments("server-2")), true)
	through("off, MCP read", tool("list_server_processes", map[string]any{"server_id": "server-1"}), true)
	through("off, REST read", rest(&agent, http.MethodGet, "/api/v1/servers/server-1/host/processes", ""), true)
	through("off, the person through the Gateway", rest(&person, http.MethodPost, action, unit), true)
	if fx.body != unit {
		t.Errorf("the handler read %q", fx.body)
	}
	// Making a restore point is a change an agent starts on the server; reading
	// the newest one is not.
	const restorePoint = "/api/v1/servers/server-1/restore-point"
	through("off, restore point, MCP", tool("create_server_restore_point", map[string]any{"server_id": "server-1"}), false)
	through("off, restore point, REST", rest(&agent, http.MethodPost, restorePoint, ""), false)
	through("off, restore point elsewhere", tool("create_server_restore_point", map[string]any{"server_id": "server-2"}), true)
	through("off, restore point by the person", rest(&person, http.MethodPost, restorePoint, ""), true)
	through("off, restore point read, MCP", tool("get_server_restore_point", map[string]any{"server_id": "server-1"}), true)
	through("off, restore point read, REST", rest(&agent, http.MethodGet, restorePoint, ""), true)
	// So is a restore drill, although it leaves live data alone.
	const restoreDrill = "/api/v1/servers/server-1/restore-drill"
	through("off, restore drill, MCP", tool("run_server_restore_drill", map[string]any{"server_id": "server-1"}), false)
	through("off, restore drill, REST", rest(&agent, http.MethodPost, restoreDrill, ""), false)
	through("off, restore drill elsewhere", tool("run_server_restore_drill", map[string]any{"server_id": "server-2"}), true)
	through("off, restore drill by the person", rest(&person, http.MethodPost, restoreDrill, ""), true)
	through("off, restore drill read, MCP", tool("get_server_restore_drill", map[string]any{"server_id": "server-1"}), true)
	through("off, deploy of its home", tool("deploy_stack", map[string]any{"stack_id": "stack-1"}), false)
	through("off, service", rest(&agent, http.MethodPost, "/api/v1/registry/services/service-1/actions", `{"action":"restart"}`), false)
	through("off, service elsewhere", rest(&agent, http.MethodPost, "/api/v1/registry/services/service-2/actions", `{"action":"restart"}`), true)
	through("off, unknown service", rest(&agent, http.MethodPost, "/api/v1/registry/services/service-9/actions", `{"action":"restart"}`), false)
	through("off, lease", rest(&agent, http.MethodPost, "/api/v1/monthly-runtimes/lease-1/stop", ""), false)
	through("off, Guard", rest(&agent, http.MethodPut, "/api/v1/workers/worker-1/security-update-policy", `{"tier":"none"}`), false)
	through("off, card", rest(&agent, http.MethodPost, "/v1/ril/action-cards/card-1/execute", `{}`), false)
	through("off, card approval", rest(&agent, http.MethodPost, "/v1/ril/action-cards/card-1/approve", `{}`), false)
	through("off, card that does not exist", rest(&agent, http.MethodPost, "/v1/ril/action-cards/card-9/execute", `{}`), true)
	through("off, card of an unknown server", rest(&agent, http.MethodPost, "/v1/ril/action-cards/card-lost/execute", `{}`), false)
	through("off, card elsewhere", rest(&agent, http.MethodPost, "/v1/ril/action-cards/card-2/execute", `{}`), true)
	through("off, new card", rest(&agent, http.MethodPost, "/v1/ril/action-cards", `{"server_id":"server-1"}`), false)
	through("off, move onto it", rest(&agent, http.MethodPost, "/api/v1/stacks/stack-2/relocations", `{"source_agent_id":"worker-2","destination_stack_id":"stack-1","destination_agent_id":"worker-1"}`), false)
	through("off, all servers", rest(&agent, http.MethodPut, "/api/v1/security-update-policy", `{"tier":"none"}`), false)
	through("off, setup over SSH", rest(&agent, http.MethodPost, "/api/v1/wizard/runs", `{"remote":{"host":"192.168.7.11"}}`), false)
	through("off, spec naming it", rest(&agent, http.MethodPost, "/api/v1/stacks", `{"user_config_raw":"nodes:\n  - id: server-1\n"}`), false)
	through("off, new home", rest(&agent, http.MethodPost, "/api/v1/stacks", `{"name":"another"}`), true)
	through("off, second JSON value", rest(&agent, http.MethodPost, "/api/v1/stacks", `{"name":"another"} {"lease":"lease-1"}`), false)
	through("off, spec naming its IPv6 address", rest(&agent, http.MethodPost, "/api/v1/stacks", `{"user_config_raw":"nodes:\n  - ssh://root@[2001:DB8:0:0::11]:22\n"}`), false)
	through("off, spec naming another IPv6 address", rest(&agent, http.MethodPost, "/api/v1/stacks", `{"user_config_raw":"nodes:\n  - 2001:db8::12/64\n"}`), true)

	// A reference the gate cannot tie to a server that is on is refused.
	through("off, unknown Guard", rest(&agent, http.MethodPost, "/api/v1/agents/worker-9/command", `{"type":"x","command":"y"}`), false)
	through("off, known Guard elsewhere", rest(&agent, http.MethodPost, "/api/v1/agents/worker-2/command", `{"type":"x","command":"y"}`), true)
	through("off, home without a server", rest(&agent, http.MethodPost, "/api/v1/stacks/stack-unlinked/deploy", ""), false)
	through("off, home without a server, MCP", tool("deploy_stack", map[string]any{"stack_id": "stack-unlinked"}), false)
	through("off, home elsewhere", rest(&agent, http.MethodPost, "/api/v1/stacks/stack-2/deploy", ""), true)
	through("off, replaced Guard", rest(&agent, http.MethodPut, "/api/v1/workers/worker-old/security-update-policy", `{"tier":"none"}`), false)
	through("off, unplaced service", rest(&agent, http.MethodPost, "/api/v1/registry/services/service-unplaced/actions", `{"action":"restart"}`), false)
	through("off, service of a server that is gone", rest(&agent, http.MethodPost, "/api/v1/registry/services/service-stale/actions", `{"action":"restart"}`), false)
	through("off, one known and one unknown end", rest(&agent, http.MethodPost, "/api/v1/stacks/stack-2/relocations", `{"source_agent_id":"worker-2","destination_stack_id":"stack-2","Destination_Agent_ID":"worker-9"}`), false)

	through("off, heartbeat", rest(&agent, http.MethodPost, "/api/v1/workers/worker-1/heartbeat", `{}`), true)
	through("off, account record", rest(&agent, http.MethodPost, "/api/v1/notifications/feed/read-all", `{}`), true)

	fx.set("server-1", agentActionsOn)
	through("on again", tool("run_server_systemd_action", arguments("server-1")), true)
}

func TestAgentActionsUnreadableStateRefuses(t *testing.T) {
	fx := newAgentActionFixture(t)
	person, agent := personAt(time.Now()), agentCallers()["agent"]
	const action = "/api/v1/servers/server-1/host/systemd-actions"
	check := func(name string) {
		t.Helper()
		before := fx.reached
		if code, body := fx.rest(&agent, http.MethodPost, action, `{}`); code != http.StatusServiceUnavailable || !strings.Contains(body, `"reason_code":"agent_actions_state_unavailable"`) {
			t.Errorf("%s, REST: %d %s", name, code, body)
		}
		if body := fx.tool("run_server_systemd_action", map[string]any{"server_id": "server-1", "action": "restart", "unit": "nginx.service"}); !strings.Contains(body, `"reason_code":"agent_actions_state_unavailable"`) || !strings.Contains(body, "cannot read whether") {
			t.Errorf("%s, MCP: %s", name, body)
		}
		if fx.reached != before {
			t.Errorf("%s: a refused change reached a handler", name)
		}
		if code, body := fx.rest(&person, http.MethodPost, action, `{}`); code != http.StatusOK {
			t.Errorf("%s: the person: %d %s", name, code, body)
		}
	}
	fx.store.failList = true
	check("store away")
	fx.store.failList = false
	fx.set("server-1", "maybe")
	check("unknown value")

	// It is that server's state only: another server that is on goes on.
	before := fx.reached
	if code, body := fx.rest(&agent, http.MethodPost, "/api/v1/servers/server-2/host/systemd-actions", `{}`); code != http.StatusOK || fx.reached != before+1 {
		t.Errorf("a change on the other server: %d %s", code, body)
	}
	if code, body := fx.rest(&agent, http.MethodPut, "/api/v1/security-update-policy", `{"tier":"none"}`); code != http.StatusServiceUnavailable || fx.reached != before+1 {
		t.Errorf("a change on all servers: %d %s", code, body)
	}

	var absent *AgentActionGate
	if refusal := absent.admit(t.Context(), []string{"tenant-1"}, "owner-1", &agentChange{named: []string{"server-1"}}); refusal == nil || refusal.reason != agentActionsReasonStateUnavailable {
		t.Errorf("no gate: %+v", refusal)
	}
}

// A request that names a household owner is judged on the servers of both
// homes: the header cannot hide the caller's own server from the gate, and the
// owner's switch holds for the household member's agent too.
func TestAgentActionsSeeTheHandlersTenantAndTheHousehold(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	fx := newAgentActionFixture(t)
	const household = "owner-9"
	if _, err := fx.store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{ID: "server-9", TenantID: householdOwnerTenantID(household), OwnerSubjectID: household,
		StackID: "stack-9", WorkerID: "worker-9", LifecycleState: "active", ConnectionState: "connected"}); err != nil {
		t.Fatal(err)
	}
	agent := agentCallers()["agent"]
	call := func(server string) (int, string) {
		t.Helper()
		before := fx.reached
		req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/"+server+"/host/systemd-actions", strings.NewReader(`{}`))
		req.Header.Set(householdOwnerHeader, household)
		signEdge(t, req, agent)
		recorder := httptest.NewRecorder()
		fx.handler.ServeHTTP(recorder, req)
		if (recorder.Code == http.StatusOK) != (fx.reached == before+1) {
			t.Errorf("%s: %d, handler calls %d", server, recorder.Code, fx.reached-before)
		}
		return recorder.Code, recorder.Body.String()
	}
	tool := func(server string) string {
		t.Helper()
		event, _ := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "owner-1", "tenant-1", nil)
		event.Request.Header.Set(householdOwnerHeader, household)
		scope, err := inventoryScopeFromEvent(event)
		if err != nil {
			t.Fatal(err)
		}
		op := fx.gate.operations["POST "+agentActionPathShape("/api/v1/servers/{serverId}/host/systemd-actions")]
		_, err = fx.gate.tool(op, func(context.Context, *mcpsdk.CallToolRequest, map[string]any) (any, error) { return nil, nil })(
			context.WithValue(event.Request.Context(), inventoryMCPCallerKey{}, inventoryMCPCaller{scope: scope, event: event}), nil, map[string]any{"server_id": server})
		var failure *inventoryMCPToolFailure
		if !errors.As(err, &failure) {
			return fmt.Sprint(err)
		}
		raw, _ := json.Marshal(failure.payload)
		return string(raw)
	}
	const disabled = `"reason_code":"agent_actions_disabled"`

	if code, body := call("server-9"); code != http.StatusOK {
		t.Errorf("household server while all are on: %d %s", code, body)
	}
	fx.set("server-1", agentActionsOff)
	if code, body := call("server-1"); code != http.StatusForbidden || !strings.Contains(body, disabled) {
		t.Errorf("own server that is off, hidden by the header: %d %s", code, body)
	}
	if body := tool("server-1"); !strings.Contains(body, disabled) {
		t.Errorf("own server that is off, hidden by the header, MCP: %s", body)
	}
	if code, body := call("server-9"); code != http.StatusOK {
		t.Errorf("household server that is on: %d %s", code, body)
	}
	fx.set("server-1", agentActionsOn)
	if _, err := persistServerMetadata(t.Context(), fx.store, time.Now, controlplane.ServerRuntime{TenantID: householdOwnerTenantID(household), ID: "server-9"},
		map[string]any{agentActionsMetadataKey: agentActionsOff}); err != nil {
		t.Fatal(err)
	}
	if code, body := call("server-9"); code != http.StatusForbidden || !strings.Contains(body, disabled) {
		t.Errorf("household server that is off: %d %s", code, body)
	}
	if body := tool("server-9"); !strings.Contains(body, disabled) {
		t.Errorf("household server that is off, MCP: %s", body)
	}
}

// Every mutating operation is either classified or names what it changes in a
// required argument, and what is classified as changing no server names none
// in its contract, or says here why it does. A tool that takes a Wallet item
// is never declared a read. This reads the contract only; the next test sends
// the requests.
func TestAgentActionsClassifyTheContract(t *testing.T) {
	fx := newAgentActionFixture(t)
	harmless := map[string]string{
		"createWalletItem": "files a Wallet entry under a home", "updateWalletItem": "files a Wallet entry under a home",
		"recommendLayout":       "calculates a proposal",
		"ingestWorkerInventory": "Guard protocol", "touchWorkerInventory": "Guard protocol", "heartbeatWorker": "Guard protocol",
		"bindWorkerIdentityKey": "Guard protocol", "rotateWorkerIdentityKey": "Guard protocol", "exchangeWorkerIdentityToken": "Guard protocol",
		"reportWorkerPosture": "Guard protocol", "exchangeWorkerReach": "Guard protocol", "ingestWorkerTelemetry": "Guard protocol",
		"connectRILServer": "Guard protocol",
	}
	known, classes := map[string]bool{}, map[string]string{}
	for _, op := range fx.gate.operations {
		known[op.OperationID] = true
		scope, classified := agentChangeScopes[op.OperationID]
		if op.MCP != nil {
			classes[op.OperationID] = apisurface.ActionClassFor(op.MCP)
			// Homelab opens the item and sends its secret to the machine the
			// request names, whatever else the call leaves unchanged.
			if raw, _ := json.Marshal(op.Arguments); strings.Contains(string(raw), "wallet_item_id") &&
				(classes[op.OperationID] == apisurface.ActionRead || !op.MCP.Annotations.OpenWorldHint) {
				t.Errorf("%s takes a Wallet item but is declared %s, open world %v", op.OperationID, classes[op.OperationID], op.MCP.Annotations.OpenWorldHint)
			}
		}
		if !op.Mutating {
			if classified {
				t.Errorf("%s is classified but changes nothing", op.OperationID)
			}
			continue
		}
		required, any := &agentChange{path: op.Path}, &agentChange{path: op.Path}
		for _, argument := range op.Arguments {
			any.reference(argument.Name, "x")
			if argument.Required {
				required.reference(argument.Name, "x")
			}
		}
		if scope == agentChangeNoServer && len(any.named)+len(any.cards) > 0 && harmless[op.OperationID] == "" {
			t.Errorf("%s names a server but is classified as changing none", op.OperationID)
		}
		// reviewOrApplyOrphanProjectionCleanup without a stack reaches all.
		if scope == agentChangeReferenced && len(required.named)+len(required.cards) == 0 && op.OperationID != "reviewOrApplyOrphanProjectionCleanup" {
			t.Errorf("%s names no server and is not classified", op.OperationID)
		}
	}
	for operation := range agentChangeScopes {
		if !known[operation] {
			t.Errorf("%s is classified but not in the contract", operation)
		}
	}
	// The Home Assistant probe sends the token as the link that follows it does.
	for _, operation := range []string{"probeHomeAssistantService", "importHomeAssistantService"} {
		if classes[operation] != apisurface.ActionExternalWrite {
			t.Errorf("%s is declared %q, want %s", operation, classes[operation], apisurface.ActionExternalWrite)
		}
	}
}

// With every server off, each mutating operation of the contract is sent
// through the real gate, over REST and as an MCP tool: one that can reach a
// server never reaches its handler, the others do.
func TestAgentActionsOffRefusesEveryOperationThatReachesAServer(t *testing.T) {
	fx := newAgentActionFixture(t)
	fx.set("server-1", agentActionsOff)
	fx.set("server-2", agentActionsOff)
	agent := agentCallers()["agent"]
	values := map[string]string{
		"server_id": "server-1", "lease_id": "lease-1", "stack_id": "stack-1", "destination_stack_id": "stack-2", "worker_id": "worker-1", "agent_id": "worker-1",
		"source_agent_id": "worker-1", "destination_agent_id": "worker-2", "service_id": "service-1", "source_service_id": "service-1", "card_id": "card-1",
	}
	event, _ := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "owner-1", "tenant-1", nil)
	toolContext := context.WithValue(event.Request.Context(), inventoryMCPCallerKey{}, inventoryMCPCaller{scope: inventoryScope{tenantID: "tenant-1", ownerID: "owner-1"}, event: event})
	refused := 0
	for _, op := range fx.gate.operations {
		if !op.Mutating {
			continue
		}
		scope := agentChangeScopes[op.OperationID]
		for _, named := range []bool{true, false} {
			// Without a reference only what can live in the body is left out.
			path, query, body, arguments := op.Path, url.Values{}, map[string]any{}, map[string]any{}
			for _, argument := range op.Arguments {
				value, isReference := values[argument.Name]
				if !isReference {
					value = "x"
					if argument.Name == "id" && (strings.HasPrefix(op.Path, "/api/v1/agents/") || strings.HasPrefix(op.Path, "/api/v1/workers/")) {
						value = "worker-1"
					}
				}
				wire := firstNonEmptyString(argument.WireName, argument.Name)
				switch argument.In {
				case apisurface.InPath:
					path = strings.ReplaceAll(path, "{"+wire+"}", value)
				case apisurface.InQuery:
					if !isReference || !named {
						continue
					}
					query.Set(wire, value)
				case apisurface.InBody:
					if !isReference || !named {
						continue
					}
					body[wire] = value
				default:
					continue
				}
				arguments[argument.Name] = value
			}
			// Work on a machine that need not exist yet passes when it names
			// no server; where the contract has no field for one, any text of
			// the body that names it counts.
			want := scope == agentChangeNoServer || (scope == agentChangeNewMachine && !named)
			if scope == agentChangeNewMachine && named && len(body) == 0 {
				body["note"], arguments["note"] = "server-1", "server-1"
			}
			raw, _ := json.Marshal(body)
			before := fx.reached
			if len(query) > 0 {
				path += "?" + query.Encode()
			}
			code, answer := fx.rest(&agent, op.Method, path, string(raw))
			if got := fx.reached > before; got != want || (!want && (code != http.StatusForbidden || !strings.Contains(answer, `"reason_code":"agent_actions_disabled"`))) {
				t.Errorf("%s, REST, named %v: reached its handler %v, want %v: %d %s", op.OperationID, named, got, want, code, answer)
			}
			if !want {
				refused++
			}
			if op.MCP == nil {
				continue
			}
			reached := false
			_, err := fx.gate.tool(op, func(context.Context, *mcpsdk.CallToolRequest, map[string]any) (any, error) {
				reached = true
				return nil, nil
			})(toolContext, nil, arguments)
			var failure *inventoryMCPToolFailure
			if reached != want || (!want && (!errors.As(err, &failure) || failure.payload[inventoryMCPErrorField].(map[string]any)[inventoryReasonCodeField] != agentActionsReasonDisabled)) {
				t.Errorf("%s, MCP, named %v: reached its handler %v, want %v: %v", op.OperationID, named, reached, want, err)
			}
		}
	}
	if refused == 0 {
		t.Fatal("no operation was refused")
	}
}

// A route outside the contract with a path parameter is gated, or listed here
// with the reason why it is not. The composed router needs a database and a
// Guard transport, so the registrations are read from the Go source of the
// packages of the module; a path that is not a constant has to be
// listed as well, so none is skipped in silence.
func TestAgentActionsKnowEveryRouteOutsideTheContract(t *testing.T) {
	const (
		guard     = "Guard ingress: the server authenticates with its own credential"
		v2Forward = "forwards the sign-in routes of pkg/v2 routeTable, which are read from that table"

		transferRelayUpload = "PUT /api/v1/internal/transfer-relay/{transferId}/{sha256}"
	)
	ungated := map[string]string{
		"POST /api/v1/agent/binary/{os}/{arch}":            guard + "; download",
		"POST /api/v1/agent/release-evidence/{os}/{arch}":  guard + "; download",
		"POST /api/v1/agent/stackkit-release/{os}/{arch}":  guard + "; download",
		"POST /api/v1/workers/{id}/commands/next":          guard,
		"POST /api/v1/workers/{id}/commands/result":        guard,
		"POST /api/v1/workers/{id}/provider/bootstrap":     guard,
		"POST /api/v1/workers/{id}/provider/next":          guard,
		"POST /api/v1/workers/{id}/provider/result":        guard,
		"POST /api/v1/workers/{id}/runtime/logs":           guard,
		"POST /api/v1/workers/{id}/stackkit/operations":    guard,
		"POST /api/v1/workers/{id}/user-notification":      guard,
		transferRelayUpload:                                guard + "; upload of one encrypted archive with a single-use token",
		"POST /api/v1/wallet/{id}/device-reauth/challenge": "asks the person's device to confirm a Wallet reveal; changes no server",
		"POST ?httpx.go: path":                             v2Forward,
		"PUT ?httpx.go: path":                              v2Forward,
		"PATCH ?httpx.go: path":                            v2Forward,
		"DELETE ?httpx.go: path":                           v2Forward,
	}
	registered := registeredChangeRoutes(t, "../..", "internal", "cmd/homelab", "pkg")
	if len(registered) < 150 {
		t.Fatalf("found only %d changing routes", len(registered))
	}
	fx := newAgentActionFixture(t)
	seen := map[string]bool{}
	for _, route := range registered {
		method, path, _ := strings.Cut(route, " ")
		if !strings.Contains(path, "{") && !strings.HasPrefix(path, "?") {
			continue
		}
		if fx.gate.operations[method+" "+agentActionPathShape(path)] != nil {
			continue
		}
		request := httptest.NewRequest(method, "/", nil)
		for _, segment := range strings.Split(path, "/") {
			if strings.HasPrefix(segment, "{") {
				request.SetPathValue(strings.TrimSuffix(strings.Trim(segment, "{}"), "..."), "x")
			}
		}
		_, gated := fx.gate.routeChange(request, path)
		seen[route] = true
		if gated == (ungated[route] != "") {
			t.Errorf("%s: gated %v, listed as ungated %q", route, gated, ungated[route])
		}
	}
	for route := range ungated {
		if !seen[route] {
			t.Errorf("%s is listed but no longer registered outside the contract", route)
		}
	}
}

// registeredChangeRoutes lists "METHOD path" of every changing route the
// packages register on an httpx router or list in a route table. A path that is no constant of the
// module reads "?file: expression".
func registeredChangeRoutes(t *testing.T, root string, packages ...string) []string {
	t.Helper()
	// Constants by "scope.name", the scope being the file and the package.
	constants, scopes := map[string]string{}, map[string][]string{}
	files := map[string]*ast.File{}
	set := token.NewFileSet()
	for _, directory := range packages {
		err := filepath.WalkDir(filepath.Join(root, directory), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, parseErr := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
			if parseErr == nil {
				files[path], scopes[path] = file, []string{path, file.Name.Name}
			}
			return parseErr
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	var text func(path string, expression ast.Expr) (string, bool)
	text = func(path string, expression ast.Expr) (string, bool) {
		switch typed := expression.(type) {
		case *ast.BasicLit:
			value, err := strconv.Unquote(typed.Value)
			return value, err == nil && typed.Kind == token.STRING
		case *ast.Ident:
			for _, scope := range scopes[path] {
				if value, ok := constants[scope+"."+typed.Name]; ok {
					return value, value != ""
				}
			}
		case *ast.SelectorExpr:
			if owner, ok := typed.X.(*ast.Ident); ok {
				value := constants[owner.Name+"."+typed.Sel.Name]
				return value, value != ""
			}
		case *ast.BinaryExpr:
			left, leftOK := text(path, typed.X)
			right, rightOK := text(path, typed.Y)
			return left + right, leftOK && rightOK && typed.Op == token.ADD
		}
		return "", false
	}
	for range 3 { // constants built from constants
		for path, file := range files {
			ast.Inspect(file, func(node ast.Node) bool {
				declaration, ok := node.(*ast.GenDecl)
				if !ok || declaration.Tok != token.CONST {
					return true
				}
				scope := scopes[path][0]
				if slices.Contains(file.Decls, ast.Decl(declaration)) {
					scope = scopes[path][1]
				}
				for _, item := range declaration.Specs {
					spec, _ := item.(*ast.ValueSpec)
					for i, name := range spec.Names {
						if i >= len(spec.Values) {
							break
						}
						if value, ok := text(path, spec.Values[i]); ok {
							key := scope + "." + name.Name
							if known, exists := constants[key]; exists && known != value {
								value = "" // two meanings: not resolved
							}
							constants[key] = value
						}
					}
				}
				return true
			})
		}
	}
	methods := map[string]bool{http.MethodPost: true, http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true, "Any": true}
	var routes []string
	for path, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			if literal, ok := node.(*ast.CompositeLit); ok {
				// A row of a route table: {method: http.MethodPost, path: "…"}.
				row := map[string]ast.Expr{}
				for _, element := range literal.Elts {
					if pair, ok := element.(*ast.KeyValueExpr); ok {
						row[types.ExprString(pair.Key)] = pair.Value
					}
				}
				if row["method"] != nil && row["path"] != nil {
					method := strings.ToUpper(strings.TrimPrefix(types.ExprString(row["method"]), "http.Method"))
					if value, resolved := text(path, row["path"]); resolved && methods[method] {
						routes = append(routes, method+" "+value)
					}
				}
			}
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !methods[selector.Sel.Name] {
				return true
			}
			value, resolved := text(path, call.Args[0])
			if !resolved {
				value = "?" + filepath.Base(path) + ": " + types.ExprString(call.Args[0])
			}
			routes = append(routes, selector.Sel.Name+" "+value)
			return true
		})
	}
	slices.Sort(routes)
	return slices.Compact(routes)
}

// The owner reads an agent's command through the jobs API exactly as it is
// stored. Every other type and field passes the log catalog.
func TestJobDetailsKeepTheStoredAgentCommand(t *testing.T) {
	const stored = "sed -i 's/password=.*/password=***/' f; reboot"
	result := func(jobType string) map[string]any {
		details := jobDetailsFromStore(controlplane.Job{Type: jobType, Result: map[string]any{"command": stored, "note": "password=hunter2;x", "command_sha256": "ab"}})
		answer, _ := details["result"].(map[string]any)
		return answer
	}
	agent := result("agent-terminal.ssh")
	if agent["command"] != stored || agent["note"] != "password=[REDACTED]" || agent["command_sha256"] != "ab" {
		t.Fatalf("agent SSH receipt = %v", agent)
	}
	if other := result("provision"); other["command"] == stored {
		t.Fatalf("another job skipped the log catalog: %v", other)
	}
}

// Homelab says once per flag and process (one Service per process) that it decided on a flag the signed
// decision has no answer for (platform-yo9gvt). The decision stays off, and
// the line carries no person, tenant or path.
func TestUnansweredFlagIsLoggedOnceAndStaysOff(t *testing.T) {
	var lines bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&lines, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	service, err := features.NewService(nil, features.ServiceConfig{Edition: config.EditionSaaSStandalone})
	if err != nil {
		t.Fatal(err)
	}
	decide := func(key string, flags map[string]bool, state commonedgeauth.FlagEvaluationState) bool {
		t.Helper()
		answer, reached := false, false
		router := httpx.NewRouter()
		router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(middleware.EdgeIdentityConfig{
			Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret, EdgeFlagsSecret: terminalEdgeFlagsSecret}))
		router.GET("/api/v1/servers", func(e *httpx.Event) error {
			reached = true
			answer, err = service.IsEnabled(e.Request.Context(), key, "owner-1")
			return err
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/servers", nil)
		signEdge(t, req, personAt(time.Now()))
		signEdgeDecision(t, req, commonedgeauth.WithFlagEvaluation(flags, state))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if !reached {
			t.Fatalf("request refused: %d %s", rec.Code, rec.Body.String())
		}
		return answer
	}
	const complete, none = commonedgeauth.FlagEvaluationComplete, commonedgeauth.FlagEvaluationNotEvaluated
	// Answered flags, on or off, are no news.
	if !decide(features.HomeRestore, map[string]bool{"home.restore": true}, complete) || decide(features.HomeRestore, map[string]bool{"home.restore": false}, complete) {
		t.Fatal("an answered flag decides by its answer")
	}
	if lines.Len() != 0 {
		t.Fatalf("an answered flag was logged: %s", lines.String())
	}
	for range 2 {
		if decide("server_hardware_fit", map[string]bool{"home.restore": true}, complete) || decide(features.HomeRestore, nil, none) {
			t.Fatal("an unanswered flag must stay off")
		}
	}
	logged := lines.String()
	if strings.Count(logged, "feature_flag_not_answered") != 2 || !strings.Contains(logged, `"flag":"server.hardware.fit","evaluation":"complete"`) ||
		!strings.Contains(logged, `"flag":"home.restore","evaluation":"not_evaluated"`) {
		t.Fatalf("logged %s", logged)
	}
	for _, private := range []string{"owner-1", "tenant-1", "/api/v1/servers", "req-terminal"} {
		if strings.Contains(logged, private) {
			t.Fatalf("the line names %q: %s", private, logged)
		}
	}
}

type recordingHomeAddressSteps struct {
	mu       sync.Mutex
	order    *[]string
	status   stackkitcommand.HomeAddress
	withdraw int
	statuses int
}

func (r *recordingHomeAddressSteps) Request(_ context.Context, _ jobs.HostOperationTarget, email, _, _ string) (stackkitcommand.HomeAddress, error) {
	return stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressWaiting, Email: email}, nil
}

func (r *recordingHomeAddressSteps) Status(_ context.Context, _ jobs.HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statuses++
	if r.order != nil {
		*r.order = append(*r.order, "status")
	}
	return r.status, nil
}

func (r *recordingHomeAddressSteps) Open(_ context.Context, _ jobs.HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	return r.status, nil
}

func (r *recordingHomeAddressSteps) Withdraw(_ context.Context, _ jobs.HostOperationTarget) (stackkitcommand.HomeAddress, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.withdraw++
	if r.order != nil {
		*r.order = append(*r.order, "withdraw")
	}
	return stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressNone}, nil
}

func TestServerHomeAddressHomeOnlyChecksPendingStateBeforeWithdraw(t *testing.T) {
	if !managedRolloutRecoveryWaitReason(jobs.WaitReasonHomeAddressConfirmation) {
		t.Fatal("managedRolloutRecoveryWaitReason must accept waiting_home_address")
	}
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: "stack-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "Home", Status: "running",
	}); err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	now := time.Now().UTC()
	if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{
		ID: "srv-1", TenantID: "tenant-1", StackID: "stack-1", Name: "proxmox-guest",
		WorkerID: "agent-1", LifecycleState: "active", ConnectionState: "connected",
		OwnerSubjectID: "owner-1", LastHeartbeatAt: &now,
	}); err != nil {
		t.Fatalf("UpsertServerRuntime: %v", err)
	}
	if _, err := store.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: "agent-1", TenantID: "tenant-1", Hostname: "proxmox-guest", Status: "online",
		Approved: true, LastSeenAt: &now,
		Capabilities: map[string]any{"stackkit_capabilities": []string{stackkitcommand.HomeAddressCapability}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat: %v", err)
	}

	callHomeOnly := func(steps *recordingHomeAddressSteps, pendingHomeOnly func(context.Context, string, string, string) error) (int, string) {
		router := httpx.NewRouter()
		router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(middleware.EdgeIdentityConfig{
			Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret,
		}))
		h := serverRuntimeHandlers{
			store: store,
			now:   time.Now,
			homeAddress: &ServerHomeAddressRouteConfig{
				Steps:           steps,
				Workers:         store,
				Stacks:          store,
				PendingHomeOnly: pendingHomeOnly,
			},
		}
		router.POST("/api/v1/servers/{serverId}/home-address", h.serverHomeAddressAction)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/srv-1/home-address", strings.NewReader(`{"action":"home_only","owner_approved":true}`))
		req.Header.Set("Content-Type", "application/json")
		signEdge(t, req, personAt(now))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. Live confirmed home: PendingHomeOnly returns ErrConflict -> 409 home_address_not_pending, NO guest withdraw!
	liveSteps := &recordingHomeAddressSteps{
		status: stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressOpen, Domain: "live.kombify.me"},
	}
	code, body := callHomeOnly(liveSteps, func(context.Context, string, string, string) error {
		return controlplane.ErrConflict
	})
	if code != http.StatusConflict || !strings.Contains(body, homeAddressNotPending) {
		t.Fatalf("confirmed live home_only = (%d, %s), want 409 %s", code, body, homeAddressNotPending)
	}
	if liveSteps.withdraw != 0 || liveSteps.statuses != 0 {
		t.Fatalf("confirmed live home_only touched guest (statuses=%d withdraw=%d), want (0, 0)", liveSteps.statuses, liveSteps.withdraw)
	}

	// 2. Pending stack: PendingHomeOnly MUST run BEFORE Status and Withdraw.
	var order []string
	pendingSteps := &recordingHomeAddressSteps{
		order:  &order,
		status: stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressWaiting, Email: "owner@example.com"},
	}
	code, body = callHomeOnly(pendingSteps, func(context.Context, string, string, string) error {
		order = append(order, "pending_home_only")
		return nil
	})
	if code != http.StatusOK || !strings.Contains(body, `"state":"none"`) {
		t.Fatalf("pending home_only = (%d, %s), want 200 state=none", code, body)
	}
	if !slices.Equal(order, []string{"pending_home_only", "status", "withdraw"}) {
		t.Fatalf("home_only call order = %v, want [pending_home_only status withdraw]", order)
	}
}

// Item 1 (platform-7rni.10.101.10): agent SSH receipts older than 1,000 newer
// stack jobs — or beyond 1,000 SSH receipts — stay visible and scoped to the
// requested server_id with exact total_items / total_pages.
func TestListJobsPaginatesAgentSSHReceiptsBeyondWindow(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: "stack-ssh", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "Home", Status: "running",
	}); err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	// Seed 25 SSH receipts for srv-1, 30 SSH receipts for srv-2, then 1,050 newer non-SSH jobs.
	for i := range 25 {
		if _, err := store.CreateJob(ctx, controlplane.UpsertJobRequest{
			ID: fmt.Sprintf("ssh-srv1-%04d", i), TenantID: "tenant-1", StackID: "stack-ssh",
			Type: agentSSHJobType, State: "completed",
			Result: map[string]any{"server_id": "srv-1", "command": fmt.Sprintf("echo srv1-%d", i), "outcome": "succeeded"},
		}); err != nil {
			t.Fatalf("CreateJob ssh-srv1-%d: %v", i, err)
		}
	}
	for i := range 30 {
		if _, err := store.CreateJob(ctx, controlplane.UpsertJobRequest{
			ID: fmt.Sprintf("ssh-srv2-%04d", i), TenantID: "tenant-1", StackID: "stack-ssh",
			Type: agentSSHJobType, State: "completed",
			Result: map[string]any{"server_id": "srv-2", "command": fmt.Sprintf("echo srv2-%d", i), "outcome": "succeeded"},
		}); err != nil {
			t.Fatalf("CreateJob ssh-srv2-%d: %v", i, err)
		}
	}
	for i := range 1050 {
		if _, err := store.CreateJob(ctx, controlplane.UpsertJobRequest{
			ID: fmt.Sprintf("drift-%04d", i), TenantID: "tenant-1", StackID: "stack-ssh",
			Type: "drift_check", State: "completed",
		}); err != nil {
			t.Fatalf("CreateJob drift-%d: %v", i, err)
		}
	}

	router := httpx.NewRouter()
	router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(middleware.EdgeIdentityConfig{
		Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret,
	}))
	RegisterJobsSSERoutes(router, JobRouteStores{Stacks: store, Jobs: store})

	getPage := func(page int) jobListPayload {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/jobs?stack_id=stack-ssh&type=agent-terminal.ssh&server_id=srv-1&page=%d&per_page=10", page), nil)
		signEdge(t, req, personAt(time.Now().UTC()))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET page %d = %d: %s", page, rec.Code, rec.Body.String())
		}
		var env struct {
			Data jobListPayload `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode page %d: %v", page, err)
		}
		return env.Data
	}

	p1 := getPage(1)
	if p1.TotalItems != 25 || p1.TotalPages != 3 || len(p1.Items) != 10 {
		t.Fatalf("page 1 = total=%d pages=%d len=%d, want 25/3/10", p1.TotalItems, p1.TotalPages, len(p1.Items))
	}
	p3 := getPage(3)
	if p3.TotalItems != 25 || p3.TotalPages != 3 || len(p3.Items) != 5 {
		t.Fatalf("page 3 = total=%d pages=%d len=%d, want 25/3/5", p3.TotalItems, p3.TotalPages, len(p3.Items))
	}
	if p3.Items[4]["id"] != "ssh-srv1-0000" {
		t.Fatalf("oldest receipt = %v, want ssh-srv1-0000", p3.Items[4]["id"])
	}
	for _, item := range append(p1.Items, p3.Items...) {
		res, _ := item["result"].(map[string]any)
		if res["server_id"] != "srv-1" {
			t.Fatalf("leaked foreign server receipt: %v", res)
		}
	}
}
