package serviceauth_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/household"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/platformprojection"
	"github.com/kombifyio/homelab/pkg/auth/serverownerfga"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

// Boundary: Homelab's outbound RIL signal publisher to Gateway signs EdDSA
// solely under SERVICE_AUTH_ED25519_PRIVATE_KEY and fails closed when only a
// shared HS256 secret is present or when the Ed25519 key is malformed.
func TestRILSignalGatewayPublisherIsEd25519Only(t *testing.T) {
	const (
		kid          = "homelab-ril-2026-12"
		sharedSecret = "shared-hs256-secret"
		sharedNext   = "shared-hs256-secret-next"
	)
	private, public, err := servicecall.GenerateSigningKey("homelab", kid)
	if err != nil {
		t.Fatal(err)
	}
	_, signingKey, err := servicecall.ParseSigningKey(private)
	if err != nil {
		t.Fatal(err)
	}
	callerKeys, err := servicecall.ParseCallerPublicKeys(public)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("signs EdDSA with process key and ignores shared secret", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, private)
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		var gotToken string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"signalId":"ril-signal:1","actionCard":{"id":"ril-action-card:1"}}`))
		}))
		t.Cleanup(upstream.Close)

		pub, err := signals.NewGatewayPublisher(upstream.URL, upstream.Client())
		if err != nil {
			t.Fatal(err)
		}
		envelope := signals.Envelope{
			SignalID:     "ril-signal:1",
			ActionCardID: "ril-action-card:1",
			TenantID:     "tenant-1",
			UserID:       "auth0|user-1",
			ServerID:     "srv-1",
			Source:       signals.SourceHealth,
			Severity:     signals.SeverityHigh,
			Priority:     signals.PriorityHigh,
		}
		if err := pub.Publish(t.Context(), envelope); err != nil {
			t.Fatal(err)
		}

		claims := assertEdDSAJWT(t, gotToken, kid, signingKey, sharedSecret, sharedNext)
		if claims.Iss != "kombify-homelab" || claims.Aud != "kombify-gateway" || claims.Svc != "homelab" {
			t.Fatalf("unexpected claims: iss=%q aud=%q svc=%q", claims.Iss, claims.Aud, claims.Svc)
		}
		if claims.OnBehalfOf == nil || claims.OnBehalfOf.Sub != "auth0|user-1" || claims.OnBehalfOf.OrgID != "tenant-1" {
			t.Fatalf("unexpected on_behalf_of: %+v", claims.OnBehalfOf)
		}
		assertAcceptedByEd25519Receiver(t, gotToken, "gateway", callerKeys)
	})

	t.Run("fails closed when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		if serviceauth.CanSign("") {
			t.Fatal("CanSign(\"\") must be false without SERVICE_AUTH_ED25519_PRIVATE_KEY")
		}
		pub, err := signals.NewGatewayPublisher("https://api.kombify.io/v1/agents/ril-ops/signals", nil)
		if pub != nil || !errors.Is(err, serviceauth.ErrNoSigningKey) {
			t.Fatalf("expected ErrNoSigningKey and nil publisher, got pub=%v err=%v", pub, err)
		}
	})

	t.Run("fails closed on malformed SERVICE_AUTH_ED25519_PRIVATE_KEY", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, kid+"=not-a-key")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		if serviceauth.Check() == nil {
			t.Fatal("Check() must report malformed SERVICE_AUTH_ED25519_PRIVATE_KEY")
		}
		if serviceauth.CanSign("") {
			t.Fatal("CanSign(\"\") must be false on malformed SERVICE_AUTH_ED25519_PRIVATE_KEY")
		}
		pub, err := signals.NewGatewayPublisher("https://api.kombify.io/v1/agents/ril-ops/signals", nil)
		if pub != nil || err == nil {
			t.Fatalf("expected error and nil publisher, got pub=%v err=%v", pub, err)
		}
		if errors.Is(err, serviceauth.ErrNoSigningKey) {
			t.Fatalf("malformed key reported as missing key: %v", err)
		}
		if !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
			t.Fatalf("expected ErrInvalidKeyMaterial, got %v", err)
		}
	})
}

// Boundary: Homelab's outbound Notifications engine client signs EdDSA using
// HOMELAB_NOTIFICATIONS_ED25519_PRIVATE_KEY (when set) or the process
// SERVICE_AUTH_ED25519_PRIVATE_KEY, never falling back to shared
// SERVICE_AUTH_SECRET HS256, and fails closed on missing or malformed keys.
func TestNotificationsEngineIsEd25519Only(t *testing.T) {
	const (
		dedicatedKid = "homelab-notif-dedicated"
		processKid   = "homelab-proc-2026-12"
		sharedSecret = "shared-hs256-secret"
		sharedNext   = "shared-hs256-secret-next"
	)
	dedicatedPrivate, dedicatedPublic, err := servicecall.GenerateSigningKey("homelab", dedicatedKid)
	if err != nil {
		t.Fatal(err)
	}
	_, dedicatedKey, err := servicecall.ParseSigningKey(dedicatedPrivate)
	if err != nil {
		t.Fatal(err)
	}
	dedicatedCallerKeys, err := servicecall.ParseCallerPublicKeys(dedicatedPublic)
	if err != nil {
		t.Fatal(err)
	}

	processPrivate, processPublic, err := servicecall.GenerateSigningKey("homelab", processKid)
	if err != nil {
		t.Fatal(err)
	}
	_, processKey, err := servicecall.ParseSigningKey(processPrivate)
	if err != nil {
		t.Fatal(err)
	}
	processCallerKeys, err := servicecall.ParseCallerPublicKeys(processPublic)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("signs EdDSA with dedicated key when process key is withheld", func(t *testing.T) {
		var gotAuthHeader, gotServiceHeader string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotServiceHeader = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feed":[]}`))
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("NOTIFICATIONS_ENGINE_URL", upstream.URL)
		t.Setenv(notifications.SigningKeyEnv, dedicatedPrivate)
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		engine := notifications.NewEngineFromEnv()
		if !engine.Configured() {
			t.Fatal("engine with dedicated Ed25519 key must report Configured() == true")
		}
		res, err := engine.Feed(t.Context(), "auth0|user-1", 10)
		if err != nil || res.Status != http.StatusOK {
			t.Fatalf("Feed failed: res=%+v err=%v", res, err)
		}
		if gotAuthHeader != "Bearer "+gotServiceHeader {
			t.Fatalf("Authorization header mismatch: auth=%q service=%q", gotAuthHeader, gotServiceHeader)
		}
		claims := assertEdDSAJWT(t, gotServiceHeader, dedicatedKid, dedicatedKey, sharedSecret, sharedNext)
		if claims.Iss != "kombify-homelab" || claims.Aud != "kombify-notifications" || claims.Svc != "homelab" || claims.Scope != "notifications:read" {
			t.Fatalf("unexpected claims: %+v", claims)
		}
		assertAcceptedByEd25519Receiver(t, gotServiceHeader, "notifications", dedicatedCallerKeys)
	})

	t.Run("dedicated key takes precedence over process key", func(t *testing.T) {
		var gotToken string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"dispatch_id":"d-1","feed_item_id":"f-1"}`))
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("NOTIFICATIONS_ENGINE_URL", upstream.URL)
		t.Setenv(notifications.SigningKeyEnv, dedicatedPrivate)
		t.Setenv(servicecall.EnvEd25519PrivateKey, processPrivate)
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		engine := notifications.NewEngineFromEnv()
		if !engine.Configured() {
			t.Fatal("engine must report Configured() == true")
		}
		res, err := engine.DispatchProduct(t.Context(), notifications.ProductEvent{
			Topic:          "system.service-degraded",
			Auth0UserID:    "auth0|user-1",
			IdempotencyKey: "idem-1",
			Payload:        map[string]any{"subject": "test"},
		})
		if err != nil || res.DispatchID != "d-1" {
			t.Fatalf("DispatchProduct failed: res=%+v err=%v", res, err)
		}
		claims := assertEdDSAJWT(t, gotToken, dedicatedKid, dedicatedKey, sharedSecret, sharedNext)
		if claims.Iss != "kombify-homelab" || claims.Aud != "kombify-notifications" || claims.Svc != "homelab" || claims.Scope != "notifications:dispatch" {
			t.Fatalf("unexpected claims: %+v", claims)
		}
		if ed25519SignatureMatches(processKey, gotToken) {
			t.Fatal("dedicated key did not take precedence over process key")
		}
	})

	t.Run("falls back to process Ed25519 key when dedicated key is absent", func(t *testing.T) {
		var gotToken string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feed":[]}`))
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("NOTIFICATIONS_ENGINE_URL", upstream.URL)
		t.Setenv(notifications.SigningKeyEnv, "")
		t.Setenv(servicecall.EnvEd25519PrivateKey, processPrivate)
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		engine := notifications.NewEngineFromEnv()
		if !engine.Configured() {
			t.Fatal("engine with process Ed25519 key must report Configured() == true")
		}
		res, err := engine.Feed(t.Context(), "auth0|user-2", 5)
		if err != nil || res.Status != http.StatusOK {
			t.Fatalf("Feed failed: res=%+v err=%v", res, err)
		}
		claims := assertEdDSAJWT(t, gotToken, processKid, processKey, sharedSecret, sharedNext)
		if claims.Iss != "kombify-homelab" || claims.Aud != "kombify-notifications" || claims.Svc != "homelab" || claims.Scope != "notifications:read" {
			t.Fatalf("unexpected claims: %+v", claims)
		}
		assertAcceptedByEd25519Receiver(t, gotToken, "notifications", processCallerKeys)
	})

	t.Run("fails closed when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("NOTIFICATIONS_ENGINE_URL", upstream.URL)
		t.Setenv(notifications.SigningKeyEnv, "")
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		engine := notifications.NewEngineFromEnv()
		if engine.Configured() {
			t.Fatal("engine must report Configured() == false with only SERVICE_AUTH_SECRET")
		}
		if _, err := engine.Feed(t.Context(), "auth0|user-1", 10); !errors.Is(err, notifications.ErrNotConfigured) {
			t.Fatalf("expected ErrNotConfigured from Feed, got %v", err)
		}
		if _, err := engine.DispatchProduct(t.Context(), notifications.ProductEvent{
			Topic:          "system.service-degraded",
			Auth0UserID:    "auth0|user-1",
			IdempotencyKey: "idem-2",
		}); !errors.Is(err, notifications.ErrNotConfigured) {
			t.Fatalf("expected ErrNotConfigured from DispatchProduct, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 upstream requests without Ed25519 key, got %d", hits.Load())
		}
	})

	t.Run("fails closed with parse error on malformed dedicated key", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("NOTIFICATIONS_ENGINE_URL", upstream.URL)
		t.Setenv(notifications.SigningKeyEnv, dedicatedKid+"=not-a-key")
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		engine := notifications.NewEngineFromEnv()
		if !engine.Configured() {
			t.Fatal("malformed dedicated key must count as Configured() == true so calls fail visibly")
		}
		_, err := engine.Feed(t.Context(), "auth0|user-1", 10)
		if err == nil || errors.Is(err, notifications.ErrNotConfigured) {
			t.Fatalf("expected parse error from Feed, got %v", err)
		}
		if !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
			t.Fatalf("expected ErrInvalidKeyMaterial, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 upstream requests on malformed key, got %d", hits.Load())
		}
	})

	t.Run("fails closed with parse error on malformed process key", func(t *testing.T) {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("NOTIFICATIONS_ENGINE_URL", upstream.URL)
		t.Setenv(notifications.SigningKeyEnv, "")
		t.Setenv(servicecall.EnvEd25519PrivateKey, processKid+"=not-a-key")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		engine := notifications.NewEngineFromEnv()
		if !engine.Configured() {
			t.Fatal("malformed process key must count as Configured() == true so calls fail visibly")
		}
		_, err := engine.Feed(t.Context(), "auth0|user-1", 10)
		if err == nil || errors.Is(err, notifications.ErrNotConfigured) {
			t.Fatalf("expected parse error from Feed, got %v", err)
		}
		if !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
			t.Fatalf("expected ErrInvalidKeyMaterial, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 upstream requests on malformed process key, got %d", hits.Load())
		}
	})
}

func assertEdDSAJWT(t *testing.T, token, wantKid string, key ed25519.PrivateKey, sharedSecret, sharedNext string) servicecall.Claims {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token is not a 3-part JWT: %q", token)
	}
	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if unmarshalErr := json.Unmarshal(rawHeader, &header); unmarshalErr != nil {
		t.Fatalf("unmarshal JWT header: %v", unmarshalErr)
	}
	if header.Alg != "EdDSA" || header.Kid != wantKid {
		t.Fatalf("header alg=%q kid=%q, want EdDSA %q", header.Alg, header.Kid, wantKid)
	}
	if !ed25519SignatureMatches(key, token) {
		t.Fatal("EdDSA signature does not verify against expected Ed25519 key")
	}
	if _, verifyErr := servicecall.VerifyToken(token, sharedSecret, sharedNext); verifyErr == nil {
		t.Fatal("token unexpectedly verified under shared HS256 secret")
	}
	rawPayload, payloadErr := base64.RawURLEncoding.DecodeString(parts[1])
	if payloadErr != nil {
		t.Fatalf("decode JWT payload: %v", payloadErr)
	}
	var claims servicecall.Claims
	if claimErr := json.Unmarshal(rawPayload, &claims); claimErr != nil {
		t.Fatalf("unmarshal JWT claims: %v", claimErr)
	}
	return claims
}

func ed25519SignatureMatches(key ed25519.PrivateKey, token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	public, ok := key.Public().(ed25519.PublicKey)
	return ok && ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), sig)
}

func assertAcceptedByEd25519Receiver(t *testing.T, token, target string, callerKeys map[string]servicecall.CallerPublicKey) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	cfg := servicecall.Config{
		ServiceName:      target,
		Target:           target,
		Enabled:          true,
		RequireEd25519:   true,
		AllowedCallers:   []string{"homelab"},
		CallerPublicKeys: callerKeys,
	}
	servicecall.RequireServiceAuth(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Ed25519-only receiver %q rejected token with status %d", target, rec.Code)
	}
}

// Boundary: Simulate runtime actions sign EdDSA under SERVICE_AUTH_ED25519_PRIVATE_KEY
// without SERVICE_AUTH_SECRET, retain HS256 fallback during transition, and fail
// closed with the parse error on malformed Ed25519 key material.
func TestSimulateRuntimeActionsEd25519Readiness(t *testing.T) {
	const (
		kid          = "homelab-sim-2026-12"
		sharedSecret = "shared-sim-hs256-secret"
	)
	private, public, err := servicecall.GenerateSigningKey("homelab", kid)
	if err != nil {
		t.Fatal(err)
	}
	_, signingKey, err := servicecall.ParseSigningKey(private)
	if err != nil {
		t.Fatal(err)
	}
	callerKeys, err := servicecall.ParseCallerPublicKeys(public)
	if err != nil {
		t.Fatal(err)
	}

	clearSimulateEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("HOMELAB_DATA_DIR", t.TempDir())
		t.Setenv("HOMELAB_SIMULATE_ACTIONS_URL", "")
		t.Setenv("HOMELAB_KOMBISIM_URL", "")
		t.Setenv("KOMBIFY_URL_VPS_SIMULATE", "")
		t.Setenv("KOMBIFY_URL_PUBLIC_SIMULATE", "")
		t.Setenv("KOMBISIM_URL", "")
		t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "")
		t.Setenv("HOMELAB_SIMULATION_GATE_PATH", "")
		t.Setenv(servicecall.EnvSecret, "")
		t.Setenv(servicecall.EnvSecretNext, "")
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)
	}

	t.Run("signs EdDSA without SERVICE_AUTH_SECRET", func(t *testing.T) {
		clearSimulateEnv(t)
		var gotToken string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"status":"ready"}}`))
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("HOMELAB_SIMULATE_ACTIONS_URL", upstream.URL)
		t.Setenv(servicecall.EnvEd25519PrivateKey, private)
		serviceauth.ResetForTest()

		actions, diag := jobs.RuntimeActionsFromEnv(jobs.RuntimeActions{})
		if actions.SimulationGate == nil {
			t.Fatalf("SimulationGate not configured with Ed25519-only; warnings=%v", diag.Warnings)
		}
		if err := actions.SimulationGate.Run(t.Context(), jobs.RuntimeActionRequest{StackID: "stk-1"}); err != nil {
			t.Fatalf("SimulationGate.Run: %v", err)
		}
		claims := assertEdDSAJWT(t, gotToken, kid, signingKey, sharedSecret, "")
		if claims.Iss != "kombify-homelab" || claims.Aud != "kombify-simulate" || claims.Svc != "homelab" {
			t.Fatalf("unexpected claims: %+v", claims)
		}
		assertAcceptedByEd25519Receiver(t, gotToken, "simulate", callerKeys)
	})

	t.Run("preserves HS256 fallback when only SERVICE_AUTH_SECRET is set", func(t *testing.T) {
		clearSimulateEnv(t)
		var gotToken string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"status":"ready"}}`))
		}))
		t.Cleanup(upstream.Close)

		t.Setenv("HOMELAB_SIMULATE_ACTIONS_URL", upstream.URL)
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		serviceauth.ResetForTest()

		actions, diag := jobs.RuntimeActionsFromEnv(jobs.RuntimeActions{})
		if actions.SimulationGate == nil {
			t.Fatalf("SimulationGate not configured with HS256 fallback; warnings=%v", diag.Warnings)
		}
		if err := actions.SimulationGate.Run(t.Context(), jobs.RuntimeActionRequest{StackID: "stk-1"}); err != nil {
			t.Fatalf("SimulationGate.Run: %v", err)
		}
		claims, verifyErr := servicecall.VerifyToken(gotToken, sharedSecret, "")
		if verifyErr != nil || claims.Aud != "kombify-simulate" || claims.Svc != "homelab" {
			t.Fatalf("HS256 fallback verify failed: claims=%+v err=%v", claims, verifyErr)
		}
	})

	t.Run("fails closed with parse diagnostic on malformed Ed25519 key", func(t *testing.T) {
		for _, secret := range []string{"", sharedSecret} {
			clearSimulateEnv(t)
			t.Setenv("HOMELAB_SIMULATE_ACTIONS_URL", "https://simulate.example.test")
			t.Setenv(servicecall.EnvSecret, secret)
			t.Setenv(servicecall.EnvEd25519PrivateKey, kid+"=not-a-key")
			serviceauth.ResetForTest()

			actions, diag := jobs.RuntimeActionsFromEnv(jobs.RuntimeActions{})
			if actions.SimulationGate != nil {
				t.Fatalf("malformed Ed25519 key configured SimulationGate (secret set=%t)", secret != "")
			}
			joined := strings.Join(diag.Warnings, "\n")
			if !strings.Contains(joined, "invalid Ed25519 key material") {
				t.Fatalf("expected invalid Ed25519 warning (secret set=%t), got %v", secret != "", diag.Warnings)
			}
		}
	})

	t.Run("missing URL diagnostic names SERVICE_AUTH_ED25519_PRIVATE_KEY", func(t *testing.T) {
		clearSimulateEnv(t)
		_, diag := jobs.RuntimeActionsFromEnv(jobs.RuntimeActions{})
		joined := strings.Join(diag.Warnings, "\n")
		if !strings.Contains(joined, servicecall.EnvEd25519PrivateKey) {
			t.Fatalf("expected missing URL warning to name %s, got %v", servicecall.EnvEd25519PrivateKey, diag.Warnings)
		}
	})
}

// Boundary: guardreach.NewGateway and serverownerfga.NewClient work with
// Ed25519-only (empty shared secret) and fail closed immediately on malformed
// Ed25519 key material instead of falling back to HS256.
func TestGuardReachAndServerOwnerFGAEd25519Readiness(t *testing.T) {
	const (
		kid          = "homelab-edge-2026-12"
		sharedSecret = "shared-hs256-secret-for-test"
	)
	private, public, err := servicecall.GenerateSigningKey("homelab", kid)
	if err != nil {
		t.Fatal(err)
	}
	_, signingKey, err := servicecall.ParseSigningKey(private)
	if err != nil {
		t.Fatal(err)
	}
	callerKeys, err := servicecall.ParseCallerPublicKeys(public)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("guardreach.NewGateway succeeds Ed25519-only and fails closed on malformed key", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, private)
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		if _, err := guardreach.NewGateway(guardreach.GatewayConfig{BaseURL: "https://api.kombify.io"}); err != nil {
			t.Fatalf("guardreach.NewGateway Ed25519-only failed: %v", err)
		}

		t.Setenv(servicecall.EnvEd25519PrivateKey, kid+"=not-a-key")
		serviceauth.ResetForTest()
		if _, err := guardreach.NewGateway(guardreach.GatewayConfig{BaseURL: "https://api.kombify.io", Secret: "dedicated-connect-secret"}); !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
			t.Fatalf("expected ErrInvalidKeyMaterial from guardreach.NewGateway with malformed key, got %v", err)
		}
	})

	t.Run("serverownerfga.NewClient signs EdDSA without secret and fails closed on malformed key", func(t *testing.T) {
		var gotToken string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get(servicecall.HeaderServiceAuth)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"projected":1,"outcomes":["applied"]}`))
		}))
		t.Cleanup(upstream.Close)

		t.Setenv(servicecall.EnvEd25519PrivateKey, private)
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		serviceauth.ResetForTest()
		t.Cleanup(serviceauth.ResetForTest)

		client, err := serverownerfga.NewClient(serverownerfga.ClientConfig{BaseURL: upstream.URL})
		if err != nil {
			t.Fatalf("serverownerfga.NewClient Ed25519-only failed: %v", err)
		}
		err = client.PublishServers(t.Context(), "usr:auth0|owner1", []serverregistry.ProjectedServer{{
			ServerID: "srv-1", TenantID: "usr:auth0|owner1", OwnerID: "auth0|owner1", LifecycleState: "active", AggregateRevision: 1,
		}})
		if err != nil {
			t.Fatalf("PublishServers: %v", err)
		}
		claims := assertEdDSAJWT(t, gotToken, kid, signingKey, sharedSecret, "")
		if claims.Aud != "kombify-administration" || claims.Svc != "homelab" || claims.Scope != serverownerfga.Scope {
			t.Fatalf("unexpected serverownerfga claims: %+v", claims)
		}
		assertAcceptedByEd25519Receiver(t, gotToken, "administration", callerKeys)

		t.Setenv(servicecall.EnvEd25519PrivateKey, kid+"=not-a-key")
		serviceauth.ResetForTest()
		for _, sec := range []string{"", sharedSecret} {
			_, err := serverownerfga.NewClient(serverownerfga.ClientConfig{BaseURL: upstream.URL, ServiceAuthSecret: sec})
			if !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
				t.Fatalf("expected ErrInvalidKeyMaterial (secret set=%t), got %v", sec != "", err)
			}
		}
	})
}

// Boundary: isolated household and platformprojection workers refuse Ed25519
// process service-auth custody alongside SERVICE_AUTH_SECRET.
func TestIsolatedRuntimesRefuseServiceAuthEd25519Custody(t *testing.T) {
	forbidden := []string{
		"SERVICE_AUTH_ED25519_PRIVATE_KEY",
		"SERVICE_AUTH_ED25519_PRIVATE_KEY_STAGED",
		"SERVICE_AUTH_ED25519_PUBLIC_KEYS",
	}

	t.Run("standalone household worker", func(t *testing.T) {
		for _, envName := range forbidden {
			t.Run(envName, func(t *testing.T) {
				t.Setenv("HOMELAB_HOUSEHOLD_WORKER_MODE", "standalone")
				t.Setenv("HOMELAB_RELEASE_CHANNEL", "stable")
				t.Setenv(db.EnvDatabaseMigrationMode, "verify")
				t.Setenv(db.EnvAllowDBGenesis, "false")
				t.Setenv(db.EnvMigrationDatabaseURL, "")
				for _, clearName := range append([]string{"DATABASE_URL", "HOMELAB_ADVANCED_ISSUER_DATABASE_URL", "HOMELAB_PROVIDER_CONTROL_RUNTIME_DATABASE_URL", "HOMELAB_ADVANCED_ISSUER_KEY", "HOMELAB_DB_CONTEXT_KEY", "SERVICE_AUTH_SECRET", "SERVICE_AUTH_SECRET_NEXT"}, forbidden...) {
					t.Setenv(clearName, "")
				}
				t.Setenv(envName, "unrelated-custody")

				_, err := household.OpenSystemWorkerFromEnv(t.Context(), false)
				if err == nil || !strings.Contains(err.Error(), "standalone household process received unrelated custody") {
					t.Fatalf("expected unrelated custody refusal for %s, got %v", envName, err)
				}
			})
		}
	})

	t.Run("platform projection runtime", func(t *testing.T) {
		for _, envName := range forbidden {
			t.Run(envName, func(t *testing.T) {
				t.Setenv("HOMELAB_RELEASE_CHANNEL", "stable")
				t.Setenv(db.EnvDatabaseMigrationMode, "verify")
				t.Setenv(db.EnvAllowDBGenesis, "false")
				t.Setenv("HOMELAB_PLATFORM_PROJECTION_ENABLED", "false")
				for _, clearName := range append([]string{
					"DATABASE_URL", db.EnvMigrationDatabaseURL, "HOMELAB_MANAGED_TEST_ADMIN_DATABASE_URL",
					"HOMELAB_PROVIDER_CONTROL_RUNTIME_DATABASE_URL", "HOMELAB_ADVANCED_ISSUER_DATABASE_URL",
					"HOMELAB_ADVANCED_ISSUER_KEY", "HOMELAB_ENCRYPTION_KEY", "HOMELAB_ADVANCED_ISSUER_CALLER_GRANTS",
					"HOMELAB_DB_CONTEXT_KEY", "SERVICE_AUTH_SECRET", "SERVICE_AUTH_SECRET_NEXT",
					"HOMELAB_HOUSEHOLD_WORKER_DATABASE_URL", "HOMELAB_HOUSEHOLD_CLOUD_DATABASE_URL",
					"HOMELAB_BACKUP_WORKER_DATABASE_URL", "HOMELAB_BACKUP_ENTITLEMENTS_DATABASE_URL",
					"HOMELAB_BACKUP_WORKER_MODE", "HOMELAB_HOUSEHOLD_WORKER_MODE",
				}, forbidden...) {
					t.Setenv(clearName, "")
				}
				t.Setenv(envName, "unrelated-custody")

				_, err := platformprojection.OpenFromEnv(t.Context())
				if err == nil || !strings.Contains(err.Error(), "platform projection received unrelated custody") {
					t.Fatalf("expected unrelated custody refusal for %s, got %v", envName, err)
				}
			})
		}
	})
}
