package edgeauth

import (
	"net/http"
	"net/textproto"
	"os"
	"strings"
	"time"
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
