package routes

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/workerauth"
)

const guardTestHost = "http://example.com"

type guardHarness struct {
	t       *testing.T
	store   *controlplane.MemoryStore
	handler workerRouteHandlers
}

func newGuardHarness(t *testing.T) *guardHarness {
	t.Helper()
	store := controlplane.NewMemoryStore()
	return &guardHarness{t: t, store: store, handler: workerRouteHandlers{
		wst: store, serverStore: store, registryStore: store, rilStore: store, identityStore: store,
	}}
}

type guardReply struct {
	Code int
	Data map[string]any
	Err  struct {
		Code    string
		Reason  string
		Details map[string]any
	}
}

func decodeReply(t *testing.T, recorder *httptest.ResponseRecorder) guardReply {
	t.Helper()
	var envelope struct {
		Data  map[string]any `json:"data"`
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if recorder.Body.Len() > 0 {
		if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
		}
	}
	reply := guardReply{Code: recorder.Code, Data: envelope.Data}
	reply.Err.Code, reply.Err.Details = envelope.Error.Code, envelope.Error.Details
	reply.Err.Reason, _ = envelope.Error.Details["reason"].(string)
	return reply
}

func (g *guardHarness) call(handle func(*httpx.Event) error, method, path, body string, headers map[string]string) guardReply {
	g.t.Helper()
	event, recorder := workerRouteTestEvent(method, path, body)
	id := strings.Split(strings.TrimPrefix(path, "/api/v1/workers/"), "/")[0]
	event.Request.SetPathValue("id", id)
	event.Request.Header.Set("X-Kombify-Tenant-ID", "tenant-1")
	for name, value := range headers {
		event.Request.Header.Set(name, value)
	}
	if err := handle(event); err != nil {
		g.t.Fatalf("%s %s: %v", method, path, err)
	}
	return decodeReply(g.t, recorder)
}

func guardProof(t *testing.T, key ed25519.PrivateKey, method, path, accessToken string, now time.Time) string {
	t.Helper()
	proof, err := guardidentity.SignProof(key, guardidentity.ProofInput{
		Method: method, URL: guardTestHost + path, AccessToken: accessToken, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

func newGuardKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	key, err := guardidentity.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// register redeems a pairing capability with a host key and returns the worker
// id and the credential the control plane issued.
func (g *guardHarness) register(rawToken, attempt string, key ed25519.PrivateKey) (string, string, guardReply) {
	g.t.Helper()
	jwk, _ := json.Marshal(guardidentity.PublicJWK(key))
	body := `{"token":"` + rawToken + `","hostname":"node-1","os":"linux","arch":"amd64","guard_public_key":` + string(jwk) + `,"attempt_id":"` + attempt + `"}`
	reply := g.registerWithProof(rawToken, body, guardProof(g.t, key, http.MethodPost, "/api/v1/workers/register", rawToken, time.Now()))
	if reply.Code != http.StatusOK {
		return "", "", reply
	}
	return reply.Data["worker_id"].(string), reply.Data["agent_token"].(string), reply
}

func (g *guardHarness) registerWithProof(rawToken, body, proof string) guardReply {
	g.t.Helper()
	headers := map[string]string{}
	if proof != "" {
		headers["DPoP"] = proof
	}
	return g.call(g.handler.register, http.MethodPost, "/api/v1/workers/register", body, headers)
}

// A stolen capability cannot enrol a host key its thief does not hold: the
// registration must carry a proof from that key, bound to this capability.
func TestGuardRegistrationRequiresProofOfHostKeyPossessionForThisCapability(t *testing.T) {
	g := newGuardHarness(t)
	victim, thief := newGuardKey(t), newGuardKey(t)
	raw := g.pairing()
	jwk, _ := json.Marshal(guardidentity.PublicJWK(victim))
	body := `{"token":"` + raw + `","hostname":"node-1","os":"linux","arch":"amd64","guard_public_key":` + string(jwk) + `,"attempt_id":"attempt-0123456789ab"}`

	for name, proof := range map[string]string{
		"no proof":         "",
		"other key":        guardProof(t, thief, http.MethodPost, "/api/v1/workers/register", raw, time.Now()),
		"other capability": guardProof(t, victim, http.MethodPost, "/api/v1/workers/register", g.pairing(), time.Now()),
	} {
		if reply := g.registerWithProof(raw, body, proof); reply.Code != http.StatusUnauthorized {
			t.Fatalf("%s: registration answered %d, want 401", name, reply.Code)
		}
	}
	if _, _, reply := g.register(raw, "attempt-0123456789ab", victim); reply.Code != http.StatusOK {
		t.Fatalf("the capability must stay redeemable by the key holder after refused attempts, got %d", reply.Code)
	}
}

func (g *guardHarness) pairing() string {
	g.t.Helper()
	raw, hash, err := pairingtoken.Generate("tenant-1")
	if err != nil {
		g.t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if _, err := g.store.UpsertPairingToken(g.t.Context(), controlplane.PairingToken{
		ID: "pairing-" + hash[:8], TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1",
		TokenHash: hash, Status: "active", ExpiresAt: &expires,
	}); err != nil {
		g.t.Fatal(err)
	}
	return raw
}

func (g *guardHarness) exchange(id, credential string, key ed25519.PrivateKey, now time.Time) guardReply {
	path := "/api/v1/workers/" + id + "/identity/token"
	return g.call(g.handler.workerIdentityToken, http.MethodPost, path, "", map[string]string{
		"Authorization": "Bearer " + credential,
		"DPoP":          guardProof(g.t, key, http.MethodPost, path, "", now),
	})
}

func (g *guardHarness) heartbeat(id string, headers map[string]string) guardReply {
	path := "/api/v1/workers/" + id + "/heartbeat"
	body := `{"source_epoch":"guard-identity","source_sequence":` + "1" + `,"observed_at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}`
	return g.call(g.handler.heartbeat, http.MethodPost, path, body, headers)
}

func (g *guardHarness) keyBoundHeartbeat(id, accessToken string, key ed25519.PrivateKey, proofPath string, now time.Time) guardReply {
	path := "/api/v1/workers/" + id + "/heartbeat"
	if proofPath == "" {
		proofPath = path
	}
	return g.heartbeat(id, map[string]string{
		"Authorization": "DPoP " + accessToken,
		"DPoP":          guardProof(g.t, key, http.MethodPost, proofPath, accessToken, now),
	})
}

func TestGuardHostKeyDeniesCopiedCredentialAndForgedOrReplayedProofs(t *testing.T) {
	g := newGuardHarness(t)
	key := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", key)
	if id == "" || credential == "" {
		t.Fatal("registration did not issue a worker credential")
	}

	// The copied bearer credential alone no longer authenticates the worker.
	if reply := g.heartbeat(id, map[string]string{"Authorization": "Bearer " + credential}); reply.Code != http.StatusUnauthorized || reply.Err.Code != guardidentity.CodeProofInvalid {
		t.Fatalf("bearer-only heartbeat = %d %s, want %s", reply.Code, reply.Err.Code, guardidentity.CodeProofInvalid)
	}
	// A proof signed by another key cannot confirm or exchange.
	if reply := g.exchange(id, credential, newGuardKey(t), time.Now()); reply.Err.Reason != guardidentity.ReasonKeyMismatch {
		t.Fatalf("foreign key exchange = %d %+v", reply.Code, reply.Err)
	}
	// The host key plus the credential mint a key-bound access token.
	exchange := g.exchange(id, credential, key, time.Now())
	if exchange.Code != http.StatusOK || exchange.Data["identity_state"] != controlplane.WorkerIdentityBound {
		t.Fatalf("exchange = %d %+v", exchange.Code, exchange.Data)
	}
	token := exchange.Data["access_token"].(string)
	if reply := g.keyBoundHeartbeat(id, token, key, "", time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("key-bound heartbeat = %d %+v", reply.Code, reply.Err)
	}
	// Replay: the same proof is refused.
	replayed := guardProof(t, key, http.MethodPost, "/api/v1/workers/"+id+"/heartbeat", token, time.Now())
	first := g.heartbeat(id, map[string]string{"Authorization": "DPoP " + token, "DPoP": replayed})
	second := g.heartbeat(id, map[string]string{"Authorization": "DPoP " + token, "DPoP": replayed})
	if first.Code != http.StatusOK || second.Err.Code != guardidentity.CodeProofReplayed {
		t.Fatalf("replay: first %d, second %d %s", first.Code, second.Code, second.Err.Code)
	}
	// A stolen access token without the key is useless: a proof for another
	// endpoint, another key or a stale clock is refused.
	for name, reply := range map[string]guardReply{
		"wrong endpoint": g.keyBoundHeartbeat(id, token, key, "/api/v1/workers/"+id+"/inventory", time.Now()),
		"other key":      g.keyBoundHeartbeat(id, token, newGuardKey(t), "", time.Now()),
		"stale proof":    g.keyBoundHeartbeat(id, token, key, "", time.Now().Add(-5*time.Minute)),
	} {
		if reply.Code != http.StatusUnauthorized || reply.Err.Code != guardidentity.CodeProofInvalid {
			t.Fatalf("%s = %d %s, want %s", name, reply.Code, reply.Err.Code, guardidentity.CodeProofInvalid)
		}
	}
	// An expired access token is reported as such so the Guard re-exchanges.
	expired, _, err := guardidentity.IssueAccessToken(g.handler.guardAccessSecret(), guardidentity.AccessClaims{
		TenantID: "tenant-1", WorkerID: id, JKT: mustThumbprint(t, key), Cred: "x",
	}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if reply := g.keyBoundHeartbeat(id, expired, key, "", time.Now()); reply.Err.Code != guardidentity.CodeTokenExpired {
		t.Fatalf("expired token = %d %s", reply.Code, reply.Err.Code)
	}
}

func mustThumbprint(t *testing.T, key ed25519.PrivateKey) string {
	t.Helper()
	thumbprint, err := guardidentity.PublicJWK(key).Thumbprint()
	if err != nil {
		t.Fatal(err)
	}
	return thumbprint
}

func TestRevokedGuardIdentityStopsAuthenticatingImmediately(t *testing.T) {
	g := newGuardHarness(t)
	key := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", key)
	token := g.exchange(id, credential, key, time.Now()).Data["access_token"].(string)
	if reply := g.keyBoundHeartbeat(id, token, key, "", time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("heartbeat before revoke = %d", reply.Code)
	}
	if err := g.store.RevokeWorkerIdentity(t.Context(), "tenant-1", id, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The still-valid access token and credential are both refused at once.
	if reply := g.keyBoundHeartbeat(id, token, key, "", time.Now()); reply.Code != http.StatusForbidden || reply.Err.Code != guardidentity.CodeIdentityRevoked {
		t.Fatalf("revoked heartbeat = %d %s", reply.Code, reply.Err.Code)
	}
	if reply := g.exchange(id, credential, key, time.Now()); reply.Err.Code != guardidentity.CodeIdentityRevoked {
		t.Fatalf("revoked exchange = %d %s", reply.Code, reply.Err.Code)
	}
}

// Access tokens are signed with a key derived for that purpose, so the base
// worker secret (which, until the dedicated secret is provisioned, is also the
// platform service secret) cannot mint one: a token signed with the raw secret
// is refused even for a worker that has a bound key (F-11).
func TestGuardAccessTokenCannotBeMintedFromTheBaseSecret(t *testing.T) {
	t.Setenv("HOMELAB_WORKER_AGENT_TOKEN_SECRET", "base-worker-secret")
	g := newGuardHarness(t)
	g.handler.credentialSecret = workerauth.SecretFromEnv()
	key := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", key)
	jwk, _ := guardidentity.ParseJWK(mustJSON(t, guardidentity.PublicJWK(key)))
	thumbprint, _ := jwk.Thumbprint()
	claims := guardidentity.AccessClaims{
		TenantID: "tenant-1", WorkerID: id, JKT: thumbprint, Cred: guardidentity.CredentialFingerprint(workerauth.SHA256Hex(credential)),
	}
	forged, _, err := guardidentity.IssueAccessToken(workerauth.SecretFromEnv(), claims, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if reply := g.keyBoundHeartbeat(id, forged, key, "", time.Now()); reply.Code == http.StatusOK {
		t.Fatalf("a token signed with the base secret authenticated the worker: %+v", reply)
	}
	genuine, _, _ := guardidentity.IssueAccessToken(g.handler.guardAccessSecret(), claims, time.Now())
	if reply := g.keyBoundHeartbeat(id, genuine, key, "", time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("the derived-key token was refused: %d %+v", reply.Code, reply.Err)
	}
}

// leasePairing records a lease-bound pairing capability, the shape both the
// managed provisioning and the managed Guard re-enrollment
// (guardbootstrap.IssueReenrollCapability) mint.
func (g *guardHarness) leasePairing(leaseID, source string) string {
	g.t.Helper()
	raw, hash, err := pairingtoken.Generate("tenant-1")
	if err != nil {
		g.t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if _, err := g.store.UpsertPairingToken(g.t.Context(), controlplane.PairingToken{
		ID: "pairing-" + hash[:8], TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1",
		TokenHash: hash, Status: "active", ExpiresAt: &expires,
		Metadata: map[string]any{"lease_id": leaseID, "source": source},
	}); err != nil {
		g.t.Fatal(err)
	}
	return raw
}
