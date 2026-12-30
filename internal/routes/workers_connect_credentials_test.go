package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

const testWorkerCredentialSecret = "test-worker-credential-secret"

func TestWorkerCredentialRotationReplaysAndRejectsStaleGeneration(t *testing.T) {
	t.Setenv("HOMELAB_WORKER_AGENT_TOKEN_SECRET", testWorkerCredentialSecret)
	store := controlplane.NewMemoryStore()
	handler := workerRouteHandlers{wst: store, serverStore: store}
	if _, err := store.UpsertWorkerHeartbeat(t.Context(), controlplane.Worker{
		ID: "runtime-1", TenantID: "tenant-1", StackID: "stack-1",
		OwnerSubjectID: "owner-1", Approved: true,
		Capabilities: map[string]any{"server_id": "server-1", "runtime_agent_id": "runtime-1"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "server-1", TenantID: "tenant-1", StackID: "stack-1",
		OwnerSubjectID: "owner-1", WorkerID: "runtime-1", NodeID: "server-1",
		LifecycleState: string(serverregistry.LifecycleEnrolling),
	}); err != nil {
		t.Fatal(err)
	}
	digest, _ := workerConnectRequestDigest("tenant-1", "owner-1", "server-1", "runtime-1", workerConnectRequest{
		ServerID: "server-1", RuntimeAgentID: "runtime-1", StackID: "stack-1",
		Hostname: "node-1",
	})
	initial, err := handler.ensureWorkerCredential(t.Context(), workerCredentialRequest{
		TenantID: "tenant-1", OwnerID: "owner-1", StackID: "stack-1",
		ServerID: "server-1", RuntimeAgentID: "runtime-1",
		IdempotencyKey: "initial-attempt-0001", RequestDigest: digest,
	})
	if err != nil {
		t.Fatal(err)
	}

	rotate := func(key string, expected int64) (int, map[string]any) {
		t.Helper()
		event, recorder := workerRouteTestEvent(
			http.MethodPost, "/v1/ril/servers/server-1/credential/rotate",
			`{"expected_credential_generation":`+integerString(expected)+`}`,
		)
		event.Request.SetPathValue("id", "server-1")
		event.Request.Header.Set("Idempotency-Key", key)
		event.Request = event.Request.WithContext(identity.NewContext(
			event.Request.Context(), &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"},
		))
		if routeErr := handler.rotateServerCredential(event); routeErr != nil {
			t.Fatalf("rotate route: %v", routeErr)
		}
		var envelope struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(recorder.Body.Bytes(), &envelope)
		return recorder.Code, envelope.Data
	}

	status, rotated := rotate("rotation-attempt-0001", 1)
	rotatedToken, _ := rotated["agent_token"].(string)
	if status != http.StatusOK || rotatedToken == "" || rotatedToken == initial.Token ||
		rotated["credential_generation"] != float64(2) {
		t.Fatalf("rotation response: status=%d data=%#v", status, rotated)
	}
	status, replay := rotate("rotation-attempt-0001", 1)
	if status != http.StatusOK || replay["agent_token"] != rotatedToken ||
		replay["credential_generation"] != float64(2) {
		t.Fatalf("rotation replay: status=%d data=%#v", status, replay)
	}
	status, _ = rotate("rotation-attempt-0001", 2)
	if status != http.StatusConflict {
		t.Fatalf("same rotation key with a different request status = %d, want 409", status)
	}
	status, _ = rotate("rotation-attempt-0002", 1)
	if status != http.StatusConflict {
		t.Fatalf("stale rotation status = %d, want 409", status)
	}
}

func integerString(value int64) string {
	const digits = "0123456789"
	if value == 0 {
		return "0"
	}
	out := make([]byte, 0, 20)
	for value > 0 {
		out = append(out, digits[value%10])
		value /= 10
	}
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return string(out)
}

func TestWorkerConnectForeignServerMatchesMissing(t *testing.T) {
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{ID: "foreign", TenantID: "tenant-1", OwnerSubjectID: "owner-1", LifecycleState: string(serverregistry.LifecyclePlanned)}); err != nil {
		t.Fatal(err)
	}
	connect := func(id string) (int, string) {
		e, recorder := workerRouteTestEvent(http.MethodPost, "/v1/ril/servers/connect", `{"server_id":"`+id+`"}`)
		e.Request.Header.Set("Idempotency-Key", "connect-attempt-0001")
		e.Request = e.Request.WithContext(identity.NewContext(e.Request.Context(), &identity.Identity{UserID: "owner-2", OrgID: "tenant-1"}))
		if err := (workerRouteHandlers{wst: store, serverStore: store}).connectServer(e); err != nil {
			t.Fatal(err)
		}
		return recorder.Code, recorder.Body.String()
	}
	foreignStatus, foreignBody := connect("foreign")
	missingStatus, missingBody := connect("missing")
	if foreignStatus != http.StatusNotFound || foreignStatus != missingStatus || foreignBody != missingBody {
		t.Fatalf("foreign = %d %s, missing = %d %s", foreignStatus, foreignBody, missingStatus, missingBody)
	}
}

type policyMembershipStore struct {
	*controlplane.MemoryStore
	membership *controlplane.Membership
}

func (s policyMembershipStore) GetMembership(context.Context, string, string) (*controlplane.Membership, error) {
	return s.membership, nil
}

func TestTenantPolicyAuthorityStopsForeignReadAndWrite(t *testing.T) {
	tenantguard.Configure(true)
	t.Cleanup(func() { tenantguard.Configure(false) })
	store := policyMembershipStore{MemoryStore: controlplane.NewMemoryStore()}
	call := func(method, tenant string, membership *controlplane.Membership) (int, string) {
		t.Helper()
		store.membership = membership
		e, recorder := workerRouteTestEvent(method, "/api/v1/security-update-policy", `{"tier":"off"}`)
		e.Request = e.Request.WithContext(identity.NewContext(e.Request.Context(), &identity.Identity{UserID: "owner-b", OrgID: tenant}))
		handler := workerRouteHandlers{wst: store}
		if method == http.MethodGet {
			_ = handler.getTenantSecurityUpdatePolicy(e)
		} else {
			_ = handler.setTenantSecurityUpdatePolicy(e)
		}
		return recorder.Code, recorder.Body.String()
	}
	member := &controlplane.Membership{TenantID: "shared", UserID: "owner-b", Status: "active", RoleKey: "member"}
	admin := &controlplane.Membership{TenantID: "shared", UserID: "owner-b", Status: "active", RoleKey: "admin"}
	call(http.MethodPut, "shared", member)
	if policy, _, err := store.SecurityUpdatePolicies(t.Context(), "shared", ""); err != nil || policy != nil {
		t.Fatalf("refused PUT stored policy: %+v err=%v", policy, err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		if status, body := call(method, "usr:owner-b", nil); status != http.StatusOK {
			t.Fatalf("personal %s: %d %s", method, status, body)
		}
		if status, body := call(method, "shared", admin); status != http.StatusOK {
			t.Fatalf("admin %s: %d %s", method, status, body)
		}
		status, body := call(method, "shared", member)
		unknownStatus, unknownBody := call(method, "shared", nil)
		if status != http.StatusNotFound || status != unknownStatus || body != unknownBody {
			t.Fatalf("member %s: %d %s; unknown: %d %s", method, status, body, unknownStatus, unknownBody)
		}
		// A Cloud sign-in membership never brings a role, whatever its stored role_key says.
		cloudAdmin := &controlplane.Membership{TenantID: "shared", UserID: "owner-b", Status: "active", RoleKey: "admin", ProviderKey: "cloud"}
		if status, body := call(method, "shared", cloudAdmin); status != unknownStatus || body != unknownBody {
			t.Fatalf("cloud admin %s: %d %s; unknown: %d %s", method, status, body, unknownStatus, unknownBody)
		}
	}
	before, _, err := store.SecurityUpdatePolicies(t.Context(), "shared", "")
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, "shared", member)
	after, _, err := store.SecurityUpdatePolicies(t.Context(), "shared", "")
	if err != nil || before == nil || after == nil || before.Tier != after.Tier || before.SetBy != after.SetBy {
		t.Fatalf("refused PUT changed policy: before=%+v after=%+v err=%v", before, after, err)
	}
}
