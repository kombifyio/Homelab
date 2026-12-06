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
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/internal/hmacpool"
)

// Pre-canonicalized MIME header keys avoid per-request textproto.CanonicalMIMEHeaderKey
// allocations on non-canonical constants like X-User-ID, X-Org-ID, X-Kombify-Edge-Key-ID.
var (
	canonHeaderEdgeAuth          = textproto.CanonicalMIMEHeaderKey(HeaderEdgeAuth)
	canonHeaderUserID            = textproto.CanonicalMIMEHeaderKey(HeaderUserID)
	canonHeaderUserIssuer        = textproto.CanonicalMIMEHeaderKey(HeaderUserIssuer)
	canonHeaderOrgID             = textproto.CanonicalMIMEHeaderKey(HeaderOrgID)
	canonHeaderUserEmail         = textproto.CanonicalMIMEHeaderKey(HeaderUserEmail)
	canonHeaderUserRoles         = textproto.CanonicalMIMEHeaderKey(HeaderUserRoles)
	canonHeaderUserTier          = textproto.CanonicalMIMEHeaderKey(HeaderUserTier)
	canonHeaderUserScope         = textproto.CanonicalMIMEHeaderKey(HeaderUserScope)
	canonHeaderRequestID         = textproto.CanonicalMIMEHeaderKey(HeaderRequestID)
	canonHeaderEdgeService       = textproto.CanonicalMIMEHeaderKey(HeaderEdgeService)
	canonHeaderPublicPrefix      = textproto.CanonicalMIMEHeaderKey(HeaderPublicPrefix)
	canonHeaderEdgeSignature     = textproto.CanonicalMIMEHeaderKey(HeaderEdgeSignature)
	canonHeaderEdgeTimestamp     = textproto.CanonicalMIMEHeaderKey(HeaderEdgeTimestamp)
	canonHeaderEdgeNonce         = textproto.CanonicalMIMEHeaderKey(HeaderEdgeNonce)
	canonHeaderEdgeSignedPath    = textproto.CanonicalMIMEHeaderKey(HeaderEdgeSignedPath)
	canonHeaderEdgeKeyID         = textproto.CanonicalMIMEHeaderKey(HeaderEdgeKeyID)
	canonHeaderEdgeSigEd25519    = textproto.CanonicalMIMEHeaderKey(HeaderEdgeSignatureEd25519)
	canonHeaderEntitlements      = textproto.CanonicalMIMEHeaderKey(HeaderEntitlements)
	canonHeaderKnowledgeTier     = textproto.CanonicalMIMEHeaderKey(HeaderKnowledgeTier)
	canonHeaderClientID          = textproto.CanonicalMIMEHeaderKey(HeaderClientID)
	canonHeaderProductID         = textproto.CanonicalMIMEHeaderKey(HeaderProductID)
	canonHeaderAIWorkload        = textproto.CanonicalMIMEHeaderKey(HeaderAIWorkload)
	canonHeaderResourceScope     = textproto.CanonicalMIMEHeaderKey(HeaderResourceScope)
	canonHeaderPrincipalType     = textproto.CanonicalMIMEHeaderKey(HeaderPrincipalType)
	canonHeaderAgentID           = textproto.CanonicalMIMEHeaderKey(HeaderAgentID)
	canonHeaderAgentClass        = textproto.CanonicalMIMEHeaderKey(HeaderAgentClass)
	canonHeaderAgentPerimeter    = textproto.CanonicalMIMEHeaderKey(HeaderAgentPerimeter)
	canonHeaderAgentPolicy       = textproto.CanonicalMIMEHeaderKey(HeaderAgentPolicy)
	canonHeaderUserAMR           = textproto.CanonicalMIMEHeaderKey(HeaderUserAMR)
	canonHeaderUserACR           = textproto.CanonicalMIMEHeaderKey(HeaderUserACR)
	canonHeaderUserAuthTime      = textproto.CanonicalMIMEHeaderKey(HeaderUserAuthTime)
	canonHeaderUserEmailVerified = textproto.CanonicalMIMEHeaderKey(HeaderUserEmailVerified)
	canonHeaderFlags             = textproto.CanonicalMIMEHeaderKey(HeaderFlags)
	canonHeaderBudgets           = textproto.CanonicalMIMEHeaderKey(HeaderBudgets)
	canonHeaderFlagsSignature    = textproto.CanonicalMIMEHeaderKey(HeaderFlagsSignature)
	canonHeaderFlagsTimestamp    = textproto.CanonicalMIMEHeaderKey(HeaderFlagsTimestamp)
	canonHeaderFlagsKeyID        = textproto.CanonicalMIMEHeaderKey(HeaderFlagsKeyID)
	canonHeaderProfile           = textproto.CanonicalMIMEHeaderKey(HeaderProfile)
	canonHeaderProfileSignature  = textproto.CanonicalMIMEHeaderKey(HeaderProfileSignature)
	canonHeaderProfileTimestamp  = textproto.CanonicalMIMEHeaderKey(HeaderProfileTimestamp)
	canonHeaderProfileKeyID      = textproto.CanonicalMIMEHeaderKey(HeaderProfileKeyID)
	unsignedIdentityCanonHeaders = [...]string{
		canonHeaderUserID,
		canonHeaderUserIssuer,
		canonHeaderOrgID,
		canonHeaderUserEmail,
		canonHeaderUserRoles,
		canonHeaderUserTier,
		canonHeaderUserScope,
		canonHeaderEntitlements,
		canonHeaderKnowledgeTier,
		canonHeaderClientID,
		canonHeaderProductID,
		canonHeaderAIWorkload,
		canonHeaderResourceScope,
		canonHeaderUserAMR,
		canonHeaderUserACR,
		canonHeaderUserAuthTime,
		canonHeaderUserEmailVerified,
		canonHeaderEdgeSignature,
		canonHeaderEdgeSigEd25519,
		canonHeaderEdgeTimestamp,
		canonHeaderEdgeNonce,
		canonHeaderEdgeSignedPath,
		canonHeaderEdgeKeyID,
	}
)

func headerGet(h http.Header, canonKey string) string {
	if h == nil {
		return ""
	}
	v := h[canonKey]
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

func headerTrimmed(h http.Header, canonKey string) string {
	return strings.TrimSpace(headerGet(h, canonKey))
}

func headerDel(h http.Header, canonKey string) {
	delete(h, canonKey)
}

func resolveEnv(cfgVal, envName string) string {
	if trimmed := strings.TrimSpace(cfgVal); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv(envName))
}

func resolveEnvWithDefault(cfgVal, envName, fallback string) string {
	if trimmed := strings.TrimSpace(cfgVal); trimmed != "" {
		return trimmed
	}
	if env := strings.TrimSpace(os.Getenv(envName)); env != "" {
		return env
	}
	return fallback
}

func upperMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete,
		http.MethodPatch, http.MethodHead, http.MethodOptions:
		return method
	default:
		return strings.ToUpper(method)
	}
}

// HeaderEdgeAuth is the edge identity marker set by the CF Edge Router after
// successful edge validation. Marker presence alone is not authorization proof;
// middleware must also verify the signed edge envelope.
const (
	HeaderEdgeAuth      = "X-Kombify-Edge-Auth"
	EdgeAuthValueJWT    = "auth0-jwt"
	EdgeAuthValueAPIKey = "api-key"
	// EdgeAuthValueServiceAuth marks machine callers the edge admitted by a
	// verified service identity (for example CI OIDC). The signed envelope is
	// still verified; the marker alone grants nothing.
	EdgeAuthValueServiceAuth = "service-auth"
)

// Headers forwarded from the edge (same names as Kong used).
const (
	HeaderUserID         = "X-User-ID"
	HeaderUserIssuer     = "X-User-Issuer"
	HeaderOrgID          = "X-Org-ID"
	HeaderUserEmail      = "X-User-Email"
	HeaderUserRoles      = "X-User-Roles"
	HeaderUserTier       = "X-User-Tier"
	HeaderUserScope      = "X-User-Scope"
	HeaderRequestID      = "X-Request-ID"
	HeaderEdgeService    = "X-Kombify-Edge-Service"
	HeaderPublicPrefix   = "X-Kombify-Public-Prefix"
	HeaderEdgeSignature  = "X-Kombify-Edge-Signature"
	HeaderEdgeTimestamp  = "X-Kombify-Edge-Timestamp"
	HeaderEdgeNonce      = "X-Kombify-Edge-Nonce"
	HeaderEdgeSignedPath = "X-Kombify-Edge-Signed-Path"
	HeaderEdgeKeyID      = "X-Kombify-Edge-Key-ID"
	// HeaderEdgeSignatureEd25519 carries "<version>=<kid>.<base64url sig>":
	// an Ed25519 signature over the same payload as HeaderEdgeSignature.
	// Origins verify it with public keys only, so they cannot mint envelopes.
	HeaderEdgeSignatureEd25519 = "X-Kombify-Edge-Signature-Ed25519"
	// HeaderEntitlements and HeaderKnowledgeTier are forwarded from the edge and
	// consumed by AI-Platform access policy / knowledge tiering. They are bound by
	// the v2 edge signature so they cannot be forged downstream.
	HeaderEntitlements     = "X-Kombify-Entitlements"
	HeaderKnowledgeTier    = "X-Kombify-Knowledge-Tier"
	HeaderClientID         = "X-Kombify-Client-ID"
	HeaderProductID        = "X-Kombify-Product-ID"
	HeaderAIWorkload       = "X-Kombify-AI-Workload"
	HeaderResourceScope    = "X-Kombify-Resource-Scope"
	edgeSignatureVersion   = "v1"
	edgeSignatureVersionV2 = "v2"
	// EdgeSignatureVersionV4 binds the verified issuer and OAuth client plus
	// the client-registration-derived AI product/workload context. Origins may
	// use AIContextBoundBySignature only after Middleware accepted the request.
	EdgeSignatureVersionV4 = "v4"
	// EdgeSignatureVersionV5 additionally binds the Gateway-selected resource
	// scope used by AI data isolation, budgets, and provider-key custody.
	EdgeSignatureVersionV5 = "v5"
	// EdgeSignatureVersionV7 binds every v6 field (issuer, AI context,
	// resource scope, principal and agent attestation) plus the step-up facts
	// amr, acr and auth_time. Only a v7 envelope yields StepUpClaims.
	EdgeSignatureVersionV7 = "v7"
	// EdgeSignatureVersionV9 binds every v7 field plus the Auth0
	// email_verified fact (HeaderUserEmailVerified). Only a v9 envelope can set
	// Identity.EmailVerified; every older version yields false. v8 is not
	// skipped by accident: the Gateway already signs a different, AI-Office-only
	// v8 payload that the AI Platform origin verifies itself, so this module
	// neither accepts nor reuses that tag.
	EdgeSignatureVersionV9 = "v9"
	defaultEdgeKeyID       = "primary"
	defaultEdgeNextKeyID   = "next"
	defaultSignatureWindow = 5 * time.Minute
)

// Headers bound only by the v7 edge signature.
const (
	// Principal and agent attestation, bound from v6 (Gateway) and by v7 here.
	HeaderPrincipalType  = "X-Kombify-Principal-Type"
	HeaderAgentID        = "X-Kombify-Agent-ID"
	HeaderAgentClass     = "X-Kombify-Agent-Class"
	HeaderAgentPerimeter = "X-Kombify-Agent-Perimeter"
	HeaderAgentPolicy    = "X-Kombify-Agent-Policy"
	// Step-up facts of the verified Auth0 token, bound only by v7:
	// comma-separated `amr`, the `acr` value and `auth_time` in Unix seconds.
	HeaderUserAMR      = "X-User-AMR"
	HeaderUserACR      = "X-User-ACR"
	HeaderUserAuthTime = "X-User-Auth-Time"
)

// HeaderUserEmailVerified carries the verified Auth0 token's email_verified
// fact, bound only by the v9 edge signature. The only value that means
// verified is EmailVerifiedTrue; an absent or any other value means false.
const (
	HeaderUserEmailVerified = "X-User-Email-Verified"
	EmailVerifiedTrue       = "true"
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
//     Config.ExpectedServices and Config.ReplayGuard when they are set.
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

			err := verifyEdgeSignature(r, cfg)
			if err == nil && cfg.ReplayGuard != nil &&
				cfg.ReplayGuard.Seen(r.Context(), headerTrimmed(r.Header, canonHeaderEdgeKeyID), headerTrimmed(r.Header, canonHeaderEdgeNonce)) {
				err = ErrEdgeNonceReplayed
			}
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

func hasExpectedServices(allowed []string) bool {
	for _, service := range allowed {
		if strings.TrimSpace(service) != "" {
			return true
		}
	}
	return false
}

// expectedServiceAllowed reports whether the signed service is one of the
// non-blank allowed names. An empty allow list admits every service.
func expectedServiceAllowed(allowed []string, signed string) bool {
	if !hasExpectedServices(allowed) {
		return true
	}
	signed = strings.TrimSpace(signed)
	for _, service := range allowed {
		if service = strings.TrimSpace(service); service != "" && service == signed {
			return true
		}
	}
	return false
}

// edgeSignatureVersionFromHeader returns the supported signature version encoded
// in the "<version>=<sig>" header. Older versions stay accepted during the
// staged rollout; origins separately decide which protected fields they need.
func edgeSignatureVersionFromHeader(signature string) (string, error) {
	switch {
	case strings.HasPrefix(signature, EdgeSignatureVersionV9+"="):
		return EdgeSignatureVersionV9, nil
	case strings.HasPrefix(signature, EdgeSignatureVersionV7+"="):
		return EdgeSignatureVersionV7, nil
	case strings.HasPrefix(signature, EdgeSignatureVersionV5+"="):
		return EdgeSignatureVersionV5, nil
	case strings.HasPrefix(signature, EdgeSignatureVersionV4+"="):
		return EdgeSignatureVersionV4, nil
	case strings.HasPrefix(signature, edgeSignatureVersionV2+"="):
		return edgeSignatureVersionV2, nil
	case strings.HasPrefix(signature, edgeSignatureVersion+"="):
		return edgeSignatureVersion, nil
	default:
		return "", fmt.Errorf("edge_signature_version_invalid")
	}
}

// buildSignaturePayload reconstructs the edge-signature payload for the given
// signature version. v1 binds identity + route headers; v2 additionally binds
// entitlements and knowledge tier; v4 additionally binds the verified issuer,
// OAuth client, and client-registration-derived product/workload context. v5
// additionally binds the selected resource scope. v7 additionally binds the
// principal/agent attestation and the step-up facts; its issuer may be empty,
// as in the Gateway's v6. v9 appends the email_verified value after the v7
// fields, immediately before timestamp and nonce. The field order must match the Cloudflare edge signer
// (kombify-Gateway/cloudflare-edge/src/edge-signature.ts).
func buildSignaturePayload(version, method, signedPath, keyID string, r *http.Request, timestamp, nonce string) string {
	h := r.Header
	bindsStepUp := version == EdgeSignatureVersionV7 || version == EdgeSignatureVersionV9
	bindsIssuer := version == EdgeSignatureVersionV4 || version == EdgeSignatureVersionV5 || bindsStepUp
	bindsEntitlements := version == edgeSignatureVersionV2 || bindsIssuer

	var b strings.Builder
	b.Grow(384)
	b.WriteString(version)
	b.WriteByte('\n')
	b.WriteString(keyID)
	b.WriteByte('\n')
	b.WriteString(upperMethod(method))
	b.WriteByte('\n')
	b.WriteString(signedPath)
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderEdgeAuth))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderEdgeService))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderPublicPrefix))
	if bindsIssuer {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserIssuer))
	}
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserID))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderOrgID))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserEmail))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserTier))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserRoles))
	b.WriteByte('\n')
	b.WriteString(headerTrimmed(h, canonHeaderUserScope))
	if bindsEntitlements {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderEntitlements))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderKnowledgeTier))
	}
	if bindsIssuer {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderClientID))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderProductID))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAIWorkload))
	}
	if version == EdgeSignatureVersionV5 || bindsStepUp {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderResourceScope))
	}
	if bindsStepUp {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderPrincipalType))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentID))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentClass))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentPerimeter))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderAgentPolicy))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserAMR))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserACR))
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserAuthTime))
	}
	if version == EdgeSignatureVersionV9 {
		b.WriteByte('\n')
		b.WriteString(headerTrimmed(h, canonHeaderUserEmailVerified))
	}
	b.WriteByte('\n')
	b.WriteString(timestamp)
	b.WriteByte('\n')
	b.WriteString(nonce)
	return b.String()
}

// AIContextBoundBySignature reports whether the request's already-verified
// edge envelope cryptographically covers client, product, and workload. It is
// a version capability check, not independent authentication proof, and must
// only be used after Middleware has accepted the request.
func AIContextBoundBySignature(r *http.Request) bool {
	signature := headerTrimmed(r.Header, canonHeaderEdgeSignature)
	return strings.HasPrefix(signature, EdgeSignatureVersionV4+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV5+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV9+"=")
}

// AIResourceContextBoundBySignature reports whether the already-verified edge
// envelope also covers the resource scope. Call it only after Middleware has
// accepted the request.
func AIResourceContextBoundBySignature(r *http.Request) bool {
	signature := headerTrimmed(r.Header, canonHeaderEdgeSignature)
	return strings.HasPrefix(signature, EdgeSignatureVersionV5+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") ||
		strings.HasPrefix(signature, EdgeSignatureVersionV9+"=")
}

func signPayload(secret, payload string) string {
	sum := hmacpool.For(secret).Sum(payload)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// verifyHMACPayload checks presented against base64url(HMAC-SHA256(secret, payload))
// in constant time without heap-allocating the encoded signature strings.
func verifyHMACPayload(secret, payload, presented string) bool {
	const encodedHMACLen = 43 // base64.RawURLEncoding.EncodedLen(sha256.Size)
	if len(presented) != encodedHMACLen {
		return false
	}
	var expectedBuf [encodedHMACLen]byte
	var presentedBuf [encodedHMACLen]byte
	sum := hmacpool.For(secret).Sum(payload)
	base64.RawURLEncoding.Encode(expectedBuf[:], sum[:])
	copy(presentedBuf[:], presented)
	return hmac.Equal(presentedBuf[:], expectedBuf[:])
}

// signedPathMatches reports whether signed equals the request's escaped path
// ("/" when empty) followed by "?" and the raw query when one is present. It
// compares in place instead of concatenating the expected value.
func signedPathMatches(r *http.Request, signed string) bool {
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	query := r.URL.RawQuery
	if query == "" {
		return signed == path
	}
	return len(signed) == len(path)+1+len(query) &&
		signed[:len(path)] == path &&
		signed[len(path)] == '?' &&
		signed[len(path)+1:] == query
}

func validateTimestamp(raw string, window time.Duration) error {
	return validateTimestampAt(raw, window, time.Now())
}

func validateTimestampAt(raw string, window time.Duration, now time.Time) error {
	if window <= 0 {
		window = defaultSignatureWindow
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("edge_signature_timestamp_invalid")
	}
	ts := time.Unix(seconds, 0)
	if ts.Before(now.Add(-window)) || ts.After(now.Add(window)) {
		return fmt.Errorf("edge_signature_timestamp_out_of_window")
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func isSupportedEdgeAuthValue(value string) bool {
	return strings.EqualFold(value, EdgeAuthValueJWT) || strings.EqualFold(value, EdgeAuthValueAPIKey) ||
		strings.EqualFold(value, EdgeAuthValueServiceAuth)
}

func hasUnsignedIdentityHeaders(r *http.Request) bool {
	h := r.Header
	for _, header := range unsignedIdentityCanonHeaders {
		if headerTrimmed(h, header) != "" {
			return true
		}
	}
	return false
}

// extractIdentity builds an Identity from the edge-injected request headers.
func extractIdentity(r *http.Request) *identity.Identity {
	h := r.Header
	id := &identity.Identity{
		UserID: headerTrimmed(h, canonHeaderUserID),
		OrgID:  headerTrimmed(h, canonHeaderOrgID),
		Email:  headerTrimmed(h, canonHeaderUserEmail),
		Tier:   headerTrimmed(h, canonHeaderUserTier),
	}
	if rolesHeader := headerTrimmed(h, canonHeaderUserRoles); rolesHeader != "" {
		id.Roles = splitCommaTrimmed(rolesHeader)
	}
	return id
}

func splitCommaTrimmed(s string) []string {
	n := strings.Count(s, ",") + 1
	out := make([]string, 0, n)
	for s != "" {
		var part string
		part, s, _ = strings.Cut(s, ",")
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// IsEdgeAuthenticated reports whether the request carries a supported
// Cloudflare Edge Router identity marker. It does not verify the signature and
// must not be used as an authorization decision.
func IsEdgeAuthenticated(r *http.Request) bool {
	return isSupportedEdgeAuthValue(headerTrimmed(r.Header, canonHeaderEdgeAuth))
}

// StepUpClaims are the authentication facts a verified v7 envelope binds:
// the Auth0 `amr` values, the `acr` value and `auth_time`. A zero AuthTime
// means the token named none.
type StepUpClaims struct {
	AMR      []string
	ACR      string
	AuthTime time.Time
}

type stepUpContextKey struct{}

// validAuthTime checks the strict auth_time form shared with the TypeScript
// verifier: positive decimal Unix seconds (^[1-9][0-9]{0,15}$), no sign,
// spaces or leading zero.
func validAuthTime(raw string) bool {
	if len(raw) == 0 || len(raw) > 16 || raw[0] < '1' || raw[0] > '9' {
		return false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}

// StepUpFromContext returns the step-up claims Middleware attached after
// verifying a v7 envelope. Any other version, an unverified request or a
// disabled middleware yields ok=false: origins treat that as "no fresh
// multi-factor sign-in" and fail closed.
func StepUpFromContext(ctx context.Context) (StepUpClaims, bool) {
	if ctx == nil {
		return StepUpClaims{}, false
	}
	claims, ok := ctx.Value(stepUpContextKey{}).(StepUpClaims)
	if !ok {
		return StepUpClaims{}, false
	}
	claims.AMR = append([]string(nil), claims.AMR...)
	return claims, true
}

// stepUpClaimsFromVerifiedRequest reads the step-up headers of a request
// whose envelope already verified. Only v7 and v9 cover them; below v7 they
// are unsigned and ignored.
func stepUpClaimsFromVerifiedRequest(r *http.Request) (StepUpClaims, bool) {
	h := r.Header
	signature := headerTrimmed(h, canonHeaderEdgeSignature)
	if !strings.HasPrefix(signature, EdgeSignatureVersionV7+"=") &&
		!strings.HasPrefix(signature, EdgeSignatureVersionV9+"=") {
		return StepUpClaims{}, false
	}
	claims := StepUpClaims{ACR: headerTrimmed(h, canonHeaderUserACR)}
	if amr := headerGet(h, canonHeaderUserAMR); amr != "" {
		claims.AMR = splitCommaTrimmed(amr)
	}
	if raw := headerGet(h, canonHeaderUserAuthTime); validAuthTime(raw) {
		seconds, _ := strconv.ParseInt(raw, 10, 64)
		claims.AuthTime = time.Unix(seconds, 0).UTC()
	}
	return claims, true
}

// emailVerifiedFromVerifiedRequest reports the email_verified fact of a request
// whose envelope already verified. It is true only for a v9 envelope that
// signs exactly EmailVerifiedTrue together with a non-empty email; every other
// version or value fails closed to false.
func emailVerifiedFromVerifiedRequest(r *http.Request) bool {
	h := r.Header
	if !strings.HasPrefix(headerTrimmed(h, canonHeaderEdgeSignature), EdgeSignatureVersionV9+"=") {
		return false
	}
	return headerTrimmed(h, canonHeaderUserEmailVerified) == EmailVerifiedTrue &&
		headerTrimmed(h, canonHeaderUserEmail) != ""
}
