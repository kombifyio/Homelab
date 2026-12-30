package serviceauth

import (
	"errors"
	"net/http"
	"net/http/httptest"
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
