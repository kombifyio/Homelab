package middleware

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth/edgeauthtest"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// testNonceSeq keeps every signed test envelope nonce unique: the edge replay
// guard rejects a repeated nonce.
var testNonceSeq atomic.Int64

const testEdgeAuthSecret = "test-edge-auth-secret"
const testEdgeFlagsSecret = "test-edge-flags-secret"

// newTestEvent creates a minimal *httpx.Event for unit testing.
func newTestEvent(method, path string) *httpx.Event {
	return &httpx.Event{
		Request:  httptest.NewRequest(method, path, nil),
		Response: httptest.NewRecorder(),
	}
}

func signEdgeRequest(t *testing.T, e *httpx.Event, secret string) {
	t.Helper()
	if e.Request.Header.Get(headerEdgeService) == "" {
		e.Request.Header.Set(headerEdgeService, "capabilities")
	}
	nonce := "test-nonce-" + strconv.FormatInt(testNonceSeq.Add(1), 10)
	edgeauthtest.Sign(t, e.Request, edgeauthtest.Config{Version: edgeSignatureVersion, Secret: secret, KeyID: defaultEdgeKeyID, At: time.Now(), Nonce: nonce})
	attachDefaultFlagDecision(t, e.Request, secret)
}

func TestEdgeIdentityMiddleware_EdgeAuth_RejectsTamperedFlags(t *testing.T) {
	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{
		Mode:           config.ModeSaaS,
		EdgeAuthSecret: testEdgeAuthSecret,
	})

	e := newTestEvent("GET", "/test")
	e.Request.Header.Set(tenantdb.ContextTokenHeader, "opaque-db-context-with-no-claims")
	e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	e.Request.Header.Set("X-User-ID", "user-flags")
	signEdgeRequest(t, e, testEdgeAuthSecret)
	flagHeaders, err := commonedgeauth.SignFlagHeaders(testEdgeAuthSecret, "primary", map[string]bool{
		"sim.monthly.runtime.standard": false,
	}, nil, time.Now())
	if err != nil {
		t.Fatalf("SignFlagHeaders: %v", err)
	}
	for key, values := range flagHeaders {
		for _, value := range values {
			e.Request.Header.Set(key, value)
		}
	}
	e.Request.Header.Set(commonedgeauth.HeaderFlags, `{"sim.monthly.runtime.standard":true}`)

	if err := mw(e); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if tenantdb.ContextTokenFromContext(e.Request.Context()) != "" || e.Request.Header.Get(tenantdb.ContextTokenHeader) != "" {
		t.Fatal("edge-denied request retained DB-context transport")
	}
	rec := e.Response.(*httptest.ResponseRecorder)
	if rec.Code != 401 {
		t.Fatalf("expected 401 for tampered flags, got %d", rec.Code)
	}
}

func TestEdgeIdentityMiddleware_EdgeAuth_RejectsDecisionTransplantAndFreshness(t *testing.T) {
	for _, tc := range []struct {
		name     string
		issuedAt time.Time
		mutate   func(*http.Request)
	}{
		{
			name: "request id transplant",
			mutate: func(r *http.Request) {
				r.Header.Set(commonedgeauth.HeaderRequestID, "request-other")
			},
		},
		{
			name:     "future decision outside freshness window",
			issuedAt: time.Now().Add(30 * time.Second),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuedAt := tc.issuedAt
			if issuedAt.IsZero() {
				issuedAt = time.Now()
			}
			mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{
				Mode: config.ModeSaaS, EdgeAuthSecret: testEdgeAuthSecret,
				EdgeFlagsSecret: testEdgeFlagsSecret, EdgeFlagsKeyID: "flags-primary",
				EdgeSignatureWindow: 5 * time.Second,
			})
			e := newTestEvent(http.MethodPost, "/api/v1/stacks/stack-1/managed-runtimes")
			e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
			e.Request.Header.Set(headerEdgeService, homelabDecisionAudience)
			e.Request.Header.Set(headerPublicPrefix, homelabDecisionPublicPrefix)
			e.Request.Header.Set(commonedgeauth.HeaderUserID, "auth0|owner-1")
			e.Request.Header.Set(commonedgeauth.HeaderOrgID, "tenant-1")
			e.Request.Header.Set(commonedgeauth.HeaderRequestID, "request-1")
			attachSignedHomelabDecisionAt(
				t, e, testEdgeAuthSecret, testEdgeFlagsSecret, "flags-primary",
				map[string]bool{"homelab.managed.runtime": true},
				map[string]any{commonedgeauth.CloudRuntimeCreditsBudgetName: map[string]any{
					"managed_servers": map[string]any{"mode": "limited", "limit": 3},
				}},
				issuedAt,
			)
			if tc.mutate != nil {
				tc.mutate(e.Request)
			}

			if err := mw(e); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := e.Response.(*httptest.ResponseRecorder).Code; got != http.StatusUnauthorized {
				t.Fatalf("status=%d, want transplanted/stale decision rejected", got)
			}
			if _, ok := commonedgeauth.FlagsFromContext(e.Request.Context()); ok {
				t.Fatal("transplanted/stale decision reached request context")
			}
		})
	}
}

// TestEdgeIdentityMiddleware_EdgeAuth_StripsHeaders verifies that identity
// headers are stripped after extraction (defense in depth).
func TestEdgeIdentityMiddleware_EdgeAuth_StripsHeaders(t *testing.T) {
	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{
		Mode:           config.ModeSaaS,
		EdgeAuthSecret: testEdgeAuthSecret,
	})

	e := newTestEvent("GET", "/test")
	e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	e.Request.Header.Set("X-User-ID", "user-strip")
	e.Request.Header.Set("X-Org-ID", "org-strip")
	e.Request.Header.Set("X-User-Email", "strip@example.com")
	e.Request.Header.Set("X-User-Roles", "user")
	e.Request.Header.Set("X-User-Plan", "free")
	e.Request.Header.Set("X-User-Tier", "free")
	signEdgeRequest(t, e, testEdgeAuthSecret)

	if err := mw(e); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, h := range []string{"X-User-ID", "X-Org-ID", "X-User-Email", "X-User-Roles", "X-User-Plan", "X-User-Tier"} {
		if v := e.Request.Header.Get(h); v != "" {
			t.Errorf("expected header %s to be stripped, got %q", h, v)
		}
	}
}

func TestEdgeIdentityMiddleware_EdgeAuth_MissingSignatureRejected(t *testing.T) {
	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{
		Mode:           config.ModeSaaS,
		EdgeAuthSecret: testEdgeAuthSecret,
	})

	e := newTestEvent("GET", "/test")
	e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	e.Request.Header.Set("X-User-ID", "user-unsigned")

	if err := mw(e); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rec := e.Response.(*httptest.ResponseRecorder)
	if rec.Code != 401 {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if id := identity.FromContext(e.Request.Context()); id != nil {
		t.Fatalf("expected no identity, got %#v", id)
	}
	if got := e.Request.Header.Get("X-User-ID"); got != "" {
		t.Fatalf("expected spoofable header to be stripped, got %q", got)
	}
}

// TestEdgeIdentityMiddleware_SpoofRejection_WithSecret verifies that when a
// shared secret is configured, requests without the correct secret are
// rejected even if they carry identity headers.
func TestEdgeIdentityMiddleware_SpoofRejection_WithSecret(t *testing.T) {
	const realSecret = "real-secret-xyz"
	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{
		Mode:           config.ModeSaaS,
		EdgeAuthSecret: realSecret,
	})

	e := newTestEvent("GET", "/test")
	// No edge auth header, wrong Edge secret — attempt to spoof identity.
	e.Request.Header.Set("X-Edge-Auth-Secret", "wrong-secret")
	e.Request.Header.Set("X-User-ID", "attacker-id")

	if err := mw(e); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// With a wrong secret, identity headers must NOT be stored.
	id := identity.FromContext(e.Request.Context())
	if id != nil && id.UserID == "attacker-id" {
		t.Error("spoofed identity was trusted despite secret mismatch")
	}
	if got := e.Request.Header.Get("X-User-ID"); got != "" {
		t.Errorf("expected spoofed headers to be stripped after secret mismatch, got %q", got)
	}
}

// signEdgeRequestV2 signs the request with a v2 edge signature, which binds the
// entitlements + knowledge-tier headers into the HMAC payload (matching
// go-common/edgeauth buildSignaturePayload for version "v2").
func signEdgeRequestV2(t *testing.T, e *httpx.Event, secret string) {
	signEdgeRequestV2At(t, e, secret, time.Now())
}

func signEdgeRequestV2At(t *testing.T, e *httpx.Event, secret string, issuedAt time.Time) {
	t.Helper()
	if e.Request.Header.Get(headerEdgeService) == "" {
		e.Request.Header.Set(headerEdgeService, "capabilities")
	}
	nonce := "test-nonce-v2-" + strconv.FormatInt(testNonceSeq.Add(1), 10)
	edgeauthtest.Sign(t, e.Request, edgeauthtest.Config{Version: "v2", Secret: secret, KeyID: defaultEdgeKeyID, At: issuedAt, Nonce: nonce})
	attachDefaultFlagDecision(t, e.Request, secret)
}

func attachSignedHomelabDecisionAt(
	t *testing.T,
	e *httpx.Event,
	edgeSecret string,
	flagsSecret string,
	flagsKeyID string,
	flags map[string]bool,
	budgets map[string]any,
	issuedAt time.Time,
) {
	t.Helper()
	signEdgeRequestV2At(t, e, edgeSecret, issuedAt)
	headers, err := commonedgeauth.SignDecisionHeaders(commonedgeauth.DecisionSignInput{
		Secret:        flagsSecret,
		KeyID:         flagsKeyID,
		Method:        e.Request.Method,
		SignedPath:    e.Request.URL.RequestURI(),
		Audience:      e.Request.Header.Get(headerEdgeService),
		PublicPrefix:  e.Request.Header.Get(headerPublicPrefix),
		SubjectID:     e.Request.Header.Get(commonedgeauth.HeaderUserID),
		TenantID:      e.Request.Header.Get(commonedgeauth.HeaderOrgID),
		RequestID:     e.Request.Header.Get(commonedgeauth.HeaderRequestID),
		EdgeKeyID:     e.Request.Header.Get(headerEdgeKeyID),
		EdgeTimestamp: e.Request.Header.Get(headerEdgeTimestamp),
		EdgeNonce:     e.Request.Header.Get(headerEdgeNonce),
		EdgeSignature: e.Request.Header.Get(headerEdgeSignature),
		Flags:         flags,
		Budgets:       budgets,
	})
	if err != nil {
		t.Fatalf("SignDecisionHeaders: %v", err)
	}
	copyHeaders(e.Request.Header, headers)
}

func copyHeaders(target, source http.Header) {
	for key, values := range source {
		for _, value := range values {
			target.Set(key, value)
		}
	}
}

// TestEdgeIdentityMiddleware_EdgeAuth_V2Signature_TamperedEntitlements_Returns401
// proves the v2 signature actually binds entitlements: escalating the
// entitlements header after signing must break the HMAC and yield 401.
func TestEdgeIdentityMiddleware_EdgeAuth_V2Signature_TamperedEntitlements_Returns401(t *testing.T) {
	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{
		Mode:           config.ModeSaaS,
		EdgeAuthSecret: testEdgeAuthSecret,
	})

	e := newTestEvent("GET", "/test")
	e.Request.Header.Set(tenantdb.ContextTokenHeader, "opaque-db-context-with-no-claims")
	e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	e.Request.Header.Set("X-User-ID", "user-v2")
	e.Request.Header.Set("X-Kombify-Entitlements", "ai.responses")
	e.Request.Header.Set("X-Kombify-Knowledge-Tier", "standard")
	signEdgeRequestV2(t, e, testEdgeAuthSecret)

	// Attacker escalates entitlements after the edge signed them.
	e.Request.Header.Set("X-Kombify-Entitlements", "ai.responses,admin.super")

	if err := mw(e); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if tenantdb.ContextTokenFromContext(e.Request.Context()) != "" || e.Request.Header.Get(tenantdb.ContextTokenHeader) != "" {
		t.Fatal("edge-denied request retained DB-context transport")
	}
	rec := e.Response.(*httptest.ResponseRecorder)
	if rec.Code != 401 {
		t.Fatalf("expected 401 for tampered v2 entitlements, got %d", rec.Code)
	}
	if id := identity.FromContext(e.Request.Context()); id != nil {
		t.Fatalf("expected no identity for tampered v2 request, got %#v", id)
	}
}

func TestEdgeIdentityMiddleware_EdgeAuth_RejectsEnvelopeSignedForAnotherService(t *testing.T) {
	e := newTestEvent("GET", "/v1/homelab/probe")
	e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	e.Request.Header.Set(headerEdgeService, "kombify-ai")
	e.Request.Header.Set("X-User-ID", "user-1")
	signEdgeRequest(t, e, testEdgeAuthSecret)

	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: testEdgeAuthSecret})
	_ = mw(e)
	if rec := e.Response.(*httptest.ResponseRecorder); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401", rec.Code)
	}
}

// signEdgeRequestV9 signs the v9 envelope: the v7 payload (issuer, AI and
// resource context, principal/agent attestation, step-up facts) plus
// X-User-Email-Verified, before timestamp and nonce (go-common edgeauth).
func signEdgeRequestV9(t *testing.T, e *httpx.Event, secret string) {
	t.Helper()
	if e.Request.Header.Get(headerEdgeService) == "" {
		e.Request.Header.Set(headerEdgeService, "homelab")
	}
	if e.Request.Header.Get(commonedgeauth.HeaderOrgID) == "" {
		e.Request.Header.Set(commonedgeauth.HeaderOrgID, "org-test")
	}
	if e.Request.Header.Get(headerPublicPrefix) == "" {
		e.Request.Header.Set(headerPublicPrefix, "/v1/homelab")
	}
	if e.Request.Header.Get(commonedgeauth.HeaderRequestID) == "" {
		e.Request.Header.Set(commonedgeauth.HeaderRequestID, "req-test")
	}
	nonce := "test-nonce-v9-" + strconv.FormatInt(testNonceSeq.Add(1), 10)
	edgeauthtest.Sign(t, e.Request, edgeauthtest.Config{Version: commonedgeauth.EdgeSignatureVersionV9, Secret: secret, KeyID: defaultEdgeKeyID, At: time.Now(), Nonce: nonce, SignedPath: e.Request.URL.RequestURI()})
	attachDefaultFlagDecision(t, e.Request, secret)
}

// An agent acting for the person is admitted only from the signed principal
// type and agent attestation of a v7/v9 envelope (section 5e): a demo or
// machine principal, an agent without a signed identity, and the same headers
// under an envelope that does not bind them never act as an agent.
func TestEdgeIdentityMiddleware_ActingAgentOnlyFromSignedAttestation(t *testing.T) {
	mw := EdgeIdentityMiddlewareWithConfig(EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: testEdgeAuthSecret})
	acting := func(principalType, agentID string, sign func(*testing.T, *httpx.Event, string)) (string, bool) {
		t.Helper()
		e := newTestEvent("POST", "/v1/homelab/servers/s1/security/repairs")
		e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
		e.Request.Header.Set("X-User-ID", "auth0|owner")
		e.Request.Header.Set(commonedgeauth.HeaderPrincipalType, principalType)
		e.Request.Header.Set(commonedgeauth.HeaderAgentID, agentID)
		sign(t, e, testEdgeAuthSecret)
		if err := mw(e); err != nil {
			t.Fatalf("middleware error: %v", err)
		}
		if code := e.Response.(*httptest.ResponseRecorder).Code; code != 200 {
			t.Fatalf("expected signed request to pass, got %d", code)
		}
		claims, ok := VerifiedStepUpFromContext(e.Request.Context())
		if !ok {
			return "", false
		}
		if claims.FreshMultiFactor(time.Now(), time.Hour) {
			t.Fatalf("an agent principal presented a step-up: %#v", claims)
		}
		return claims.ActingAgent()
	}
	for _, principalType := range []string{PrincipalTypeAgent, PrincipalTypeDelegatedUser} {
		if agentID, ok := acting(principalType, "companion-1", signEdgeRequestV9); !ok || agentID != "companion-1" {
			t.Fatalf("%s: signed agent not acting: %q %v", principalType, agentID, ok)
		}
	}
	for _, refused := range []struct{ principalType, agentID string }{
		{PrincipalTypeAgent, ""}, {"demo", "companion-1"}, {"machine", "companion-1"}, {PrincipalTypeUser, "companion-1"},
	} {
		if agentID, ok := acting(refused.principalType, refused.agentID, signEdgeRequestV9); ok {
			t.Fatalf("%+v acted as agent %q", refused, agentID)
		}
	}
	if agentID, ok := acting(PrincipalTypeAgent, "companion-1", signEdgeRequestV2); ok {
		t.Fatalf("an unbound v2 agent header acted as agent %q", agentID)
	}
}

func attachDefaultFlagDecision(t *testing.T, r *http.Request, secret string) {
	t.Helper()
	if r.Header.Get(commonedgeauth.HeaderFlags) != "" || r.Header.Get(commonedgeauth.HeaderFlagsSignature) != "" {
		return
	}
	var h http.Header
	var err error
	if r.Header.Get(headerEdgeService) == "homelab" && edgeIdentityHasSubjectAndTenant(r) {
		h, err = commonedgeauth.SignDecisionHeaders(commonedgeauth.DecisionSignInput{
			Secret: secret, KeyID: defaultEdgeKeyID, Method: r.Method, SignedPath: r.URL.RequestURI(),
			Audience: r.Header.Get(headerEdgeService), PublicPrefix: r.Header.Get(headerPublicPrefix),
			SubjectID: r.Header.Get(commonedgeauth.HeaderUserID), TenantID: r.Header.Get(commonedgeauth.HeaderOrgID),
			RequestID: r.Header.Get(commonedgeauth.HeaderRequestID), EdgeKeyID: r.Header.Get(headerEdgeKeyID),
			EdgeTimestamp: r.Header.Get(headerEdgeTimestamp), EdgeNonce: r.Header.Get(headerEdgeNonce), EdgeSignature: r.Header.Get(headerEdgeSignature),
			Flags: map[string]bool{}, Budgets: map[string]any{},
		})
	} else {
		h, err = commonedgeauth.SignFlagHeaders(secret, defaultEdgeKeyID, map[string]bool{}, map[string]any{}, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	copyHeaders(r.Header, h)
}

// signHomelabHop signs a v2 identity for the homelab audience with the
// given subject and tenant and attaches the flag envelope the Gateway sends
// for it: the request-bound decision with both, the detached v1 envelope
// otherwise (kombify-Gateway docs/API_REFERENCE.md "Signed flag envelope").
func signHomelabHop(t *testing.T, subject, tenant string, flags map[string]bool) *httpx.Event {
	t.Helper()
	e := newTestEvent("GET", "/api/v1/stacks")
	e.Request.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	e.Request.Header.Set(headerEdgeService, homelabDecisionAudience)
	e.Request.Header.Set(headerPublicPrefix, homelabDecisionPublicPrefix)
	e.Request.Header.Set(commonedgeauth.HeaderRequestID, "req-"+strconv.FormatInt(testNonceSeq.Add(1), 10))
	if subject != "" {
		e.Request.Header.Set(commonedgeauth.HeaderUserID, subject)
	}
	if tenant != "" {
		e.Request.Header.Set(commonedgeauth.HeaderOrgID, tenant)
	}
	nonce := "test-nonce-hop-" + strconv.FormatInt(testNonceSeq.Add(1), 10)
	edgeauthtest.Sign(t, e.Request, edgeauthtest.Config{Version: "v2", Secret: testEdgeAuthSecret, KeyID: defaultEdgeKeyID, At: time.Now(), Nonce: nonce, SignedPath: e.Request.URL.RequestURI()})
	var h http.Header
	var err error
	if subject != "" && tenant != "" {
		h, err = commonedgeauth.SignDecisionHeaders(commonedgeauth.DecisionSignInput{
			Secret: testEdgeAuthSecret, KeyID: defaultEdgeKeyID, Method: e.Request.Method, SignedPath: e.Request.URL.RequestURI(),
			Audience: homelabDecisionAudience, PublicPrefix: homelabDecisionPublicPrefix, SubjectID: subject, TenantID: tenant,
			RequestID: e.Request.Header.Get(commonedgeauth.HeaderRequestID), EdgeKeyID: e.Request.Header.Get(headerEdgeKeyID),
			EdgeTimestamp: e.Request.Header.Get(headerEdgeTimestamp), EdgeNonce: e.Request.Header.Get(headerEdgeNonce),
			EdgeSignature: e.Request.Header.Get(headerEdgeSignature), Flags: flags, Budgets: map[string]any{},
		})
	} else {
		h, err = commonedgeauth.SignFlagHeaders(testEdgeAuthSecret, defaultEdgeKeyID, flags, map[string]any{}, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	copyHeaders(e.Request.Header, h)
	return e
}

// Exercise the real SQL guard and signed envelope on both replicas. Only the
// SQL execution results are scripted: one claim, a conflict, and an outage.
func TestEdgeIdentitySharedReplayGuard(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const claim = "INSERT INTO homelab_edge_nonces "
	newReplica := func() func(*httpx.Event) error {
		t.Helper()
		mock.ExpectExec(claim).WillReturnResult(sqlmock.NewResult(0, 1)) // startup
		guard, err := NewEdgeReplayGuard(t.Context(), db, 0)
		if err != nil {
			t.Fatal(err)
		}
		return EdgeIdentityMiddlewareWithReplayGuard(&config.Config{
			DeploymentMode: config.ModeSaaS, EdgeAuthSecret: testEdgeAuthSecret,
		}, guard)
	}
	first, second := newReplica(), newReplica()
	signed := func() *http.Request {
		return signHomelabHop(t, "owner", "tenant", map[string]bool{"homelab.inventory.read": true}).Request
	}
	check := func(replica func(*httpx.Event) error, req *http.Request, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		e := &httpx.Event{Request: req.Clone(t.Context()), Response: rec}
		if err := replica(e); err != nil {
			t.Fatal(err)
		}
		if rec.Code != want || IsEdgeAuthenticated(e.Request.Context()) != (want == http.StatusOK) {
			t.Fatalf("status=%d want=%d, authenticated=%t", rec.Code, want, IsEdgeAuthenticated(e.Request.Context()))
		}
	}
	request := signed()
	key := "primary\x1f" + request.Header.Get(commonedgeauth.HeaderEdgeNonce)
	mock.ExpectExec(claim).WithArgs(key, sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	check(first, request, http.StatusOK)
	mock.ExpectExec(claim).WithArgs(key, sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 0))
	check(second, request, http.StatusUnauthorized)
	mock.ExpectExec(claim).WillReturnError(errors.New("nonce store offline"))
	check(second, signed(), http.StatusUnauthorized)

	// A bound write reaches the handler with its complete body, and its headers
	// verify again without one (the execution gateway holds only the headers).
	const body = `{"name":"bound"}`
	digest := sha256.Sum256([]byte(body))
	write := httptest.NewRequest(http.MethodPost, "/api/v1/stacks", strings.NewReader(body))
	write.Header.Set(headerEdgeAuth, edgeAuthValueJWT)
	write.Header.Set(headerEdgeService, homelabDecisionAudience)
	write.Header.Set(headerPublicPrefix, homelabDecisionPublicPrefix)
	write.Header.Set(commonedgeauth.HeaderUserID, "owner")
	edgeauthtest.Sign(t, write, edgeauthtest.Config{Version: "v2", Secret: testEdgeAuthSecret, KeyID: defaultEdgeKeyID, At: time.Now(),
		Nonce: "bound-" + strconv.FormatInt(testNonceSeq.Add(1), 10) + ".b1." + base64.RawURLEncoding.EncodeToString(digest[:])})
	envelope := cloneEdgeEnvelope(write)
	mock.ExpectExec(claim).WillReturnResult(sqlmock.NewResult(0, 1))
	event := &httpx.Event{Request: write, Response: httptest.NewRecorder()}
	if err := first(event); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(event.Request.Body); err != nil || string(got) != body || !IsEdgeAuthenticated(event.Request.Context()) {
		t.Fatalf("bound write: body=%q err=%v authenticated=%t", got, err, IsEdgeAuthenticated(event.Request.Context()))
	}
	if _, err := ReverifyEdgeEnvelope(envelope, &config.Config{DeploymentMode: config.ModeSaaS, EdgeAuthSecret: testEdgeAuthSecret}); err != nil {
		t.Fatalf("bound envelope refused on re-verification: %v", err)
	}

	mock.ExpectExec(claim).WillReturnError(errors.New("nonce table missing"))
	if guard, err := NewEdgeReplayGuard(t.Context(), db, 0); err == nil || guard != nil {
		t.Fatal("startup accepted an unavailable nonce table")
	}
	if guard, err := NewEdgeReplayGuard(t.Context(), nil, 0); err == nil || guard != nil {
		t.Fatal("startup accepted a missing PostgreSQL pool")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
