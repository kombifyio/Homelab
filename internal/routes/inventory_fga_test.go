package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

type fakeInventoryRelationshipChecker struct {
	allowed  bool
	err      error
	calls    int
	user     string
	relation string
	object   string
}

type countingInventoryReadStore struct {
	controlplane.InventoryReadStore
	reads int
}

func (s *countingInventoryReadStore) GetInventoryServer(ctx context.Context, scope controlplane.InventoryReadScope, serverID string) (*controlplane.ServerRuntime, error) {
	s.reads++
	return s.InventoryReadStore.GetInventoryServer(ctx, scope, serverID)
}

func (s *countingInventoryReadStore) GetInventoryStack(ctx context.Context, scope controlplane.InventoryReadScope, stackID string) (*controlplane.Stack, error) {
	s.reads++
	return s.InventoryReadStore.GetInventoryStack(ctx, scope, stackID)
}

func (s *countingInventoryReadStore) ListInventoryServers(ctx context.Context, scope controlplane.InventoryReadScope, page controlplane.InventoryPageRequest) (controlplane.InventoryServerPage, error) {
	s.reads++
	return s.InventoryReadStore.ListInventoryServers(ctx, scope, page)
}

func (s *countingInventoryReadStore) ListInventoryServices(ctx context.Context, scope controlplane.InventoryReadScope, serverID string, page controlplane.InventoryPageRequest) (controlplane.InventoryServicePage, error) {
	s.reads++
	return s.InventoryReadStore.ListInventoryServices(ctx, scope, serverID, page)
}

func (f *fakeInventoryRelationshipChecker) Check(_ context.Context, user, relation, object string) (bool, error) {
	f.calls++
	f.user, f.relation, f.object = user, relation, object
	return f.allowed, f.err
}

func TestInventoryFGAPolicyRequiresEntitlementAndRelationship(t *testing.T) {
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	policy := NewInventoryFGAPolicy(checker)
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "owner-1",
		ResourceType: "server", ResourceID: "server-1", Action: InventoryActionRead,
	}
	if _, err := policy.AuthorizeInventory(t.Context(), authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("missing entitlement error = %v, want access denied", err)
	}
	if checker.calls != 0 {
		t.Fatalf("FGA called before entitlement gate: %d", checker.calls)
	}
	featureFlagOnly := commonedgeauth.FlagsToContext(t.Context(), commonedgeauth.FlagSet{Flags: map[string]bool{InventoryEntitlementRead: true}})
	if _, err := policy.AuthorizeInventory(featureFlagOnly, authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("feature flag was treated as signed entitlement: %v", err)
	}
	if checker.calls != 0 {
		t.Fatalf("FGA called for feature-flag-only request: %d", checker.calls)
	}

	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)
	decision, err := policy.AuthorizeInventory(ctx, authorization)
	if err != nil {
		t.Fatalf("authorized read: %v", err)
	}
	targetType, targetID := decision.ReadScope.Target()
	if decision.ReadScope.IsOwnerScoped() || decision.ReadScope.TenantID() != "tenant-1" || targetType != "server" || targetID != "server-1" {
		t.Fatalf("exact-object read scope = %#v", decision.ReadScope)
	}
	if checker.user != "user:owner-1" || checker.relation != inventoryFGARelationAccessor || checker.object != "surface:tenant-1/inventory/servers" {
		t.Fatalf("FGA tuple = (%q,%q,%q)", checker.user, checker.relation, checker.object)
	}

	wildcardCtx := middleware.WithSignedEntitlements(t.Context(), "*")
	if _, err := policy.AuthorizeInventory(wildcardCtx, authorization); err != nil {
		t.Fatalf("canonical signed wildcard read: %v", err)
	}
	if checker.calls != 2 {
		t.Fatalf("FGA wildcard read calls = %d, want 2 total", checker.calls)
	}

	authorization.Action = InventoryActionOperate
	if _, err := policy.AuthorizeInventory(ctx, authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("read entitlement authorized operate: %v", err)
	}
	if checker.calls != 2 {
		t.Fatalf("FGA called for entitlement denial: %d", checker.calls)
	}
	for _, action := range []InventoryAction{InventoryActionWrite, InventoryActionProvision, InventoryActionOperate, InventoryActionTransfer, InventoryActionAdmin, InventoryActionRILRead} {
		restricted := authorization
		restricted.Action = action
		if _, err := policy.AuthorizeInventory(middleware.WithSignedEntitlements(t.Context(), "mcp.customer.access"), restricted); !errors.Is(err, ErrInventoryAccessDenied) {
			t.Fatalf("customer inventory baseline authorized %s: %v", action, err)
		}
	}

	operateCtx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementOperate)
	if _, err := policy.AuthorizeInventory(operateCtx, authorization); err != nil {
		t.Fatalf("authorized operate: %v", err)
	}
	if checker.calls != 3 {
		t.Fatalf("FGA operate calls = %d, want 3 total", checker.calls)
	}
	if checker.user != "user:owner-1" || checker.relation != inventoryFGARelationCaller || checker.object != "server:tenant-1/server-1" {
		t.Fatalf("operate FGA tuple = (%q,%q,%q)", checker.user, checker.relation, checker.object)
	}
}

func TestInventoryAdminMembershipDoesNotImplicitlyWidenRESTOrMCPScope(t *testing.T) {
	store := controlplane.NewMemoryStore()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-admin-1", TenantID: "tenant-1", OwnerSubjectID: "admin-1"},
		{ID: "server-owner-2", TenantID: "tenant-1", OwnerSubjectID: "owner-2"},
		{ID: "server-other-tenant", TenantID: "tenant-2", OwnerSubjectID: "owner-1"},
	} {
		if _, err := store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	app := &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(checker), now: time.Now}
	h := inventoryHandlers{app: app, version: "test"}
	event, recorder := registryRouteStoreTestEvent(http.MethodGet, "/api/v1/inventory/servers?limit=10", "admin-1", "tenant-1", nil)
	ctx := identity.NewContext(event.Request.Context(), &identity.Identity{
		UserID: "admin-1", OrgID: "tenant-1", Roles: []string{"admin"},
	})
	event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(ctx, "*"))

	if err := h.httpListServers(event); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("admin membership read status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"server-admin-1"`) || strings.Contains(body, `"server-owner-2"`) || strings.Contains(body, `"server-other-tenant"`) {
		t.Fatalf("admin membership implicitly widened inventory scope: %s", body)
	}
	if checker.calls != 1 || checker.relation != inventoryFGARelationAccessor ||
		checker.object != "surface:tenant-1/inventory/servers" {
		t.Fatalf("admin membership FGA decision = calls:%d relation:%q object:%q", checker.calls, checker.relation, checker.object)
	}

	mcpEvent, mcpRecorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "admin-1", "tenant-1", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	mcpContext := identity.NewContext(mcpEvent.Request.Context(), &identity.Identity{
		UserID: "admin-1", OrgID: "tenant-1", Roles: []string{"admin"},
	})
	mcpEvent.Request = mcpEvent.Request.WithContext(middleware.WithSignedEntitlements(mcpContext, "*"))
	mcpEvent.Request.Header.Set("Content-Type", "application/json")
	mcpEvent.Request.Header.Set("Accept", "application/json, text/event-stream")
	noOperations := func(string, string) (httpx.HandlerFunc, string, bool) { return nil, "", false }
	if err := newInventoryMCPHandler(h, noOperations)(mcpEvent); err != nil {
		t.Fatal(err)
	}
	if mcpRecorder.Code != http.StatusOK || !strings.Contains(mcpRecorder.Body.String(), `"tools"`) {
		t.Fatalf("admin membership MCP tools/list = %d %s", mcpRecorder.Code, mcpRecorder.Body.String())
	}
	if checker.calls != 2 || checker.relation != inventoryFGARelationAccessor ||
		checker.object != "surface:tenant-1/inventory/tools" {
		t.Fatalf("admin membership MCP FGA decision = calls:%d relation:%q object:%q", checker.calls, checker.relation, checker.object)
	}
}

func TestInventoryBackupReadNarrowsToOneOwnedServer(t *testing.T) {
	store := controlplane.NewMemoryStore()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-a", TenantID: "tenant-1", OwnerSubjectID: "owner-1"},
		{ID: "server-b", TenantID: "tenant-1", OwnerSubjectID: "owner-1"},
		{ID: "server-other-owner", TenantID: "tenant-1", OwnerSubjectID: "owner-2"},
	} {
		if _, err := store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	h := inventoryHandlers{app: &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true}), now: time.Now}, version: "test"}
	read := func(target string) *httptest.ResponseRecorder {
		event, recorder := registryRouteStoreTestEvent(http.MethodGet, target, "owner-1", "tenant-1", nil)
		event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementRead))
		err := h.httpInventoryBackups(event)
		if recorder.Code == http.StatusNotFound {
			if !errors.Is(err, httpx.ErrResponseWritten) {
				t.Fatalf("refused inventory read did not stop the handler: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		return recorder
	}
	own := read("/api/v1/inventory/backups?server_id=server-b")
	body := own.Body.String()
	if own.Code != http.StatusOK || !strings.Contains(body, `"server_id":"server-b"`) || strings.Contains(body, `"server-a"`) || strings.Contains(body, `"server-other-owner"`) {
		t.Fatalf("server-scoped backup read = %d %s", own.Code, body)
	}
	// The memory store keeps no applied-state record: the Apply is named as
	// unavailable, never as verified.
	if !strings.Contains(body, `"verified_apply":{"status":"unavailable","reason_code":"applied_state_not_provisioned","snapshot_after_apply":false}`) {
		t.Fatalf("server-scoped backup read named an Apply it cannot know: %s", body)
	}
	if foreign := read("/api/v1/inventory/backups?server_id=server-other-owner"); foreign.Code != http.StatusNotFound || strings.Contains(foreign.Body.String(), `"servers"`) {
		t.Fatalf("another owner's server was readable through the backup read: %d %s", foreign.Code, foreign.Body.String())
	}
	if all := read("/api/v1/inventory/backups"); all.Code != http.StatusOK || !strings.Contains(all.Body.String(), `"server-a"`) || !strings.Contains(all.Body.String(), `"server-b"`) ||
		strings.Contains(all.Body.String(), `"server-other-owner"`) {
		t.Fatalf("owner-wide backup read = %d %s", all.Code, all.Body.String())
	}
}

func TestInventoryApplicationFGADenialHappensBeforeStoreRead(t *testing.T) {
	read := &countingInventoryReadStore{InventoryReadStore: controlplane.NewMemoryStore()}
	checker := &fakeInventoryRelationshipChecker{allowed: false}
	app := &inventoryApplication{read: read, policy: NewInventoryFGAPolicy(checker), now: time.Now}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)

	if _, err := app.listServers(ctx, inventoryScope{tenantID: "tenant-1", ownerID: "reader-1"}, inventoryPageOptions{Limit: 10}); err == nil {
		t.Fatal("FGA denial returned no error")
	}
	if checker.calls != 1 || read.reads != 0 {
		t.Fatalf("denial calls = fga:%d store:%d, want FGA once and zero reads", checker.calls, read.reads)
	}
}

func TestInventoryFGAPolicyFailsUnavailableWithoutCheckerOrOnError(t *testing.T) {
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "owner-1",
		ResourceType: "service_collection", Action: InventoryActionRead,
	}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)
	if _, err := NewInventoryFGAPolicy(nil).AuthorizeInventory(ctx, authorization); !errors.Is(err, errInventoryPolicyUnavailable) {
		t.Fatalf("nil checker error = %v, want unavailable", err)
	}
	checker := &fakeInventoryRelationshipChecker{err: errors.New("backend unavailable")}
	if _, err := NewInventoryFGAPolicy(checker).AuthorizeInventory(ctx, authorization); !errors.Is(err, errInventoryPolicyUnavailable) {
		t.Fatalf("backend error = %v, want unavailable", err)
	}
}

// Re-pairing a server hands the token to the person alone; for an agent
// nothing is minted, over MCP and over REST.
func TestServerBindingRepairAnswersTheTokenOnlyToThePerson(t *testing.T) {
	signed := func(principalType, agentID string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: principalType, AgentID: agentID})
		}
	}
	for _, test := range []struct {
		name           string
		origin         func(context.Context) context.Context
		mcp, wantToken bool
	}{
		{name: "local session", wantToken: true},
		{name: "signed person", origin: signed(middleware.PrincipalTypeUser, ""), wantToken: true},
		{name: "signed agent", origin: signed(middleware.PrincipalTypeAgent, "agent-1")},
		{name: "on behalf of the person", origin: signed(middleware.PrincipalTypeDelegatedUser, "agent-1")},
		{name: "MCP", mcp: true},
		{name: "MCP with a signed person", origin: signed(middleware.PrincipalTypeUser, ""), mcp: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			if _, err := store.UpsertWorkerHeartbeat(t.Context(), controlplane.Worker{
				ID: "worker-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
				Capabilities: map[string]any{"guard_posture": map[string]any{"binding_pin": guardbinding.BindingPinAbsent}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
				ID: "server-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", WorkerID: "worker-1",
			}); err != nil {
				t.Fatal(err)
			}
			handlers := serverRuntimeHandlers{
				store: store, workers: store, now: time.Now,
				bindingRepair: NewBindingRepairAuthority(TrustRouteStores{Stacks: store, Workers: store, Jobs: store}),
			}
			router := httpx.NewRouter()
			router.POST("/api/v1/servers/{serverId}/binding-repair", handlers.bindingRepairPair)

			target, body := "/api/v1/servers/server-1/binding-repair", map[string]any(nil)
			if test.mcp {
				target, body = "/api/v1/mcp", map[string]any{
					"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": "repair_server_binding", "arguments": map[string]any{"server_id": "server-1"}},
				}
			}
			event, recorder := registryRouteStoreTestEvent(http.MethodPost, target, "owner-1", "tenant-1", body)
			ctx := middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementWrite)
			if test.origin != nil {
				ctx = test.origin(ctx)
			}
			event.Request = event.Request.WithContext(ctx)
			if test.mcp {
				setMCPTestHeaders(event.Request)
				// The owner's switch for changes by agents is on for this server.
				gate, err := NewAgentActionGate(store, store, nil)
				if err != nil {
					t.Fatal(err)
				}
				inventory := inventoryHandlers{app: &inventoryApplication{policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true})}, version: "test", agentActions: gate}
				if err := newInventoryMCPHandler(inventory, router.LeafHandler)(event); err != nil {
					t.Fatal(err)
				}
			} else {
				event.Request.SetPathValue("serverId", "server-1")
				if err := handlers.bindingRepairPair(event); err != nil {
					t.Fatal(err)
				}
			}

			minted, err := store.ListPairingTokensByOwner(t.Context(), "tenant-1", "owner-1")
			if err != nil {
				t.Fatal(err)
			}
			answer := recorder.Body.String()
			if test.wantToken {
				if recorder.Code != http.StatusCreated || !strings.Contains(answer, `"token":"kpt1.`) || !strings.Contains(answer, `"expires_at"`) || len(minted) != 1 {
					t.Fatalf("the person's own call must receive the token: status %d, %d minted", recorder.Code, len(minted))
				}
				return
			}
			if strings.Contains(answer, "kpt1.") || len(minted) != 0 {
				t.Fatalf("an agent call received or minted a token: %d minted", len(minted))
			}
			if recorder.Code != http.StatusOK || strings.Contains(answer, `"isError":true`) || !strings.Contains(answer, "Re-pair this server") ||
				!strings.Contains(answer, guardbinding.CodeBindingRepairRequired) {
				t.Fatalf("the agent answer names no route for the person: %d %s", recorder.Code, answer)
			}
		})
	}
}

// restorePointCards keeps the cards the restore point route creates.
type restorePointCards struct {
	actions.Authority
	cards   map[string]*actions.GovernedCard
	created []actions.CreateGovernedCard
	active  string
}

func (c *restorePointCards) Create(_ context.Context, in actions.CreateGovernedCard) (*actions.GovernedCard, error) {
	c.created = append(c.created, in)
	card := &actions.GovernedCard{ID: in.ID, TenantID: in.TenantID, OwnerSubjectID: in.OwnerSubjectID, ServerID: in.ServerID, Title: in.Title, Status: "awaiting_approval", Template: in.Template}
	c.cards[in.ID] = card
	return card, nil
}

func (c *restorePointCards) Get(_ context.Context, tenantID, ownerID, id string) (*actions.GovernedCard, error) {
	card, ok := c.cards[id]
	if !ok || card.TenantID != tenantID || card.OwnerSubjectID != ownerID {
		return nil, actions.ErrCardNotFound
	}
	return card, nil
}

func (c *restorePointCards) List(_ context.Context, tenantID, ownerID string) ([]actions.GovernedCard, error) {
	var out []actions.GovernedCard
	for _, card := range c.cards {
		if card.TenantID == tenantID && card.OwnerSubjectID == ownerID {
			out = append(out, *card)
		}
	}
	return out, nil
}

func (c *restorePointCards) ServiceMutationConflict(context.Context, string, string, string, string, string) (actions.MutationConflict, error) {
	return actions.MutationConflict{CardID: c.active}, nil
}

// restorePointLauncher admits every card and reports each run it is handed.
// While down it stands for a Gateway that cannot be reached: the card stays as
// it was created, never admitted.
type restorePointLauncher struct {
	cards    *restorePointCards
	admitted int
	down     bool
	ran      chan string
}

func (l *restorePointLauncher) Admit(_ context.Context, in actions.BeginExecution) (*actions.GovernedCard, bool, error) {
	if l.down {
		return nil, false, errors.Join(actions.ErrAdmissionUnavailable, errors.New("gateway down"))
	}
	l.admitted++
	card := l.cards.cards[in.CardID]
	card.Status = "executing"
	return card, true, nil
}

func (l *restorePointLauncher) Execute(_ context.Context, in actions.BeginExecution) (*actions.GovernedCard, error) {
	l.ran <- in.CardID
	return &actions.GovernedCard{ID: in.CardID, Status: "completed"}, nil
}

// restorePointLifecycle stands for the orchestrator: it owns backup custody
// and names the plan the server runs.
type restorePointLifecycle struct {
	managed  bool
	plan     string
	prepared []jobs.StackKitLifecycleRequest
}

func (l *restorePointLifecycle) PrepareStackKitLifecycleCommand(_ context.Context, req jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, error) {
	l.prepared = append(l.prepared, req)
	if l.managed {
		return req, orchestrator.ErrStackKitBackupCustodyManaged
	}
	return req, nil
}

func (l *restorePointLifecycle) AppliedPlanHash(context.Context, *controlplane.Stack, string) (string, error) {
	return l.plan, nil
}

// restorePointFixture is one owner with a Basement server (it keeps its own
// backups), a Cloud Kit server (it backs itself up), a server without a Guard,
// one that is degraded and one whose Guard stopped answering ten minutes ago
// while its stored state still says connected, the Guard posture they report
// to and the governed card path.
type restorePointFixture struct {
	now       time.Time
	store     *controlplane.MemoryStore
	posture   *guardposture.Service
	cards     *restorePointCards
	launcher  *restorePointLauncher
	lifecycle *restorePointLifecycle
	denied    bool
	asked     []InventoryAuthorization
	h         serverRuntimeHandlers
	sequence  int64
}

func newRestorePointFixture(t *testing.T) *restorePointFixture {
	t.Helper()
	fx := &restorePointFixture{now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), store: controlplane.NewMemoryStore(),
		cards: &restorePointCards{cards: map[string]*actions.GovernedCard{}}, lifecycle: &restorePointLifecycle{plan: "sha256:" + strings.Repeat("a", 64)}}
	fx.launcher = &restorePointLauncher{cards: fx.cards, ran: make(chan string, 8)}
	heartbeat, silent := fx.now, fx.now.Add(-10*time.Minute)
	for _, server := range []controlplane.ServerRuntime{
		{ID: "home", WorkerID: "guard-home", StackID: "stack-home", Metadata: map[string]any{"stackkit": "basement-kit"}},
		{ID: "home-2", WorkerID: "guard-home-2", StackID: "stack-home", Metadata: map[string]any{"stackkit": "basement"}},
		{ID: "cloud", WorkerID: "guard-cloud", StackID: "stack-cloud", Metadata: map[string]any{"stackkit": "cloud-kit"}},
		{ID: "offline", WorkerID: "guard-offline", StackID: "stack-home", ConnectionState: "offline", Metadata: map[string]any{"stackkit": "basement-kit"}},
		{ID: "degraded", WorkerID: "guard-degraded", StackID: "stack-home", ConnectionState: "degraded", Metadata: map[string]any{"stackkit": "basement-kit"}},
		{ID: "silent", WorkerID: "guard-silent", StackID: "stack-home", Metadata: map[string]any{"stackkit": "basement-kit"},
			SourceAuthority: serverregistry.AuthorityGuard, SourceID: "guard-silent", SourceEpoch: "epoch-1", LastHeartbeatAt: &silent},
		{ID: "bare"},
	} {
		server.TenantID, server.OwnerSubjectID, server.Name, server.LifecycleState = "tenant-1", "owner-1", server.ID, "active"
		if server.LastHeartbeatAt == nil {
			server.LastHeartbeatAt = &heartbeat
		}
		if server.ConnectionState == "" {
			server.ConnectionState = "connected"
		}
		if _, err := fx.store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	for _, stack := range []string{"stack-home", "stack-cloud"} {
		if _, err := fx.store.CreateStack(t.Context(), controlplane.CreateStackRequest{ID: stack, TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: stack}); err != nil {
			t.Fatal(err)
		}
	}
	posture, err := guardposture.NewService(guardposture.ServiceConfig{Store: guardposture.NewMemoryStore(nil), Now: func() time.Time { return fx.now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(posture.Close)
	fx.posture = posture
	fx.h = serverRuntimeHandlers{store: fx.store, now: func() time.Time { return fx.now },
		policy: InventoryPolicyFunc(func(_ context.Context, auth InventoryAuthorization) (InventoryDecision, error) {
			fx.asked = append(fx.asked, auth)
			if fx.denied || auth.Action != InventoryActionOperate || !auth.OwnerVerified {
				return InventoryDecision{}, ErrInventoryAccessDenied
			}
			scope, scopeErr := controlplane.NewOwnerInventoryReadScope(auth.TenantID, auth.SubjectID)
			return InventoryDecision{ReadScope: scope}, scopeErr
		}),
		restorePoints: &ServerRestorePointRouteConfig{Posture: posture, Stacks: fx.store, ActionCards: &ServiceActionCards{
			Authority: fx.cards, Launcher: fx.launcher, Lifecycle: fx.lifecycle, Background: func(ctx context.Context) context.Context { return ctx },
		}},
	}
	return fx
}

// report is one backup observation of a server's Guard at the fixture's time.
func (fx *restorePointFixture) report(t *testing.T, worker string, backup guardposture.BackupReport) {
	t.Helper()
	fx.reportFor(t, worker, strings.TrimPrefix(worker, "guard-"), "owner-1", backup)
}

// reportFor is one backup observation that a Guard sends for the server and
// the owner it is bound to at that moment.
func (fx *restorePointFixture) reportFor(t *testing.T, worker, server, owner string, backup guardposture.BackupReport) {
	t.Helper()
	fx.sequence++
	body, err := json.Marshal(guardposture.Report{SchemaVersion: guardposture.ReportSchema, SourceEpoch: "guard", Sequence: fx.sequence, ObservedAt: fx.now, Backup: &backup})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.posture.Ingest(t.Context(), guardposture.Identity{TenantID: "tenant-1", OwnerSubjectID: owner, ServerID: server, WorkerID: worker}, "", body); err != nil {
		t.Fatal(err)
	}
}

func (fx *restorePointFixture) call(t *testing.T, handler func(*httpx.Event) error, method, target, owner, server, key string) (int, string) {
	t.Helper()
	event, recorder := registryRouteStoreTestEvent(method, target, owner, "tenant-1", nil)
	event.Request.SetPathValue("serverId", server)
	if key != "" {
		event.Request.Header.Set("Idempotency-Key", key)
	}
	if err := handler(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
		t.Fatal(err)
	}
	return recorder.Code, recorder.Body.String()
}

func (fx *restorePointFixture) read(t *testing.T, owner, server string) (int, serverRestorePoint, string) {
	t.Helper()
	code, body := fx.call(t, fx.h.restorePointRead, http.MethodGet, "/api/v1/servers/"+server+"/restore-point", owner, server, "")
	var envelope struct {
		Data serverRestorePoint `json:"data"`
	}
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &envelope); err != nil {
			t.Fatal(err)
		}
	}
	return code, envelope.Data, body
}

func (fx *restorePointFixture) create(t *testing.T, owner, server, key string) (int, string) {
	t.Helper()
	return fx.call(t, fx.h.restorePointCreate, http.MethodPost, "/api/v1/servers/"+server+"/restore-point", owner, server, key)
}

// serverRestoreFake is the Orchestrator's side of a restore.
type serverRestoreFake struct {
	status  orchestrator.ServerRestoreStatus
	refuse  string
	err     error
	started map[string]orchestrator.ServerRestoreRun
	starts  []orchestrator.ServerRestoreRequest
}

func (f *serverRestoreFake) ServerRestoreStatus(_ context.Context, _ orchestrator.ServerRestoreTarget, takenAt *time.Time) (orchestrator.ServerRestoreStatus, error) {
	status := f.status
	if takenAt == nil {
		status.RestoreBlocker = jobs.RestoreCheckNoBackup
	}
	return status, f.err
}

func (f *serverRestoreFake) StartedServerRestore(_ context.Context, request orchestrator.ServerRestoreRequest) (*orchestrator.ServerRestoreRun, error) {
	if run, ok := f.started[request.IdempotencyKey]; ok {
		return &run, nil
	}
	return nil, nil
}

func (f *serverRestoreFake) StartServerRestore(_ context.Context, request orchestrator.ServerRestoreRequest) (*orchestrator.ServerRestoreRun, error) {
	if f.refuse != "" {
		return nil, &jobs.ServerRestoreRefusedError{Reason: f.refuse}
	}
	if f.err != nil {
		return nil, f.err
	}
	f.starts = append(f.starts, request)
	run := orchestrator.ServerRestoreRun{JobID: "job-" + request.IdempotencyKey, State: orchestrator.ServerRestoreStatePending}
	f.started[request.IdempotencyKey] = run
	return &run, nil
}

type receiptFeature bool

func (f receiptFeature) IsEnabled(context.Context, string, string) (bool, error) { return bool(f), nil }

type unreadableFeature struct{}

func (unreadableFeature) IsEnabled(context.Context, string, string) (bool, error) {
	return false, errors.New("flag store away")
}

// A server is restored only from the backup its reader saw, by its owner or an
// agent that acts for them, and nothing else can be named.
func TestServerRestoreTakesOnlyTheBackupThatWasShown(t *testing.T) {
	fx, restores := newRestorePointFixture(t), &serverRestoreFake{started: map[string]orchestrator.ServerRestoreRun{}, status: orchestrator.ServerRestoreStatus{UndoBlocker: jobs.ServerRestoreNone}}
	fx.h.restores = &ServerRestoreRouteConfig{Restores: restores, ActionCards: fx.h.restorePoints.ActionCards}
	const path = "/api/v1/servers/home/restore"
	send := func(agent bool, handler httpx.HandlerFunc, owner, key string, body map[string]any) (int, string) {
		t.Helper()
		event, recorder := registryRouteStoreTestEvent(http.MethodPost, path, owner, "tenant-1", body)
		if agent {
			event.Request = event.Request.WithContext(preenrollment.MarkAgentCall(event.Request.Context()))
		}
		event.Request.SetPathValue("serverId", "home")
		event.Request.Header.Set("Idempotency-Key", key)
		if err := handler(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
			t.Fatal(err)
		}
		return recorder.Code, recorder.Body.String()
	}
	expect := func(name string, code int, body string, status int, wants ...string) {
		t.Helper()
		if code != status {
			t.Errorf("%s: want %d, got %d %s", name, status, code, body)
		}
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: %s is missing in %s", name, want, body)
			}
		}
	}
	read := func(owner string) (int, string) {
		t.Helper()
		return fx.call(t, fx.h.serverRestoreRead, http.MethodGet, path, owner, "home", "")
	}
	taken := fx.now.Add(-6 * time.Hour)
	named := map[string]any{"backup_taken_at": taken.Format(time.RFC3339Nano)}

	code, body := read("owner-1")
	expect("read without a report", code, body, http.StatusOK, `"state":"unknown"`, `"restore":{"available":false,"reason_code":"backup_not_known"`, `"undo":{"available":false,"reason_code":"no_restore"`)
	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "key", named)
	expect("restore without a report", code, body, http.StatusConflict, `"reason_code":"backup_not_known"`)

	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: &taken})
	code, body = read("owner-1")
	expect("read", code, body, http.StatusOK, `"state":"available"`, `"age_seconds":21600`, `"scope":"all_application_data"`, `"restore":{"available":true}`)
	code, body = read("owner-2")
	expect("another person's server", code, body, http.StatusNotFound)

	code, body = send(false, fx.h.serverRestoreRun, "owner-1", "", named)
	expect("no Idempotency-Key", code, body, http.StatusBadRequest)
	for name, request := range map[string]map[string]any{"no backup": {}, "no time": {"backup_taken_at": "newest"}, "a free snapshot": {"backup_taken_at": named["backup_taken_at"], "snapshot_anchor_id": "sha256:x"}, "another spelling": {"Backup_Taken_At": named["backup_taken_at"]}} {
		code, body = send(false, fx.h.serverRestoreRun, "owner-1", "key", request)
		expect(name, code, body, http.StatusBadRequest)
	}
	code, body = send(true, fx.h.serverRestoreRun, "owner-2", "key", named)
	expect("another person's server", code, body, http.StatusNotFound)
	fx.denied = true
	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "key", named)
	expect("without the right to operate", code, body, http.StatusForbidden)
	fx.denied = false
	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "key", map[string]any{"backup_taken_at": taken.Add(-time.Second).Format(time.RFC3339Nano)})
	expect("another backup", code, body, http.StatusConflict, `"reason_code":"newest_backup_changed"`, `"newest_backup_taken_at":`)
	fx.cards.active = "card-of-an-update"
	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "key", named)
	expect("another governed action", code, body, http.StatusConflict, `"reason_code":"service_action_active"`, "card-of-an-update")
	fx.cards.active = ""
	for reason := range serverRestoreRefusals {
		restores.refuse = reason
		code, body = send(true, fx.h.serverRestoreRun, "owner-1", "key", named)
		expect("refused", code, body, http.StatusConflict, `"reason_code":"`+reason+`"`)
	}
	restores.refuse, restores.err = "", errors.New("store away")
	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "key", named)
	expect("the records cannot be read", code, body, http.StatusServiceUnavailable, `"reason_code":"server_restore_not_started"`)
	code, body = read("owner-1")
	expect("read without the records", code, body, http.StatusServiceUnavailable)
	restores.err = nil
	// Nobody can say whether the owner signs it, so it does not start unsigned.
	fx.h.restores.Features = unreadableFeature{}
	for name, start := range map[string]func() (int, string){
		"restore": func() (int, string) { return send(true, fx.h.serverRestoreRun, "owner-1", "key", named) },
		"undo": func() (int, string) {
			return send(true, fx.h.serverRestoreUndo, "owner-1", "key", map[string]any{"restore_id": "job-restore"})
		},
	} {
		code, body = start()
		expect(name+" while the flag cannot be read", code, body, http.StatusServiceUnavailable, `"reason_code":"stackkit_decision_flag_unavailable"`)
	}
	fx.h.restores.Features = nil
	if len(restores.starts) != 0 {
		t.Fatalf("a refused restore started: %+v", restores.starts)
	}

	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "restore", named)
	expect("restore", code, body, http.StatusAccepted, `"job_id":"job-restore"`, `"status":"pending"`, `"backup_taken_at":`)
	if start := restores.starts[0]; !start.BackupTakenAt.Equal(taken) || start.RestoreID != "" || start.ServerID != "home" || start.StackID != "stack-home" || start.RequestedBy == "" || start.DecisionPrincipal != "" || strings.Contains(body, "decision_receipt") {
		t.Fatalf("started %+v: %s", start, body)
	}
	// The answer was lost, and the restore made another newest backup.
	later := fx.now.Add(-time.Minute)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: &later})
	code, body = send(true, fx.h.serverRestoreRun, "owner-1", "restore", named)
	expect("the same request", code, body, http.StatusAccepted, `"job_id":"job-restore"`)

	ended := fx.now
	restores.status = orchestrator.ServerRestoreStatus{RestoreBlocker: jobs.ServerRestoreSafetyCopy, UndoRestoreID: "job-restore",
		Last: &orchestrator.ServerRestoreRun{JobID: "job-restore", State: orchestrator.ServerRestoreStateRestored, BackupTakenAt: &taken, EndedAt: &ended}}
	code, body = read("owner-1")
	expect("read after it", code, body, http.StatusOK, `"reason_code":"newest_backup_is_safety_copy"`, `"last":{"restore_id":"job-restore","status":"restored"`, `"undo":{"available":true,"restore_id":"job-restore"}`)
	code, body = send(true, fx.h.serverRestoreUndo, "owner-1", "undo", map[string]any{"restore_id": strings.Repeat("x", 129)})
	expect("no restore id", code, body, http.StatusBadRequest)
	fx.h.restores.Features = receiptFeature(true)
	code, body = send(false, fx.h.serverRestoreUndo, "owner-1", "undo", map[string]any{"restore_id": "job-restore"})
	expect("undo while the owner signs restores", code, body, http.StatusAccepted, `"undone_restore_id":"job-restore"`, `"decision_receipt":"required"`)
	if undo := restores.starts[1]; undo.RestoreID != "job-restore" || !undo.BackupTakenAt.IsZero() || undo.DecisionPrincipal == "" {
		t.Fatalf("undo = %+v", undo)
	}

	fx.h.restores = &ServerRestoreRouteConfig{}
	code, body = read("owner-1")
	expect("read where nothing can be restored", code, body, http.StatusOK, `"reason_code":"server_restore_unavailable"`)
	code, body = send(false, fx.h.serverRestoreRun, "owner-1", "other", named)
	expect("restore where nothing can be restored", code, body, http.StatusServiceUnavailable, `"reason_code":"server_restore_unavailable"`)
}
