package guardreach

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/kombifyme"
)

func TestManagedRestartEligibilityUsesBoundFreshDecision(t *testing.T) {
	t.Setenv("SERVICE_AUTH_ED25519_PRIVATE_KEY", "")
	var ids []string
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var body struct{ Operation, ServerID, RequestID string }
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != rilAuthorityPath ||
			body.Operation != "managed-restart-eligibility" || body.ServerID != "node" || body.RequestID == "" {
			t.Errorf("wrong request: %s %s %#v", r.Method, r.URL.Path, body)
			return
		}
		ids = append(ids, body.RequestID)
		parts := strings.Split(r.Header.Get(servicecall.HeaderServiceAuth), ".")
		if len(parts) != 3 {
			t.Error("missing service assertion")
			return
		}
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Error(err)
			return
		}
		var claims gatewayClaims
		if err := json.Unmarshal(payload, &claims); err != nil {
			t.Error(err)
			return
		}
		hash := sha256.Sum256(raw)
		if claims.Scope != "ril-authority:managed-restart-eligibility" || claims.OnBehalfOf == nil ||
			claims.OnBehalfOf.Sub != "owner" || claims.OnBehalfOf.OrgID != "usr:owner" ||
			claims.RequestBinding.Method != "POST" || claims.RequestBinding.RequestURI != rilAuthorityPath ||
			claims.RequestBinding.BodySHA256 != fmt.Sprintf("%x", hash) {
			t.Error("service assertion does not bind owner, tenant, scope and request")
			return
		}
		w.WriteHeader(statusCode)
		_ = json.NewEncoder(w).Encode(map[string]any{"schemaVersion": managedEligibilitySchema,
			"ownerSubject": "owner", "tenantId": "usr:owner", "serverId": "node", "requestId": body.RequestID,
			"eligible": true, "expiresAt": time.Now().Unix() + 10})
	}))
	defer srv.Close()
	g := &Gateway{base: srv.URL, secret: "isolated-test-key", http: srv.Client()}
	for range 2 {
		ok, err := g.ManagedRestartEligible(context.Background(), "owner", "usr:owner", "node")
		if err != nil || !ok {
			t.Fatalf("valid decision refused: %v", err)
		}
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatal("requests did not use unique identifiers")
	}
	statusCode = http.StatusCreated
	if _, err := g.ManagedRestartEligible(context.Background(), "owner", "usr:owner", "node"); err == nil {
		t.Fatal("unexpected success status accepted")
	}
}

func TestManagedRestartEligibilityRejectsAlteredResponses(t *testing.T) {
	started := time.Unix(1800000000, 0)
	makeBody := func(owner, tenant, server, id string, eligible any, expiry int64) []byte {
		raw, _ := json.Marshal(map[string]any{"schemaVersion": managedEligibilitySchema, "ownerSubject": owner,
			"tenantId": tenant, "serverId": server, "requestId": id, "eligible": eligible, "expiresAt": expiry})
		return raw
	}
	accept := makeBody("owner", "usr:owner", "node", "id", true, started.Unix()+10)
	reject := makeBody("owner", "usr:owner", "node", "id", false, started.Unix()+10)
	if yes, err := parseManagedRestartEligibility(accept, "owner", "usr:owner", "node", "id", started, started); err != nil || !yes {
		t.Fatal("positive answer", err)
	}
	if yes, err := parseManagedRestartEligibility(reject, "owner", "usr:owner", "node", "id", started, started); err != nil || yes {
		t.Fatal("negative answer", err)
	}
	cases := [][]byte{
		makeBody("other", "usr:owner", "node", "id", true, started.Unix()+10),
		makeBody("owner", "usr:other", "node", "id", true, started.Unix()+10),
		makeBody("owner", "usr:owner", "other", "id", true, started.Unix()+10),
		makeBody("owner", "usr:owner", "node", "other", true, started.Unix()+10),
		makeBody("owner", "usr:owner", "node", "id", nil, started.Unix()+10),
		makeBody("owner", "usr:owner", "node", "id", true, started.Unix()),
		makeBody("owner", "usr:owner", "node", "id", true, started.Unix()+16),
		[]byte(strings.Replace(string(accept), "\"eligible\"", "\"ELIGIBLE\"", 1)),
		[]byte(strings.TrimSuffix(string(accept), "}") + ",\"extra\":true}"),
		[]byte(strings.TrimSuffix(string(accept), "}") + ",\"eligible\":true}"),
		append(accept, []byte(` {}`)...),
	}
	for i, raw := range cases {
		if _, err := parseManagedRestartEligibility(raw, "owner", "usr:owner", "node", "id", started, started); err == nil {
			t.Fatalf("case %d accepted malformed, changed or stale answer", i)
		}
	}
}

func TestRILDecisionDenialReasonRemainsBounded(t *testing.T) {
	denial := parseGatewayDenial(403, []byte(`{"allowed":false,"reason":"ril_decision_not_allowed"}`))
	if denial.Status != 403 || denial.ReasonCode != "ril_decision_not_allowed" {
		t.Fatal("canonical RIL denial was not preserved")
	}
	denial = parseGatewayDenial(403, []byte(`{"allowed":false,"reason":"ril_recovery_owner_denied"}`))
	if denial.Status != 403 || denial.ReasonCode != "ril_recovery_owner_denied" {
		t.Fatal("canonical RIL recovery owner denial was not preserved")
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

func TestProjectProxmoxHomeGraphUsesBoundServiceAuth(t *testing.T) {
	t.Setenv("SERVICE_AUTH_ED25519_PRIVATE_KEY", "")
	var gotPath, gotMethod string
	var gotPayload ProxmoxHomeGraphPayload
	var gotClaims gatewayClaims
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		gotMethod = r.Method
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if err := json.Unmarshal(raw, &gotPayload); err != nil {
			t.Errorf("unmarshal body: %v", err)
			return
		}
		parts := strings.Split(r.Header.Get(servicecall.HeaderServiceAuth), ".")
		if len(parts) != 3 {
			t.Errorf("missing service auth token")
			return
		}
		claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil || json.Unmarshal(claimBytes, &gotClaims) != nil {
			t.Errorf("decode service auth claims: %v", err)
			return
		}
		wantHash := fmt.Sprintf("%x", sha256.Sum256(raw))
		if gotClaims.RequestBinding.BodySHA256 != wantHash ||
			gotClaims.RequestBinding.Method != http.MethodPost ||
			gotClaims.RequestBinding.RequestURI != ProxmoxHomeGraphPath {
			t.Errorf("request binding mismatch: %+v", gotClaims.RequestBinding)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ProxmoxHomeGraphResult{
			Schema:        "kombify.home_graph.proxmox_projection_result.v1",
			Status:        "projected",
			SpacesUpdated: 1,
			Results: []ProxmoxHomeGraphSpaceResult{{
				SpaceID:             "spc_aaaaaaaaaaaaaaaaaaaaaaaa",
				Revision:            2,
				HostDeviceID:        "hdv_111111111111111111111111",
				HostAction:          "created",
				GuestDevicesCreated: 2,
				PartOfCreated:       2,
			}},
		})
	}))
	defer srv.Close()

	gw, err := NewGateway(GatewayConfig{BaseURL: srv.URL, Secret: "0123456789abcdef0123456789abcdef", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	res, err := gw.ProjectProxmoxHomeGraph(context.Background(), "auth0|owner1", "usr:auth0|owner1", ProxmoxHomeGraphPayload{
		SnapshotComplete: true,
		Host: ProxmoxHomeGraphHost{
			ServerID:      "srv_pve_1",
			Name:          "pve-home",
			ConnectNodeID: "tsn_01JABCDEFGHJKMNPQRSTVWXYZ1",
			PVENode:       "pve",
		},
		Guests: []ProxmoxHomeGraphGuest{
			{GuestID: 100, Name: "kombify-vm", Management: "managed", ServerID: "srv_vm_100"},
			{GuestID: 101, Name: "legacy-nas", Management: "observed", Status: "stopped"},
		},
	})
	if err != nil {
		t.Fatalf("ProjectProxmoxHomeGraph: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != ProxmoxHomeGraphPath {
		t.Fatalf("unexpected request %s %s", gotMethod, gotPath)
	}
	if gotClaims.Iss != "kombify-homelab" || gotClaims.Aud != "kombify-gateway" ||
		gotClaims.Svc != "homelab" || gotClaims.Scope != ProxmoxHomeGraphScope ||
		gotClaims.OnBehalfOf == nil || gotClaims.OnBehalfOf.Sub != "auth0|owner1" ||
		gotClaims.OnBehalfOf.OrgID != "usr:auth0|owner1" || gotClaims.JTI == "" ||
		gotClaims.Exp-gotClaims.Iat > 60 {
		t.Fatalf("unexpected claims: %+v", gotClaims)
	}
	if gotPayload.Schema != ProxmoxHomeGraphSchema || !gotPayload.SnapshotComplete || len(gotPayload.Guests) != 2 {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	if res == nil || res.Status != "projected" || res.SpacesUpdated != 1 || len(res.Results) != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if _, err := gw.ProjectProxmoxHomeGraph(context.Background(), "", "usr:auth0|owner1", ProxmoxHomeGraphPayload{}); err == nil {
		t.Fatal("expected error for missing owner subject")
	}
	if _, err := gw.ProjectProxmoxHomeGraph(context.Background(), "auth0|owner1", "", ProxmoxHomeGraphPayload{}); err == nil {
		t.Fatal("expected error for missing connect tenant")
	}
}

func TestParseSignInOriginFailClosed(t *testing.T) {
	const keyBoundOrigin = "https://h7e02c81e088e35b01b70c900.kombifyid.com"
	for _, valid := range []string{
		keyBoundOrigin,
		"https://id.homelab.example.com",
		"https://id.example.org",
	} {
		got, ok := ParseSignInOrigin(valid)
		if !ok || got != valid {
			t.Fatalf("ParseSignInOrigin(%q) = (%q, %v), want (%q, true)", valid, got, ok, valid)
		}
	}

	for _, invalid := range []string{
		"",
		" " + keyBoundOrigin,
		keyBoundOrigin + " ",
		"http://h7e02c81e088e35b01b70c900.kombifyid.com",
		keyBoundOrigin + "/",
		keyBoundOrigin + "/device/kombify/callback",
		keyBoundOrigin + ":443",
		keyBoundOrigin + ":8443",
		keyBoundOrigin + "?a=1",
		keyBoundOrigin + "#frag",
		"https://user@h7e02c81e088e35b01b70c900.kombifyid.com",
		keyBoundOrigin + ".",
		// D-2026-12-17-01: only h{24 lowercase hex} directly under kombifyid.com; no kombify.me.
		"https://kombifyid.com",
		"https://id.myhome.kombifyid.com",
		"https://id.h7e02c81e088e35b01b70c900.kombifyid.com",
		"https://h7e02c81e088e35b01b70c90.kombifyid.com",
		"https://h7e02c81e088e35b01b70c9000.kombifyid.com",
		"https://h7e02c81e088e35b01b70c90g.kombifyid.com",
		"https://H7E02C81E088E35B01B70C900.kombifyid.com",
		"https://kombify.me",
		"https://id.home.kombify.me",
		"https://id.myhome.kombify.me",
		// Local-only, IP literals, reserved zones, and kombify control-plane domains.
		"https://127.0.0.1",
		"https://[::1]",
		"https://localhost",
		"https://id.lab.home",
		"https://id.lab.local",
		"https://id.lab.localdomain",
		"https://id.lab.lan",
		"https://id.lab.internal",
		"https://id.lab.home.arpa",
		"https://id.lab.test",
		"https://id.lab.invalid",
		"https://id.lab.example",
		"https://id.lab.onion",
		"https://id.lab.alt",
		"https://id.lab.arpa",
		"https://login.kombify.io",
		"https://kombify.io",
		"https://api.kombify.dev",
		"https://tools.kombify.space",
		"https://homelab",
		"https://id.example.com-",
	} {
		if got, ok := ParseSignInOrigin(invalid); ok || got != "" {
			t.Fatalf("ParseSignInOrigin(%q) = (%q, %v), want (\"\", false)", invalid, got, ok)
		}
	}
}

func TestPutNodeSignInOriginContract(t *testing.T) {
	t.Setenv("SERVICE_AUTH_ED25519_PRIVATE_KEY", "")
	const signInOrigin = "https://h7e02c81e088e35b01b70c900.kombifyid.com"
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
			return
		}
		bodies = append(bodies, body)
		resp := map[string]any{
			"node_id": "tsn_01JABCDEFGHJKMNPQRSTVWXYZ1",
			"status":  "active",
			"guard":   map[string]any{"binding_generation": 1},
		}
		if origin, ok := body["signin_origin"].(string); ok {
			resp["signin_origin"] = origin
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	gw, err := NewGateway(GatewayConfig{BaseURL: srv.URL, Secret: "0123456789abcdef0123456789abcdef", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	base := NodeUpsert{
		OwnerSubject:    "auth0|owner1",
		ConnectTenantID: "usr:auth0|owner1",
		HostProof:       "proof.jwt.sig",
		KeyThumbprint:   strings.Repeat("a", 43),
		DisplayName:     "Home Node",
		StackID:         "stack-1",
		Placement:       "byo",
	}

	// Valid signin_origin is sent and echoed back on Node.SignInOrigin.
	withOrigin := base
	withOrigin.SignInOrigin = signInOrigin
	node, err := gw.PutNode(context.Background(), withOrigin)
	if err != nil {
		t.Fatalf("PutNode with valid signin_origin: %v", err)
	}
	if node.SignInOrigin != signInOrigin {
		t.Fatalf("node.SignInOrigin = %q, want %q", node.SignInOrigin, signInOrigin)
	}
	if bodies[0]["signin_origin"] != signInOrigin {
		t.Fatalf("wire signin_origin = %v, want %q", bodies[0]["signin_origin"], signInOrigin)
	}

	// Empty SignInOrigin omits the signin_origin wire field.
	node, err = gw.PutNode(context.Background(), base)
	if err != nil {
		t.Fatalf("PutNode without signin_origin: %v", err)
	}
	if node.SignInOrigin != "" {
		t.Fatalf("node.SignInOrigin = %q, want empty", node.SignInOrigin)
	}
	if _, present := bodies[1]["signin_origin"]; present {
		t.Fatalf("wire payload unexpectedly included signin_origin: %#v", bodies[1])
	}

	// ClearSignInOrigin sends explicit `"signin_origin": null` on the wire.
	clearReq := base
	clearReq.ClearSignInOrigin = true
	node, err = gw.PutNode(context.Background(), clearReq)
	if err != nil {
		t.Fatalf("PutNode with ClearSignInOrigin: %v", err)
	}
	if node.SignInOrigin != "" {
		t.Fatalf("node.SignInOrigin after clear = %q, want empty", node.SignInOrigin)
	}
	if val, present := bodies[2]["signin_origin"]; !present || val != nil {
		t.Fatalf("wire clear payload signin_origin = (%#v, present=%v), want (nil, true)", val, present)
	}

	// Setting both SignInOrigin and ClearSignInOrigin fails closed before hitting Gateway.
	both := base
	both.SignInOrigin = signInOrigin
	both.ClearSignInOrigin = true
	if _, err := gw.PutNode(context.Background(), both); !errors.Is(err, ErrSignInOriginInvalid) {
		t.Fatalf("PutNode(both set and clear) err = %v, want ErrSignInOriginInvalid", err)
	}

	// Invalid signin_origin fails closed before hitting Gateway.
	for _, bad := range []string{
		"https://id.lab.home",
		"https://id.myhome.kombify.me",
		"https://login.kombify.io",
		"https://id.h7e02c81e088e35b01b70c900.kombifyid.com",
	} {
		invalid := base
		invalid.SignInOrigin = bad
		if _, err := gw.PutNode(context.Background(), invalid); !errors.Is(err, ErrSignInOriginInvalid) {
			t.Fatalf("PutNode(%q) err = %v, want ErrSignInOriginInvalid", bad, err)
		}
	}
	if len(bodies) != 3 {
		t.Fatalf("invalid PutNode calls hit upstream: got %d requests, want 3", len(bodies))
	}
}

type fakeSignInConnect struct {
	puts         []NodeUpsert
	revokes      int
	storedOrigin string
	echoOverride *string
}

func (f *fakeSignInConnect) PutNode(_ context.Context, in NodeUpsert) (*Node, error) {
	f.puts = append(f.puts, in)
	switch {
	case in.ClearSignInOrigin:
		f.storedOrigin = ""
	case in.SignInOrigin != "":
		f.storedOrigin = in.SignInOrigin
	}
	echo := f.storedOrigin
	if f.echoOverride != nil {
		echo = *f.echoOverride
	}
	return &Node{
		NodeID:            "tsn_01JABCDEFGHJKMNPQRSTVWXYZ1",
		Status:            "active",
		BindingGeneration: 1,
		SignInOrigin:      echo,
	}, nil
}

func (f *fakeSignInConnect) RevokeNode(context.Context, string, string, string, string) (*Node, error) {
	f.revokes++
	return &Node{NodeID: "tsn_01JABCDEFGHJKMNPQRSTVWXYZ1", Status: "revoked"}, nil
}

func (f *fakeSignInConnect) Revocations(context.Context, int64, int) (*RevocationPage, error) {
	return &RevocationPage{}, nil
}

type fakeSignInMe struct{}

func (fakeSignInMe) EnsureRoute(context.Context, kombifyme.ManagedAddress, string, string, string, RoutePlacement, time.Time) (Route, error) {
	return Route{}, nil
}
func (fakeSignInMe) RegisterServer(context.Context, MeRegistration) error              { return nil }
func (fakeSignInMe) RevokeServer(context.Context, string, string, string) error        { return nil }
func (fakeSignInMe) DeregisterBinding(context.Context, kombifyme.ManagedAddress) error { return nil }

type fakeSignInIdentities struct{ subject Subject }

func (f fakeSignInIdentities) Resolve(context.Context, string, string, string) (Subject, error) {
	return f.subject, nil
}

type fakeSignInRevoker struct{}

func (fakeSignInRevoker) RevokeGuardAccess(context.Context, string, string, time.Time) error {
	return nil
}

type stubSignInHomelabStore struct {
	controlplane.HomelabStore
	homelab *controlplane.Homelab
}

func (s stubSignInHomelabStore) GetHomelabByOwner(context.Context, string, string) (*controlplane.Homelab, error) {
	if s.homelab == nil {
		return nil, controlplane.ErrNotFound
	}
	return s.homelab, nil
}

type countingSignInOrigins struct {
	inner SignInOrigins
	calls int
}

func (c *countingSignInOrigins) SignInOrigin(ctx context.Context, row Row) (string, error) {
	c.calls++
	return c.inner.SignInOrigin(ctx, row)
}

type noopAgentLinkDelivery struct{}

func (noopAgentLinkDelivery) LinkedMembers(context.Context, Row) ([]AgentLinkMember, error) {
	return nil, nil
}
func (noopAgentLinkDelivery) Install(context.Context, Row, []byte) error { return nil }
func (noopAgentLinkDelivery) Remove(context.Context, Row) error          { return nil }

func TestControlPlaneSignInOriginsAndRefresh(t *testing.T) {
	ctx := context.Background()
	const (
		tenantID  = "usr:auth0|owner1"
		ownerID   = "auth0|owner1"
		workerID  = "worker-1"
		serverID  = "server-1"
		stackID   = "stack-1"
		keyOrigin = "https://h7e02c81e088e35b01b70c900.kombifyid.com"
		ownDomain = "myhome.example.org"
		ownOrigin = "https://id.myhome.example.org"
	)

	// 1. Key derivation from stack_spec_v2.identity.signInOwnerKey matches
	//    kombifyid-signin-name-v1 and fails closed for local-only stacks.
	ownerPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	encodedKey := base64.RawURLEncoding.EncodeToString(ownerPub)
	h := sha256.New()
	h.Write([]byte("kombifyid-signin-name-v1"))
	h.Write([]byte{0})
	h.Write(ownerPub)
	wantDerivedOrigin := "https://h" + hex.EncodeToString(h.Sum(nil)[:12]) + ".kombifyid.com"

	cp := controlplane.NewMemoryStore()
	if _, err := cp.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: stackID, TenantID: tenantID, OwnerSubjectID: ownerID, Name: "home",
		Config: map[string]any{
			"stack_spec_v2": map[string]any{
				"network":  map[string]any{"domain": map[string]any{"base": "home1.kombify.me"}},
				"identity": map[string]any{"signInOwnerKey": encodedKey},
			},
		},
	}); err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	resolver := ControlPlaneSignInOrigins{Stacks: cp, Workers: cp, Homelabs: cp}
	row := Row{TenantID: tenantID, WorkerID: workerID, ServerID: serverID, StackID: stackID, OwnerSubjectID: ownerID}

	got, err := resolver.SignInOrigin(ctx, row)
	if err != nil || got != wantDerivedOrigin {
		t.Fatalf("signInOwnerKey SignInOrigin = (%q, %v), want (%q, nil)", got, err, wantDerivedOrigin)
	}

	// Nit #1: when committed spec carries identity.signInOwnerKey, a Guard
	// cannot substitute a different h<hex>.kombifyid.com origin; matching
	// key-bound origin is accepted.
	otherKeyOrigin := "https://h000000000000000000000000.kombifyid.com"
	if otherKeyOrigin == wantDerivedOrigin {
		otherKeyOrigin = "https://h111111111111111111111111.kombifyid.com"
	}
	if _, err := cp.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "home1.kombify.me", "sign_in_origin_url": otherKeyOrigin}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat mismatch: %v", err)
	}
	if got, err := resolver.SignInOrigin(ctx, row); !errors.Is(err, errSignInOwnerKeyMismatch) || got != "" {
		t.Fatalf("signInOwnerKey Guard mismatch = (%q, %v), want (\"\", errSignInOwnerKeyMismatch)", got, err)
	}
	if _, err := cp.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "home1.kombify.me", "sign_in_origin_url": wantDerivedOrigin}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat match: %v", err)
	}
	if got, err := resolver.SignInOrigin(ctx, row); err != nil || got != wantDerivedOrigin {
		t.Fatalf("signInOwnerKey Guard match = (%q, %v), want (%q, nil)", got, err, wantDerivedOrigin)
	}

	// Local-only stack (lab.home or placement.mode=local-only) fails closed even
	// when signInOwnerKey or Guard sign_in_origin_url is present.
	for name, spec := range map[string]map[string]any{
		"lab.home": {
			"network":  map[string]any{"domain": map[string]any{"base": "lab.home"}},
			"identity": map[string]any{"signInOwnerKey": encodedKey},
		},
		"placement-local-only": {
			"placement": map[string]any{"mode": "local-only"},
			"network":   map[string]any{"domain": map[string]any{"base": ownDomain}},
			"identity":  map[string]any{"signInOwnerKey": encodedKey},
		},
	} {
		localCP := controlplane.NewMemoryStore()
		if _, err := localCP.CreateStack(ctx, controlplane.CreateStackRequest{
			ID: stackID, TenantID: tenantID, OwnerSubjectID: ownerID, Name: name,
			Config: map[string]any{"stack_spec_v2": spec},
		}); err != nil {
			t.Fatalf("CreateStack %s: %v", name, err)
		}
		if _, err := localCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
			ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
			Resources: map[string]any{"deployment": map[string]any{"domain": "home1.kombify.me", "sign_in_origin_url": keyOrigin}},
		}); err != nil {
			t.Fatalf("UpsertWorkerHeartbeat %s: %v", name, err)
		}
		localResolver := ControlPlaneSignInOrigins{Stacks: localCP, Workers: localCP, Homelabs: localCP}
		if got, err := localResolver.SignInOrigin(ctx, row); err != nil || got != "" {
			t.Fatalf("%s SignInOrigin = (%q, %v), want (\"\", nil)", name, got, err)
		}
	}

	// Legacy kombify.me stack without key-bound origin resolves to empty (omitted).
	legacyCP := controlplane.NewMemoryStore()
	if _, err := legacyCP.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: stackID, TenantID: tenantID, OwnerSubjectID: ownerID, Name: "legacy",
		Config: map[string]any{
			"stack_spec_v2": map[string]any{
				"network": map[string]any{"domain": map[string]any{"base": "legacy.kombify.me"}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateStack legacy: %v", err)
	}
	legacyResolver := ControlPlaneSignInOrigins{Stacks: legacyCP, Workers: legacyCP, Homelabs: legacyCP}
	if got, err := legacyResolver.SignInOrigin(ctx, row); err != nil || got != "" {
		t.Fatalf("legacy kombify.me SignInOrigin = (%q, %v), want (\"\", nil)", got, err)
	}

	// Own-domain stack resolves to https://id.<domain>, and Guard-observed
	// key-bound kombifyid.com origin takes precedence once reported.
	ownCP := controlplane.NewMemoryStore()
	if _, err := ownCP.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: stackID, TenantID: tenantID, OwnerSubjectID: ownerID, Name: "own",
		Config: map[string]any{
			"stack_spec_v2": map[string]any{
				"network": map[string]any{"domain": map[string]any{"base": ownDomain}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateStack own: %v", err)
	}
	ownResolver := ControlPlaneSignInOrigins{Stacks: ownCP, Workers: ownCP, Homelabs: ownCP}
	if got, err := ownResolver.SignInOrigin(ctx, row); err != nil || got != ownOrigin {
		t.Fatalf("own-domain SignInOrigin = (%q, %v), want (%q, nil)", got, err, ownOrigin)
	}
	if _, err := ownCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": ownDomain, "sign_in_origin_url": keyOrigin}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat own: %v", err)
	}
	if got, err := ownResolver.SignInOrigin(ctx, row); err != nil || got != keyOrigin {
		t.Fatalf("guard-observed SignInOrigin = (%q, %v), want (%q, nil)", got, err, keyOrigin)
	}

	// 2. End-to-end Service.Exchange refresh lifecycle: initial PutNode runs
	//    before sign_in_origin_url exists, then triggers one refresh once
	//    inventory delivers sign_in_origin_url, then stops requesting proofs.
	guardPub, guardPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey guard: %v", err)
	}
	thumb, err := guardidentity.JWKFromPublic(guardPub).Thumbprint()
	if err != nil {
		t.Fatalf("Thumbprint: %v", err)
	}
	now := time.Unix(1800000000, 0).UTC()
	reachStore := NewMemoryStore()
	reachStore.now = func() time.Time { return now }
	if err := reachStore.Enroll(ctx, Enrollment{
		TenantID: tenantID, WorkerID: workerID, ServerID: serverID, StackID: stackID,
		OwnerSubjectID: ownerID, DisplayName: "Home", Placement: "byo", ConnectTenantID: tenantID,
	}); err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if _, err := reachStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Generation = 1
		r.KeyThumbprint = thumb
		return true
	}); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	connect := &fakeSignInConnect{}
	svc, err := New(Config{
		Store:         reachStore,
		Me:            fakeSignInMe{},
		Connect:       connect,
		Identities:    fakeSignInIdentities{subject: Subject{Found: true, WorkerActive: true, IdentityState: "bound", Thumbprint: thumb}},
		Access:        fakeSignInRevoker{},
		SignInOrigins: legacyResolver,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New service: %v", err)
	}

	mintProof := func(gen int64) string {
		proof, err := guardidentity.SignHostProof(guardPriv, guardidentity.HostProofInput{
			Issuer: workerID, Subject: serverID, TenantID: tenantID,
			Audience: guardidentity.AudienceConnect, Generation: gen, Now: now,
		})
		if err != nil {
			t.Fatalf("SignHostProof: %v", err)
		}
		return proof
	}

	// Step A: initial exchange requests proof; submitting registers without signin_origin.
	doc, err := svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{})
	if err != nil || len(doc.ProofRequests) != 1 {
		t.Fatalf("initial Exchange = (%+v, %v), want 1 proof request", doc, err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil {
		t.Fatalf("initial register Exchange: %v", err)
	}
	if len(connect.puts) != 1 || connect.puts[0].SignInOrigin != "" {
		t.Fatalf("initial PutNode = %+v, want 1 call with empty SignInOrigin", connect.puts)
	}
	if len(doc.ProofRequests) != 0 {
		t.Fatalf("settled Exchange without signin_origin requested proofs: %+v", doc.ProofRequests)
	}

	// Step B: Guard inventory reports key-bound kombifyid.com sign-in origin.
	// Next Exchange requests a Connect proof to push signin_origin to Gateway.
	if _, err := legacyCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "legacy.kombify.me", "sign_in_origin_url": keyOrigin}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat: %v", err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{})
	if err != nil || len(doc.ProofRequests) != 1 {
		t.Fatalf("post-inventory Exchange = (%+v, %v), want 1 refresh proof request", doc, err)
	}

	// Step C: submitting fresh proof registers signin_origin; further exchanges settle.
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil {
		t.Fatalf("refresh register Exchange: %v", err)
	}
	if len(connect.puts) != 2 || connect.puts[1].SignInOrigin != keyOrigin || connect.puts[1].ClearSignInOrigin {
		t.Fatalf("refresh PutNode = %+v, want 2nd call with SignInOrigin=%q", connect.puts, keyOrigin)
	}
	if len(doc.ProofRequests) != 0 {
		t.Fatalf("post-confirm Exchange still requested proofs: %+v", doc.ProofRequests)
	}

	// Step C2 (Important #1): transitioning to local-only (want == "") while
	// Gateway holds keyOrigin triggers a refresh with explicit ClearSignInOrigin
	// (`"signin_origin": null`), then settles with zero further proof requests.
	if _, err := legacyCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "lab.home"}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat local-only: %v", err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{})
	if err != nil || len(doc.ProofRequests) != 1 {
		t.Fatalf("post-local-only Exchange = (%+v, %v), want 1 clear proof request", doc, err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil {
		t.Fatalf("clear register Exchange: %v", err)
	}
	if len(connect.puts) != 3 || connect.puts[2].SignInOrigin != "" || !connect.puts[2].ClearSignInOrigin {
		t.Fatalf("clear PutNode = %+v, want 3rd call with ClearSignInOrigin=true", connect.puts)
	}
	if connect.storedOrigin != "" {
		t.Fatalf("gateway storedOrigin after clear = %q, want empty", connect.storedOrigin)
	}
	if len(doc.ProofRequests) != 0 {
		t.Fatalf("post-clear Exchange still requested proofs: %+v", doc.ProofRequests)
	}

	// Step C3 (Important #1, cold cache via agent-key refresh): after a Homelab
	// restart (empty confirmed cache), a daily agent-key refresh learns
	// Node.SignInOrigin from Gateway's echo and immediately triggers a single
	// explicit null clear when Homelab wants "".
	staleAt := now.Add(-25 * time.Hour)
	if _, err := reachStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Connect = Target{State: TargetRegistered, Generation: 1, Ref: "tsn_01JABCDEFGHJKMNPQRSTVWXYZ1", UpdatedAt: &staleAt}
		return true
	}); err != nil {
		t.Fatalf("seed stale connect row: %v", err)
	}
	coldConnect := &fakeSignInConnect{storedOrigin: keyOrigin}
	coldSvc, err := New(Config{
		Store:         reachStore,
		Me:            fakeSignInMe{},
		Connect:       coldConnect,
		Identities:    fakeSignInIdentities{subject: Subject{Found: true, WorkerActive: true, IdentityState: "bound", Thumbprint: thumb}},
		Access:        fakeSignInRevoker{},
		AgentLinks:    noopAgentLinkDelivery{},
		SignInOrigins: legacyResolver,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New cold service: %v", err)
	}
	// Agent-key refresh proof lands: omits signin_origin, learns Gateway holds
	// keyOrigin, and immediately emits a proof request to clear it.
	doc, err = coldSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil {
		t.Fatalf("cold agent-key refresh Exchange: %v", err)
	}
	if len(coldConnect.puts) != 1 || coldConnect.puts[0].SignInOrigin != "" || coldConnect.puts[0].ClearSignInOrigin {
		t.Fatalf("agent-key refresh PutNode = %+v, want omitted signin_origin", coldConnect.puts)
	}
	if len(doc.ProofRequests) != 1 {
		t.Fatalf("post-agent-key refresh Exchange = %+v, want 1 clear proof request", doc)
	}
	// Follow-up proof sends explicit ClearSignInOrigin=true and settles.
	doc, err = coldSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil {
		t.Fatalf("cold clear Exchange: %v", err)
	}
	if len(coldConnect.puts) != 2 || !coldConnect.puts[1].ClearSignInOrigin || coldConnect.storedOrigin != "" {
		t.Fatalf("cold clear PutNode = %+v storedOrigin=%q, want ClearSignInOrigin=true and empty storedOrigin", coldConnect.puts, coldConnect.storedOrigin)
	}
	if len(doc.ProofRequests) != 0 {
		t.Fatalf("post-cold-clear Exchange still requested proofs: %+v", doc.ProofRequests)
	}

	// Step C4 (Nit #4): caching sent/applied origin (or "" on explicit clear)
	// prevents a reconcile loop even if Gateway echoes a mismatched origin.
	mismatchedEcho := "https://id.other.example.org"
	connect.echoOverride = &mismatchedEcho
	if _, err := legacyCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "legacy.kombify.me", "sign_in_origin_url": keyOrigin}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat restore: %v", err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil || len(doc.ProofRequests) != 0 {
		t.Fatalf("echo-mismatch set Exchange = (%+v, %v), want 0 proof requests (no loop)", doc, err)
	}
	// Also after explicit clear when Gateway echoes stale origin: caches "" and settles.
	if _, err := legacyCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "lab.home"}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat clear loop check: %v", err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	})
	if err != nil || len(doc.ProofRequests) != 0 {
		t.Fatalf("echo-mismatch clear Exchange = (%+v, %v), want 0 proof requests (no loop)", doc, err)
	}
	connect.echoOverride = nil
	// Restore keyOrigin for Step D rebind test.
	if _, err := legacyCP.UpsertWorkerHeartbeat(ctx, controlplane.Worker{
		ID: workerID, TenantID: tenantID, StackID: stackID, OwnerSubjectID: ownerID,
		Resources: map[string]any{"deployment": map[string]any{"domain": "legacy.kombify.me", "sign_in_origin_url": keyOrigin}},
	}); err != nil {
		t.Fatalf("UpsertWorkerHeartbeat rebind prep: %v", err)
	}

	// Step D: higher-generation rebind sends signin_origin again on generation 2.
	putsBeforeRebind := len(connect.puts)
	if _, err := reachStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Generation = 2
		r.Connect = Target{State: TargetPending}
		return true
	}); err != nil {
		t.Fatalf("rebind row: %v", err)
	}
	doc, err = svc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 2, Proof: mintProof(2)}},
	})
	if err != nil {
		t.Fatalf("rebind Exchange: %v", err)
	}
	if len(connect.puts) != putsBeforeRebind+1 || connect.puts[putsBeforeRebind].SignInOrigin != keyOrigin || connect.puts[putsBeforeRebind].ClearSignInOrigin {
		t.Fatalf("rebind PutNode = %+v, want call with SignInOrigin=%q", connect.puts[putsBeforeRebind:], keyOrigin)
	}
	if len(doc.ProofRequests) != 0 {
		t.Fatalf("post-rebind Exchange still requested proofs: %+v", doc.ProofRequests)
	}

	// Step D2 (Nit #2): short-circuit skips SignInOrigins lookups on early-return
	// paths (ProofWanted, RetryAt backoff, PaperworkSignIn revoking, DesiredRevoked)
	// and avoids duplicate lookups within a single proof-submitting Exchange.
	counted := &countingSignInOrigins{inner: legacyResolver}
	countConnect := &fakeSignInConnect{}
	countStore := NewMemoryStore()
	countStore.now = func() time.Time { return now }
	if err := countStore.Enroll(ctx, Enrollment{
		TenantID: tenantID, WorkerID: workerID, ServerID: serverID, StackID: stackID,
		OwnerSubjectID: ownerID, DisplayName: "Home", Placement: "byo", ConnectTenantID: tenantID,
	}); err != nil {
		t.Fatalf("Enroll countStore: %v", err)
	}
	if _, err := countStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Generation = 1
		r.KeyThumbprint = thumb
		return true
	}); err != nil {
		t.Fatalf("seed countStore: %v", err)
	}
	countSvc, err := New(Config{
		Store:         countStore,
		Me:            fakeSignInMe{},
		Connect:       countConnect,
		Identities:    fakeSignInIdentities{subject: Subject{Found: true, WorkerActive: true, IdentityState: "bound", Thumbprint: thumb}},
		Access:        fakeSignInRevoker{},
		SignInOrigins: counted,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New countSvc: %v", err)
	}
	// ProofWanted: Exchange without proof skips SignInOrigins entirely.
	if _, err := countSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{}); err != nil {
		t.Fatalf("countSvc ProofWanted Exchange: %v", err)
	}
	if counted.calls != 0 {
		t.Fatalf("ProofWanted Exchange made %d SignInOrigins calls, want 0", counted.calls)
	}
	// Proof submission does exactly 1 SignInOrigins lookup (reused by document).
	if _, err := countSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	}); err != nil {
		t.Fatalf("countSvc register Exchange: %v", err)
	}
	if counted.calls != 1 {
		t.Fatalf("proof-submitting Exchange made %d SignInOrigins calls, want 1", counted.calls)
	}
	// RetryAt backoff: both registerConnect and document skip SignInOrigins.
	futureRetry := now.Add(time.Minute)
	if _, err := countStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Connect.RetryAt = &futureRetry
		return true
	}); err != nil {
		t.Fatalf("set RetryAt: %v", err)
	}
	counted.calls = 0
	if _, err := countSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	}); err != nil {
		t.Fatalf("backoff Exchange: %v", err)
	}
	if counted.calls != 0 {
		t.Fatalf("RetryAt backoff Exchange made %d SignInOrigins calls, want 0", counted.calls)
	}
	// PaperworkSignIn revoking: skips SignInOrigins.
	if _, err := countStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Connect.RetryAt = nil
		r.PaperworkSignIn = PaperworkSignInProgress{State: "revoking", Generation: 1}
		return true
	}); err != nil {
		t.Fatalf("set PaperworkSignIn revoking: %v", err)
	}
	if _, err := countSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	}); err != nil {
		t.Fatalf("paperwork revoking Exchange: %v", err)
	}
	if counted.calls != 0 {
		t.Fatalf("PaperworkSignIn revoking Exchange made %d SignInOrigins calls, want 0", counted.calls)
	}
	// DesiredRevoked: skips SignInOrigins.
	if _, err := countStore.Update(ctx, tenantID, workerID, func(r *Row) bool {
		r.Desired = DesiredRevoked
		return true
	}); err != nil {
		t.Fatalf("set DesiredRevoked: %v", err)
	}
	if _, err := countSvc.Exchange(ctx, tenantID, workerID, ExchangeRequest{
		Proofs: []ProofSubmission{{Audience: guardidentity.AudienceConnect, Generation: 1, Proof: mintProof(1)}},
	}); err != nil {
		t.Fatalf("revoked Exchange: %v", err)
	}
	if counted.calls != 0 {
		t.Fatalf("DesiredRevoked Exchange made %d SignInOrigins calls, want 0", counted.calls)
	}

	// Step E: cross-owner stack and non-Authority server fail closed.
	crossCP := controlplane.NewMemoryStore()
	if _, err := crossCP.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: stackID, TenantID: tenantID, OwnerSubjectID: "auth0|other", Name: "foreign",
		Config: map[string]any{
			"stack_spec_v2": map[string]any{
				"network": map[string]any{"domain": map[string]any{"base": ownDomain}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateStack cross-owner: %v", err)
	}
	crossResolver := ControlPlaneSignInOrigins{Stacks: crossCP, Workers: crossCP, Homelabs: crossCP}
	if got, err := crossResolver.SignInOrigin(ctx, row); err == nil || got != "" {
		t.Fatalf("cross-owner SignInOrigin = (%q, %v), want error and empty origin", got, err)
	}

	// Non-Authority server in a homelab whose current IdentityAuthority is
	// another server returns empty signin_origin; Authority server with
	// own-domain origin resolves https://id.<domain>; local-only Authority
	// fails closed.
	ownIdentityOrigin, ok := controlplane.HomelabIdentityOriginOf(ownDomain)
	if !ok {
		t.Fatalf("HomelabIdentityOriginOf(%q) failed", ownDomain)
	}
	multiResolver := ControlPlaneSignInOrigins{
		Homelabs: stubSignInHomelabStore{homelab: &controlplane.Homelab{
			ID: "homelab-1", TenantID: tenantID, OwnerSubjectID: ownerID,
			IdentityAuthority: &controlplane.HomelabIdentityAuthority{
				ServerID: "auth-server", StackID: "auth-stack", Origin: ownIdentityOrigin, ObservedAt: now,
			},
		}},
	}
	if got, err := multiResolver.SignInOrigin(ctx, Row{
		TenantID: tenantID, WorkerID: "auth-worker", ServerID: "auth-server", StackID: "auth-stack", OwnerSubjectID: ownerID,
	}); err != nil || got != ownOrigin {
		t.Fatalf("authority fallback SignInOrigin = (%q, %v), want (%q, nil)", got, err, ownOrigin)
	}
	if got, err := multiResolver.SignInOrigin(ctx, Row{
		TenantID: tenantID, WorkerID: workerID, ServerID: serverID, StackID: stackID, OwnerSubjectID: ownerID,
	}); err != nil || got != "" {
		t.Fatalf("non-authority SignInOrigin = (%q, %v), want (\"\", nil)", got, err)
	}
	localAuthorityOrigin, _ := controlplane.HomelabIdentityOriginOf("lab.home")
	localAuthResolver := ControlPlaneSignInOrigins{
		Stacks: ownCP, Workers: ownCP,
		Homelabs: stubSignInHomelabStore{homelab: &controlplane.Homelab{
			ID: "homelab-1", TenantID: tenantID, OwnerSubjectID: ownerID,
			IdentityAuthority: &controlplane.HomelabIdentityAuthority{
				ServerID: serverID, StackID: stackID, Origin: localAuthorityOrigin, ObservedAt: now,
			},
		}},
	}
	if got, err := localAuthResolver.SignInOrigin(ctx, row); err != nil || got != "" {
		t.Fatalf("local-only authority SignInOrigin = (%q, %v), want (\"\", nil)", got, err)
	}
}
