package routes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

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
	router.GET("/api/v1/servers/{serverId}/execution-node-role", switches.executionNodeRoleRead)
	router.PUT("/api/v1/servers/{serverId}/execution-node-role", switches.executionNodeRoleSet)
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
		if !strings.HasSuffix(op.Path, "/agent-actions") && !strings.HasSuffix(op.Path, "/execution-node-role") {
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
			// Setup and plan checks can omit a target. When the contract
			// has no field for one, any text that names the server counts.
			want := scope == agentChangeNoServer || (scope == agentChangeOptionalTarget && !named)
			if scope == agentChangeOptionalTarget && named && len(body) == 0 {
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
