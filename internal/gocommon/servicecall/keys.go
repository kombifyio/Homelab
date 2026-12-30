package servicecall

import (
	"errors"
	"os"
)

// Env var names for secret loading.
const (
	EnvSecret = "SERVICE_AUTH_SECRET" // #nosec G101 -- public environment-variable identifier, not a secret value.
	// #nosec G101 -- public rotation environment-variable identifier, not a secret value.
	EnvSecretNext = "SERVICE_AUTH_SECRET_NEXT"
)

// ErrSecretMissing is returned by LoadKeysFromEnv when the primary secret
// is not set.
var ErrSecretMissing = errors.New("servicecall: SERVICE_AUTH_SECRET is not set")

// LoadKeysFromEnv reads SERVICE_AUTH_SECRET (primary) and
// SERVICE_AUTH_SECRET_NEXT (optional, during rotation).
//
// The primary is required unless SERVICE_AUTH_REQUIRE_ED25519=true: a
// receiver that has cut over to per-caller Ed25519 verification
// (LoadEd25519FromEnv) rejects HS256 tokens, so it must be able to boot
// with the shared secret removed. In that secretless Ed25519-only mode a
// stale SERVICE_AUTH_SECRET_NEXT is dropped too: handing it back would
// resurrect HS256 verification through the rotation secret on a receiver
// that has retired the shared secret. In every other configuration a
// missing primary still fails closed with ErrSecretMissing.
func LoadKeysFromEnv() (primary, next string, err error) {
	primary = os.Getenv(EnvSecret)
	if primary == "" && requireEd25519FromEnv() {
		return "", "", nil
	}
	next = os.Getenv(EnvSecretNext)
	if primary == "" {
		return "", "", ErrSecretMissing
	}
	return primary, next, nil
}
