// Package auth provides REST API routes for authentication configuration.
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	authsession "github.com/kombifyio/homelab/internal/gocommon/authsession"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth/localcloud"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/auth/sso"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// PortalVerifyRequest is the request body for POST /api/v1/auth/portal-verify
type PortalVerifyRequest struct {
	Token string `json:"token"`
	// PortalOrigin is the origin of the page embedding this app, when the
	// exchange runs inside a portal frame. It decides whether the browser
	// session must be usable cross-site (see setPortalSessionCookies).
	PortalOrigin string `json:"portal_origin,omitempty"`
}

// PortalVerifyResponse is the response for POST /api/v1/auth/portal-verify
type PortalVerifyResponse struct {
	CloudUser     CloudUserInfo      `json:"cloud_user"`
	StackIdentity *sso.StackIdentity `json:"stack_identity,omitempty"`
}

// CloudUserInfo contains cloud user information from the SSO token.
type CloudUserInfo struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// PortalSession carries the V2 browser-session manager and cookie settings
// so the embedded SSO exchange (portal-verify) mints the same
// homelab_session session that the interactive OIDC login issues. Without
// it the exchange cannot establish authenticated embedded requests.
type PortalSession struct {
	Manager *authsession.Manager
	// Browser stamps the idle Max-Age and the absolute-cap anchor onto the
	// issued cookie (nil leaves the plain session cookie).
	Browser    *sessionpolicy.Browser
	CookieName string
	Secure     bool
	AuthStore  controlplane.AuthStore
}

// RegisterRuntimeSSORoutes registers POST /api/v1/auth/portal-verify, which
// verifies the SSO token from the kombify Cloud Portal.
func RegisterRuntimeSSORoutes(r *httpx.Router, ps PortalSession) {
	// Portal verify endpoint validates SSO and establishes the V2 session.
	r.POST("/api/v1/auth/portal-verify", handleRuntimePortalVerify(ps))

	// NOTE: GET /auth/sso is intentionally NOT registered here.
	// The SvelteKit frontend owns /auth/sso. It extracts the JWT token from the
	// URL fragment and POSTs it to /api/v1/auth/portal-verify; the Go router owns
	// only the exchange endpoint and the resulting session cookie.
}

// handlePortalVerify handles POST /api/v1/auth/portal-verify
// Called by frontend when user arrives with SSO token from kombify Cloud Portal.
//
// Request:
//
//	{
//	  "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."
//	}
//
// A successful response contains the cloud identity and sets the authoritative
// V2 browser-session cookie.
func handleRuntimePortalVerify(ps PortalSession) func(e *httpx.Event) error {
	replay := sso.NewReplayGuard()
	return func(e *httpx.Event) error {
		// Parse request body
		var req PortalVerifyRequest
		if err := e.BindBody(&req); err != nil {
			return httpx.BadRequest(e, "Invalid request body")
		}

		if req.Token == "" {
			return httpx.BadRequest(e, "Token is required")
		}

		ssoSecret, ssoSecretNext, err := portalSSOSecrets()
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"SSO configuration error", nil)
		}

		verifier, err := sso.NewVerifier(sso.Config{
			LocalCloud:   ps.Secure,
			Secret:       ssoSecret,
			NextSecret:   ssoSecretNext,
			AllowedTools: []string{"kombifystack"},
			ClockSkew:    portalSSOClockSkew,
		})
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to initialize SSO verifier", nil)
		}

		// Verify the SSO token
		payload, err := verifier.Verify(req.Token)
		if err != nil {
			return handleSSOError(e, err)
		}
		local := localcloud.IsToken(req.Token)
		if (local && req.PortalOrigin != localcloud.Origin) ||
			(req.PortalOrigin == localcloud.Origin && !local) {
			return handleSSOError(e, sso.ErrTokenInvalid)
		}
		if _, err := portalTenantID(payload); err != nil {
			return handleSSOError(e, fmt.Errorf("%w: tenant_id", sso.ErrMissingClaims))
		}

		// Launch tokens are single-use. Cloud's embed re-sends its cached
		// token after an in-frame reload, so the browser that already holds
		// this subject's session may present it again; nobody else may.
		reserved := replay.Reserve(payload.ID, time.Unix(payload.ExpiresAt, 0).Add(portalSSOClockSkew))
		if !reserved && !portalSessionHeldBy(e.Request, ps, payload.Sub) {
			// The embed recovers by asking kombify Cloud for a fresh token.
			return httpx.Error(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized,
				"SSO token has already been used", map[string]any{
					"reason_code": portalSSOTokenReplayed,
					"retryable":   true,
				})
		}
		exchanged := false
		if reserved {
			// A failed exchange must not burn the token Cloud keeps re-sending.
			defer func() {
				if !exchanged {
					replay.Release(payload.ID)
				}
			}()
		}

		// portal-verify is only a successful login when it can establish the
		// same V2 browser session consumed by /api/v2/whoami. Do this preflight
		// before mutating legacy compatibility records, and do not report the
		// identity payload as an authenticated browser session without it.
		portalSessionToken, err := mintPortalSessionToken(ps, payload)
		if err != nil {
			slog.Warn("Portal SSO: failed to prepare session cookie", "error", err)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to establish browser session", nil)
		}
		if err := provisionSSOControlPlaneUser(e.Request.Context(), ps, payload); err != nil {
			slog.Error("Portal SSO: canonical identity projection failed", "error", err)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to establish canonical identity", nil)
		}

		// The launch token's Stack Identity is only echoed for the first paint.
		// The homelab row is the one local copy; the browser's Cloud sync
		// (Gateway /v1/cloud/stack-identity) is what persists it there.

		// The V2 cookie is the authoritative browser-session proof. It is issued
		// only after every fallible portal-verify step above has completed.
		if err := setPortalSessionCookies(e.Response, ps, portalSessionToken, req.PortalOrigin); err != nil {
			slog.Error("Portal SSO: failed to issue browser session", "error", err)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to establish browser session", nil)
		}

		// Build response
		response := PortalVerifyResponse{
			CloudUser: CloudUserInfo{
				Sub:   payload.Sub,
				Email: payload.Email,
				Name:  payload.Name,
			},
			StackIdentity: launchStackIdentity(payload.StackIdentity),
		}

		exchanged = true
		return httpx.Success(e, http.StatusOK, response)
	}
}

// ssoProviderKey is the control-plane provider key for kombify Cloud SSO users.
const ssoProviderKey = "cloud"

// setPortalSessionCookies issues the browser session for a completed portal
// exchange.
//
// The production portal (kombify.io) and this app (homelab.kombify.io) are
// one site, so the SameSite=Lax session cookie every login issues reaches the
// embedded app. A kombify Cloud Render PR preview frames Homelab from
// *.onrender.com: that is cross-site, and a Lax cookie never accompanies the
// embedded requests, so the exchange succeeds and /api/v2/whoami still sees no
// session. For that one sanctioned portal origin the session and the CSRF
// cookie are issued with SameSite=None; Secure, which lets the preview embed
// authenticate and mutate exactly as production does. The CSRF double-submit
// keeps gating every unsafe request and frame-ancestors keeps limiting who may
// embed; only the sanctioned preview pattern and only secure deployments
// qualify, because browsers reject SameSite=None without Secure.
func setPortalSessionCookies(w http.ResponseWriter, ps PortalSession, token, portalOrigin string) error {
	name := strings.TrimSpace(ps.CookieName)
	defer ps.Browser.StampLogin(w.Header())
	if !ps.Secure || (config.CloudPreviewFrameOrigin(portalOrigin) == "" && portalOrigin != localcloud.Origin) {
		authsession.SetSessionCookie(w, name, token, ps.Secure)
		return nil
	}
	http.SetCookie(w, &http.Cookie{
		Name:        name,
		Value:       token,
		Path:        "/",
		HttpOnly:    true,
		Secure:      true,
		SameSite:    http.SameSiteNoneMode,
		Partitioned: portalOrigin == localcloud.Origin,
	})
	if portalOrigin == localcloud.Origin {
		return middleware.IssuePartitionedCSRFCookie(w)
	}
	return middleware.IssueCrossSiteCSRFCookie(w)
}

// mintPortalSessionToken prepares the homelab_session V2 session that the
// embedded request path requires. A portal exchange must fail closed if this
// browser session cannot be issued; the legacy PocketBase token alone is not a
// valid session on the post-Edge request path.
func mintPortalSessionToken(ps PortalSession, payload *sso.SSOTokenPayload) (string, error) {
	if ps.Manager == nil {
		return "", errors.New("v2 session manager is not configured")
	}
	if strings.TrimSpace(ps.CookieName) == "" {
		return "", errors.New("v2 session cookie name is not configured")
	}
	tenant, err := portalTenantID(payload)
	if err != nil {
		return "", err
	}
	token, err := ps.Manager.Issue(authsession.Claims{
		Subject:  strings.TrimSpace(payload.Sub),
		TenantID: tenant,
		Email:    strings.TrimSpace(payload.Email),
		Provider: ssoProviderKey,
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// provisionSSOControlPlaneUser upserts the canonical control-plane
// tenant/user/membership before a browser session is issued. PocketBase records
// are compatibility projections and cannot substitute for this authority.
func provisionSSOControlPlaneUser(ctx context.Context, ps PortalSession, payload *sso.SSOTokenPayload) error {
	sub := strings.TrimSpace(payload.Sub)
	if ps.AuthStore == nil {
		return errors.New("control-plane auth store is not configured")
	}
	if sub == "" {
		return errors.New("SSO subject is required")
	}
	tenant, err := portalTenantID(payload)
	if err != nil {
		return err
	}
	if _, err := ps.AuthStore.UpsertTenant(ctx, controlplane.Tenant{ID: tenant}); err != nil {
		return fmt.Errorf("upsert tenant: %w", err)
	}
	if _, err := ps.AuthStore.UpsertUser(ctx, controlplane.User{
		ID:           sub,
		PrimaryEmail: strings.TrimSpace(payload.Email),
		DisplayName:  strings.TrimSpace(payload.Name),
		Metadata:     map[string]any{"email_verified": true},
	}); err != nil {
		return fmt.Errorf("upsert user: %w", err)
	}
	if _, err := ps.AuthStore.UpsertMembership(ctx, controlplane.Membership{
		ID:          tenant + ":" + sub,
		TenantID:    tenant,
		UserID:      sub,
		RoleKey:     "member",
		ProviderKey: ssoProviderKey,
		SubjectID:   sub,
	}); err != nil {
		return fmt.Errorf("upsert membership: %w", err)
	}
	return nil
}

// portalTenantID validates the signed Cloud tenant against the only supported
// SaaS namespaces. The embedded exchange must never fall back to the shared
// local/default tenant: a missing or inconsistent claim requires re-auth.
func portalTenantID(payload *sso.SSOTokenPayload) (string, error) {
	if payload == nil {
		return "", errors.New("SSO payload is required")
	}
	tenant := strings.TrimSpace(payload.TenantID)
	subject := strings.TrimSpace(payload.Sub)
	if tenant == "" || subject == "" {
		return "", errors.New("signed SSO tenant and subject are required")
	}
	if tenant == demoguard.DemoTenantID() && demoguard.IsDemoUser(subject) {
		return tenant, nil
	}
	// The person's own home, also where a Cloud from before this rule still
	// signs the organization (platform-7rni.10.93).
	if home := "usr:" + subject; tenant == home || strings.HasPrefix(tenant, "org_") {
		return home, nil
	}
	return "", errors.New("signed SSO tenant is inconsistent with subject")
}

// portalSSOClockSkew is the leeway for launch-token time claims.
const portalSSOClockSkew = 30 * time.Second

// portalSSOTokenReplayed tells the embedded app to request a fresh launch
// token (postMessage auth-request with fresh=true) instead of re-sending one.
const portalSSOTokenReplayed = "sso_token_replayed"

// portalSSOSecrets returns the Homelab-only portal SSO secret and its
// optional rotation slot. Cloud signs Homelab launch tokens with a secret no
// other service holds; the shared SSO_JWT_SECRET is deliberately not read, so
// services that hold it (Simulate, kombify.me provisioning) cannot mint
// Homelab sessions.
func portalSSOSecrets() (string, string, error) {
	secret := strings.TrimSpace(os.Getenv("HOMELAB_SSO_JWT_SECRET"))
	next := strings.TrimSpace(os.Getenv("HOMELAB_SSO_JWT_SECRET_NEXT"))
	if secret == "" {
		secret, next = next, ""
	}
	if secret == "" {
		return "", "", errors.New("HOMELAB_SSO_JWT_SECRET not configured")
	}
	return secret, next, nil
}

// portalSessionHeldBy reports whether the request already carries a valid V2
// browser session for subject.
func portalSessionHeldBy(r *http.Request, ps PortalSession, subject string) bool {
	if r == nil || ps.Manager == nil || strings.TrimSpace(ps.CookieName) == "" {
		return false
	}
	cookie, err := r.Cookie(strings.TrimSpace(ps.CookieName))
	if err != nil || cookie.Value == "" {
		return false
	}
	claims, err := ps.Manager.Verify(cookie.Value)
	return err == nil && claims != nil && strings.TrimSpace(claims.Subject) == strings.TrimSpace(subject)
}

// handleSSOError maps SSO verification errors to appropriate HTTP responses.
func handleSSOError(e *httpx.Event, err error) error {
	switch {
	case errors.Is(err, sso.ErrTokenExpired):
		return httpx.Error(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized,
			"SSO token has expired", nil)
	case errors.Is(err, sso.ErrInvalidTool):
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Invalid tool claim in SSO token", nil)
	case errors.Is(err, sso.ErrTokenInvalid):
		return httpx.Error(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized,
			"Invalid SSO token", nil)
	default:
		return httpx.Error(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized,
			"SSO token verification failed", nil)
	}
}
