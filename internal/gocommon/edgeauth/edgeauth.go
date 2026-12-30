// Package edgeauth provides middleware that trusts headers set by the
// Cloudflare Edge Router after Auth0 JWT validation.
//
// The Cloudflare Edge Router (kombify-Gateway/cloudflare-edge):
//  1. Validates the incoming Bearer JWT against Auth0 JWKS (RS256).
//  2. Strips any client-injected x-user-*, x-org-*, and x-kombify-edge-* headers.
//  3. Injects x-user-*, x-org-*, x-kombify-edge-auth, route context, and HMAC
//     signature headers from the validated JWT claims or service identity.
//
// In production, configure EDGE_AUTH_SECRET so the origin verifies that the
// downstream identity headers were set by the edge after real JWT validation.
//
// New code must use identity.FromContext() for the canonical identity. The
// legacy kong package has been removed (Kong decommissioned 2026-04-17).
//
// Self-hosted deployments (StackKits, Simulate CLI, SpeechKit) do not go through
// the CF Edge Router. They should set Enabled=false and handle auth locally.
package edgeauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
)

// Config configures the edge auth middleware.
type Config struct {
	// Enabled controls whether the middleware is active.
	// Defaults to false so self-hosted (StackKits, Simulate, SpeechKit) are safe.
	Enabled bool

	// RequireEdgeAuth forces a 401 when the X-Kombify-Edge-Auth header is
	// absent or has an unexpected value. Set to true for SaaS-only services.
	// When false, requests without the header proceed without identity context.
	RequireEdgeAuth bool

	// EdgeAuthSecret verifies HMAC-signed identity headers from the Cloudflare
	// Edge Router. When empty, EDGE_AUTH_SECRET is read from the environment.
	EdgeAuthSecret string

	// EdgeAuthNextSecret is accepted during dual-key rotation. When empty,
	// EDGE_AUTH_SECRET_NEXT is read from the environment.
	EdgeAuthNextSecret string

	// EdgeAuthKeyID identifies EdgeAuthSecret in the signed envelope. When
	// empty, EDGE_AUTH_KEY_ID is read from the environment, then "primary".
	EdgeAuthKeyID string

	// EdgeAuthNextKeyID identifies EdgeAuthNextSecret in the signed envelope.
	// When empty, EDGE_AUTH_KEY_ID_NEXT is read from the environment, then "next".
	EdgeAuthNextKeyID string

	// RequireSignature is retained for source compatibility. Edge-authenticated
	// requests and unsigned identity headers are always verified fail-closed.
	RequireSignature bool

	// SignatureWindow is the maximum allowed skew for X-Kombify-Edge-Timestamp.
	// Defaults to 5 minutes. 60 seconds is the recommended value. Timestamps
	// up to SignatureWindow in the future are accepted, so an envelope stays
	// acceptable for up to 2 × SignatureWindow after a ReplayGuard first
	// records it; the guard must remember nonces at least that long.
	SignatureWindow time.Duration

	// ExpectedServices lists every X-Kombify-Edge-Service name under which the
	// edge router reaches the handler this Config protects. An origin can be
	// addressed under several names (for example "simulation" and
	// "simulation-nodes"); list all of them. When set, a correctly signed
	// envelope that names any other service is denied with
	// ErrEdgeServiceMismatch, so an envelope minted for one origin cannot be
	// replayed against another. Blank entries are ignored. When no non-blank
	// entry is set, the service is not checked and Middleware logs a one-time
	// deprecation warning; every SaaS origin should set it.
	ExpectedServices []string

	// EdgePublicKeys lists the Ed25519 envelope verification keys as
	// "kid=base64url(32-byte public key)" entries separated by commas. When
	// empty, EDGE_AUTH_ED25519_PUBLIC_KEYS is read from the environment. A
	// present Ed25519 signature is then verified and, when valid, accepted
	// without the HMAC secret; an invalid one is denied.
	EdgePublicKeys string

	// RequireEd25519 denies envelopes without a valid Ed25519 signature, so
	// HMAC-only envelopes stop being accepted. When false,
	// EDGE_AUTH_REQUIRE_ED25519=true in the environment has the same effect.
	RequireEd25519 bool

	// ReplayGuard, when set, is consulted by Middleware after the envelope
	// verified; an envelope whose nonce it reports as seen is denied with
	// ErrEdgeNonceReplayed. When nil, nonces are not checked.
	ReplayGuard ReplayGuard

	// BodyAlreadyVerified skips the comparison of the body with the digest a
	// bound nonce carries. Set it only to verify stored headers a second time,
	// when the receiver of the request compared the body and the body is not
	// at hand. The caller then vouches for whatever it does with that envelope:
	// nothing here ties the envelope to another request. Never set it on a
	// handler that receives requests.
	BodyAlreadyVerified bool
}

// ReplayGuard records verified edge envelope nonces. Seen atomically records
// the (kid, nonce) pair and reports whether it had already been recorded. It
// never sees the envelope timestamp, and the verifier accepts timestamps up to
// Config.SignatureWindow in the future, so it must remember a pair for at
// least 2 × Config.SignatureWindow from first sight. It must report true when
// it cannot decide (store unavailable, capacity exhausted), so the verifier
// fails closed. A guard shared across replicas needs a shared store.
type ReplayGuard interface {
	Seen(ctx context.Context, kid, nonce string) bool
}

// Error-code header and stable service-fault code emitted when an origin cannot
// verify a hop the edge signed (platform-zatf1m, D-2026-11-18-10).
const (
	HeaderErrorCode              = "X-Kombify-Error-Code"
	ErrorCodeEdgeHopUnverifiable = "edge_hop_unverifiable"
)

// Typed verification failures. Middleware returns their text as the JSON
// "reason"; wrapping verifiers keep them for errors.Is.
var (
	// ErrEdgeServiceMismatch: the signed X-Kombify-Edge-Service does not
	// name any of Config.ExpectedServices.
	ErrEdgeServiceMismatch = errors.New("edge_service_mismatch")
	// ErrEdgeNonceReplayed: Config.ReplayGuard has already seen the nonce.
	ErrEdgeNonceReplayed = errors.New("edge_signature_replayed")
	// ErrEdgeUnknownKeyID: the signed key id does not match any key configured
	// on this origin (key-id split between Gateway and origin).
	ErrEdgeUnknownKeyID = errors.New("edge_signature_unknown_key_id")
	// ErrEdgeSecretMissing: origin has no HMAC or Ed25519 verification key configured.
	ErrEdgeSecretMissing = errors.New("edge_signature_secret_missing")
	// ErrEdgePublicKeyMissing: origin requires Ed25519 but has no public keys configured.
	ErrEdgePublicKeyMissing = errors.New("edge_signature_public_key_missing")
	// ErrEdgePublicKeyInvalid: origin's configured Ed25519 public-key set is malformed.
	ErrEdgePublicKeyInvalid = errors.New("edge_signature_public_key_invalid")
	// ErrEdgeEd25519Missing: origin requires Ed25519 but the signed hop carried only HMAC.
	ErrEdgeEd25519Missing = errors.New("edge_signature_ed25519_missing")
)

// IsHopVerificationFault reports whether err indicates an origin-side identity
// or flag/decision verifier configuration or key-split fault rather than a
// missing, forged, or replayed caller credential. Origins answer 503 with
// Retry-After and a stable code for these faults, never 401
// (platform-zatf1m, D-2026-11-18-10).
// Note: an unauthenticated caller can supply an unconfigured key id and elicit
// 503 without being admitted; operational alerts should key on sustained
// hop_fault rates rather than single 503 events.
func IsHopVerificationFault(err error) bool {
	return errors.Is(err, ErrEdgeUnknownKeyID) ||
		errors.Is(err, ErrEdgeSecretMissing) ||
		errors.Is(err, ErrEdgePublicKeyMissing) ||
		errors.Is(err, ErrEdgePublicKeyInvalid) ||
		errors.Is(err, ErrDecisionSecretMissing) ||
		errors.Is(err, ErrDecisionAudienceMissing) ||
		errors.Is(err, ErrDecisionRotationKeyIDConflict) ||
		errors.Is(err, ErrDecisionUnknownKeyID) ||
		errors.Is(err, ErrFlagSecretMissing) ||
		errors.Is(err, ErrFlagRotationKeyIDConflict) ||
		errors.Is(err, ErrFlagUnknownKeyID)
}

func truncateLogField(value string, maxBytes int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maxBytes {
		return value
	}
	return value[:maxBytes]
}

func logEdgeVerificationFailure(r *http.Request, reason string, hopFault bool) {
	slog.Warn("edgeauth: request verification failed",
		"reason", reason,
		"hop_fault", hopFault,
		"method", r.Method,
		"path", truncateLogField(r.URL.Path, 128),
		"service", truncateLogField(r.Header.Get(HeaderEdgeService), 128),
		"key_id", truncateLogField(r.Header.Get(HeaderEdgeKeyID), 128),
	)
}

func writeEdgeUnauthorized(w http.ResponseWriter, r *http.Request, reason string) {
	logEdgeVerificationFailure(r, reason, false)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("WWW-Authenticate", `Bearer realm="api.kombify.io"`)
	w.Header().Set(HeaderErrorCode, reason)
	w.WriteHeader(http.StatusUnauthorized)
	body, _ := json.Marshal(struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}{Error: "edge_auth_required", Reason: reason})
	_, _ = w.Write(body)
}

func writeEdgeHopFault(w http.ResponseWriter, r *http.Request, reason string) {
	logEdgeVerificationFailure(r, reason, true)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "2")
	w.Header().Set(HeaderErrorCode, ErrorCodeEdgeHopUnverifiable)
	w.WriteHeader(http.StatusServiceUnavailable)
	// Keep specific origin misconfiguration details in the server log only;
	// callers receive the stable retryable error code.
	body, _ := json.Marshal(struct {
		Error     string `json:"error"`
		ErrorCode string `json:"error_code"`
		Reason    string `json:"reason"`
		Retryable bool   `json:"retryable"`
	}{
		Error:     "service_unavailable",
		ErrorCode: ErrorCodeEdgeHopUnverifiable,
		Reason:    ErrorCodeEdgeHopUnverifiable,
		Retryable: true,
	})
	_, _ = w.Write(body)
}

var expectedServiceDeprecation sync.Once

func warnExpectedServiceUnset() {
	expectedServiceDeprecation.Do(func() {
		slog.Warn("edgeauth: Config.ExpectedServices is unset; edge envelopes are accepted for any X-Kombify-Edge-Service. Set edgeauth.Config.ExpectedServices to every edge service name the router uses for this origin (deprecated behaviour, Module B).")
	})
}

// Middleware returns an http.Handler middleware that:
//  1. Skips if Enabled=false.
//  2. Requires a supported X-Kombify-Edge-Auth marker value.
//  3. Verifies the signed edge envelope fail-closed, including
//     Config.ExpectedServices, the body digest a bound nonce carries, and
//     Config.ReplayGuard when it is set. A bound body is buffered and handed
//     on complete through r.Body.
//  4. On success: extracts identity, stores in context via identity.NewContext.
//  5. On missing header: rejects (401) if RequireEdgeAuth=true, else passes through.
//
// Use identity.FromContext(ctx) to retrieve the identity in handlers.
func Middleware(cfg Config) func(next http.Handler) http.Handler {
	if cfg.Enabled && !hasExpectedServices(cfg.ExpectedServices) {
		warnExpectedServiceUnset()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cfg.Enabled {
				next.ServeHTTP(w, r)
				return
			}

			edgeAuth := headerTrimmed(r.Header, canonHeaderEdgeAuth)
			if edgeAuth == "" {
				if hasUnsignedIdentityHeaders(r) {
					writeEdgeUnauthorized(w, r, "edge_signature_missing")
					return
				}
				if cfg.RequireEdgeAuth {
					writeEdgeUnauthorized(w, r, "missing_edge_auth_header")
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if !isSupportedEdgeAuthValue(edgeAuth) {
				writeEdgeUnauthorized(w, r, "invalid_edge_auth_header")
				return
			}

			err := verifyReceivedEnvelope(r, cfg)
			if err != nil {
				if IsHopVerificationFault(err) {
					writeEdgeHopFault(w, r, err.Error())
					return
				}
				writeEdgeUnauthorized(w, r, err.Error())
				return
			}

			id := extractIdentity(r)
			if emailVerifiedFromVerifiedRequest(r) {
				id.EmailVerified = true
			} else {
				// Below v9 the header is unsigned: drop it so no handler can
				// read it as if it were verified.
				headerDel(r.Header, canonHeaderUserEmailVerified)
			}
			ctx := identity.NewContext(r.Context(), id)
			if claims, ok := stepUpClaimsFromVerifiedRequest(r); ok {
				ctx = context.WithValue(ctx, stepUpContextKey{}, claims)
			} else {
				// Below v7 the step-up headers are unsigned: drop them so no
				// handler can read them as if they were verified.
				headerDel(r.Header, canonHeaderUserAMR)
				headerDel(r.Header, canonHeaderUserACR)
				headerDel(r.Header, canonHeaderUserAuthTime)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func verifyEdgeSignature(r *http.Request, cfg Config) error {
	primary := resolveEnv(cfg.EdgeAuthSecret, "EDGE_AUTH_SECRET")
	next := resolveEnv(cfg.EdgeAuthNextSecret, "EDGE_AUTH_SECRET_NEXT")
	primaryKeyID := resolveEnvWithDefault(cfg.EdgeAuthKeyID, "EDGE_AUTH_KEY_ID", defaultEdgeKeyID)
	nextKeyID := resolveEnvWithDefault(cfg.EdgeAuthNextKeyID, "EDGE_AUTH_KEY_ID_NEXT", defaultEdgeNextKeyID)
	rawPublicKeys := cfg.EdgePublicKeys
	if strings.TrimSpace(rawPublicKeys) == "" {
		rawPublicKeys = os.Getenv("EDGE_AUTH_ED25519_PUBLIC_KEYS")
	}
	publicKeys, err := parseEdgePublicKeysCached(rawPublicKeys)
	if err != nil {
		return err
	}
	requireEd25519 := cfg.RequireEd25519 || strings.EqualFold(strings.TrimSpace(os.Getenv("EDGE_AUTH_REQUIRE_ED25519")), "true")
	if requireEd25519 && len(publicKeys) == 0 {
		return ErrEdgePublicKeyMissing
	}
	hasSecret := primary != "" || next != ""
	if !hasSecret && len(publicKeys) == 0 {
		return ErrEdgeSecretMissing
	}

	h := r.Header
	signature := headerTrimmed(h, canonHeaderEdgeSignature)
	asymmetric := headerTrimmed(h, canonHeaderEdgeSigEd25519)
	timestamp := headerTrimmed(h, canonHeaderEdgeTimestamp)
	nonce := headerTrimmed(h, canonHeaderEdgeNonce)
	signedPath := headerTrimmed(h, canonHeaderEdgeSignedPath)
	keyID := headerTrimmed(h, canonHeaderEdgeKeyID)
	if (signature == "" && asymmetric == "") || timestamp == "" || nonce == "" || signedPath == "" || keyID == "" {
		return fmt.Errorf("edge_signature_missing")
	}
	firstSig := signature
	if firstSig == "" {
		firstSig = asymmetric
	}
	version, err := edgeSignatureVersionFromHeader(firstSig)
	if err != nil {
		return err
	}
	if signature != "" && asymmetric != "" {
		asymVersion, err := edgeSignatureVersionFromHeader(asymmetric)
		if err != nil || asymVersion != version {
			return fmt.Errorf("edge_signature_version_mismatch")
		}
	}
	if !signedPathMatches(r, signedPath) {
		return fmt.Errorf("edge_signature_path_mismatch")
	}
	if err := validateTimestamp(timestamp, cfg.SignatureWindow); err != nil {
		return err
	}

	payload := buildSignaturePayload(version, r.Method, signedPath, keyID, r, timestamp, nonce)
	if asymmetric != "" && len(publicKeys) > 0 {
		err := verifyEd25519Envelope(publicKeys, asymmetric[len(version)+1:], payload)
		if err == nil {
			if !expectedServiceAllowed(cfg.ExpectedServices, headerGet(h, canonHeaderEdgeService)) {
				return ErrEdgeServiceMismatch
			}
			return nil
		}
		// During an Ed25519 rotation, if the origin does not yet hold the new
		// Ed25519 public key and is not in RequireEd25519 mode, fall through to
		// HMAC verification when both an HMAC header and secret are present.
		if !(errors.Is(err, ErrEdgeUnknownKeyID) && !requireEd25519 && signature != "" && hasSecret) {
			return err
		}
	}
	if requireEd25519 {
		return ErrEdgeEd25519Missing
	}
	if signature == "" || !hasSecret {
		return fmt.Errorf("edge_signature_missing")
	}
	presented := signature[len(version)+1:]
	matchedKey := false
	candidates := [2]struct {
		keyID  string
		secret string
	}{
		{keyID: primaryKeyID, secret: primary},
		{keyID: nextKeyID, secret: next},
	}
	for _, candidate := range candidates {
		if candidate.secret == "" || keyID != candidate.keyID {
			continue
		}
		matchedKey = true
		if verifyHMACPayload(candidate.secret, payload, presented) {
			if !expectedServiceAllowed(cfg.ExpectedServices, headerGet(h, canonHeaderEdgeService)) {
				return ErrEdgeServiceMismatch
			}
			return nil
		}
	}
	if !matchedKey {
		return ErrEdgeUnknownKeyID
	}
	return fmt.Errorf("edge_signature_invalid")
}
