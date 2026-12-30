package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
