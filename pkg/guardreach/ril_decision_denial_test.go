package guardreach

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

func TestRILDecisionDenialReasonRemainsBounded(t *testing.T) {
	denial := parseGatewayDenial(403, []byte(`{"allowed":false,"reason":"ril_decision_not_allowed"}`))
	if denial.Status != 403 || denial.ReasonCode != "ril_decision_not_allowed" {
		t.Fatal("canonical RIL denial was not preserved")
	}
	for _, body := range []string{`{"reason":"secret payload: do not log"}`, `{"reason":"RIL_DECISION_NOT_ALLOWED"}`} {
		if d := parseGatewayDenial(403, []byte(body)); d.ReasonCode != "" {
			t.Fatal("unbounded reason was admitted")
		}
	}
}

func TestPaperworkLinkedSignInAcceptsFlatAndInstallZoneOnly(t *testing.T) {
	now := time.Unix(1800000000, 0)
	svcName := routeServiceName("org_abc123", "srv-1", paperworkService)
	flatRef := "sh-lab-1234-" + svcName + ".kombify.me"
	zoneRef := svcName + ".sh-lab-1234.kombify.me"
	shortZoneRef := svcName + ".a.kombify.me"

	baseRow := Row{
		TenantID:        "org_abc123",
		ConnectTenantID: "org_abc123",
		ServerID:        "srv-1",
		StackID:         "stk-1",
		OwnerSubjectID:  "auth0|owner",
		WorkerID:        "wrk-1",
		Desired:         DesiredActive,
		KeyThumbprint:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Generation:      2,
		Connect:         Target{State: TargetRegistered, Generation: 2, Ref: "node-1"},
		Me:              Target{State: TargetRegistered, Generation: 2, Ref: flatRef},
		Public:          PublicReach{Enabled: true, Service: paperworkService, Scheme: "http", Port: 8080},
	}

	addr, err := kombifyme.NewManagedAddress(baseRow.TenantID, baseRow.OwnerSubjectID, baseRow.StackID)
	if err != nil {
		t.Fatalf("NewManagedAddress: %v", err)
	}

	var gotRoutes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.URL.Query().Get("route")
		gotRoutes = append(gotRoutes, route)
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tenant_id":            baseRow.TenantID,
			"server_id":            baseRow.ServerID,
			"owner_ref":            addr.OwnerRef,
			"stack_ref":            addr.StackRef,
			"worker_id":            baseRow.WorkerID,
			"guard_key_thumbprint": baseRow.KeyThumbprint,
			"generation":           baseRow.Generation,
			"origin":               "https://" + route + "." + meZoneDomain,
			"valid_until":          now.Unix() + 60,
		})
	}))
	defer srv.Close()

	me := NewMe(kombifyme.NewClient(kombifyme.Config{
		DirectAPIBase: srv.URL,
		CloudAPIBase:  srv.URL,
		APIKey:        "kbi_test",
		HTTPClient:    srv.Client(),
	}))

	for _, ref := range []string{flatRef, zoneRef, shortZoneRef} {
		row := baseRow
		row.Me.Ref = ref
		if !paperworkRouteReady(row) {
			t.Fatalf("expected paperworkRouteReady to accept %q", ref)
		}
		proof, err := me.VerifyPaperworkRoute(context.Background(), row, now)
		if err != nil || proof == nil || proof.Origin != "https://"+ref {
			t.Fatalf("VerifyPaperworkRoute(%q) = (%+v, %v), want origin https://%s", ref, proof, err, ref)
		}
	}
	if len(gotRoutes) != 3 {
		t.Fatalf("expected 3 upstream verifications, got %d (%v)", len(gotRoutes), gotRoutes)
	}

	wrongSvcName := paperworkService + "-0000"
	if wrongSvcName == svcName {
		wrongSvcName = paperworkService + "-1111"
	}
	for _, unverified := range []string{
		wrongSvcName + ".sh-lab-1234.kombify.me",
		wrongSvcName + ".x-" + svcName + ".kombify.me",
	} {
		wrongServer := baseRow
		wrongServer.Me.Ref = unverified
		if proof, err := me.VerifyPaperworkRoute(context.Background(), wrongServer, now); err != errPaperworkRouteUnverified || proof != nil {
			t.Fatalf("wrong service shape %q = (%+v, %v), want errPaperworkRouteUnverified", unverified, proof, err)
		}
	}

	for _, rejected := range []string{
		"web-ef01.sh-lab-1234.kombify.me",
		"sh-lab-1234-web-abcd.kombify.me",
		"sub." + zoneRef,
		svcName + ".sh-lab-1234.other.kombify.me",
		"paperwork-EF01.sh-lab-1234.kombify.me",
		"paperwork-ef0.sh-lab-1234.kombify.me",
		"paperwork-ef012.sh-lab-1234.kombify.me",
		svcName + ".-sh-lab.kombify.me",
		svcName + ".sh-lab-.kombify.me",
		svcName + ".sh-lab-1234.example.com",
	} {
		row := baseRow
		row.Me.Ref = rejected
		if paperworkRouteReady(row) {
			t.Fatalf("paperworkRouteReady admitted rejected ref %q", rejected)
		}
		if proof, err := me.VerifyPaperworkRoute(context.Background(), row, now); proof != nil || err != nil {
			t.Fatalf("VerifyPaperworkRoute(%q) = (%+v, %v), want (nil, nil)", rejected, proof, err)
		}
	}
	if len(gotRoutes) != 3 {
		t.Fatalf("rejected refs must not query Me upstream, got routes %v", gotRoutes)
	}
}
