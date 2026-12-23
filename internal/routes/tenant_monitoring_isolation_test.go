package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monitoring"
)

func hostedCall(router *httpx.Router, method, target string, id *identity.Identity) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	request = request.WithContext(identity.NewContext(context.Background(), id))
	recorder := httptest.NewRecorder()
	router.BuildMux().ServeHTTP(recorder, request)
	return recorder
}

// The connected-agent table is process-wide; a hosted customer must only ever
// reach the agents their own enrollment bound to their tenant.
func TestHostedAgentRoutesNeverReachAnotherTenantsAgent(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	server, err := grpcserver.New(grpcserver.Config{ListenAddr: ":0"}, logger.New("error", "text"))
	if err != nil {
		t.Fatalf("grpc server: %v", err)
	}
	for _, agent := range []*grpcserver.ConnectedAgent{
		{ID: "agent-a", Hostname: "tenant-a-host", Tenant: "tenant-1"},
		{ID: "agent-b", Hostname: "tenant-b-secret-host", Tenant: "tenant-2"},
		{ID: "agent-unbound", Hostname: "unbound-secret-host"},
	} {
		if err := server.RegisterAgent(agent); err != nil {
			t.Fatalf("register agent: %v", err)
		}
	}
	router := httpx.NewRouter()
	RegisterAgentRoutes(router, server)
	customer := &identity.Identity{UserID: "auth0|owner-1", OrgID: "tenant-1"}

	list := hostedCall(router, http.MethodGet, "/api/v1/agents", customer)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "tenant-a-host") ||
		strings.Contains(list.Body.String(), "secret-host") {
		t.Fatalf("agent list = %d %s, want only the caller's agent", list.Code, list.Body.String())
	}
	for _, foreign := range []struct{ method, target string }{
		{http.MethodGet, "/api/v1/agents/agent-b"},
		{http.MethodGet, "/api/v1/agents/agent-b/logs"},
		{http.MethodGet, "/api/v1/agents/agent-unbound"},
		{http.MethodDelete, "/api/v1/agents/agent-b"},
	} {
		if rec := hostedCall(router, foreign.method, foreign.target, customer); rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d %s, want 404", foreign.method, foreign.target, rec.Code, rec.Body.String())
		}
	}
	if _, stillThere := server.GetAgent("agent-b"); !stillThere {
		t.Fatal("a foreign tenant's DELETE deregistered another tenant's agent")
	}
	if rec := hostedCall(router, http.MethodGet, "/api/v1/agents", &identity.Identity{UserID: "auth0|owner-1"}); rec.Code != http.StatusForbidden {
		t.Fatalf("tenant-less agent list = %d, want 403", rec.Code)
	}
}

// The alert engine evaluates one fleet-wide rule set, so a firing state carries
// a value measured on some tenant's host.
func TestHostedAlertRoutesHideFleetStatesFromCustomers(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	tsdb, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open monitoring TSDB: %v", err)
	}
	t.Cleanup(func() { _ = tsdb.Close() })
	if err := tsdb.Write([]monitoring.MetricSample{{
		Name: "cpu_usage", Value: 97, Timestamp: time.Now(),
		Labels: map[string]string{"tenant_id": "tenant-2", "hostname": "tenant-b-secret-host"},
	}}); err != nil {
		t.Fatalf("seed TSDB: %v", err)
	}
	engine := monitoring.NewAlertEngine(tsdb, nil, []monitoring.AlertRule{
		{Name: "FleetCPUHot", Expr: `cpu_usage > 90`, Severity: "critical", Message: "cpu hot"},
		{Name: "TenantOneRule", Expr: `cpu_usage > 90`, Severity: "warning", Message: "own rule", Labels: map[string]string{"tenant_id": "tenant-1"}},
	}, monitoring.AlertEngineConfig{Interval: 5 * time.Millisecond})
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go engine.Run(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for len(engine.ActiveAlerts()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("alert engine never fired the seeded rules")
		}
		time.Sleep(5 * time.Millisecond)
	}
	router := httpx.NewRouter()
	RegisterAlertRoutes(router, engine)
	customer := &identity.Identity{UserID: "auth0|owner-1", OrgID: "tenant-1"}
	platformRole := &identity.Identity{UserID: "auth0|owner-1", OrgID: "tenant-1", Roles: []string{"admin", "global_admin"}}

	for _, target := range []string{"/api/v1/monitor/alerts", "/api/v1/monitor/alerts/rules"} {
		own := hostedCall(router, http.MethodGet, target, customer).Body.String()
		if strings.Contains(own, "FleetCPUHot") || !strings.Contains(own, "TenantOneRule") {
			t.Fatalf("customer %s = %s, want only the rule labelled with their tenant", target, own)
		}
		if staffView := hostedCall(router, http.MethodGet, target, platformRole).Body.String(); strings.Contains(staffView, "FleetCPUHot") || !strings.Contains(staffView, "TenantOneRule") {
			t.Fatalf("platform-role caller %s = %s, want only the rule labelled with their tenant", target, staffView)
		}
		if rec := hostedCall(router, http.MethodGet, target, &identity.Identity{UserID: "auth0|owner-1"}); rec.Code != http.StatusForbidden {
			t.Fatalf("tenant-less %s = %d, want 403", target, rec.Code)
		}
	}
}

// The monitoring summary on the stack views reads the whole store's size.
func TestHostedMonitoringSummaryDoesNotDisclosePlatformSeriesCount(t *testing.T) {
	tsdb, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open monitoring TSDB: %v", err)
	}
	t.Cleanup(func() { _ = tsdb.Close() })
	if err := tsdb.Write([]monitoring.MetricSample{{
		Name: "cpu_usage", Value: 1, Timestamp: time.Now(), Labels: map[string]string{"tenant_id": "tenant-2"},
	}}); err != nil {
		t.Fatalf("seed TSDB: %v", err)
	}
	handlers := stackOperationsRouteHandlers{backend: tsdb}

	if got := handlers.monitoringSummary(context.Background()).SeriesCount; got == 0 {
		t.Fatal("self-hosted summary lost its series count")
	}
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	if got := handlers.monitoringSummary(context.Background()).SeriesCount; got != 0 {
		t.Fatalf("hosted summary series count = %d, want it withheld", got)
	}
}

type recordingAlertNotifier struct {
	mu     sync.Mutex
	alerts []monitoring.Alert
}

func (n *recordingAlertNotifier) Name() string { return "recording" }

func (n *recordingAlertNotifier) Notify(_ context.Context, alert monitoring.Alert) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.alerts = append(n.alerts, alert)
	return nil
}

func (n *recordingAlertNotifier) snapshot() []monitoring.Alert {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]monitoring.Alert, len(n.alerts))
	copy(out, n.alerts)
	return out
}

type memoryAlertStateStore struct {
	mu     sync.Mutex
	states map[monitoring.AlertStateKey]monitoring.AlertState
}

func newMemoryAlertStateStore() *memoryAlertStateStore {
	return &memoryAlertStateStore{states: make(map[monitoring.AlertStateKey]monitoring.AlertState)}
}

func (s *memoryAlertStateStore) ListKnownTenants(_ context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool)
	var out []string
	for key := range s.states {
		if key.TenantID != "" && !seen[key.TenantID] {
			seen[key.TenantID] = true
			out = append(out, key.TenantID)
		}
	}
	return out, nil
}

func (s *memoryAlertStateStore) LoadActiveStatesForTenant(_ context.Context, tenantID string) ([]monitoring.AlertState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []monitoring.AlertState
	for key, state := range s.states {
		if key.TenantID == tenantID && state.Active {
			out = append(out, state)
		}
	}
	return out, nil
}

func (s *memoryAlertStateStore) UpsertState(_ context.Context, state monitoring.AlertState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[state.Key()] = state
	return nil
}

// Multi-tenant, multi-server alerts for one rule must track independently per
// (tenant_id, server_id, rule_name), persist across restarts without re-firing,
// propagate PromQL labels, and remain strictly tenant-isolated on HTTP reads.
func TestHostedAlertsPersistPerTenantAndServerAcrossRestart(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })

	tsdb, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open monitoring TSDB: %v", err)
	}
	t.Cleanup(func() { _ = tsdb.Close() })

	now := time.Now()
	if err := tsdb.Write([]monitoring.MetricSample{
		{
			Name: "cpu_usage", Value: 95, Timestamp: now,
			Labels: map[string]string{"tenant_id": "tenant-1", "server_id": "srv-1a", "hostname": "alpha"},
		},
		{
			Name: "cpu_usage", Value: 98, Timestamp: now,
			Labels: map[string]string{"tenant_id": "tenant-1", "server_id": "srv-1b", "hostname": "beta"},
		},
		{
			Name: "cpu_usage", Value: 99, Timestamp: now,
			Labels: map[string]string{"tenant_id": "tenant-2", "server_id": "srv-2a", "hostname": "secret-gamma"},
		},
	}); err != nil {
		t.Fatalf("seed TSDB: %v", err)
	}

	rules := []monitoring.AlertRule{{
		Name:     "HighCPU",
		Expr:     `cpu_usage > 90`,
		Severity: "critical",
		Message:  "CPU above 90%",
	}}
	store := newMemoryAlertStateStore()
	firstNotifier := &recordingAlertNotifier{}
	firstEngine := monitoring.NewAlertEngine(tsdb, firstNotifier, rules, monitoring.AlertEngineConfig{
		Interval: 5 * time.Millisecond,
		Store:    store,
	})

	ctx1, stop1 := context.WithCancel(context.Background())
	go firstEngine.Run(ctx1)
	deadline := time.Now().Add(10 * time.Second)
	for len(firstNotifier.snapshot()) < 3 {
		if time.Now().After(deadline) {
			stop1()
			t.Fatalf("expected 3 scoped alert notifications, got %d", len(firstNotifier.snapshot()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop1()

	// Verify PromQL labels propagated to every fired alert.
	seenServers := map[string]string{}
	for _, fired := range firstNotifier.snapshot() {
		seenServers[fired.Labels["server_id"]] = fired.Labels["tenant_id"]
	}
	if seenServers["srv-1a"] != "tenant-1" || seenServers["srv-1b"] != "tenant-1" || seenServers["srv-2a"] != "tenant-2" {
		t.Fatalf("unexpected fired alert scopes: %+v", seenServers)
	}

	// Simulate process restart with a fresh AlertEngine backed by the same store.
	secondNotifier := &recordingAlertNotifier{}
	restartedEngine := monitoring.NewAlertEngine(tsdb, secondNotifier, rules, monitoring.AlertEngineConfig{
		Interval: 5 * time.Millisecond,
		Store:    store,
	})

	// Even before the next tick runs, tenant-scoped route hydrates only its own persisted alerts.
	router := httpx.NewRouter()
	RegisterAlertRoutes(router, restartedEngine)
	tenantOne := &identity.Identity{UserID: "auth0|owner-1", OrgID: "tenant-1"}
	rec := hostedCall(router, http.MethodGet, "/api/v1/monitor/alerts", tenantOne)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/monitor/alerts = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "srv-2a") || strings.Contains(body, "secret-gamma") {
		t.Fatalf("tenant-1 saw tenant-2 persisted alert: %s", body)
	}
	var envelope struct {
		Data []monitoring.AlertState `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode alert response: %v", err)
	}
	if len(envelope.Data) != 2 {
		t.Fatalf("tenant-1 persisted alerts = %d, want 2 (%s)", len(envelope.Data), body)
	}

	// Running the restarted engine against the same still-firing TSDB must NOT re-fire.
	ctx2, stop2 := context.WithCancel(context.Background())
	go restartedEngine.Run(ctx2)
	time.Sleep(30 * time.Millisecond)
	stop2()
	if got := len(secondNotifier.snapshot()); got != 0 {
		t.Fatalf("restarted engine re-fired %d already-fired alerts, want 0", got)
	}
}

// When an alert fired before a restart and the condition cleared while the
// process was down, startup hydration must resolve it with its persisted
// PromQL labels so it does not stay stuck active or silence a future fire.
func TestHostedAlertsResolveAfterRestartWhenMetricCleared(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })

	firedAt := time.Now().UTC().Add(-2 * time.Minute)
	store := newMemoryAlertStateStore()
	_ = store.UpsertState(context.Background(), monitoring.AlertState{
		TenantID:    "tenant-1",
		ServerID:    "srv-1a",
		Rule:        monitoring.AlertRule{Name: "HighCPU", Severity: "critical", Message: "CPU above 90%"},
		Labels:      map[string]string{"tenant_id": "tenant-1", "server_id": "srv-1a", "agent_id": "agent-1a"},
		Active:      true,
		Value:       96,
		ActiveSince: &firedAt,
		FiredAt:     &firedAt,
		LastEval:    firedAt,
	})

	// Empty TSDB simulates the condition having cleared while the process was down.
	emptyTSDB, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open monitoring TSDB: %v", err)
	}
	t.Cleanup(func() { _ = emptyTSDB.Close() })

	notifier := &recordingAlertNotifier{}
	engine := monitoring.NewAlertEngine(emptyTSDB, notifier, []monitoring.AlertRule{{
		Name:     "HighCPU",
		Expr:     `cpu_usage > 90`,
		Severity: "critical",
		Message:  "CPU above 90%",
	}}, monitoring.AlertEngineConfig{
		Interval: 5 * time.Millisecond,
		Store:    store,
	})

	ctx, stop := context.WithCancel(context.Background())
	go engine.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for len(notifier.snapshot()) < 1 {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("restarted engine never resolved persisted alert after metric cleared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()

	resolved := notifier.snapshot()[0]
	if resolved.ResolvedAt == nil || resolved.Severity != "resolved" {
		t.Fatalf("expected resolved alert, got %+v", resolved)
	}
	if resolved.Labels["tenant_id"] != "tenant-1" || resolved.Labels["server_id"] != "srv-1a" || resolved.Labels["agent_id"] != "agent-1a" {
		t.Fatalf("resolved alert lost persisted labels: %+v", resolved.Labels)
	}
	remaining, err := store.LoadActiveStatesForTenant(context.Background(), "tenant-1")
	if err != nil {
		t.Fatalf("load remaining active states: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("persisted active states after resolve = %d, want 0", len(remaining))
	}
}

// Two tenants can legitimately share a common hostname such as "pve". In hosted
// mode, stack operations alert matching must scope by tenant first so a shared
// hostname can never expose another tenant's firing alert.
func TestHostedStackOperationsAlertsNeverLeakAcrossSharedHostname(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })

	tsdb, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open monitoring TSDB: %v", err)
	}
	t.Cleanup(func() { _ = tsdb.Close() })

	if err := tsdb.Write([]monitoring.MetricSample{{
		Name: "cpu_usage", Value: 97, Timestamp: time.Now(),
		Labels: map[string]string{"tenant_id": "tenant-2", "hostname": "pve"},
	}}); err != nil {
		t.Fatalf("seed TSDB: %v", err)
	}

	engine := monitoring.NewAlertEngine(tsdb, nil, []monitoring.AlertRule{{
		Name:     "HighCPU",
		Expr:     `cpu_usage > 90`,
		Severity: "critical",
		Message:  "CPU above 90%",
	}}, monitoring.AlertEngineConfig{Interval: 5 * time.Millisecond})

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go engine.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for len(engine.ActiveAlerts()) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("alert engine never fired tenant-2 sample")
		}
		time.Sleep(5 * time.Millisecond)
	}

	handlers := stackOperationsRouteHandlers{alerts: engine}
	tenantOneServers := []stackOperationServer{{
		ID:         "srv-1",
		Hostname:   "pve",
		Assignment: "stack",
	}}
	alerts, unscoped := handlers.operationAlerts(context.Background(), "tenant-1", "stack-1", tenantOneServers)
	if len(alerts) != 0 || unscoped != 0 {
		t.Fatalf("tenant-1 operationAlerts leaked tenant-2 shared-hostname alert: alerts=%+v unscoped=%d", alerts, unscoped)
	}

	tenantTwoServers := []stackOperationServer{{
		ID:         "srv-2",
		Hostname:   "pve",
		Assignment: "stack",
	}}
	ownAlerts, _ := handlers.operationAlerts(context.Background(), "tenant-2", "stack-2", tenantTwoServers)
	if len(ownAlerts) != 1 || ownAlerts[0].Name != "HighCPU" {
		t.Fatalf("tenant-2 operationAlerts = %+v, want 1 own HighCPU alert", ownAlerts)
	}
}

type scopedAlertOutbox struct {
	recordingAlertNotifier
	unavailable bool
}

func (*scopedAlertOutbox) Name() string { return "scoped-outbox" }

func (n *scopedAlertOutbox) Notify(ctx context.Context, alert monitoring.Alert) error {
	if n.unavailable && alert.Labels["tenant_id"] == "one" && alert.Labels["container_name"] == "photos" {
		return context.DeadlineExceeded
	}
	return n.recordingAlertNotifier.Notify(ctx, alert)
}

// A stopped container on a shared server owns its pending timer, alert and
// recovery. Another container or tenant cannot inherit any of the three.
func TestHostedContainerIncidentsAcrossRestart(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	store := newMemoryAlertStateStore()
	rule := monitoring.AlertRule{
		Name: "ContainerDown", Expr: "container_running == 0", Severity: "warning",
		Labels: map[string]string{"container_name": "static-label"},
	}
	sample := func(tenant, name string, value float64) monitoring.MetricSample {
		return monitoring.MetricSample{Name: "container_running", Value: value, Timestamp: time.Now(),
			Labels: map[string]string{"tenant_id": tenant, "server_id": "shared", "container_name": name}}
	}
	// Each evaluation uses a new engine and TSDB. Only the persisted states
	// carry over, exactly as they do across a monitoring process restart.
	accepted := &recordingAlertNotifier{}
	retried := &scopedAlertOutbox{unavailable: true}
	run := func(samples []monitoring.MetricSample, ready func(*monitoring.AlertEngine, []monitoring.Alert) bool) (*monitoring.AlertEngine, []monitoring.Alert) {
		t.Helper()
		db, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err = db.Write(samples); err != nil {
			t.Fatal(err)
		}
		n := &recordingAlertNotifier{}
		engine := monitoring.NewAlertEngine(db, n, []monitoring.AlertRule{rule}, monitoring.AlertEngineConfig{
			Interval: 10 * time.Millisecond, Store: store, Outboxes: []monitoring.Notifier{accepted, retried},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		done := make(chan struct{})
		go func() { defer close(done); engine.Run(ctx) }()
		defer func() { cancel(); <-done }()
		for !ready(engine, n.snapshot()) {
			if ctx.Err() != nil {
				t.Fatalf("unexpected incident state: alerts=%+v active=%+v", n.snapshot(), engine.ActiveAlerts())
			}
			time.Sleep(5 * time.Millisecond)
		}
		return engine, n.snapshot()
	}
	first, notices := run([]monitoring.MetricSample{
		sample("one", "photos", 0), sample("one", "music", 0), sample("two", "music", 0),
	}, func(_ *monitoring.AlertEngine, a []monitoring.Alert) bool { return len(a) >= 3 })
	active := first.ActiveAlertsForTenant(context.Background(), "one")
	if len(accepted.snapshot()) != 3 || len(retried.snapshot()) != 2 {
		t.Fatal("one failed enqueue held back another tenant or destination")
	}
	retried.unavailable = false
	if len(notices) != 3 || notices[0].FiredAt.Nanosecond()%1000 != 0 || len(active) != 2 || active[0].Key().ContainerName != "music" || active[1].Key().ContainerName != "photos" ||
		active[0].EffectiveLabels()["container_name"] != "music" || !active[0].FiredAt.Equal(*active[1].FiredAt) {
		t.Fatalf("same-tick incidents were not distinct: %+v %+v", notices, active)
	}
	// The tenant-two series disappears. Its namesake in tenant one has a
	// positive running sample, which only confirms recovery in tenant one.
	second, notices := run([]monitoring.MetricSample{
		sample("one", "music", 1), sample("one", "photos", 0),
	}, func(e *monitoring.AlertEngine, a []monitoring.Alert) bool {
		return len(a) >= 1 && len(e.ActiveAlerts()) == 1
	})
	if len(notices) != 1 || notices[0].ResolvedAt == nil || notices[0].Labels["tenant_id"] != "one" ||
		notices[0].Labels["container_name"] != "music" || second.ActiveAlerts()[0].Key().ContainerName != "photos" {
		t.Fatalf("incorrect resolution or duplicate notification: %+v", notices)
	}
	replays := retried.snapshot()
	if len(accepted.snapshot()) != 4 || len(replays) != 4 {
		t.Fatal("restart lost a pending alert or replayed a completed delivery")
	}
	found := false
	for _, alert := range replays[2:] {
		if alert.ResolvedAt == nil {
			found = true
			if alert.Labels["tenant_id"] != "one" || alert.Labels["container_name"] != "photos" ||
				alert.Labels["server_id"] != "shared" || !alert.FiredAt.Equal(*second.ActiveAlerts()[0].FiredAt) {
				t.Fatal("pending alert crossed tenant, server, container or incident")
			}
		}
	}
	if !found {
		t.Fatal("the failed destination did not receive the original alert")
	}
	// A new container must start its own For window when the previous one
	// clears. A persisted pending timer on this server cannot fire it early.
	rule.For = time.Hour
	old := time.Now().UTC().Add(-2 * time.Hour)
	if err := store.UpsertState(context.Background(), monitoring.AlertState{TenantID: "one", ServerID: "shared", Rule: rule,
		Labels: map[string]string{"container_name": "old"}, Active: true, ActiveSince: &old}); err != nil {
		t.Fatal(err)
	}
	third, notices := run([]monitoring.MetricSample{sample("one", "new", 0), sample("one", "photos", 1)},
		func(e *monitoring.AlertEngine, a []monitoring.Alert) bool {
			return len(a) >= 1 && len(e.AllStatesForTenant(context.Background(), "one")) == 1
		})
	states := third.AllStatesForTenant(context.Background(), "one")
	if len(notices) != 1 || notices[0].Labels["container_name"] != "photos" || notices[0].ResolvedAt == nil ||
		len(states) != 1 || states[0].Key().ContainerName != "new" || states[0].ActiveSince == nil || states[0].FiredAt != nil {
		t.Fatalf("a pending timer crossed containers: states=%+v notices=%+v", states, notices)
	}
}
