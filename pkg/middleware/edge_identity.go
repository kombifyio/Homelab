package middleware

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/textproto"
	"os"
	"strings"
	"time"

	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// userPlanContextKey is a context key for the user's subscription plan/tier.
type userPlanContextKey struct{}

type edgeAuthenticatedContextKey struct{}

// UserPlanFromContext retrieves the user plan from the request context.
// Returns empty string if not present.
func UserPlanFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	plan, _ := ctx.Value(userPlanContextKey{}).(string)
	return plan
}

func markEdgeAuthenticatedContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, edgeAuthenticatedContextKey{}, true)
}

// IsEdgeAuthenticated reports whether the request passed a verified Gateway
// edge envelope.
// Product handlers use this only to decide whether edge-minted projections may
// be consumed; it grants no entitlement by itself.
func IsEdgeAuthenticated(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	edgeAuthenticated, _ := ctx.Value(edgeAuthenticatedContextKey{}).(bool)
	return edgeAuthenticated
}

const edgeNonceTable = "homelab_edge_nonces"

// NewEdgeReplayGuard verifies the actual atomic claim before serving traffic.
// The constructor alone does not touch PostgreSQL. A random startup nonce
// exercises schema, permissions and row security without consuming a request.
func NewEdgeReplayGuard(ctx context.Context, db *sql.DB, signatureWindow time.Duration) (commonedgeauth.ReplayGuard, error) {
	if db == nil {
		return nil, errors.New("PostgreSQL is required for edge replay protection")
	}
	// A future-dated envelope can remain valid for twice the accepted skew.
	// Zero selects edgeauth's matching default (2 × 5 minutes).
	guard, err := commonedgeauth.NewSQLReplayGuard(db, edgeNonceTable, 2*signatureWindow)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if guard.Seen(probe, "startup", rand.Text()) {
		return nil, errors.New("edge nonce claim failed: check PostgreSQL and apply 237_homelab_edge_nonces.sql with runtime grants")
	}
	return guard, nil
}

// PruneEdgeNonces removes expired keys that never recur. Reclaiming a
// repeated key is atomic in SQLReplayGuard and independent of this cleanup.
func PruneEdgeNonces(ctx context.Context, db *sql.DB) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			prune, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := db.ExecContext(prune, "DELETE FROM "+edgeNonceTable+" WHERE expires_at <= statement_timestamp()")
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("edge nonce cleanup failed", "table", edgeNonceTable, "error", err)
			}
		}
	}
}

// EdgeIdentityConfig holds configuration for Edge identity extraction.
type EdgeIdentityConfig struct {
	// replayGuard is consumed only on the first verification, never on the
	// decision-header recheck of the same authenticated envelope.
	replayGuard commonedgeauth.ReplayGuard
	// bodyVerifiedOnReceipt is set only by ReverifyEdgeEnvelope: the body was
	// compared where the request was received and is not part of the envelope.
	bodyVerifiedOnReceipt bool
	// Mode is the deployment mode (self-hosted or saas).
	Mode config.DeploymentMode
	// EdgeAuthSecret verifies HMAC-signed Cloudflare edge identity headers.
	// Defaults to EDGE_AUTH_SECRET when empty.
	EdgeAuthSecret string
	// EdgeAuthNextSecret is accepted during edge-auth key rotation.
	// Defaults to EDGE_AUTH_SECRET_NEXT when empty.
	EdgeAuthNextSecret string
	// EdgeAuthKeyID and EdgeAuthNextKeyID identify the identity-envelope keys.
	// This keyring remains separate from the request-decision keyring.
	EdgeAuthKeyID     string
	EdgeAuthNextKeyID string
	// EdgeFlagsSecret signs request-bound Homelab v2 decisions. When empty,
	// EDGE_FLAGS_SECRET is used, then the identity secret as a compatibility
	// fallback. Legacy v1 rollout flags are never commercial authority.
	EdgeFlagsSecret     string
	EdgeFlagsNextSecret string
	EdgeFlagsKeyID      string
	EdgeFlagsNextKeyID  string
	// EdgeSignatureWindow is the maximum accepted timestamp skew.
	// Defaults to 5 minutes.
	EdgeSignatureWindow time.Duration
}

// EdgeIdentityMiddlewareFromConfig is for standalone verifiers without a
// database handle. Hosted HTTP startup supplies its own shared guard.
func EdgeIdentityMiddlewareFromConfig(cfg *config.Config) func(*httpx.Event) error {
	return EdgeIdentityMiddlewareWithReplayGuard(cfg, localEdgeReplayGuard)
}

// EdgeIdentityMiddlewareWithReplayGuard binds the runtime keyrings and guard.
// A missing hosted guard must never select process-local replay protection.
func EdgeIdentityMiddlewareWithReplayGuard(cfg *config.Config, guard commonedgeauth.ReplayGuard) func(*httpx.Event) error {
	if guard == nil {
		panic("Homelab edge identity requires a replay guard")
	}
	return edgeIdentityMiddleware(edgeIdentityConfigFrom(cfg, guard))
}

func edgeIdentityConfigFrom(cfg *config.Config, guard commonedgeauth.ReplayGuard) EdgeIdentityConfig {
	if cfg == nil {
		return EdgeIdentityConfig{replayGuard: guard}
	}
	return EdgeIdentityConfig{
		replayGuard:         guard,
		Mode:                cfg.DeploymentMode,
		EdgeSignatureWindow: cfg.EdgeSignatureWindow,
		EdgeAuthSecret:      cfg.EdgeAuthSecret,
		EdgeAuthNextSecret:  cfg.EdgeAuthNextSecret,
		EdgeAuthKeyID:       cfg.EdgeAuthKeyID,
		EdgeAuthNextKeyID:   cfg.EdgeAuthNextKeyID,
		EdgeFlagsSecret:     cfg.EdgeFlagsSecret,
		EdgeFlagsNextSecret: cfg.EdgeFlagsNextSecret,
		EdgeFlagsKeyID:      cfg.EdgeFlagsKeyID,
		EdgeFlagsNextKeyID:  cfg.EdgeFlagsNextKeyID,
	}
}

// Edge-auth constants — headers set by the Cloudflare Edge Router after Auth0
// JWT validation. The CF Worker strips client-injected identity headers and
// only sets X-Kombify-Edge-Auth after successful validation.
const (
	headerEdgeAuth       = "X-Kombify-Edge-Auth"
	edgeAuthValueJWT     = "auth0-jwt"
	edgeAuthValueAPIKey  = "api-key"
	headerEdgeSignature  = "X-Kombify-Edge-Signature"
	headerEdgeTimestamp  = "X-Kombify-Edge-Timestamp"
	headerEdgeNonce      = "X-Kombify-Edge-Nonce"
	headerEdgeSignedPath = "X-Kombify-Edge-Signed-Path"
	headerEdgeKeyID      = "X-Kombify-Edge-Key-ID"
	headerEdgeService    = "X-Kombify-Edge-Service"
	headerPublicPrefix   = "X-Kombify-Public-Prefix"
	headerUserScope      = "X-User-Scope"

	homelabDecisionAudience     = "homelab"
	homelabDecisionPublicPrefix = "/v1/homelab"

	// edgeSignatureVersion is the v1 signature prefix. Version negotiation and
	// crypto now live in go-common/edgeauth; this constant is retained for the
	// signature-construction test helpers.
	edgeSignatureVersion = "v1"
	defaultEdgeKeyID     = "primary"

	// edgeDecisionUnverifiableReason lets a client tell "this origin cannot
	// verify the edge's signed decision" apart from "your session ended".
	// Re-authenticating never changes the former.
	edgeDecisionUnverifiableReason = "edge_decision_unverifiable"

	// edgeFlagsKeyDivergenceReason is the precise sub-case: the edge presented a
	// signing key ID this origin holds no secret for.
	edgeFlagsKeyDivergenceReason = "edge_flags_key_divergence"

	// The identity and entitlement envelopes get the same treatment as the
	// decision envelope: a stable code, never a session signal. A wrong or
	// rotated edge trust key is an operator fault no sign-in repairs, and the
	// web client's renewal layer excludes both codes (an identity or
	// entitlement hop fault is not a session matter).
	edgeAuthenticationUnverifiableCode = "edge_authentication_unverifiable"
	edgeEntitlementsUnverifiableCode   = "edge_entitlements_unverifiable"

	defaultEdgeNextKeyID = "next"
)

// EdgeIdentityMiddlewareWithConfig creates standalone identity middleware
// for a verifier without a database handle.
//
// Gateway requests require a signed identity; a flag envelope, when present,
// must verify, and without one no flag-gated feature is granted.
// Self-hosted requests retain local identity; connected requests also verify flags.
func EdgeIdentityMiddlewareWithConfig(cfg EdgeIdentityConfig) func(*httpx.Event) error {
	cfg.replayGuard = localEdgeReplayGuard
	return edgeIdentityMiddleware(cfg)
}

func edgeIdentityMiddleware(cfg EdgeIdentityConfig) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		if !cfg.Mode.IsSaaS() {
			if e.Request.Header.Get(headerEdgeAuth) == "" && e.Request.Header.Get(commonedgeauth.HeaderFlags) == "" && e.Request.Header.Get(commonedgeauth.HeaderFlagsSignature) == "" {
				return e.Next()
			}
			// A connected installation consumes decisions without replacing its local
			// Owner identity or granting a Cloud principal local installation access.
			if !isSupportedEdgeAuthValue(strings.TrimSpace(e.Request.Header.Get(headerEdgeAuth))) {
				writeEdgeTrustFault(e, edgeAuthenticationUnverifiableCode, "invalid edge authentication")
				return nil
			}
			if _, _, _, err := verifyEdgeSignature(e.Request, cfg); err != nil {
				writeEdgeVerificationFailure(e, err)
				return nil
			}
			ctx, err := attachEdgeFlagsContext(e.Request.Context(), e.Request, cfg)
			if err != nil {
				stripIdentityHeaders(e.Request)
				writeEdgeDecisionUnverifiable(e, err)
				return nil
			}
			if _, present := commonedgeauth.FlagsFromContext(ctx); !present {
				ctx = commonedgeauth.FlagsToContext(ctx, commonedgeauth.FlagSet{})
			}
			e.Request = e.Request.WithContext(ctx)
			stripIdentityHeaders(e.Request)
			return e.Next()
		}

		// ── Path 1: Cloudflare Edge Router auth ─────────────────────────────────
		edgeAuth := strings.TrimSpace(e.Request.Header.Get(headerEdgeAuth))
		if edgeAuth != "" {
			if !isSupportedEdgeAuthValue(edgeAuth) {
				writeEdgeTrustFault(e, edgeAuthenticationUnverifiableCode, "invalid edge authentication")
				return nil
			}
			envelope := cloneEdgeEnvelope(e.Request)
			stepUp, stepUpBound, emailVerified, err := verifyEdgeSignature(e.Request, cfg)
			if err != nil {
				writeEdgeVerificationFailure(e, err)
				return nil
			}
			ctx := e.Request.Context()
			if stepUpBound {
				// Only a verified v7 envelope binds amr/acr/auth_time. Any
				// other version attaches nothing, so step-up checks fail closed.
				// v7 also binds the principal type, which the step-up requires,
				// and the attested agent of an agent principal.
				ctx = WithVerifiedStepUp(ctx, StepUpClaims{
					AMR: stepUp.AMR, ACR: stepUp.ACR, AuthTime: stepUp.AuthTime,
					PrincipalType: strings.TrimSpace(e.Request.Header.Get(commonedgeauth.HeaderPrincipalType)),
					AgentID:       strings.TrimSpace(e.Request.Header.Get(commonedgeauth.HeaderAgentID)),
				})
			}
			ctx, err = attachSignedEdgeEntitlementsContext(ctx, e.Request)
			if err != nil {
				slog.Warn("edge identity: entitlement envelope invalid", "error", err, "reason_code", edgeEntitlementsUnverifiableCode)
				writeEdgeTrustFault(e, edgeEntitlementsUnverifiableCode, "invalid edge entitlements")
				return nil
			}
			ctx = markEdgeAuthenticatedContext(ctx)
			id := identity.FromHeaders(e.Request.Header.Get)
			// Only a verified v9 envelope signs email_verified together with
			// the email; every other version leaves it false (fail closed).
			id.EmailVerified = emailVerified && strings.TrimSpace(id.Email) != ""
			if id.IsAuthenticated() {
				ctx = identity.NewContext(ctx, id)
			}
			// X-User-Tier (CF) → plan context; fall back to X-User-Plan (Edge).
			tier := strings.TrimSpace(e.Request.Header.Get("X-User-Tier"))
			if tier == "" {
				tier = strings.TrimSpace(e.Request.Header.Get("X-User-Plan"))
			}
			if tier != "" {
				ctx = context.WithValue(ctx, userPlanContextKey{}, tier)
			}
			ctx, err = attachEdgeFlagsContext(ctx, e.Request, cfg)
			if err != nil {
				stripIdentityHeaders(e.Request)
				writeEdgeDecisionUnverifiable(e, err)
				return nil
			}
			// The profile signature binds the identity headers, so it is
			// verified before they are stripped (data_profile.go).
			var profileOK bool
			ctx, profileOK = attachDataProfileContext(ctx, e, cfg)
			if !profileOK {
				stripIdentityHeaders(e.Request)
				return nil
			}
			// Carry only the opaque DB-context token after every edge check. The
			// database must verify it before use; it grants no HTTP identity,
			// tenant selection or authorization here.
			if id.IsAuthenticated() {
				if token := strings.TrimSpace(e.Request.Header.Get(tenantdb.ContextTokenHeader)); token != "" && len(token) <= maxDBContextTokenLen {
					ctx = tenantdb.NewContextWithToken(ctx, token)
				}
			}
			ctx = context.WithValue(ctx, verifiedEdgeEnvelopeKey{}, envelope)
			e.Request = e.Request.WithContext(ctx)
			stripIdentityHeaders(e.Request)
			return e.Next()
		}

		// An unsigned hop cannot authenticate through a shared secret header.
		stripIdentityHeaders(e.Request)
		return e.Next()
	}
}

// stripIdentityHeaders removes Edge-injected headers from the request
// so that downstream handlers cannot be confused by them if they were
// spoofed by an external caller (defense in depth).
func stripIdentityHeaders(r *http.Request) {
	r.Header.Del("X-Edge-Auth-Secret")
	r.Header.Del(tenantdb.ContextTokenHeader)
	r.Header.Del("X-User-ID")
	r.Header.Del("X-Org-ID")
	r.Header.Del("X-User-Email")
	r.Header.Del("X-User-Roles")
	r.Header.Del("X-User-Plan")
	r.Header.Del("X-User-Tier")
	r.Header.Del(headerUserScope)
	r.Header.Del(commonedgeauth.HeaderUserEmailVerified)
	// Step-up headers are read only from a verified v7 envelope, into the
	// request context (see step_up.go); the raw headers never reach handlers.
	r.Header.Del(HeaderUserAMR)
	r.Header.Del(HeaderUserACR)
	r.Header.Del(HeaderUserAuthTime)
	r.Header.Del(commonedgeauth.HeaderEntitlements)
	r.Header.Del(commonedgeauth.HeaderKnowledgeTier)
	// A profile is only trusted from attachDataProfile on the verified path.
	stripProfileHeaders(r)
	r.Header.Del(commonedgeauth.HeaderFlags)
	r.Header.Del(commonedgeauth.HeaderBudgets)
	r.Header.Del(commonedgeauth.HeaderFlagsSignature)
	r.Header.Del(commonedgeauth.HeaderFlagsTimestamp)
	r.Header.Del(commonedgeauth.HeaderFlagsKeyID)
}

// maxDBContextTokenLen matches tenantdb's wire bound for X-Kombify-DB-Context.
const maxDBContextTokenLen = 4096

// attachSignedEdgeEntitlementsContext copies only entitlements cryptographically
// bound to a verified v2, v7 or v9 (both v2 supersets) Edge envelope into an immutable
// request-context set. V1 requests deliberately receive no
// authorization grants.
func attachSignedEdgeEntitlementsContext(ctx context.Context, r *http.Request) (context.Context, error) {
	if r == nil {
		return ctx, nil
	}
	signature := strings.TrimSpace(r.Header.Get(headerEdgeSignature))
	if !strings.HasPrefix(signature, "v2=") &&
		!strings.HasPrefix(signature, commonedgeauth.EdgeSignatureVersionV7+"=") &&
		!strings.HasPrefix(signature, commonedgeauth.EdgeSignatureVersionV9+"=") {
		return ctx, nil
	}
	raw := strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderEntitlements))
	if raw == "" {
		return ctx, nil
	}
	entitlements := make([]string, 0, strings.Count(raw, ",")+1)
	for rest := raw; ; {
		entitlement, after, hasComma := strings.Cut(rest, ",")
		entitlement = strings.TrimSpace(entitlement)
		if !validEdgeEntitlement(entitlement) {
			return ctx, fmt.Errorf("edge_entitlement_invalid")
		}
		entitlements = append(entitlements, entitlement)
		if !hasComma {
			break
		}
		rest = after
	}
	return WithSignedEntitlements(ctx, entitlements...), nil
}

func validEdgeEntitlement(value string) bool {
	// The Gateway's canonical entitlement contract normalizes all_features to
	// the exact wildcard "*". Accept only that whole value; embedded wildcard
	// characters remain invalid.
	if value == "*" {
		return true
	}
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != ':' && c != '-' {
			return false
		}
	}
	return true
}

func attachEdgeFlagsContext(ctx context.Context, r *http.Request, cfg EdgeIdentityConfig) (context.Context, error) {
	if r == nil {
		return ctx, fmt.Errorf("edge flag request is missing")
	}
	// A flag envelope authorizes features, not the request (kombify-Gateway
	// docs/API_REFERENCE.md "Signed flag envelope", platform-42ocp6.18). A hop
	// without any flag header is served with an empty, unsigned set: every
	// flag is unanswered, so no flag-gated feature, decision binding, budget
	// or job authority is granted, whatever the edition's offline default. A
	// partial, forged, expired or misbound envelope, or one in the wrong form
	// for the identity, still refuses the request below.
	if !hasAnyEdgeFlagHeader(r) {
		return commonedgeauth.FlagsToContext(ctx, commonedgeauth.FlagSet{}), nil
	}
	keys := edgeFlagVerificationConfig(cfg)
	if strings.TrimSpace(r.Header.Get(headerEdgeService)) == homelabDecisionAudience && edgeIdentityHasSubjectAndTenant(r) {
		flags, err := commonedgeauth.VerifyDecisionHeadersWithKeys(r, commonedgeauth.DecisionVerifyConfig{
			PrimarySecret:        keys.PrimarySecret,
			NextSecret:           keys.NextSecret,
			PrimaryKeyID:         keys.PrimaryKeyID,
			NextKeyID:            keys.NextKeyID,
			ExpectedAudience:     homelabDecisionAudience,
			ExpectedPublicPrefix: homelabDecisionPublicPrefix,
			SignatureWindow:      cfg.EdgeSignatureWindow,
			IdentityConfig:       edgeIdentityCommonConfig(cfg, false),
		})
		if err != nil {
			return ctx, describeEdgeFlagsError(r, keys, err)
		}
		return commonedgeauth.FlagsToContext(ctx, flags), nil
	}

	// Other services sharing the Homelab origin, and a homelab hop whose
	// signed identity has no subject or no tenant, carry the detached v1
	// envelope: a request-bound decision binds both, so the Gateway cannot
	// sign one there (kombify-Gateway docs/API_REFERENCE.md "Signed flag
	// envelope"). Those flags have no VerifiedDecisionBinding and therefore
	// cannot become cost-bearing commercial authority or job authority.
	flags, err := commonedgeauth.VerifyFlagHeadersWithKeys(r, keys)
	if err != nil {
		return ctx, describeEdgeFlagsError(r, keys, err)
	}
	return commonedgeauth.FlagsToContext(ctx, flags), nil
}

// edgeIdentityCommonConfig resolves the shared go-common edgeauth.Config
// lazily so os.Getenv is never called when cfg already supplies the value.
func edgeIdentityCommonConfig(cfg EdgeIdentityConfig, withMiddleware bool) commonedgeauth.Config {
	out := commonedgeauth.Config{
		EdgeAuthSecret:     resolveEnvDefault(cfg.EdgeAuthSecret, "EDGE_AUTH_SECRET", ""),
		EdgeAuthNextSecret: resolveEnvDefault(cfg.EdgeAuthNextSecret, "EDGE_AUTH_SECRET_NEXT", ""),
		EdgeAuthKeyID:      resolveEnvDefault(cfg.EdgeAuthKeyID, "EDGE_AUTH_KEY_ID", defaultEdgeKeyID),
		EdgeAuthNextKeyID:  resolveEnvDefault(cfg.EdgeAuthNextKeyID, "EDGE_AUTH_KEY_ID_NEXT", defaultEdgeNextKeyID),
		SignatureWindow:    cfg.EdgeSignatureWindow,
		ExpectedServices:   edgeExpectedServices,
	}
	if withMiddleware {
		out.Enabled = true
		out.RequireEdgeAuth = true
		out.ReplayGuard = cfg.replayGuard
		out.BodyAlreadyVerified = cfg.bodyVerifiedOnReceipt
	}
	return out
}

func resolveEnvDefault(configured, envKey, fallback string) string {
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	if v := os.Getenv(envKey); strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// edgeIdentityHasSubjectAndTenant reads the identity headers the verified
// edge signature binds. With both, a homelab hop must carry the
// request-bound decision and a detached v1 envelope is refused; dropping
// either value would break the identity signature.
func edgeIdentityHasSubjectAndTenant(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderUserID)) != "" &&
		strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderOrgID)) != ""
}

// Resolve the budget key set once, independently from identity authentication.
// NEXT-only preload keeps the old primary until the producer rotates. Once a
// dedicated primary is configured, absent budget NEXT stays disabled.
func edgeFlagVerificationConfig(cfg EdgeIdentityConfig) commonedgeauth.FlagVerifyConfig {
	keys := commonedgeauth.FlagVerifyConfig{
		PrimarySecret:   resolveEnvDefault(cfg.EdgeFlagsSecret, "EDGE_FLAGS_SECRET", ""),
		NextSecret:      resolveEnvDefault(cfg.EdgeFlagsNextSecret, "EDGE_FLAGS_SECRET_NEXT", ""),
		PrimaryKeyID:    resolveEnvDefault(cfg.EdgeFlagsKeyID, "EDGE_FLAGS_KEY_ID", defaultEdgeKeyID),
		NextKeyID:       resolveEnvDefault(cfg.EdgeFlagsNextKeyID, "EDGE_FLAGS_KEY_ID_NEXT", defaultEdgeNextKeyID),
		SignatureWindow: cfg.EdgeSignatureWindow,
	}
	if keys.PrimarySecret == "" {
		keys.PrimarySecret = resolveEnvDefault(cfg.EdgeAuthSecret, "EDGE_AUTH_SECRET", "")
		keys.PrimaryKeyID = resolveEnvDefault(cfg.EdgeAuthKeyID, "EDGE_AUTH_KEY_ID", defaultEdgeKeyID)
		if keys.NextSecret == "" {
			keys.NextSecret = resolveEnvDefault(cfg.EdgeAuthNextSecret, "EDGE_AUTH_SECRET_NEXT", "")
			keys.NextKeyID = resolveEnvDefault(cfg.EdgeAuthNextKeyID, "EDGE_AUTH_KEY_ID_NEXT", defaultEdgeNextKeyID)
		}
	}
	return keys
}

// hasAnyEdgeFlagHeader reports whether any part of a flag envelope is present.
// Only a request with none of them is "missing"; any part alone is a partial
// envelope and fails verification.
func hasAnyEdgeFlagHeader(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderFlags)) != "" ||
		strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderBudgets)) != "" ||
		strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderFlagsSignature)) != "" ||
		strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderFlagsTimestamp)) != "" ||
		strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderFlagsKeyID)) != ""
}

// edgeExpectedServices lists the X-Kombify-Edge-Service values the Gateway
// signs for routes that reach this origin (see kombify-Gateway
// cloudflare-edge router.ts).
var edgeExpectedServices = []string{
	"homelab", "capabilities", "capability-catalog", "supply-dock-catalog",
	"capability-activations", "connector-vault", "harness-policy", "ril",
}

// The standalone, no-database verifier is also used to recheck forwarded
// envelopes. Keep one guard across those calls, not one per request.
var localEdgeReplayGuard = commonedgeauth.NewMemoryReplayGuard(10*time.Minute, 0)

// Canonical header keys that go-common edgeauth.Middleware may delete on
// sub-v9/sub-v7 envelopes. Saving and restoring just these 4 keys avoids a
// full http.Request.Clone (which deep-copies the URL and every header slice).
var (
	canonHeaderUserEmailVerified = textproto.CanonicalMIMEHeaderKey(commonedgeauth.HeaderUserEmailVerified)
	canonHeaderUserAMR           = textproto.CanonicalMIMEHeaderKey(HeaderUserAMR)
	canonHeaderUserACR           = textproto.CanonicalMIMEHeaderKey(HeaderUserACR)
	canonHeaderUserAuthTime      = textproto.CanonicalMIMEHeaderKey(HeaderUserAuthTime)
)

// edgeVerifyResponseWriter captures rejection status/headers/body from
// commonedgeauth.Middleware without allocating a header map or bytes.Buffer on
// the common accepted path.
type edgeVerifyResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *edgeVerifyResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header, 4)
	}
	return w.header
}

func (w *edgeVerifyResponseWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *edgeVerifyResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(p)
}

// verifyEdgeSignature delegates HMAC envelope verification to the shared
// go-common edgeauth verifier, which accepts v1, v2, v7 and v9 signatures. The
// v2 payload additionally binds X-Kombify-Entitlements + X-Kombify-Knowledge-Tier
// so those headers cannot be forged downstream; v7 also binds the step-up
// facts, which it returns with bound=true; v9 also binds the Auth0
// email_verified fact, returned as emailVerified (false for every other
// version). Homelab no longer hand-rolls
// the edge-signature crypto — go-common is the single source of truth for the
// contract (platform/standards/EDGE-AUTH-RESPONSIBILITY-STANDARD.md), so the
// Gateway flip from v1 to v2 is accepted here without a further code change.
//
// The caller only invokes this after confirming X-Kombify-Edge-Auth is present
// and supported, so RequireEdgeAuth is set; go-common performs the version
// negotiation, timestamp-window, signed-path and dual-key-rotation checks.
func verifyEdgeSignature(r *http.Request, cfg EdgeIdentityConfig) (stepUp commonedgeauth.StepUpClaims, bound bool, emailVerified bool, err error) {
	commonCfg := edgeIdentityCommonConfig(cfg, true)

	// commonedgeauth.Middleware may delete these four header keys on older
	// envelope versions; preserve them so downstream decision/profile checks
	// see the exact incoming headers without deep-cloning http.Request.
	savedEmailVerified, hasEmailVerified := r.Header[canonHeaderUserEmailVerified]
	savedAMR, hasAMR := r.Header[canonHeaderUserAMR]
	savedACR, hasACR := r.Header[canonHeaderUserACR]
	savedAuthTime, hasAuthTime := r.Header[canonHeaderUserAuthTime]
	defer func() {
		if hasEmailVerified {
			r.Header[canonHeaderUserEmailVerified] = savedEmailVerified
		}
		if hasAMR {
			r.Header[canonHeaderUserAMR] = savedAMR
		}
		if hasACR {
			r.Header[canonHeaderUserACR] = savedACR
		}
		if hasAuthTime {
			r.Header[canonHeaderUserAuthTime] = savedAuthTime
		}
	}()

	verified := false
	var capture edgeVerifyResponseWriter
	reqCopy := *r
	commonedgeauth.Middleware(commonCfg)(http.HandlerFunc(func(_ http.ResponseWriter, accepted *http.Request) {
		verified = true
		// go-common reads a bound body to compare it with the signed digest
		// and hands the complete bytes back on the request it was given. That
		// is the copy: without this the handler would read an empty body.
		r.Body = accepted.Body
		stepUp, bound = commonedgeauth.StepUpFromContext(accepted.Context())
		if id := identity.FromContext(accepted.Context()); id != nil {
			emailVerified = id.EmailVerified
		}
	})).ServeHTTP(&capture, &reqCopy)
	if !verified {
		var errCode string
		if capture.header != nil {
			errCode = capture.header.Get(commonedgeauth.HeaderErrorCode)
		}
		return commonedgeauth.StepUpClaims{}, false, false, &edgeSignatureRejection{
			status: capture.code, reason: edgeRejectionReason(capture.body.Bytes()),
			hopFault: capture.code == http.StatusServiceUnavailable && errCode == commonedgeauth.ErrorCodeEdgeHopUnverifiable,
		}
	}
	return stepUp, bound, emailVerified, nil
}

// edgeRejectionReason returns the go-common denial code (for example
// edge_signature_secret_missing or edge_signature_path_mismatch) so an operator
// can tell a missing key from a key mismatch or a path or clock problem. Only
// a short lower-case code is returned; anything else reads "unknown".
func edgeRejectionReason(body []byte) string {
	var denial struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(body, &denial) != nil || denial.Reason == "" || len(denial.Reason) > 64 {
		return "unknown"
	}
	for _, r := range denial.Reason {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return "unknown"
		}
	}
	return denial.Reason
}

func isSupportedEdgeAuthValue(value string) bool {
	normalized := strings.TrimSpace(value)
	return strings.EqualFold(normalized, edgeAuthValueJWT) ||
		strings.EqualFold(normalized, edgeAuthValueAPIKey)
}

// The shared identity verifier exposes failures through HTTP, while flag and
// decision verifiers return typed errors. Preserve its classification at this adapter.
type edgeSignatureRejection struct {
	status   int
	reason   string
	hopFault bool
}

func (e *edgeSignatureRejection) Error() string {
	return fmt.Sprintf("edge signature rejected (status %d, reason %s)", e.status, e.reason)
}

func writeEdgeHopFault(e *httpx.Event, err error) {
	slog.Warn("edge hop verification unavailable", "error", err,
		"reason_code", commonedgeauth.ErrorCodeEdgeHopUnverifiable, "path", e.Request.URL.Path)
	stripIdentityHeaders(e.Request)
	e.Response.Header().Set("Retry-After", "2")
	e.Response.Header().Set(commonedgeauth.HeaderErrorCode, commonedgeauth.ErrorCodeEdgeHopUnverifiable)
	e.Response.Header().Set("Cache-Control", "no-store")
	_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		"Edge request could not be verified", map[string]any{
			"error_code":  commonedgeauth.ErrorCodeEdgeHopUnverifiable,
			"reason_code": commonedgeauth.ErrorCodeEdgeHopUnverifiable,
			"retryable":   true,
		})
}

// IsEdgeHopVerificationFault preserves both typed verifier failures and the
// shared identity middleware's HTTP classification across internal adapters.
func IsEdgeHopVerificationFault(err error) bool {
	var rejection *edgeSignatureRejection
	return commonedgeauth.IsHopVerificationFault(err) || (errors.As(err, &rejection) && rejection.hopFault)
}

func writeEdgeVerificationFailure(e *httpx.Event, err error) {
	if IsEdgeHopVerificationFault(err) {
		writeEdgeHopFault(e, err)
		return
	}
	slog.Warn("edge identity: signature verification failed", "error", err)
	writeEdgeTrustFault(e, edgeAuthenticationUnverifiableCode, "invalid edge authentication")
}

// writeEdgeTrustFault rejects invalid credentials with a stable denial code.
func writeEdgeTrustFault(e *httpx.Event, reasonCode, message string) {
	if e == nil || e.Request == nil {
		return
	}
	stripIdentityHeaders(e.Request)
	_ = httpx.Error(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized, message, map[string]any{
		"error_code":  reasonCode,
		"reason_code": reasonCode,
		"retryable":   true,
	})
}

// writeEdgeDecisionUnverifiable separates verifier faults from invalid signatures.
func writeEdgeDecisionUnverifiable(e *httpx.Event, err error) {
	if commonedgeauth.IsHopVerificationFault(err) {
		writeEdgeHopFault(e, err)
		return
	}
	slog.Warn("edge flags: decision envelope unverifiable", "error", err,
		"reason_code", edgeDecisionUnverifiableReason, "path", e.Request.URL.Path)
	_ = httpx.Error(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized,
		"Edge decision could not be verified", map[string]any{
			"error_code":  edgeDecisionUnverifiableReason,
			"reason_code": edgeDecisionUnverifiableReason,
			"retryable":   true,
			"user_guidance": map[string]any{
				"title": "Service could not verify this request",
				"body":  "Homelab Runtime could not verify the gateway's signed decision. This is a service-side trust problem; signing in again does not change it.",
				"next_steps": []string{
					"Retry in a moment",
					"If it persists, this needs an operator, not another sign-in",
				},
			},
		})
}

// Keep key-divergence diagnostics without replacing the shared verifier's error.
func describeEdgeFlagsError(r *http.Request, keys commonedgeauth.FlagVerifyConfig, err error) error {
	if !errors.Is(err, commonedgeauth.ErrFlagUnknownKeyID) && !errors.Is(err, commonedgeauth.ErrDecisionUnknownKeyID) {
		return err
	}
	presented := strings.TrimSpace(r.Header.Get(commonedgeauth.HeaderFlagsKeyID))
	configured := make([]string, 0, 2)
	if strings.TrimSpace(keys.PrimarySecret) != "" {
		configured = append(configured, strings.TrimSpace(keys.PrimaryKeyID))
	}
	if strings.TrimSpace(keys.NextSecret) != "" {
		configured = append(configured, strings.TrimSpace(keys.NextKeyID))
	}
	held := "none"
	if len(configured) > 0 {
		held = strings.Join(configured, ",")
	}
	return fmt.Errorf("%w: %s: edge signed with key id %q, this origin holds [%s]",
		err, edgeFlagsKeyDivergenceReason, presented, held)
}
