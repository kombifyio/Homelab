package serviceauth

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
)

// Boundary: the environment decides signing and verification, and a malformed
// key fails closed instead of leaving the shared HS256 secret in charge.
func TestEnvDrivesEd25519AndMalformedKeyFailsClosed(t *testing.T) {
	private, public, err := servicecall.GenerateSigningKey("homelab", "ts-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(servicecall.EnvEd25519PrivateKey, private)
	t.Setenv(servicecall.EnvEd25519PublicKeys, public)
	t.Setenv(servicecall.EnvRequireEd25519, "true")
	reset()
	t.Cleanup(reset)

	base := servicecall.Config{ServiceName: "homelab", Target: "homelab", Secret: "shared", Enabled: true,
		AllowedCallers: []string{"homelab"}}
	cfg, err := Apply(base)
	if err != nil {
		t.Fatal(err)
	}
	reach := func(token string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(servicecall.HeaderServiceAuth, token)
		servicecall.RequireServiceAuth(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})).ServeHTTP(rec, req)
		return rec.Code
	}

	edToken, err := servicecall.IssueToken(cfg, "homelab", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if code := reach(edToken); code != http.StatusOK {
		t.Fatalf("EdDSA token refused: %d", code)
	}
	hsToken, err := servicecall.IssueToken(base, "homelab", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if code := reach(hsToken); code == http.StatusOK {
		t.Fatal("HS256 token accepted although Ed25519 is required")
	}

	t.Setenv(servicecall.EnvEd25519PrivateKey, "ts-1=not-a-key")
	reset()
	if Check() == nil {
		t.Fatal("malformed key accepted")
	}
	if _, err := Apply(base); err == nil {
		t.Fatal("malformed key fell back to HS256")
	}
}

// Boundary: an Ed25519 public set alone lets a receiver verify without the
// shared secret, and with neither configured every gate fails closed.
func TestEd25519AloneIsEnoughAndNeitherFailsClosed(t *testing.T) {
	private, public, err := servicecall.GenerateSigningKey("homelab", "ts-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(servicecall.EnvEd25519PrivateKey, "")
	t.Setenv(servicecall.EnvEd25519PublicKeys, "")
	t.Setenv(servicecall.EnvRequireEd25519, "")
	reset()
	t.Cleanup(reset)
	if CanVerifyEd25519() || CanSign("") {
		t.Fatal("neither secret nor key must fail closed")
	}

	t.Setenv(servicecall.EnvEd25519PrivateKey, private)
	t.Setenv(servicecall.EnvEd25519PublicKeys, public)
	reset()
	if !CanVerifyEd25519() || !CanSign("") {
		t.Fatal("Ed25519 key material alone must be enough")
	}
	cfg, err := Apply(servicecall.Config{ServiceName: "homelab", Target: "homelab", Enabled: true,
		AllowedCallers: []string{"homelab"}})
	if err != nil {
		t.Fatal(err)
	}
	token, err := servicecall.IssueToken(cfg, "homelab", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	servicecall.RequireServiceAuth(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("EdDSA token without secret = %d", rec.Code)
	}
}

// Boundary: a hand-built claim set (Gateway Connect tokens carry a jti and an
// owner identity) is signed EdDSA under the process key and accepted by a
// receiver bound to that key; without a key nothing is signed.
func TestSignEdDSAIsAcceptedByTheKeyBoundReceiver(t *testing.T) {
	private, public, err := servicecall.GenerateSigningKey("homelab", "ts-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(servicecall.EnvEd25519PrivateKey, "")
	t.Setenv(servicecall.EnvEd25519PublicKeys, "")
	reset()
	t.Cleanup(reset)
	if _, ok, err := SignEdDSA([]byte(`{}`)); ok || err != nil {
		t.Fatalf("signed without a key: ok=%v err=%v", ok, err)
	}

	t.Setenv(servicecall.EnvEd25519PrivateKey, private)
	t.Setenv(servicecall.EnvEd25519PublicKeys, public)
	reset()
	now := time.Now()
	payload, _ := json.Marshal(map[string]any{
		"iss": "kombify-homelab", "aud": "kombify-gateway", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"svc": "homelab", "scope": "connect:homelab-nodes:read", "jti": "0123456789abcdef0123",
	})
	token, ok, err := SignEdDSA(payload)
	if err != nil || !ok {
		t.Fatalf("sign: ok=%v err=%v", ok, err)
	}
	cfg, err := Apply(servicecall.Config{ServiceName: "gateway", Target: "gateway", Enabled: true, AllowedCallers: []string{"homelab"}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	servicecall.RequireServiceAuth(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("EdDSA hand-built token = %d", rec.Code)
	}
}

// Boundary: an own-key client signs EdDSA under the process key and never
// keeps a caller-supplied shared secret, including when that secret is also
// present in the environment. A missing or malformed private key builds nothing.
func TestNewOwnKeyClientIsEd25519Only(t *testing.T) {
	const kid = "techstack-2026-10"
	private, _, err := servicecall.GenerateSigningKey("homelab", kid)
	if err != nil {
		t.Fatal(err)
	}
	_, parsedKey, err := servicecall.ParseSigningKey(private)
	if err != nil {
		t.Fatal(err)
	}
	const suppliedSecret = "caller-supplied-shared-secret"
	const suppliedNext = "caller-supplied-shared-secret-next"
	caller := servicecall.Config{
		ServiceName: "homelab", Target: "cloud", Scope: "data-profile.read",
		Secret: suppliedSecret, SecretNext: suppliedNext, TokenTTL: time.Minute,
	}

	t.Run("signs EdDSA with the configured kid and drops caller secrets", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, private)
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, suppliedSecret)
		t.Setenv(servicecall.EnvSecretNext, suppliedNext)
		reset()
		t.Cleanup(reset)

		client, err := NewOwnKeyClient(caller)
		if err != nil {
			t.Fatal(err)
		}
		if secret, next := ownKeyClientSecrets(t, client); secret != "" || next != "" {
			t.Fatal("caller-supplied shared secrets were retained on the client")
		}
		var token string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token = r.Header.Get(servicecall.HeaderServiceAuth)
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(upstream.Close)
		res, err := client.Get(t.Context(), upstream.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := res.Body.Close(); err != nil {
			t.Fatal(err)
		}
		alg, gotKid := jwtAlgKid(t, token)
		if alg != "EdDSA" || gotKid != kid {
			t.Fatalf("token header alg=%s kid=%s, want EdDSA %s", alg, gotKid, kid)
		}
		if !ed25519TokenSignedBy(parsedKey, token) {
			t.Fatal("EdDSA signature does not match SERVICE_AUTH_ED25519_PRIVATE_KEY")
		}
		if _, err := servicecall.VerifyToken(token, suppliedSecret, suppliedNext); err == nil {
			t.Fatal("own-key token verified under the caller-supplied HS256 secret")
		}
	})

	t.Run("fails closed without a key even when the shared secret is set", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, suppliedSecret)
		t.Setenv(servicecall.EnvSecretNext, suppliedNext)
		reset()
		t.Cleanup(reset)

		got, err := NewOwnKeyClient(caller)
		if !errors.Is(err, ErrNoSigningKey) || got != nil {
			t.Fatalf("own-key client built from the shared secret alone: %v", err)
		}
	})

	t.Run("fails closed on a malformed private key", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, kid+"=not-a-key")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, suppliedSecret)
		reset()
		t.Cleanup(reset)

		got, err := NewOwnKeyClient(caller)
		if err == nil || got != nil {
			t.Fatal("own-key client built from a malformed signing key")
		}
		if errors.Is(err, ErrNoSigningKey) {
			t.Fatal("malformed signing key reported as a missing key")
		}
		if !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
			t.Fatal("malformed signing key was not refused as invalid key material")
		}
	})
}

// Boundary: ApplyInboundEd25519 and CanVerifyEd25519 enforce Ed25519-only
// inbound verification against SERVICE_AUTH_ED25519_PUBLIC_KEYS, dropping any
// shared HS256 secret and forcing RequireEd25519 even when
// SERVICE_AUTH_REQUIRE_ED25519 is unset.
func TestApplyInboundEd25519IsEd25519Only(t *testing.T) {
	const (
		kid          = "cloud-inbound-2026-12"
		sharedSecret = "shared-hs256-secret"
		sharedNext   = "shared-hs256-secret-next"
	)
	private, public, err := servicecall.GenerateSigningKey("cloud", kid)
	if err != nil {
		t.Fatal(err)
	}
	parsedKid, signingKey, err := servicecall.ParseSigningKey(private)
	if err != nil {
		t.Fatal(err)
	}
	bogusPriv, bogusPub, err := servicecall.GenerateSigningKey("cloud", "caller-supplied-bogus")
	if err != nil {
		t.Fatal(err)
	}
	bogusKid, bogusKey, err := servicecall.ParseSigningKey(bogusPriv)
	if err != nil {
		t.Fatal(err)
	}
	bogusCallerKeys, err := servicecall.ParseCallerPublicKeys(bogusPub)
	if err != nil {
		t.Fatal(err)
	}

	base := servicecall.Config{
		ServiceName:      "homelab",
		Secret:           sharedSecret,
		SecretNext:       sharedNext,
		SigningKey:       signingKey,
		SigningKeyID:     parsedKid,
		CallerPublicKeys: bogusCallerKeys,
		AllowedCallers:   []string{"cloud"},
	}

	t.Run("accepts EdDSA and rejects HS256 even with SERVICE_AUTH_SECRET set and RequireEd25519 unset", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, public)
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		reset()
		t.Cleanup(reset)

		if !CanVerifyEd25519() {
			t.Fatal("CanVerifyEd25519() must be true when SERVICE_AUTH_ED25519_PUBLIC_KEYS is set")
		}
		cfg, err := ApplyInboundEd25519(base)
		if err != nil {
			t.Fatalf("ApplyInboundEd25519: %v", err)
		}
		if cfg.Secret != "" || cfg.SecretNext != "" {
			t.Fatal("ApplyInboundEd25519 retained caller-supplied shared secrets")
		}
		if cfg.SigningKey != nil || cfg.SigningKeyID != "" {
			t.Fatal("ApplyInboundEd25519 retained signing key on inbound config")
		}
		if !cfg.Enabled || !cfg.RequireEd25519 {
			t.Fatalf("ApplyInboundEd25519 must force Enabled and RequireEd25519: enabled=%v require=%v", cfg.Enabled, cfg.RequireEd25519)
		}
		if _, leaked := cfg.CallerPublicKeys[bogusKid]; leaked {
			t.Fatal("ApplyInboundEd25519 retained caller-supplied CallerPublicKeys instead of process keys")
		}

		verify := func(token string) int {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set(servicecall.HeaderServiceAuth, token)
			servicecall.RequireServiceAuth(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(rec, req)
			return rec.Code
		}

		edToken, err := servicecall.IssueToken(servicecall.Config{
			ServiceName: "cloud", SigningKey: signingKey, SigningKeyID: parsedKid, TokenTTL: time.Minute,
		}, "homelab", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if code := verify(edToken); code != http.StatusOK {
			t.Fatalf("valid EdDSA token status = %d, want 200", code)
		}

		hsToken, err := servicecall.IssueToken(servicecall.Config{
			ServiceName: "cloud", Secret: sharedSecret, TokenTTL: time.Minute,
		}, "homelab", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if code := verify(hsToken); code != http.StatusUnauthorized {
			t.Fatalf("HS256 token status = %d, want 401", code)
		}

		bogusToken, err := servicecall.IssueToken(servicecall.Config{
			ServiceName: "cloud", SigningKey: bogusKey, SigningKeyID: bogusKid, TokenTTL: time.Minute,
		}, "homelab", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if code := verify(bogusToken); code != http.StatusUnauthorized {
			t.Fatalf("untrusted EdDSA key status = %d, want 401", code)
		}

		// Mutating the returned map must not corrupt cached process keys.
		delete(cfg.CallerPublicKeys, parsedKid)
		again, err := ApplyInboundEd25519(servicecall.Config{ServiceName: "homelab", AllowedCallers: []string{"cloud"}})
		if err != nil {
			t.Fatalf("second ApplyInboundEd25519: %v", err)
		}
		if _, ok := again.CallerPublicKeys[parsedKid]; !ok {
			t.Fatal("mutating returned CallerPublicKeys corrupted process cache")
		}
	})

	t.Run("fails closed without caller keys even when SERVICE_AUTH_SECRET is set", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		t.Setenv(servicecall.EnvSecretNext, sharedNext)
		reset()
		t.Cleanup(reset)

		if CanVerifyEd25519() {
			t.Fatal("CanVerifyEd25519() must be false when only SERVICE_AUTH_SECRET is set")
		}
		if _, err := ApplyInboundEd25519(base); !errors.Is(err, ErrNoCallerKeys) {
			t.Fatalf("expected ErrNoCallerKeys, got %v", err)
		}
	})

	t.Run("fails closed on malformed SERVICE_AUTH_ED25519_PUBLIC_KEYS", func(t *testing.T) {
		t.Setenv(servicecall.EnvEd25519PrivateKey, "")
		t.Setenv(servicecall.EnvEd25519PublicKeys, "cloud:bad=not-a-key")
		t.Setenv(servicecall.EnvRequireEd25519, "")
		t.Setenv(servicecall.EnvSecret, sharedSecret)
		reset()
		t.Cleanup(reset)

		if CanVerifyEd25519() {
			t.Fatal("CanVerifyEd25519() must be false on malformed public keys")
		}
		_, err := ApplyInboundEd25519(base)
		if err == nil || errors.Is(err, ErrNoCallerKeys) {
			t.Fatalf("expected parse error, got %v", err)
		}
		if !errors.Is(err, servicecall.ErrInvalidKeyMaterial) {
			t.Fatalf("expected ErrInvalidKeyMaterial, got %v", err)
		}
	})
}

func jwtAlgKid(t *testing.T, token string) (alg, kid string) {
	t.Helper()
	header, _, ok := strings.Cut(token, ".")
	if !ok || header == "" {
		t.Fatal("token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		t.Fatal(err)
	}
	var fields struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	return fields.Alg, fields.Kid
}

func ed25519TokenSignedBy(key ed25519.PrivateKey, token string) bool {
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

// ownKeyClientSecrets reads the unexported client config. The security
// property is that the shared secret is gone, not merely unused because
// IssueToken prefers a signing key.
func ownKeyClientSecrets(t *testing.T, client *servicecall.Client) (secret, next string) {
	t.Helper()
	cfg := reflect.ValueOf(client).Elem().FieldByName("cfg")
	if !cfg.IsValid() {
		t.Fatal("servicecall.Client config is not readable")
	}
	sec := cfg.FieldByName("Secret")
	secNext := cfg.FieldByName("SecretNext")
	if !sec.IsValid() || !secNext.IsValid() {
		t.Fatal("servicecall.Config secret fields are not readable")
	}
	return sec.String(), secNext.String()
}
