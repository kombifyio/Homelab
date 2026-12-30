package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/internal/routes/sessionreauth"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
)

func v2SessionIdentityMiddleware(boot *v2Boot) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		if config.SecondaryChannel() && secondaryPublicPath(e.Request.URL.Path) {
			return e.Next()
		}
		if boot == nil || boot.session == nil || e == nil || e.Request == nil {
			return e.Next()
		}
		if id := identity.FromContext(e.Request.Context()); id != nil && id.IsAuthenticated() {
			if boot.saasMode && (operatortenant.IsReserved(id.OrgID) || isBreakglassSubject(id.UserID)) {
				return operatorDataRefusal()
			}
			// Refuse before any projection write: a signed edge tenant on the
			// other side of the test boundary never gains a row.
			if err := testidentity.Admit(id.UserID, id.OrgID); err != nil {
				return testIdentityRefusal(err)
			}
			// A hosted identity never probes a shared fallback tenant (platform-5oo7ft).
			membership, lookupErr := enrichIdentityFromMembership(e.Request.Context(), boot.authStore, id,
				hostedMembershipTenants(boot.saasMode, id.UserID, boot.defaultTenant, id.OrgID, boot.defaultTenant, sharedFallbackTenantID)...)
			if err := membershipLookupFault(id.OrgID, lookupErr); err != nil {
				return err
			}
			// Edge-signed tenants are authoritative per request: never rebind
			// them to another tenant; an unrecoverable projection failure is
			// answered with the retryable re-auth signal (a fresh login
			// re-mints the projection through v2CloudUserUpsert).
			membership, projectionErr := resolveIdentityTenantProjection(e, boot, id, membership, false)
			if projectionErr != nil {
				logger.Default().Error("tenant_identity_projection_failed", "error", projectionErr, "tenant_id", id.OrgID)
				return sessionProjectionFailure(e, id.OrgID, projectionErr)
			}
			ctx := identity.NewContext(e.Request.Context(), id)
			ctx = contextWithMembershipAuthorization(ctx, membership)
			e.Request = e.Request.WithContext(ctx)
			return e.Next()
		}
		token, ok := v2SessionTokenFromRequest(e.Request, boot.cookieName)
		if !ok {
			return e.Next()
		}
		claims, err := boot.session.Verify(token)
		if err != nil {
			// A session cookie that no longer yields a session is a session
			// that needs renewal, never a sign-in error: any 401 this request
			// earns becomes the renewal signal (AUTHENTICATION.md §6). A
			// rejected Authorization bearer keeps its ordinary 401.
			if v2SessionTokenFromCookie(e.Request) {
				e.Request = e.Request.WithContext(httpx.WithSessionRenewalReason(e.Request.Context(), httpx.SessionRenewalReasonSessionExpired))
			}
			return e.Next()
		}
		id := identityFromV2SessionClaims(claims)
		if boot.saasMode {
			// A session issued while an organization still named the tenant means
			// the person's own home, like every new sign-in.
			id.OrgID = personTenantID(id.OrgID, id.UserID)
		}
		if boot.saasMode && (operatortenant.IsReserved(id.OrgID) || isBreakglassSubject(id.UserID)) {
			if !hostedOperatorSession(claims) || !operatorSessionPath(e.Request.Method, e.Request.URL.Path) {
				return operatorDataRefusal()
			}
			// Operator authentication never reads or projects a user membership.
			boot.browserSessions.Renew(e.Response, e.Request)
			ctx := identity.NewContext(e.Request.Context(), id)
			e.Request = e.Request.WithContext(authsession.WithClaims(ctx, claims))
			return e.Next()
		}
		membership, lookupErr := enrichV2SessionIdentityFromMembership(e.Request.Context(), boot.authStore, boot.defaultTenant, boot.saasMode, claims, id)
		if errors.Is(lookupErr, errSessionProjectionStore) {
			return sessionProjectionFailure(e, id.OrgID, lookupErr)
		}
		if err := membershipLookupFault(id.OrgID, lookupErr); err != nil {
			return err
		}
		// Session claims are login-time snapshots, not per-request authority:
		// when their tenant no longer projects, the recovery ladder may rebind
		// the identity the same way a fresh login would.
		membership, err = resolveIdentityTenantProjection(e, boot, id, membership, true)
		if err != nil {
			logger.Default().Error("tenant_identity_projection_failed", "error", err, "tenant_id", id.OrgID)
			return sessionProjectionFailure(e, id.OrgID, err)
		}
		hydrateIdentityTenantFromMembership(id, membership)
		boot.browserSessions.Renew(e.Response, e.Request)
		ctx := identity.NewContext(e.Request.Context(), id)
		ctx = authsession.WithClaims(ctx, claims)
		if v2SessionTokenFromCookie(e.Request) {
			ctx = boot.browserSessions.WithSignIn(ctx, e.Request)
		}
		ctx = contextWithMembershipAuthorization(ctx, membership)
		e.Request = e.Request.WithContext(ctx)
		return e.Next()
	}
}

var errSessionProjectionStore = errors.New("session projection store unavailable")

func sessionProjectionFailure(e *httpx.Event, tenantID string, err error) error {
	if errors.Is(err, errSessionProjectionStore) {
		return sessionreauth.StoreUnavailable(e, tenantID, err)
	}
	return sessionreauth.Denial(e, tenantID, err)
}

// resolveIdentityTenantProjection is the shared middleware seam that turns a
// signed identity into a projected control-plane tenant. It hydrates the
// tenant, applies the owner fallback, projects it, and - when the initial
// projection has no eligible membership - attempts the server-side recovery
// ladder. Store faults stop recovery and preserve the session for a retry.
func resolveIdentityTenantProjection(
	e *httpx.Event,
	boot *v2Boot,
	id *identity.Identity,
	membership *controlplane.Membership,
	allowTenantRebind bool,
) (*controlplane.Membership, error) {
	hydrateIdentityTenantFromMembership(id, membership)
	applyOwnerTenantFallback(id, boot.saasMode)
	// A hosted identity bound to a shared fallback tenant is neither projected
	// nor rebound: the session ends and a fresh sign-in resolves the person's
	// own tenant (platform-5oo7ft).
	if hostedSharedTenantRefused(boot.saasMode, id.UserID, id.OrgID, boot.defaultTenant) {
		return nil, errSharedTenantRefused
	}
	projected, err := ensureIdentityTenantProjection(e.Request.Context(), boot.authStore, id, membership)
	if err == nil {
		hydrateIdentityTenantFromMembership(id, projected)
		return projected, nil
	}
	if !allowTenantRebind || errors.Is(err, errSessionProjectionStore) {
		return nil, err
	}
	failedTenant := strings.TrimSpace(id.OrgID)
	recovered, rung, recoveryErr := recoverIdentityTenantProjection(e.Request.Context(), boot, id)
	if recoveryErr != nil {
		return nil, recoveryErr
	}
	hydrateIdentityTenantFromMembership(id, recovered)
	sessionreauth.RecordRecovered(e, failedTenant, id.OrgID, rung)
	return recovered, nil
}

// recoverIdentityTenantProjection is the server-side re-projection ladder for
// a signature-valid session whose tenant projection failed (e.g. its tenant
// rows were removed by a migration or the runtime-db incident 2026-08-12).
// It never invents access: it only rebinds the identity to the canonical
// per-user owner tenant, the one a fresh login resolves.
func recoverIdentityTenantProjection(ctx context.Context, boot *v2Boot, id *identity.Identity) (*controlplane.Membership, string, error) {
	if boot == nil || id == nil || !id.IsAuthenticated() {
		return nil, "", fmt.Errorf("identity is not recoverable")
	}
	failedTenant := strings.TrimSpace(id.OrgID)
	candidate := *id
	// SaaS: owner-tenant fallback - bootstrap the user's personal tenant,
	// mirroring applyOwnerTenantFallback for tenant-less identities.
	if boot.saasMode {
		if userID := strings.TrimSpace(id.UserID); userID != "" {
			candidate.OrgID = canonicalOwnerTenantID(userID)
			if projected, err := ensureIdentityTenantProjection(ctx, boot.authStore, &candidate, nil); err == nil {
				id.OrgID = candidate.OrgID
				return projected, "owner_tenant_bootstrap", nil
			} else if errors.Is(err, errSessionProjectionStore) {
				return nil, "", err
			}
		}
	}
	return nil, "", fmt.Errorf("session tenant %q is not recoverable server-side", failedTenant)
}

// ensureIdentityTenantProjection makes the signed Edge organization a real
// Postgres tenant before any tenant-scoped runtime write occurs. Cloud login
// historically created only the shared fallback membership; copying that
// membership into the signed organization preserves its role/entitlements
// while keeping stacks, servers, leases, and services owner-isolated.
func ensureIdentityTenantProjection(ctx context.Context, store controlplane.AuthStore, id *identity.Identity, membership *controlplane.Membership) (*controlplane.Membership, error) {
	const activeStatus = "active"

	if store == nil || id == nil || !id.IsAuthenticated() {
		return membership, nil
	}
	tenantID := strings.TrimSpace(id.OrgID)
	if tenantID == "" {
		return membership, nil
	}
	if operatortenant.IsReserved(tenantID) {
		return nil, operatortenant.ErrReserved
	}
	// No path projects a test identity into a real tenant, or a real person
	// into a test tenant (D-2026-10-22-02).
	if err := testidentity.Admit(id.UserID, tenantID); err != nil {
		return nil, err
	}
	if membership == nil {
		subjectID := strings.TrimSpace(id.UserID)
		if demoguard.IsDemoUser(subjectID) && demoguard.IsDemoTenant(tenantID) {
			return bootstrapIdentityTenantProjection(ctx, store, id, tenantID, subjectID)
		}
		if isOwnerTenantID(tenantID, subjectID) {
			// Owner tenant (applyOwnerTenantFallback): materialize the user's
			// personal tenant on first contact, mirroring the demo bootstrap.
			return bootstrapIdentityTenantProjection(ctx, store, id, tenantID, subjectID)
		}
		return nil, fmt.Errorf("signed edge tenant %q has no eligible control-plane membership", tenantID)
	}
	if strings.TrimSpace(membership.TenantID) == tenantID {
		return membership, nil
	}
	if _, err := store.UpsertTenant(ctx, controlplane.Tenant{
		ID: tenantID, ExternalOrgID: tenantID, DisplayName: tenantID, Kind: "saas", Status: activeStatus,
	}); err != nil {
		return nil, fmt.Errorf("%w: upsert signed edge tenant: %w", errSessionProjectionStore, err)
	}
	projected := *membership
	projected.ID = tenantID + ":" + strings.TrimSpace(id.UserID)
	projected.TenantID = tenantID
	projected.UserID = strings.TrimSpace(id.UserID)
	projected.Status = activeStatus
	created, err := store.UpsertMembership(ctx, projected)
	if err != nil {
		return nil, fmt.Errorf("%w: project cloud membership into signed edge tenant: %w", errSessionProjectionStore, err)
	}
	return created, nil
}

// bootstrapIdentityTenantProjection materializes tenant + user + membership
// for identities whose tenant has no control-plane rows yet: the demo tenant
// and the per-user owner tenant (applyOwnerTenantFallback).
func bootstrapIdentityTenantProjection(
	ctx context.Context,
	store controlplane.AuthStore,
	id *identity.Identity,
	tenantID string,
	subjectID string,
) (*controlplane.Membership, error) {
	const activeStatus = "active"

	if _, err := store.UpsertTenant(ctx, controlplane.Tenant{
		ID: tenantID, ExternalOrgID: tenantID, DisplayName: tenantID, Kind: "saas", Status: activeStatus,
	}); err != nil {
		return nil, fmt.Errorf("%w: bootstrap tenant: %w", errSessionProjectionStore, err)
	}
	if _, err := store.UpsertUser(ctx, controlplane.User{
		ID: subjectID, PrimaryEmail: strings.TrimSpace(id.Email), Status: activeStatus,
	}); err != nil {
		return nil, fmt.Errorf("%w: bootstrap user: %w", errSessionProjectionStore, err)
	}
	membership, err := store.UpsertMembership(ctx, controlplane.Membership{
		ID:          tenantID + ":" + subjectID,
		TenantID:    tenantID,
		UserID:      subjectID,
		RoleKey:     "member",
		ProviderKey: "cloud",
		SubjectID:   subjectID,
		Status:      activeStatus,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: bootstrap membership: %w", errSessionProjectionStore, err)
	}
	return membership, nil
}

// v2SessionTokenFromCookie reports whether v2SessionTokenFromRequest took the
// token from the browser session cookie rather than an Authorization bearer.
func v2SessionTokenFromCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	parts := strings.SplitN(h, " ", 2)
	return len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == ""
}

func v2SessionTokenFromRequest(r *http.Request, cookieName string) (string, bool) {
	if r == nil {
		return "", false
	}
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		parts := strings.SplitN(h, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			if token := strings.TrimSpace(parts[1]); token != "" {
				return token, true
			}
		}
	}
	if strings.TrimSpace(cookieName) == "" {
		cookieName = v2SessionCookieNameFromEnv()
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	token := strings.TrimSpace(cookie.Value)
	return token, token != ""
}

func identityFromV2SessionClaims(claims *authsession.Claims) *identity.Identity {
	if claims == nil {
		return &identity.Identity{}
	}
	var roles []string
	for _, role := range strings.Split(claims.Role, ",") {
		if role = strings.TrimSpace(role); role != "" {
			roles = append(roles, role)
		}
	}
	return &identity.Identity{
		UserID: v2SessionOwnerID(claims),
		OrgID:  v2SessionTenantID(claims),
		Email:  strings.TrimSpace(claims.Email),
		Roles:  roles,
	}
}

// v2SessionOwnerID returns the canonical control-plane user id carried by the
// session subject. The OIDC subject is used directly as the user id (see
// v2CloudUserUpsert).
func v2SessionOwnerID(claims *authsession.Claims) string {
	if claims == nil {
		return ""
	}
	return strings.TrimSpace(claims.Subject)
}

func v2SessionTenantID(claims *authsession.Claims) string {
	if claims == nil {
		return ""
	}
	if subject := v2SessionOwnerID(claims); subject != "" && demoguard.IsDemoUser(subject) {
		if tenantID := demoguard.DemoTenantID(); tenantID != "" {
			return tenantID
		}
	}
	orgID := strings.TrimSpace(claims.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(claims.TenantID)
	}
	return orgID
}
