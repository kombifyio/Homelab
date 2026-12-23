package routes

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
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

func TestGuardRepeatedRedemptionNeverActivatesTwoCredentials(t *testing.T) {
	g := newGuardHarness(t)
	key := newGuardKey(t)
	raw := g.pairing()
	id, _, _ := g.register(raw, "attempt-0123456789ab", key)
	if id == "" {
		t.Fatal("first redemption failed")
	}

	// Concurrent repetitions of the same capability, attempt and key: every
	// response carries a credential, but only the last one stored can work.
	var mu sync.Mutex
	credentials := []string{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, credential, reply := g.register(raw, "attempt-0123456789ab", key); reply.Code == http.StatusOK {
				mu.Lock()
				credentials = append(credentials, credential)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(credentials) == 0 {
		t.Fatal("no repetition was answered")
	}
	active := 0
	var confirmed string
	for _, credential := range credentials {
		if g.exchange(id, credential, key, time.Now()).Code == http.StatusOK {
			active++
			confirmed = credential
		}
	}
	if active != 1 {
		t.Fatalf("%d credentials authenticate, want exactly 1", active)
	}
	// After confirmation the capability cannot be redeemed again.
	if _, _, reply := g.register(raw, "attempt-0123456789ab", key); reply.Code != http.StatusUnauthorized {
		t.Fatalf("repeat after confirmation = %d, want 401", reply.Code)
	}
	if g.exchange(id, confirmed, key, time.Now()).Code != http.StatusOK {
		t.Fatal("the confirmed credential stopped working")
	}
	// A different key or attempt cannot take over an unconfirmed redemption.
	other := g.pairing()
	otherID, _, _ := g.register(other, "attempt-aaaaaaaaaaaa", key)
	if otherID == "" {
		t.Fatal("second pairing failed")
	}
	if _, _, reply := g.register(other, "attempt-bbbbbbbbbbbb", key); reply.Code != http.StatusUnauthorized {
		t.Fatalf("different attempt = %d, want 401", reply.Code)
	}
	if _, _, reply := g.register(other, "attempt-aaaaaaaaaaaa", newGuardKey(t)); reply.Code != http.StatusUnauthorized {
		t.Fatalf("different key = %d, want 401", reply.Code)
	}
}

func TestLegacyBearerWorkerKeyIsBoundOnlyWhenTheOwnerOrTheirAgentApprovesIt(t *testing.T) {
	g := newGuardHarness(t)
	const id = "legacy-worker"
	bearer, tokenErr := workerauth.OpaqueToken()
	if tokenErr != nil {
		t.Fatal(tokenErr)
	}
	if _, err := g.store.UpsertWorkerHeartbeat(t.Context(), controlplane.Worker{
		ID: id, TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1", Hostname: "legacy",
		Status: "approved", Approved: true, Capabilities: map[string]any{"server_id": "legacy-server"},
		Resources: map[string]any{"agent_token_sha256": workerauth.SHA256Hex(bearer)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "legacy-server", WorkerID: id, TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1",
		Name: "legacy", LifecycleState: "active", ConnectionState: "connected", HealthState: "healthy",
	}); err != nil {
		t.Fatal(err)
	}
	// Until it binds a key the worker keeps working and is flagged legacy.
	if reply := g.heartbeat(id, map[string]string{"Authorization": "Bearer " + bearer}); reply.Code != http.StatusOK {
		t.Fatalf("legacy heartbeat = %d %+v", reply.Code, reply.Err)
	}

	// A legacy control implementation cannot filter observation from mutation.
	// The installed Guard stays connected without reaching its unsafe poll.
	legacyControl := &unfilteredIdentityTestControl{}
	g.handler.typedControl = legacyControl
	reply := g.call(g.handler.nextTypedCommand, http.MethodPost, "/api/v1/workers/"+id+"/commands/next", `{}`, map[string]string{"Authorization": "Bearer " + bearer})
	if reply.Code != http.StatusNoContent || legacyControl.polled {
		t.Fatalf("legacy observe-only poll = %d, unsafe poll=%v", reply.Code, legacyControl.polled)
	}
	worker, err := g.store.GetWorker(t.Context(), "tenant-1", id)
	if err != nil || worker.Capabilities["identity_binding"] != controlplane.IdentityBindingLegacyBearer {
		t.Fatalf("legacy worker flag = %+v, %v", worker, err)
	}
	if reply := g.exchange(id, bearer, newGuardKey(t), time.Now()); reply.Err.Reason != guardidentity.ReasonIdentityUnbound {
		t.Fatalf("exchange before bind = %d %+v", reply.Code, reply.Err)
	}

	key := newGuardKey(t)
	bind := func(bearerToken string, bindKey ed25519.PrivateKey, proofKey ed25519.PrivateKey) guardReply {
		path := "/api/v1/workers/" + id + "/identity/bind"
		jwk, _ := json.Marshal(guardidentity.PublicJWK(bindKey))
		return g.call(g.handler.workerIdentityBind, http.MethodPost, path,
			`{"public_key":`+string(jwk)+`,"attempt_id":"attempt-0123456789ab"}`, map[string]string{
				"Authorization": "Bearer " + bearerToken,
				"DPoP":          guardProof(t, proofKey, http.MethodPost, path, "", time.Now()),
			})
	}
	if reply := bind(bearer, key, newGuardKey(t)); reply.Err.Reason != guardidentity.ReasonKeyMismatch {
		t.Fatalf("bind without possession = %d %+v", reply.Code, reply.Err)
	}
	stolen, _ := workerauth.OpaqueToken()
	if reply := bind(stolen, key, key); reply.Code != http.StatusUnauthorized {
		t.Fatalf("bind with a wrong credential = %d", reply.Code)
	}
	// Whoever holds the bearer may propose a key, but a proposal binds nothing:
	// the worker stays observe-only on its bearer and the key authenticates
	// nothing until the owner approves that exact key.
	if reply := bind(bearer, key, key); reply.Code != http.StatusAccepted || reply.Data["identity_state"] != controlplane.WorkerIdentityUpgradePending {
		t.Fatalf("bind = %d %+v %+v", reply.Code, reply.Data, reply.Err)
	}
	if reply := g.heartbeat(id, map[string]string{"Authorization": "Bearer " + bearer}); reply.Code != http.StatusOK {
		t.Fatalf("bearer heartbeat while the key is pending = %d %+v", reply.Code, reply.Err)
	}
	if reply := g.exchange(id, bearer, key, time.Now()); reply.Err.Code != guardidentity.CodeIdentityUpgradePending {
		t.Fatalf("exchange before approval = %d %+v", reply.Code, reply.Err)
	}
	attacker := newGuardKey(t)
	if reply := bind(bearer, attacker, attacker); reply.Err.Code != guardidentity.CodeIdentityUpgradePending || reply.Err.Reason != guardidentity.ReasonOtherKeyPending {
		t.Fatalf("a second key while one is pending = %d %+v", reply.Code, reply.Err)
	}

	approve := func(ownerID string, fresh bool, thumbprint string, principal *middleware.StepUpClaims) int {
		h := g.handler
		h.entitlements = stepUpGate{EntitlementGate: selfHostedEntitlementGate{}, fresh: fresh}
		event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/workers/"+id+"/identity/upgrade/approve", ownerID, "tenant-1",
			map[string]any{"key_thumbprint": thumbprint})
		if principal != nil {
			event.Request = event.Request.WithContext(middleware.WithVerifiedStepUp(event.Request.Context(), *principal))
		}
		event.Request.SetPathValue("id", id)
		_ = h.identityUpgradeApprove(event)
		return recorder.Code
	}
	owner := func(ownerID string, fresh bool, thumbprint string) int {
		return approve(ownerID, fresh, thumbprint, nil)
	}
	// The person's own session presents a fresh second factor; an agent the
	// Gateway attested as acting for the person needs none (section 5e).
	agent := &middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "companion-1"}
	jwk, _ := guardidentity.ParseJWK(mustJSON(t, guardidentity.PublicJWK(key)))
	thumbprint, _ := jwk.Thumbprint()
	attackerJWK, _ := guardidentity.ParseJWK(mustJSON(t, guardidentity.PublicJWK(attacker)))
	attackerThumbprint, _ := attackerJWK.Thumbprint()
	if code := owner("owner-2", true, thumbprint); code != http.StatusNotFound {
		t.Fatalf("another owner got %d", code)
	}
	if code := owner("owner-1", false, thumbprint); code != http.StatusForbidden {
		t.Fatalf("approval without a fresh second factor got %d", code)
	}
	// The person's fresh second factor passes the gate and reaches the exact-key
	// check; the key itself is bound below by the agent, because a key binds once.
	if code := owner("owner-1", true, attackerThumbprint); code != http.StatusConflict {
		t.Fatalf("approving a key that is not the pending one got %d", code)
	}
	for _, refused := range []middleware.StepUpClaims{
		{PrincipalType: middleware.PrincipalTypeAgent}, {PrincipalType: "demo", AgentID: "companion-1"},
		{PrincipalType: "machine", AgentID: "companion-1"},
	} {
		if code := approve("owner-1", false, thumbprint, &refused); code != http.StatusForbidden {
			t.Fatalf("%+v approved without a fresh second factor: %d", refused, code)
		}
	}
	if code := approve("owner-2", false, thumbprint, agent); code != http.StatusNotFound {
		t.Fatalf("an agent of another owner got %d", code)
	}
	if code := approve("owner-1", false, attackerThumbprint, agent); code != http.StatusConflict {
		t.Fatalf("an agent approving a key that is not the pending one got %d", code)
	}
	if reply := g.exchange(id, bearer, key, time.Now()); reply.Err.Code != guardidentity.CodeIdentityUpgradePending {
		t.Fatalf("a refused approval bound the key: %d %+v", reply.Code, reply.Err)
	}
	if code := approve("owner-1", false, thumbprint, agent); code != http.StatusOK {
		t.Fatalf("agent approval for the owner got %d", code)
	}

	// Bearer-only requests are denied from now on; a second key cannot bind.
	if reply := g.heartbeat(id, map[string]string{"Authorization": "Bearer " + bearer}); reply.Err.Code != guardidentity.CodeProofInvalid {
		t.Fatalf("bearer after approval = %d %s", reply.Code, reply.Err.Code)
	}
	second := newGuardKey(t)
	if reply := bind(bearer, second, second); reply.Err.Code != guardidentity.CodeIdentityAlreadyBound {
		t.Fatalf("replacing a bound key = %d %+v", reply.Code, reply.Err)
	}
	exchange := g.exchange(id, bearer, key, time.Now())
	if exchange.Code != http.StatusOK {
		t.Fatalf("exchange after approval = %d %+v", exchange.Code, exchange.Err)
	}
	if reply := g.keyBoundHeartbeat(id, exchange.Data["access_token"].(string), key, "", time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("key-bound heartbeat = %d %+v", reply.Code, reply.Err)
	}
	worker, _ = g.store.GetWorker(t.Context(), "tenant-1", id)
	if worker.Capabilities["identity_binding"] != controlplane.IdentityBindingHostKey {
		t.Fatalf("bound worker flag = %v", worker.Capabilities["identity_binding"])
	}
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

func TestGuardKeyRotationIsProvenByBothKeysAndKeepsOnlyTheNewKey(t *testing.T) {
	g := newGuardHarness(t)
	oldKey := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", oldKey)
	token := g.exchange(id, credential, oldKey, time.Now()).Data["access_token"].(string)
	path := "/api/v1/workers/" + id + "/identity/rotate"
	newKey := newGuardKey(t)
	rotate := func(newPublic, proofKey ed25519.PrivateKey) guardReply {
		jwk, _ := json.Marshal(guardidentity.PublicJWK(newPublic))
		return g.call(g.handler.workerIdentityRotate, http.MethodPost, path,
			`{"new_public_key":`+string(jwk)+`,"new_key_proof":"`+guardProof(t, proofKey, http.MethodPost, path, "", time.Now())+`"}`,
			map[string]string{"Authorization": "DPoP " + token, "DPoP": guardProof(t, oldKey, http.MethodPost, path, token, time.Now())})
	}
	if reply := rotate(newKey, newGuardKey(t)); reply.Err.Reason != guardidentity.ReasonKeyMismatch {
		t.Fatalf("rotation without possession of the new key = %d %+v", reply.Code, reply.Err)
	}
	if reply := rotate(newKey, newKey); reply.Code != http.StatusOK {
		t.Fatalf("rotation = %d %+v", reply.Code, reply.Err)
	}
	if reply := g.exchange(id, credential, newKey, time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("exchange with the new key = %d %+v", reply.Code, reply.Err)
	}
	identity, err := g.store.GetWorkerIdentity(t.Context(), "tenant-1", id)
	if err != nil || identity.Thumbprint != mustThumbprint(t, newKey) || identity.PreviousValidUntil == nil {
		t.Fatalf("identity after rotation = %+v, %v", identity, err)
	}
	// The predecessor is honoured only for the bounded overlap.
	if !identity.AcceptsThumbprint(mustThumbprint(t, oldKey), time.Now()) ||
		identity.AcceptsThumbprint(mustThumbprint(t, oldKey), identity.PreviousValidUntil.Add(time.Second)) {
		t.Fatal("the previous key overlap is not bounded")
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

// A Guard that suspects its key was copied rotates with emergency set: the old
// key stops authenticating at once, with no overlap window for a thief (F-19).
func TestEmergencyKeyRotationLeavesNoOverlapForTheOldKey(t *testing.T) {
	g := newGuardHarness(t)
	oldKey, newKey := newGuardKey(t), newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", oldKey)
	token := g.exchange(id, credential, oldKey, time.Now()).Data["access_token"].(string)
	path := "/api/v1/workers/" + id + "/identity/rotate"
	jwk, _ := json.Marshal(guardidentity.PublicJWK(newKey))
	reply := g.call(g.handler.workerIdentityRotate, http.MethodPost, path,
		`{"emergency":true,"new_public_key":`+string(jwk)+`,"new_key_proof":"`+guardProof(t, newKey, http.MethodPost, path, "", time.Now())+`"}`,
		map[string]string{"Authorization": "DPoP " + token, "DPoP": guardProof(t, oldKey, http.MethodPost, path, token, time.Now())})
	if reply.Code != http.StatusOK {
		t.Fatalf("rotation = %d %+v", reply.Code, reply.Err)
	}
	identity, err := g.store.GetWorkerIdentity(t.Context(), "tenant-1", id)
	if err != nil || identity.AcceptsThumbprint(mustThumbprint(t, oldKey), time.Now().Add(time.Second)) {
		t.Fatalf("the old key is still accepted after an emergency rotation: %+v, %v", identity, err)
	}
	if reply := g.exchange(id, credential, oldKey, time.Now().Add(time.Second)); reply.Code == http.StatusOK {
		t.Fatal("the old key obtained an access token after an emergency rotation")
	}
}

// A lease named by the worker (capability or tag) proves nothing about whose
// key it is: a copied bearer credential must still wait for the owner, and the
// owner finds the waiting server in one listing.
func TestLeaseClaimDoesNotApproveALegacyKeyAndTheOwnerSeesItPending(t *testing.T) {
	g := newGuardHarness(t)
	const id, leaseID = "claimed-worker", "lease-managed-1"
	g.handler.managedRuntimeLeases = fakeManagedRuntimeLeaseLister{leases: []vmlease.Lease{
		createStackOperationsTestLease(leaseID, "tenant-1", "owner-1", "stack-1", monthlyRuntimeEnrollmentStatusEnrolled),
	}}
	bearer, tokenErr := workerauth.OpaqueToken()
	if tokenErr != nil {
		t.Fatal(tokenErr)
	}
	if _, err := g.store.UpsertWorkerHeartbeat(t.Context(), controlplane.Worker{
		ID: id, TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1", Hostname: "claimed",
		Status: "approved", Approved: true,
		Capabilities: map[string]any{"lease_id": leaseID}, Tags: map[string]any{"lease_id": leaseID},
		Resources: map[string]any{"agent_token_sha256": workerauth.SHA256Hex(bearer)},
	}); err != nil {
		t.Fatal(err)
	}
	key := newGuardKey(t)
	path := "/api/v1/workers/" + id + "/identity/bind"
	jwk, _ := json.Marshal(guardidentity.PublicJWK(key))
	reply := g.call(g.handler.workerIdentityBind, http.MethodPost, path,
		`{"public_key":`+string(jwk)+`,"attempt_id":"attempt-0123456789ab"}`, map[string]string{
			"Authorization": "Bearer " + bearer,
			"DPoP":          guardProof(t, key, http.MethodPost, path, "", time.Now()),
		})
	if reply.Code != http.StatusAccepted || reply.Data["identity_state"] != controlplane.WorkerIdentityUpgradePending {
		t.Fatalf("bind with a claimed lease = %d %+v %+v", reply.Code, reply.Data, reply.Err)
	}

	list := func(ownerID string) []any {
		event, recorder := registryRouteStoreTestEvent(http.MethodGet, "/api/v1/workers/identity-upgrades", ownerID, "tenant-1", nil)
		if err := g.handler.identityUpgradeList(event); err != nil {
			t.Fatal(err)
		}
		upgrades, _ := decodeReply(t, recorder).Data["upgrades"].([]any)
		return upgrades
	}
	if got := list("owner-1"); len(got) != 1 {
		t.Fatalf("owner sees %d pending upgrades, want 1", len(got))
	}
	if got := list("owner-2"); len(got) != 0 {
		t.Fatalf("another owner sees %d pending upgrades, want 0", len(got))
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

// The managed Guard re-enrollment (platform-2jlnx7.14): a node paired before
// the rename is paired again with a fresh host key through a second lease-bound
// capability. The redemption lands on the lease's existing worker and server,
// the old host key and credential stop authenticating, the new pair exchanges
// and its heartbeat is accepted, and the Guard receives the binding pin the
// server derives today.
func TestLeaseBoundReenrollmentReplacesTheHostIdentityOfTheExistingWorker(t *testing.T) {
	g := newGuardHarness(t)
	base := []byte("0123456789abcdef0123456789abcdef")
	g.handler.bindingKeyBase = base
	oldKey, newKey := newGuardKey(t), newGuardKey(t)

	id, oldCredential, first := g.register(g.leasePairing("lease-1", "managed-provision-cloud-init"), "attempt-0123456789ab", oldKey)
	if id == "" || oldCredential == "" {
		t.Fatalf("first enrollment = %d %+v", first.Code, first.Err)
	}
	if reply := g.exchange(id, oldCredential, oldKey, time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("first exchange = %d %+v", reply.Code, reply.Err)
	}

	again, newCredential, second := g.register(g.leasePairing("lease-1", "managed-guard-reenroll"), "attempt-abcdef012345", newKey)
	if again != id || newCredential == "" || newCredential == oldCredential {
		t.Fatalf("re-enrollment bound worker %q (want %q), new credential issued %t: %d %+v", again, id, newCredential != "" && newCredential != oldCredential, second.Code, second.Err)
	}
	if second.Data["server_id"] != first.Data["server_id"] {
		t.Fatalf("re-enrollment moved the server: %v -> %v", first.Data["server_id"], second.Data["server_id"])
	}
	if reply := g.exchange(id, oldCredential, oldKey, time.Now()); reply.Code == http.StatusOK {
		t.Fatal("the pre-rename host key and credential still exchange after the re-enrollment")
	}
	exchange := g.exchange(id, newCredential, newKey, time.Now())
	if exchange.Code != http.StatusOK || exchange.Data["identity_state"] != controlplane.WorkerIdentityBound {
		t.Fatalf("re-enrolled exchange = %d %+v %+v", exchange.Code, exchange.Data, exchange.Err)
	}
	if reply := g.keyBoundHeartbeat(id, exchange.Data["access_token"].(string), newKey, "", time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("re-enrolled heartbeat = %d %+v", reply.Code, reply.Err)
	}

	signer, err := guardbinding.DeriveWorkerSigner(base, "tenant-1", id)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(second.Data["binding_signing_keys"])
	want, _ := json.Marshal(signer.PublicKeys())
	if string(got) != string(want) {
		t.Fatalf("re-enrollment pins = %s, want the current derivation %s", got, want)
	}
}

type failingWorkerLookupStore struct {
	controlplane.WorkerStore
	err error
}

func (s failingWorkerLookupStore) GetWorker(context.Context, string, string) (*controlplane.Worker, error) {
	return nil, s.err
}

// A transient worker-store failure during a server or database restart must
// answer 503 guard_identity_unavailable (retryable), never 401 Unauthorized:
// a bare 401 on /identity/token would lock the Guard into recovery_needed
// until re-enrolled (platform-0oscgv).
func TestTransientWorkerStoreFailureReturnsUnavailableNotUnauthorized(t *testing.T) {
	g := newGuardHarness(t)
	key := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", key)
	token := g.exchange(id, credential, key, time.Now()).Data["access_token"].(string)

	g.handler.wst = failingWorkerLookupStore{WorkerStore: g.store, err: errors.New("connection refused")}

	if reply := g.keyBoundHeartbeat(id, token, key, "", time.Now()); reply.Code != http.StatusServiceUnavailable || reply.Err.Code != guardidentity.CodeIdentityUnavailable {
		t.Fatalf("key-bound heartbeat on transient DB error = %d %+v, want 503 %s", reply.Code, reply.Err, guardidentity.CodeIdentityUnavailable)
	}
	if reply := g.exchange(id, credential, key, time.Now()); reply.Code != http.StatusServiceUnavailable || reply.Err.Code != guardidentity.CodeIdentityUnavailable {
		t.Fatalf("identity/token on transient DB error = %d %+v, want 503 %s", reply.Code, reply.Err, guardidentity.CodeIdentityUnavailable)
	}
	if reply := g.heartbeat(id, map[string]string{"Authorization": "Bearer " + credential}); reply.Code != http.StatusServiceUnavailable || reply.Err.Code != guardidentity.CodeIdentityUnavailable {
		t.Fatalf("opaque bearer heartbeat on transient DB error = %d %+v, want 503 %s", reply.Code, reply.Err, guardidentity.CodeIdentityUnavailable)
	}

	g.handler.wst = failingWorkerLookupStore{WorkerStore: g.store, err: controlplane.ErrNotFound}
	if reply := g.keyBoundHeartbeat(id, token, key, "", time.Now()); reply.Code != http.StatusUnauthorized || reply.Err.Code != guardidentity.CodeProofInvalid {
		t.Fatalf("key-bound heartbeat on missing worker = %d %+v, want 401 %s", reply.Code, reply.Err, guardidentity.CodeProofInvalid)
	}
	if reply := g.exchange(id, credential, key, time.Now()); reply.Code != http.StatusUnauthorized {
		t.Fatalf("identity/token on missing worker = %d %+v, want 401", reply.Code, reply.Err)
	}
}

// Without a configured worker secret, access tokens are signed with a
// process-local ephemeral key. A token signed before a restart must be
// answered with guard_token_expired so enrolled Guards re-exchange
// transparently instead of looping on 401 (platform-0oscgv).
func TestEphemeralSecretRestartTreatsPriorAccessTokenAsExpired(t *testing.T) {
	t.Setenv("HOMELAB_WORKER_AGENT_TOKEN_SECRET", "")
	t.Setenv("HOMELAB_WORKER_TOKEN_SECRET", "")
	t.Setenv("SERVICE_AUTH_SECRET", "")
	g := newGuardHarness(t)
	key := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789ab", key)
	if reply := g.exchange(id, credential, key, time.Now()); reply.Code != http.StatusOK {
		t.Fatalf("initial exchange = %d %+v", reply.Code, reply.Err)
	}
	priorSecret := []byte("prior-process-ephemeral-signing-key!")
	priorToken, _, err := guardidentity.IssueAccessToken(priorSecret, guardidentity.AccessClaims{
		TenantID: "tenant-1", WorkerID: id, JKT: mustThumbprint(t, key),
		Cred: guardidentity.CredentialFingerprint(workerauth.SHA256Hex(credential)),
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reply := g.keyBoundHeartbeat(id, priorToken, key, "", time.Now())
	if reply.Code != http.StatusUnauthorized || reply.Err.Code != guardidentity.CodeTokenExpired {
		t.Fatalf("heartbeat with pre-restart ephemeral token = %d %+v, want 401 %s", reply.Code, reply.Err, guardidentity.CodeTokenExpired)
	}
}

func TestKeyBoundInventoryUnchangedTouch(t *testing.T) {
	g := newGuardHarness(t)
	key := newGuardKey(t)
	id, credential, _ := g.register(g.pairing(), "attempt-0123456789cd", key)
	token := g.exchange(id, credential, key, time.Now()).Data["access_token"].(string)

	digest := strings.Repeat("a", 64)
	t1 := time.Now().UTC().Add(-20 * time.Second).Truncate(time.Millisecond)
	invPath := "/api/v1/workers/" + id + "/inventory"
	invBody, err := json.Marshal(map[string]any{
		"source_epoch":              "epoch-1",
		"source_sequence":           1,
		"observed_at":               t1.Format(time.RFC3339Nano),
		"runtime_agent_id":          id,
		"hostname":                  "node-1",
		"inventory_material_digest": digest,
		"manifest_observed":         true,
		"discovery_observed":        true,
		"ports_observed":            true,
		"open_ports":                []string{"tcp:0.0.0.0:443"},
		"host":                      map[string]any{"hostname": "node-1", "os": "linux", "arch": "amd64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	invReply := g.call(g.handler.inventory, http.MethodPost, invPath, string(invBody), map[string]string{
		"Authorization": guardidentity.TokenType + " " + token,
		"DPoP":          guardProof(t, key, http.MethodPost, invPath, token, time.Now()),
	})
	if invReply.Code != http.StatusOK {
		t.Fatalf("full inventory = %d %+v, want 200", invReply.Code, invReply.Err)
	}
	serverID, _ := invReply.Data["server_id"].(string)
	before, err := g.store.GetServerRuntime(context.Background(), "tenant-1", serverID)
	if err != nil {
		t.Fatalf("load server after full inventory: %v", err)
	}
	if got, _ := before.Metadata["guard_inventory_material_digest"].(string); got != digest {
		t.Fatalf("guard_inventory_material_digest = %q, want %q", got, digest)
	}
	if before.InventoryRevision <= 0 {
		t.Fatalf("inventory_revision = %d, want > 0", before.InventoryRevision)
	}

	// Matching unchanged touch succeeds and advances inventory_observed_at without bumping inventory_revision.
	t2 := time.Now().UTC().Truncate(time.Millisecond)
	touchPath := "/api/v1/workers/" + id + "/inventory/unchanged"
	touchBody, _ := json.Marshal(map[string]any{
		"source_epoch":              "epoch-1",
		"source_sequence":           2,
		"observed_at":               t2.Format(time.RFC3339Nano),
		"runtime_agent_id":          id,
		"inventory_material_digest": digest,
	})
	touchReply := g.call(g.handler.inventoryUnchanged, http.MethodPost, touchPath, string(touchBody), map[string]string{
		"Authorization": guardidentity.TokenType + " " + token,
		"DPoP":          guardProof(t, key, http.MethodPost, touchPath, token, time.Now()),
	})
	if touchReply.Code != http.StatusOK || touchReply.Data["applied"] != true || touchReply.Data["unchanged"] != true {
		t.Fatalf("unchanged touch = %d data=%+v err=%+v, want 200 applied=true", touchReply.Code, touchReply.Data, touchReply.Err)
	}
	after, err := g.store.GetServerRuntime(context.Background(), "tenant-1", serverID)
	if err != nil {
		t.Fatalf("load server after touch: %v", err)
	}
	if after.InventoryRevision != before.InventoryRevision {
		t.Fatalf("inventory_revision changed %d -> %d on unchanged touch", before.InventoryRevision, after.InventoryRevision)
	}
	if got, _ := after.Metadata["inventory_observed_at"].(string); got != t2.Format(time.RFC3339Nano) {
		t.Fatalf("inventory_observed_at = %q, want %q", got, t2.Format(time.RFC3339Nano))
	}

	// Mismatched digest asks the Guard for a full refresh.
	mismatchBody, _ := json.Marshal(map[string]any{
		"source_epoch":              "epoch-1",
		"source_sequence":           3,
		"observed_at":               t2.Add(time.Second).Format(time.RFC3339Nano),
		"runtime_agent_id":          id,
		"inventory_material_digest": strings.Repeat("b", 64),
	})
	mismatchReply := g.call(g.handler.inventoryUnchanged, http.MethodPost, touchPath, string(mismatchBody), map[string]string{
		"Authorization": guardidentity.TokenType + " " + token,
		"DPoP":          guardProof(t, key, http.MethodPost, touchPath, token, time.Now()),
	})
	if mismatchReply.Code != http.StatusOK || mismatchReply.Data["full_refresh_required"] != true || mismatchReply.Data["applied"] != false {
		t.Fatalf("mismatched touch = %d data=%+v err=%+v, want 200 full_refresh_required=true", mismatchReply.Code, mismatchReply.Data, mismatchReply.Err)
	}

	// Missing/wrong proof is rejected with 401.
	badProofReply := g.call(g.handler.inventoryUnchanged, http.MethodPost, touchPath, string(mismatchBody), map[string]string{
		"Authorization": guardidentity.TokenType + " " + token,
		"DPoP":          guardProof(t, key, http.MethodPost, invPath, token, time.Now()),
	})
	if badProofReply.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-path proof touch = %d, want 401", badProofReply.Code)
	}
}

type unfilteredIdentityTestControl struct{ polled bool }

func (c *unfilteredIdentityTestControl) Poll(context.Context, string, []string) (*agentpb.StackKitCommand, bool, error) {
	c.polled = true
	return &agentpb.StackKitCommand{CommandId: "must-not-dispatch"}, true, nil
}
func (*unfilteredIdentityTestControl) SubmitResult(string, *agentpb.StackKitResult) error { return nil }

func TestRecordInstalledUpdateSupportAndPollOptionsFirstGenVsCorruptedRotation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	caps := []string{
		stackkitcommand.AutomaticApplicationUpdateCapability,
		stackkitcommand.UpdateInspectionCapability,
	}
	proof := &stackkitcommand.InstalledUpdateSupport{
		GuardVersion:       "v0.60.2",
		Version:            "v0.64.16",
		PlatformOS:         "linux",
		PlatformArch:       "amd64",
		ArchiveSHA256:      strings.Repeat("a", 64),
		ReleaseIndexSHA256: strings.Repeat("b", 64),
		MeasuredAt:         now.Add(-5 * time.Second),
	}

	makeAuth := func(binding string, resources map[string]any) runtimeAgentAuthContext {
		return runtimeAgentAuthContext{
			TenantID:        "tenant-1",
			RuntimeAgentID:  "worker-1",
			ServerID:        "server-1",
			IdentityBinding: binding,
			ProofThumbprint: "thumb-1",
			Worker:          &controlplane.Worker{ID: "worker-1", TenantID: "tenant-1", Resources: resources},
		}
	}

	// Legitimate first-generation pairing host (agent_token_sha256 present, credential_generation absent).
	firstGenAuth := makeAuth(controlplane.IdentityBindingHostKey, map[string]any{
		controlplane.WorkerCredentialTokenSHA256ResourceKey: strings.Repeat("1", 64),
	})
	m := map[string]any{}
	recordInstalledUpdateSupport(m, firstGenAuth, caps, proof, now)
	recorded, ok := m["automatic_update_support"].(map[string]any)
	if !ok || recorded["generation"] != int64(0) {
		t.Fatalf("first-gen pairing host automatic_update_support = %#v, want generation 0", m["automatic_update_support"])
	}
	if opts := workerPollOptions(firstGenAuth, workerControlRequest{Capabilities: caps}); opts.AutomaticServerID != "server-1" || opts.CurrentGeneration != 0 {
		t.Fatalf("first-gen poll options = %+v, want server-1 gen 0", opts)
	}

	// Rotated host (generation 1 + CAS metadata) is admitted at generation 1.
	rotatedAuth := makeAuth(controlplane.IdentityBindingHostKey, map[string]any{
		controlplane.WorkerCredentialGenerationResourceKey:        int64(1),
		controlplane.WorkerCredentialTokenSHA256ResourceKey:       strings.Repeat("1", 64),
		controlplane.WorkerCredentialRequestSHA256ResourceKey:     strings.Repeat("2", 64),
		controlplane.WorkerCredentialIdempotencySHA256ResourceKey: strings.Repeat("3", 64),
	})
	m = map[string]any{}
	recordInstalledUpdateSupport(m, rotatedAuth, caps, proof, now)
	recorded, ok = m["automatic_update_support"].(map[string]any)
	if !ok || recorded["generation"] != int64(1) {
		t.Fatalf("rotated host automatic_update_support = %#v, want generation 1", m["automatic_update_support"])
	}
	if opts := workerPollOptions(rotatedAuth, workerControlRequest{Capabilities: caps}); opts.AutomaticServerID != "server-1" || opts.CurrentGeneration != 1 {
		t.Fatalf("rotated poll options = %+v, want server-1 gen 1", opts)
	}

	// Corrupted rotation metadata without positive generation is refused at ingress and poll.
	corruptedAuth := makeAuth(controlplane.IdentityBindingHostKey, map[string]any{
		controlplane.WorkerCredentialTokenSHA256ResourceKey:   strings.Repeat("1", 64),
		controlplane.WorkerCredentialRequestSHA256ResourceKey: strings.Repeat("2", 64),
	})
	m = map[string]any{"automatic_update_support": "stale"}
	recordInstalledUpdateSupport(m, corruptedAuth, caps, proof, now)
	if _, exists := m["automatic_update_support"]; exists {
		t.Fatalf("corrupted rotation host must not persist automatic_update_support: %#v", m["automatic_update_support"])
	}
	if opts := workerPollOptions(corruptedAuth, workerControlRequest{Capabilities: caps}); opts.AutomaticServerID != "" {
		t.Fatalf("corrupted rotation poll options must withhold AutomaticServerID: %+v", opts)
	}

	// Legacy bearer host is refused at ingress and poll.
	legacyAuth := makeAuth(controlplane.IdentityBindingLegacyBearer, map[string]any{
		controlplane.WorkerCredentialTokenSHA256ResourceKey: strings.Repeat("1", 64),
	})
	m = map[string]any{"automatic_update_support": "stale"}
	recordInstalledUpdateSupport(m, legacyAuth, caps, proof, now)
	if _, exists := m["automatic_update_support"]; exists {
		t.Fatalf("legacy bearer host must not persist automatic_update_support: %#v", m["automatic_update_support"])
	}
	if opts := workerPollOptions(legacyAuth, workerControlRequest{Capabilities: caps}); opts.AutomaticServerID != "" || !opts.ObserveOnly {
		t.Fatalf("legacy bearer poll options = %+v, want empty AutomaticServerID and ObserveOnly", opts)
	}
}

func TestInventoryWorkerDeploymentSignInOriginFailClosed(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const (
		validKeyBound = "https://h7e02c81e088e35b01b70c900.kombifyid.com"
		validOwn      = "https://id.myhome.example.org"
	)
	hostKeyAuth := runtimeAgentAuthContext{
		TenantID: "usr:auth0|owner1", OwnerID: "auth0|owner1", StackID: "stack-1",
		ServerID: "server-1", RuntimeAgentID: "worker-1",
		IdentityBinding: controlplane.IdentityBindingHostKey,
	}
	legacyAuth := hostKeyAuth
	legacyAuth.IdentityBinding = controlplane.IdentityBindingLegacyBearer

	// Host-key-bound Guard with observed manifest and remote domain records valid origins.
	for _, tc := range []struct {
		domain, origin string
	}{
		{"home1.kombify.me", validKeyBound},
		{"myhome.example.org", validOwn},
	} {
		w := inventoryWorker(hostKeyAuth, workerInventoryRequest{
			Domain: tc.domain, SignInOriginURL: tc.origin, ManifestObserved: true,
		}, now)
		dep, _ := w.Resources["deployment"].(map[string]any)
		if dep["sign_in_origin_url"] != tc.origin {
			t.Fatalf("domain=%q origin=%q stored %#v, want %q", tc.domain, tc.origin, dep["sign_in_origin_url"], tc.origin)
		}
	}

	// Refused cases: legacy bearer, unobserved manifest, local-only domain, kombify.me/control-plane/invalid origins.
	refused := []struct {
		name     string
		auth     runtimeAgentAuthContext
		domain   string
		origin   string
		observed bool
	}{
		{"legacy-bearer", legacyAuth, "home1.kombify.me", validKeyBound, true},
		{"manifest-unobserved", hostKeyAuth, "home1.kombify.me", validKeyBound, false},
		{"local-only-lab-home", hostKeyAuth, "lab.home", validKeyBound, true},
		{"local-only-dot-home", hostKeyAuth, "my.home", validKeyBound, true},
		{"local-only-dot-local", hostKeyAuth, "box.local", validKeyBound, true},
		{"kombify-me-origin", hostKeyAuth, "home1.kombify.me", "https://id.home1.kombify.me", true},
		{"control-plane-origin", hostKeyAuth, "home1.kombify.me", "https://login.kombify.io", true},
		{"nested-kombifyid", hostKeyAuth, "home1.kombify.me", "https://id.h7e02c81e088e35b01b70c900.kombifyid.com", true},
		{"http-origin", hostKeyAuth, "myhome.example.org", "http://id.myhome.example.org", true},
	}
	for _, tc := range refused {
		w := inventoryWorker(tc.auth, workerInventoryRequest{
			Domain: tc.domain, SignInOriginURL: tc.origin, ManifestObserved: tc.observed,
		}, now)
		dep, _ := w.Resources["deployment"].(map[string]any)
		if _, present := dep["sign_in_origin_url"]; present {
			t.Fatalf("%s unexpectedly persisted sign_in_origin_url: %#v", tc.name, dep)
		}
	}

	// Switching to local-only, omitting sign_in_origin_url, or losing manifest observation clears any previously stored value.
	existing := inventoryWorker(hostKeyAuth, workerInventoryRequest{
		Domain: "home1.kombify.me", SignInOriginURL: validKeyBound, ManifestObserved: true,
	}, now)
	withExisting := hostKeyAuth
	withExisting.Worker = existing
	for _, tc := range []struct {
		name string
		req  workerInventoryRequest
	}{
		{"transition-to-lab-home", workerInventoryRequest{Domain: "lab.home", SignInOriginURL: validKeyBound, ManifestObserved: true}},
		{"omit-signin-origin", workerInventoryRequest{Domain: "home1.kombify.me", SignInOriginURL: "", ManifestObserved: true}},
		{"manifest-unobserved", workerInventoryRequest{Domain: "home1.kombify.me", SignInOriginURL: validKeyBound, ManifestObserved: false}},
	} {
		updated := inventoryWorker(withExisting, tc.req, now)
		dep, _ := updated.Resources["deployment"].(map[string]any)
		if _, present := dep["sign_in_origin_url"]; present {
			t.Fatalf("%s: stale sign_in_origin_url survived: %#v", tc.name, dep)
		}
	}
}
