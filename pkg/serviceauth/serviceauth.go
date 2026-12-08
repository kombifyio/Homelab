// Package serviceauth applies the per-caller Ed25519 service identity
// (AUTHENTICATION.md §8) to every servicecall.Config Homelab
// builds, so one environment decides how the whole process signs and verifies.
//
// The keys come from SERVICE_AUTH_ED25519_PRIVATE_KEY (this process as a
// caller), SERVICE_AUTH_ED25519_PUBLIC_KEYS (this process as a receiver) and
// SERVICE_AUTH_REQUIRE_ED25519. Inbound receivers built with
// ApplyInboundEd25519 / CanVerifyEd25519 admit EdDSA only against
// caller-bound public keys and never fall back to a shared HS256 secret;
// outbound clients built with NewOwnKeyClient sign only with this process's
// own Ed25519 key. Apply and CanSign preserve caller-provided shared secrets
// for legacy outbound edges whose receivers have not cut over yet. A
// malformed value never degrades to HS256; it makes Check, Apply,
// ApplyInboundEd25519, CanVerifyEd25519, NewOwnKeyClient and therefore every
// port that uses them fail closed with the parse error.
package serviceauth

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
)

type loaded struct {
	signingKey   ed25519.PrivateKey
	signingKeyID string
	callerKeys   map[string]servicecall.CallerPublicKey
	require      bool
	err          error
}

var (
	mu    sync.Mutex
	state *loaded
)

// load parses the environment once per process and remembers the outcome,
// including a failure, so a bad key stays bad for every caller.
func load() *loaded {
	mu.Lock()
	defer mu.Unlock()
	if state == nil {
		var probe servicecall.Config
		err := servicecall.LoadEd25519FromEnv(&probe)
		state = &loaded{
			signingKey:   probe.SigningKey,
			signingKeyID: probe.SigningKeyID,
			callerKeys:   probe.CallerPublicKeys,
			require:      probe.RequireEd25519,
			err:          err,
		}
	}
	return state
}

// Check reports a malformed Ed25519 environment. Startup calls it so a typo
// stops the process instead of silently leaving the shared secret in charge.
func Check() error { return load().err }

// Apply returns cfg with the process Ed25519 identity applied. Secret,
// SecretNext, AllowedCallers and every other field stay as the caller set them.
func Apply(cfg servicecall.Config) (servicecall.Config, error) {
	s := load()
	if s.err != nil {
		return cfg, s.err
	}
	if cfg.SigningKey == nil {
		cfg.SigningKey, cfg.SigningKeyID = s.signingKey, s.signingKeyID
	}
	if cfg.CallerPublicKeys == nil {
		cfg.CallerPublicKeys = s.callerKeys
	}
	cfg.RequireEd25519 = cfg.RequireEd25519 || s.require
	return cfg, nil
}

// CanSign reports whether this process can sign service tokens: the shared
// secret or its own Ed25519 key is enough, neither fails closed.
func CanSign(secret string) bool {
	return strings.TrimSpace(secret) != "" || load().signingKey != nil
}

// ErrNoSigningKey refuses an outbound call that must carry Homelab's own key.
var ErrNoSigningKey = errors.New("serviceauth: SERVICE_AUTH_ED25519_PRIVATE_KEY is required")

// NewOwnKeyClient is servicecall.NewClient signing only with this process's
// own Ed25519 key. Apply fails closed on a malformed Ed25519 environment.
// Any shared secret on cfg is dropped, so HS256 cannot be selected even when
// the caller passed one. Without the signing key it returns ErrNoSigningKey.
func NewOwnKeyClient(cfg servicecall.Config) (*servicecall.Client, error) {
	cfg.SigningKey, cfg.SigningKeyID = nil, ""
	cfg, err := Apply(cfg)
	if err != nil {
		return nil, err
	}
	cfg.Secret, cfg.SecretNext = "", ""
	if cfg.SigningKey == nil {
		return nil, ErrNoSigningKey
	}
	return servicecall.NewClient(cfg)
}

// SignEdDSA signs a JWT payload under the process Ed25519 key, the way
// servicecall signs its own claims. ok is false when no key is configured, so
// the caller keeps its HS256 path.
func SignEdDSA(payload []byte) (token string, ok bool, err error) {
	s := load()
	if s.err != nil {
		return "", false, s.err
	}
	if s.signingKey == nil {
		return "", false, nil
	}
	header, err := json.Marshal(map[string]string{"alg": "EdDSA", "kid": s.signingKeyID, "typ": "JWT"})
	if err != nil {
		return "", false, err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(header) + "." + enc.EncodeToString(payload)
	return signingInput + "." + enc.EncodeToString(ed25519.Sign(s.signingKey, []byte(signingInput))), true, nil
}

// ErrNoCallerKeys refuses an inbound route that must verify callers under
// Ed25519 when no caller public keys are configured.
var ErrNoCallerKeys = errors.New("serviceauth: SERVICE_AUTH_ED25519_PUBLIC_KEYS is required")

// CanVerifyEd25519 reports whether inbound service calls can be verified
// solely against caller-bound Ed25519 public keys. A malformed Ed25519
// environment or an empty key set fails closed; a shared HS256 secret is
// never enough.
func CanVerifyEd25519() bool {
	s := load()
	return s.err == nil && len(s.callerKeys) > 0
}

// ApplyInboundEd25519 returns cfg configured for Ed25519-only inbound
// verification against this process's caller-bound public keys. Any shared
// secret or signing key on cfg is dropped, Enabled and RequireEd25519 are
// forced true regardless of SERVICE_AUTH_REQUIRE_ED25519, and CallerPublicKeys
// is populated from SERVICE_AUTH_ED25519_PUBLIC_KEYS. A malformed Ed25519
// environment fails with the parse error; an empty caller key set returns
// ErrNoCallerKeys.
func ApplyInboundEd25519(cfg servicecall.Config) (servicecall.Config, error) {
	s := load()
	if s.err != nil {
		return servicecall.Config{}, s.err
	}
	if len(s.callerKeys) == 0 {
		return servicecall.Config{}, ErrNoCallerKeys
	}
	cfg.Secret, cfg.SecretNext = "", ""
	cfg.SigningKey, cfg.SigningKeyID = nil, ""
	cfg.CallerPublicKeys = maps.Clone(s.callerKeys)
	cfg.Enabled = true
	cfg.RequireEd25519 = true
	return cfg, nil
}

// reset forgets the parsed environment so a test can change it.
func reset() {
	mu.Lock()
	state = nil
	mu.Unlock()
}
