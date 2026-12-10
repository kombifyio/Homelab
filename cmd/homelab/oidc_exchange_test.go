package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
