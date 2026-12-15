package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/golang-jwt/jwt/v5"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"bytes"
	"github.com/kombifyio/homelab/internal/gocommon/authflow"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/trustedproxy"
	"time"
)

func TestSchemaExpandAuthorityRejectsMalformedRequest(t *testing.T) {
	t.Setenv("HOMELAB_SCHEMA_AUTH_BODY", `{"schema":"homelab.schema-expand-company.v1"}`)
	t.Setenv("HOMELAB_SCHEMA_AUTH_TOKEN", "forged.token.value")
	if _, err := verifySchemaExpandAuthority(context.Background()); !errors.Is(err, errDatabaseDeliveryAdmission) {
		t.Fatalf("unreviewed producer: got %v, want admission denial", err)
	}
}

func TestRotatingOIDCCodeExchangerRetriesNextSecretAfterInvalidClient(t *testing.T) {
	var receivedSecrets []string
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, secret, _ := r.BasicAuth()
		receivedSecrets = append(receivedSecrets, secret)
		w.Header().Set("Content-Type", "application/json")
		if len(receivedSecrets) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"credentials rejected"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id_token":"rotated-id-token","access_token":"rotated-access-token","token_type":"Bearer"}`))
	}))
	defer providerServer.Close()

	provider, err := oidcclient.NewProvider(oidcclient.ProviderConfig{
		ID:           "primary",
		Kind:         oidcclient.KindAuth0,
		Issuer:       providerServer.URL,
		ClientID:     "cloud-client",
		ClientSecret: "current-client-secret",
		TokenURL:     providerServer.URL + "/oauth/token",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	exchanger := newRotatingOIDCCodeExchanger(providerServer.Client(), "next-client-secret")
	result, err := exchanger.ExchangeCode(context.Background(), provider, oidcclient.CodeExchangeRequest{
		Code:        "authorization-code",
		RedirectURI: "https://homelab.example/api/v2/auth/callback",
	})
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if result.IDToken != "rotated-id-token" {
		t.Fatalf("id token = %q, want rotated-id-token", result.IDToken)
	}
	if got, want := receivedSecrets, []string{"current-client-secret", "next-client-secret"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("provider credentials = %#v, want %#v", got, want)
	}
}

func TestRotatingOIDCCodeExchangerDoesNotRetryAfterOtherOAuthError(t *testing.T) {
	var requests atomic.Int32
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"next-client-secret must never be exposed"}`))
	}))
	defer providerServer.Close()

	provider := newRotatingOIDCTestProvider(t, providerServer.URL, "current-client-secret")
	exchanger := newRotatingOIDCCodeExchanger(providerServer.Client(), "next-client-secret")
	_, err := exchanger.ExchangeCode(context.Background(), provider, oidcclient.CodeExchangeRequest{
		Code:        "authorization-code",
		RedirectURI: "https://homelab.example/api/v2/auth/callback",
	})
	if err == nil {
		t.Fatal("ExchangeCode unexpectedly succeeded")
	}
	if requests.Load() != 1 {
		t.Fatalf("provider requests = %d, want 1", requests.Load())
	}
	if message := err.Error(); strings.Contains(message, "current-client-secret") || strings.Contains(message, "next-client-secret") {
		t.Fatalf("token exchange error exposed a client secret: %q", message)
	}
}

func TestRotatingOIDCCodeExchangerDoesNotRetryAfterNetworkError(t *testing.T) {
	var requests atomic.Int32
	client := &http.Client{Transport: rotatingOIDCRoundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("provider network unavailable")
	})}
	provider := newRotatingOIDCTestProvider(t, "https://login.example", "current-client-secret")
	exchanger := newRotatingOIDCCodeExchanger(client, "next-client-secret")

	_, err := exchanger.ExchangeCode(context.Background(), provider, oidcclient.CodeExchangeRequest{
		Code:        "authorization-code",
		RedirectURI: "https://homelab.example/api/v2/auth/callback",
	})
	if err == nil {
		t.Fatal("ExchangeCode unexpectedly succeeded")
	}
	if requests.Load() != 1 {
		t.Fatalf("provider requests = %d, want 1", requests.Load())
	}
}

func TestRotatingOIDCCodeExchangerPreservesCurrentSecretWithoutNext(t *testing.T) {
	var requests atomic.Int32
	var receivedSecret string
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, receivedSecret, _ = r.BasicAuth()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id_token":"current-id-token","token_type":"Bearer"}`))
	}))
	defer providerServer.Close()

	provider := newRotatingOIDCTestProvider(t, providerServer.URL, "current-client-secret")
	exchanger := newRotatingOIDCCodeExchanger(providerServer.Client(), "")
	result, err := exchanger.ExchangeCode(context.Background(), provider, oidcclient.CodeExchangeRequest{
		Code:        "authorization-code",
		RedirectURI: "https://homelab.example/api/v2/auth/callback",
	})
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if result.IDToken != "current-id-token" || receivedSecret != "current-client-secret" || requests.Load() != 1 {
		t.Fatalf("result=%#v receivedSecret=%q requests=%d", result, receivedSecret, requests.Load())
	}
}

func newRotatingOIDCTestProvider(t *testing.T, issuer, clientSecret string) *oidcclient.Provider {
	t.Helper()
	provider, err := oidcclient.NewProvider(oidcclient.ProviderConfig{
		ID:           "primary",
		Kind:         oidcclient.KindAuth0,
		Issuer:       issuer,
		ClientID:     "cloud-client",
		ClientSecret: clientSecret,
		TokenURL:     strings.TrimRight(issuer, "/") + "/oauth/token",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return provider
}

type rotatingOIDCRoundTripFunc func(*http.Request) (*http.Response, error)

func (function rotatingOIDCRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestDeviceSignInExchangeRefusalClassificationAndRotatedRevoke(t *testing.T) {
	assertion := deviceAssertion{
		Assertion:        "hdr." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"auth0|owner-1"}`)) + ".sig",
		SubjectTokenType: "urn:kombify:params:oauth:token-type:device-assertion",
		DeviceID:         "dvr_01ARZ3NDEKTSV4RRFFQ69G5FAV",
		ClientID:         "cloud-client",
	}
	if got := assertion.subject(); got != "auth0|owner-1" {
		t.Fatalf("assertion.subject() = %q, want auth0|owner-1", got)
	}
	if got := (deviceAssertion{Assertion: "not-a-jwt"}).subject(); got != "" {
		t.Fatalf("malformed assertion subject = %q, want empty", got)
	}

	cases := []struct {
		name          string
		status        int
		body          string
		wantStatus    int
		wantError     string
		wantClass     string
		wantRetryable bool
		wantAsk       bool
	}{
		{
			name:          "5xx with access_denied stays transient",
			status:        http.StatusBadGateway,
			body:          `{"error":"access_denied","error_description":"upstream timeout"}`,
			wantStatus:    http.StatusServiceUnavailable,
			wantError:     "device_sign_in_unavailable",
			wantClass:     "transient",
			wantRetryable: true,
		},
		{
			name:          "408 request timeout stays transient",
			status:        http.StatusRequestTimeout,
			body:          `{"error":"request_timeout"}`,
			wantStatus:    http.StatusServiceUnavailable,
			wantError:     "device_sign_in_unavailable",
			wantClass:     "transient",
			wantRetryable: true,
		},
		{
			name:          "429 stays transient",
			status:        http.StatusTooManyRequests,
			body:          `{"error":"access_denied"}`,
			wantStatus:    http.StatusServiceUnavailable,
			wantError:     "device_sign_in_unavailable",
			wantClass:     "transient",
			wantRetryable: true,
		},
		{
			name:          "missing client grant is 403 configuration not definite",
			status:        http.StatusForbidden,
			body:          `{"error":"access_denied","error_description":"Client is not authorized to access https://api.kombify.io. You need to create a client-grant associated to this API."}`,
			wantStatus:    http.StatusForbidden,
			wantError:     "device_exchange_refused",
			wantClass:     "configuration",
			wantRetryable: false,
		},
		{
			name:          "blocked account access_denied is 403 definite ask",
			status:        http.StatusForbidden,
			body:          `{"error":"access_denied","error_description":"user is blocked"}`,
			wantStatus:    http.StatusForbidden,
			wantError:     "access_denied",
			wantClass:     "definite",
			wantRetryable: false,
			wantAsk:       true,
		},
		{
			name:          "unauthorized_client is 403 configuration not 502",
			status:        http.StatusForbidden,
			body:          `{"error":"unauthorized_client"}`,
			wantStatus:    http.StatusForbidden,
			wantError:     "device_exchange_refused",
			wantClass:     "configuration",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			h := &deviceSignIn{
				http:     srv.Client(),
				provider: newRotatingOIDCTestProvider(t, srv.URL, "current-secret"),
			}
			_, _, refusal := h.exchange(context.Background(), assertion)
			if refusal == nil {
				t.Fatal("expected refusal, got nil")
			}
			if refusal.status != tc.wantStatus || refusal.body.Error != tc.wantError ||
				refusal.body.Class != tc.wantClass || refusal.body.Retryable != tc.wantRetryable ||
				refusal.body.Ask != tc.wantAsk {
				t.Fatalf("refusal = %+v, want status=%d error=%q class=%q retryable=%v ask=%v",
					refusal, tc.wantStatus, tc.wantError, tc.wantClass, tc.wantRetryable, tc.wantAsk)
			}
		})
	}

	t.Run("rotated nextSecret is returned and used to revoke refresh token", func(t *testing.T) {
		var tokenCalls int
		var revokedSecret, revokedToken string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/oauth/revoke" {
				_ = r.ParseForm()
				revokedSecret = r.FormValue("client_secret")
				revokedToken = r.FormValue("token")
				w.WriteHeader(http.StatusOK)
				return
			}
			tokenCalls++
			_, secret, _ := r.BasicAuth()
			w.Header().Set("Content-Type", "application/json")
			if secret == "current-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id_token":"id-tok","refresh_token":"rt-rotated"}`))
		}))
		defer srv.Close()
		h := &deviceSignIn{
			http:       srv.Client(),
			provider:   newRotatingOIDCTestProvider(t, srv.URL, "current-secret"),
			nextSecret: "next-secret",
		}
		tokens, usedSecret, refusal := h.exchange(context.Background(), assertion)
		if refusal != nil {
			t.Fatalf("unexpected refusal: %+v", refusal)
		}
		if tokenCalls != 2 || usedSecret != "next-secret" || tokens.RefreshToken != "rt-rotated" {
			t.Fatalf("calls=%d usedSecret=%q tokens=%+v", tokenCalls, usedSecret, tokens)
		}
		h.revoke(tokens.RefreshToken, usedSecret)
		if revokedSecret != "next-secret" || revokedToken != "rt-rotated" {
			t.Fatalf("revoke sent secret=%q token=%q, want next-secret / rt-rotated", revokedSecret, revokedToken)
		}
	})
}

func TestDeviceSignInMembershipErrorsDPoPAndRateLimit(t *testing.T) {
	t.Run("transient DB error returns error instead of definite membership refusal", func(t *testing.T) {
		h := &deviceSignIn{
			memberships: &contextErrAuthStore{err: errors.New("postgres connection reset")},
		}
		active, err := h.activeMembership(context.Background(), authsession.Claims{
			Subject:  "auth0|owner-1",
			TenantID: "tenant-1",
		})
		if active || err == nil {
			t.Fatalf("active=%v err=%v, want false and non-nil error", active, err)
		}

		notFound := &deviceSignIn{
			memberships: &contextErrAuthStore{err: controlplane.ErrNotFound},
		}
		active, err = notFound.activeMembership(context.Background(), authsession.Claims{
			Subject:  "auth0|owner-1",
			TenantID: "tenant-1",
		})
		if active || err != nil {
			t.Fatalf("not-found active=%v err=%v, want false and nil error", active, err)
		}
	})

	t.Run("duplicate DPoP headers are rejected with 400", func(t *testing.T) {
		h := &deviceSignIn{origin: "https://homelab.kombify.io"}
		req := httptest.NewRequest(http.MethodPost, deviceSignInPath, strings.NewReader(`{"device_id":"dvr_01ARZ3NDEKTSV4RRFFQ69G5FAV"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Add("DPoP", "proof-one")
		req.Header.Add("DPoP", "proof-two")
		rec := httptest.NewRecorder()
		h.serve(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want 400", rec.Code)
		}
	})

	t.Run("per-IP device sign-in limiter answers 429 transient refusal and ignores spoofed X-Forwarded-For", func(t *testing.T) {
		proxies := trustedproxy.Parse("")
		limiter := middleware.NewRateLimiter(0.01, 1)
		handler := limitDeviceSignInByIP(limiter, proxies, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		// Behind a trusted proxy hop (10.0.0.1), rotating spoofed leftmost X-Forwarded-For
		// or X-Real-IP headers must still key on the real client (198.51.100.10).
		for i, spoof := range []string{"203.0.113.1", "203.0.113.2"} {
			req := httptest.NewRequest(http.MethodPost, deviceSignInPath, nil)
			req.RemoteAddr = "10.0.0.1:443"
			req.Header.Set("X-Forwarded-For", spoof+", 198.51.100.10")
			req.Header.Set("X-Real-IP", spoof)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if i == 0 && rec.Code != http.StatusOK {
				t.Fatalf("first request status=%d, want 200", rec.Code)
			}
			if i == 1 {
				if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
					t.Fatalf("second request status=%d retry-after=%q, want 429 + Retry-After", rec.Code, rec.Header().Get("Retry-After"))
				}
				var body deviceRefusal
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != "device_rate_limited" || body.Class != "transient" || !body.Retryable {
					t.Fatalf("body=%s parsed=%+v", rec.Body.String(), body)
				}
			}
		}

		// IPv6 addresses in the same /64 share one rate-limit bucket.
		reqA := httptest.NewRequest(http.MethodPost, deviceSignInPath, nil)
		reqA.RemoteAddr = "[2001:db8:abcd:1::1]:1234"
		reqB := httptest.NewRequest(http.MethodPost, deviceSignInPath, nil)
		reqB.RemoteAddr = "[2001:db8:abcd:1::99]:5678"
		if gotA, gotB := deviceSignInRateLimitKey(proxies, reqA), deviceSignInRateLimitKey(proxies, reqB); gotA != "2001:db8:abcd:1::/64" || gotA != gotB {
			t.Fatalf("ipv6 keys = %q / %q, want matching 2001:db8:abcd:1::/64", gotA, gotB)
		}
	})

	t.Run("newDeviceSignInHandler rejects non-canonical Auth0 issuer", func(t *testing.T) {
		sessions, err := authsession.NewManager(authsession.Config{
			Secret:   []byte("test-session-secret-0123456789abcdef"),
			Issuer:   "homelab-test",
			Audience: "homelab-test",
		})
		if err != nil {
			t.Fatalf("authsession.NewManager: %v", err)
		}
		boot := &v2Boot{
			saasMode:        true,
			session:         sessions,
			browserSessions: &sessionpolicy.Browser{},
			authStore:       &stubAuthStore{},
		}
		var resolve authflow.TenantResolver = func(context.Context, *oidcclient.Claims, string, string) (string, error) {
			return "tenant-1", nil
		}
		foreign := newRotatingOIDCTestProvider(t, "https://other-tenant.example", "secret")
		if got := newDeviceSignInHandler(boot, foreign, resolve, nil, "https://homelab.kombify.io", true); got != nil {
			t.Fatal("expected nil handler for non-canonical issuer")
		}
	})
}

// Tenant-isolation boundary (incident platform-5oo7ft, platform-liod5u): the
// shared fallback tenant `default` holds several persons' Guards. A rebind out
// of it offers only the selected person's own Guards, never names another
// person's worker, and never prints the subject the containment marker
// resolved.
type sharedTenantRebindStore struct {
	controlplane.WorkerTenantRebindStore
	controlplane.WorkerCredentialStore
	workers  map[string][]controlplane.Worker
	subjects []string
}

func (s *sharedTenantRebindStore) ListWorkersByTenant(_ context.Context, tenantID string) ([]controlplane.Worker, error) {
	return append([]controlplane.Worker(nil), s.workers[tenantID]...), nil
}

func (s *sharedTenantRebindStore) ManagedLeaseCustodyHeldBy(context.Context, string, string) (bool, error) {
	return false, nil
}

func (s *sharedTenantRebindStore) RetiredSharedTenantSubjects(context.Context, string) ([]string, error) {
	return s.subjects, nil
}

func sharedTenantWorker(id, owner string) controlplane.Worker {
	return controlplane.Worker{
		ID: id, TenantID: guardTenantRebindSharedTenant, OwnerSubjectID: owner, Approved: true, Status: "online",
		Capabilities: map[string]any{"server_id": "server-" + id},
		Resources: map[string]any{
			controlplane.WorkerCredentialTokenSHA256ResourceKey: strings.Repeat("a", 64),
			controlplane.WorkerCredentialGenerationResourceKey:  int64(1),
		},
	}
}

func TestGuardTenantRebindSharedTenantOffersOnlyTheRetiredPersonsGuards(t *testing.T) {
	const alice, bob = "auth0|alice-shared", "auth0|bob-shared"
	store := &sharedTenantRebindStore{
		workers: map[string][]controlplane.Worker{guardTenantRebindSharedTenant: {
			sharedTenantWorker("w-alice", alice), sharedTenantWorker("w-bob", bob), sharedTenantWorker("w-nobody", ""),
		}},
		subjects: []string{alice},
	}
	args, err := parseGuardTenantRebindArgs([]string{"stage", "--from", "default", "--retired-by-run", "48450004062"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var out bytes.Buffer
	if err := runGuardTenantRebindForRetired(context.Background(), args, store, []byte("test-worker-secret-0123456789abcdef"), time.Now().UTC(), &out); err != nil {
		t.Fatalf("stage: %v\n%s", err, out.String())
	}
	text := out.String()
	if !strings.Contains(text, "worker=w-alice") || !strings.Contains(text, "to=usr:retired-subject-1") ||
		!strings.Contains(text, "staged=1 skipped=0 other_owners_not_offered=2") {
		t.Fatalf("stage output:\n%s", text)
	}
	if strings.Contains(text, "w-bob") || strings.Contains(text, "w-nobody") || strings.Contains(text, alice) || strings.Contains(text, bob) {
		t.Fatalf("stage named another person's worker or a subject:\n%s", text)
	}

	// Any other legacy tenant keeps refusing a worker of another subject.
	store.workers["legacy-label"] = []controlplane.Worker{sharedTenantWorker("w-a", alice), sharedTenantWorker("w-b", bob)}
	store.workers["legacy-label"][0].TenantID, store.workers["legacy-label"][1].TenantID = "legacy-label", "legacy-label"
	labelled, err := parseGuardTenantRebindArgs([]string{"stage", "--from", "legacy-label", "--legacy-label", "legacy-label",
		"--to", "usr:" + alice, "--subject", alice}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parse labelled: %v", err)
	}
	if err := runGuardTenantRebindWith(context.Background(), labelled, store, []byte("test-worker-secret-0123456789abcdef"), time.Now().UTC(), &bytes.Buffer{}); err == nil {
		t.Fatal("a legacy tenant shared with another subject was offered")
	}

	// The marker mode derives every tenant itself.
	for _, bad := range [][]string{
		{"stage", "--from", "legacy-label", "--retired-by-run", "48450004062"},
		{"stage", "--from", "default", "--retired-by-run", "48450004062", "--subject", alice},
		{"stage", "--from", "default", "--retired-by-run", "not-a-run"},
	} {
		if _, err := parseGuardTenantRebindArgs(bad, &bytes.Buffer{}); err == nil {
			t.Fatalf("parse admitted %v", bad)
		}
	}
}

// The enrollment's bearer is the sign-in's own Gateway API token: a store that
// this deployment did not enable keeps nothing, and a token that is not this
// tenant's JWT for the Gateway audience is never kept (Auth0 answers an opaque
// userinfo token when the authorization request names no audience).
func TestInteractiveGatewayTokensKeepsOnlyAVerifiedGatewayToken(t *testing.T) {
	t.Setenv(deviceEnrollEnvAudience, "")
	if tokens := newInteractiveGatewayTokens("https://login.kombify.io/", &http.Client{Timeout: time.Second}); tokens != nil {
		t.Fatalf("a deployment without HOMELAB_V2_AUTH_API_AUDIENCE keeps tokens")
	}
	t.Setenv(deviceEnrollEnvAudience, deviceSignInAudience)
	tokens := newInteractiveGatewayTokens("https://login.kombify.io/", &http.Client{Timeout: time.Second})
	if tokens == nil {
		t.Fatalf("the Gateway audience is set, but no store was built")
	}
	for _, raw := range []string{"", "opaque-userinfo-token", "a.b.c"} {
		tokens.record(context.Background(), raw)
	}
	tokens.store("fresh-session", interactiveGatewayToken{subject: "subject", token: "kept", expires: tokens.now().Add(time.Second)})
	if token, ok := tokens.take("subject", "fresh-session"); !ok || token != "kept" {
		t.Fatalf("a fresh entry is not handed out: %q %v", token, ok)
	}
	if _, ok := tokens.take("subject", "older-session"); ok {
		t.Fatal("an older session borrowed another login's enrollment bearer")
	}
	if _, ok := tokens.take("other", "fresh-session"); ok {
		t.Fatalf("a token was handed out for another subject")
	}
	tokens.store("stale-session", interactiveGatewayToken{subject: "subject", token: "stale", expires: tokens.now().Add(-time.Second)})
	if _, ok := tokens.take("subject", "stale-session"); ok {
		t.Fatalf("an expired token was handed out")
	}
	if _, kept := tokens.entries["subject.stale-session"]; kept {
		t.Fatalf("an expired token was kept")
	}
}

func TestEnrollmentBearerFollowsOnlyTheSuccessfulInteractiveSession(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, rotated := range []bool{false, true} {
		for _, issued := range []bool{false, true} {
			t.Run(fmt.Sprintf("rotated=%v/issued=%v", rotated, issued), func(t *testing.T) {
				t.Setenv(deviceEnrollEnvAudience, deviceSignInAudience)
				var signed string
				var exchanges int
				issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/.well-known/jwks.json" {
						_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
							"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256",
							"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
						}}})
						return
					}
					exchanges++
					if rotated && exchanges == 1 {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"access_token": signed, "id_token": "synthetic-id", "token_type": "Bearer"})
				}))
				defer issuer.Close()
				claims := jwt.MapClaims{"iss": issuer.URL, "aud": deviceSignInAudience, "sub": "person", "exp": time.Now().Add(time.Minute).Unix()}
				jwtToken := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
				jwtToken.Header["kid"] = "test-key"
				signed, err = jwtToken.SignedString(key)
				if err != nil {
					t.Fatal(err)
				}
				cfg := sessionpolicy.BrowserSessionConfig("enrollment-test", bytes.Repeat([]byte{7}, 32))
				manager, err := authsession.NewManager(cfg)
				if err != nil {
					t.Fatal(err)
				}
				browser, err := sessionpolicy.NewBrowser(cfg, manager, "session", true)
				if err != nil {
					t.Fatal(err)
				}
				tokens := newInteractiveGatewayTokens(issuer.URL, issuer.Client())
				exchanger := newRotatingOIDCCodeExchanger(issuer.Client(), "next-test-credential").withGatewayTokens(tokens)
				provider := newRotatingOIDCTestProvider(t, issuer.URL, "current-test-credential")
				callback := tokens.captureLogin(browser.WrapLogin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if _, err := exchanger.ExchangeCode(r.Context(), provider, oidcclient.CodeExchangeRequest{Code: "synthetic-code", RedirectURI: issuer.URL + "/callback"}); err != nil {
						t.Fatal(err)
					}
					if issued {
						session, err := manager.Issue(authsession.Claims{Subject: "person", TenantID: "tenant", Email: "interactive"})
						if err != nil {
							t.Fatal(err)
						}
						authsession.SetSessionCookie(w, "session", session, true)
					}
					w.WriteHeader(http.StatusFound)
				})), browser, "session")
				response := httptest.NewRecorder()
				callback.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/callback", nil))
				if !issued {
					if len(tokens.entries) != 0 {
						t.Fatal("an unsuccessful callback exposed enrollment authority")
					}
					return
				}
				request := enrollmentResponseRequest(response.Header())
				session := enrollmentSession(request, "session")
				if actual, ok := tokens.take("person", session); !ok || actual != signed {
					t.Fatal("the successful interactive session lost its enrollment bearer")
				}
				old, err := browser.IssueDevice(authsession.Claims{Subject: "person", TenantID: "tenant"}, "old-device")
				if err != nil {
					t.Fatal(err)
				}
				oldRequest := httptest.NewRequest(http.MethodPost, "/enroll", nil)
				oldRequest.AddCookie(&http.Cookie{Name: "session", Value: old})
				if _, ok := tokens.take("person", enrollmentSession(oldRequest, "session")); ok {
					t.Fatal("an existing device session borrowed a fresh interactive bearer")
				}
				transfer, err := browser.VerifyTransfer(request)
				if err != nil {
					t.Fatal(err)
				}
				native := httptest.NewRecorder()
				if err := browser.IssueTransfer(native, transfer); err != nil {
					t.Fatal(err)
				}
				tokens.transferSession("person", session, native.Header(), "session")
				if _, ok := tokens.take("person", enrollmentSession(enrollmentResponseRequest(native.Header()), "session")); !ok {
					t.Fatal("the native handoff lost the interactive enrollment bearer")
				}
			})
		}
	}
}
