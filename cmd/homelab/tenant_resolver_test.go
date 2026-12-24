package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"encoding/json"
	"github.com/kombifyio/homelab/internal/gocommon/authlocal"
	authsession "github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/v2"
	"golang.org/x/crypto/bcrypt"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/sessionreauth"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func TestV2CloudTenantResolverPrefersDemoTenant(t *testing.T) {
	t.Setenv("HOMELAB_DEMO_USER_IDS", "auth0|demo-user")
	t.Setenv("HOMELAB_DEMO_TENANT_ID", "tenant-demo")

	resolver := v2CloudTenantResolver("")
	tenantID, err := resolver(context.Background(), &oidcclient.Claims{Subject: "auth0|demo-user"}, "primary", "")
	if err != nil || tenantID != "tenant-demo" {
		t.Fatalf("resolver = %q, %v; want tenant-demo", tenantID, err)
	}
}

func TestV2CloudTenantResolverPinsTestIdentityToItsTestTenant(t *testing.T) {
	t.Setenv("HOMELAB_TEST_SUBJECTS", "auth0|tester")
	resolver := v2CloudTenantResolver("")
	// A real organization claim never moves a test identity into that tenant.
	claims := &oidcclient.Claims{Subject: "auth0|tester", Raw: map[string]any{"org_id": "org_real"}}
	tenantID, err := resolver(context.Background(), claims, "primary", "")
	if err != nil || tenantID != "usr:auth0|tester" {
		t.Fatalf("resolver = %q, %v; want usr:auth0|tester", tenantID, err)
	}
}

func TestV2CloudTenantResolverKeepsThePersonsTenantUnderAnOrgClaim(t *testing.T) {
	resolver := v2CloudTenantResolver("")
	claims := &oidcclient.Claims{
		Subject: "auth0|user-1",
		Raw:     map[string]any{"org_id": "org_claimed"},
	}
	tenantID, err := resolver(context.Background(), claims, "primary", "")
	if err != nil || tenantID != "usr:auth0|user-1" {
		t.Fatalf("resolver = %q, %v; want the person's own tenant", tenantID, err)
	}
}

func TestV2CloudTenantResolverPrefersNamespacedKombifyClaim(t *testing.T) {
	// The Auth0 post-login action mints https://kombify.io/org_id from
	// app_metadata; the Cloudflare edge derives x-org-id from the same claim,
	// so the session must resolve the identical tenant (one-truth rule).
	resolver := v2CloudTenantResolver("")
	claims := &oidcclient.Claims{
		Subject: "auth0|user-1",
		Raw: map[string]any{
			"https://kombify.io/org_id": "tenant_portal",
			"org_id":                    "tenant_plain_should_lose",
		},
	}
	tenantID, err := resolver(context.Background(), claims, "primary", "")
	if err != nil || tenantID != "tenant_portal" {
		t.Fatalf("resolver = %q, %v; want tenant_portal from the namespaced claim", tenantID, err)
	}
}

func TestV2CloudTenantResolverReadsOrganizationClaimLikeTheGateway(t *testing.T) {
	// The session tenant is the value the Gateway signs as x-org-id for the
	// same token (packages/edge-auth organization-claims.ts): org, then tenant,
	// then organization family; a present namespaced claim shadows its plain
	// alias even when unusable; "org" is no Gateway claim.
	resolver := v2CloudTenantResolver("")
	for _, tc := range []struct {
		name string
		raw  map[string]any
		want string
	}{
		{"plain org beats namespaced tenant", map[string]any{"org_id": "org_plain", "https://kombify.io/tenant_id": "tenant_ns"}, "usr:auth0|user-1"},
		{"plain tenant claim", map[string]any{"tenant_id": "tenant_plain"}, "tenant_plain"},
		{"organization family last", map[string]any{"https://kombify.io/organization_id": "tenant_family"}, "tenant_family"},
		{"empty namespaced org shadows plain org", map[string]any{"https://kombify.io/org_id": " ", "org_id": "org_shadowed", "tenant_id": "tenant_next"}, "tenant_next"},
		{"null namespaced org falls to plain org", map[string]any{"https://kombify.io/org_id": nil, "org_id": "tenant_plain"}, "tenant_plain"},
		{"bare org claim is ignored", map[string]any{"org": "org_legacy"}, "usr:auth0|user-1"},
		// Gateway JS `ns ?? plain`: a present non-string namespaced claim still
		// shadows a usable plain alias, and the family yields nothing.
		{"non-string namespaced org shadows plain org", map[string]any{"https://kombify.io/org_id": 42, "org_id": "org_plain"}, "usr:auth0|user-1"},
		{"whitespace-only plain claim is no tenant", map[string]any{"org_id": " \t "}, "usr:auth0|user-1"},
	} {
		claims := &oidcclient.Claims{Subject: "auth0|user-1", Raw: tc.raw}
		if tenantID, err := resolver(context.Background(), claims, "primary", ""); err != nil || tenantID != tc.want {
			t.Fatalf("%s: resolver = %q, %v; want %q", tc.name, tenantID, err, tc.want)
		}
	}
}

func TestV2CloudTenantResolverRefusesSharedFallbackTenantClaim(t *testing.T) {
	// No organization claim may land a hosted person in the shared "default"
	// tenant or in the configured default tenant (platform-5oo7ft).
	resolver := v2CloudTenantResolver("tenant-shared")
	for _, claimed := range []string{"default", "DEFAULT", "tenant-shared"} {
		claims := &oidcclient.Claims{Subject: "auth0|user-1", Raw: map[string]any{"https://kombify.io/tenant_id": claimed}}
		if tenantID, err := resolver(context.Background(), claims, "primary", ""); err == nil || tenantID != "" {
			t.Fatalf("claim %q: resolver = %q, %v; want refusal", claimed, tenantID, err)
		}
	}
}

func TestV2CloudUserUpsertRefusesSharedFallbackTenantForHostedIdentities(t *testing.T) {
	t.Setenv("HOMELAB_TEST_SUBJECTS", `["auth0|tester"]`)
	for _, tenantID := range []string{"default", "tenant-shared"} {
		store := &stubAuthStore{}
		claims := &oidcclient.Claims{Subject: "auth0|user-1", Email: "user-1@kombify.io"}
		err := v2CloudUserUpsert(store, true, "tenant-shared", nil)(context.Background(), claims, tenantID, "primary")
		if !errors.Is(err, errSharedTenantRefused) || len(store.tenants) != 0 || len(store.memberships) != 0 {
			t.Fatalf("tenant %q: error = %v, tenants = %#v, memberships = %#v; want refusal without writes", tenantID, err, store.tenants, store.memberships)
		}
		fixture := &oidcclient.Claims{Subject: "auth0|tester", Email: "tester@kombify.io"}
		if err := v2CloudUserUpsert(store, true, "tenant-shared", nil)(context.Background(), fixture, tenantID, "primary"); err != nil {
			t.Fatalf("tenant %q: fixture upsert = %v, want allowed", tenantID, err)
		}
	}
	// Self-hosted keeps its single installation tenant.
	store := &stubAuthStore{}
	claims := &oidcclient.Claims{Subject: "auth0|user-1", Email: "user-1@kombify.io"}
	if err := v2CloudUserUpsert(store, false, "default", nil)(context.Background(), claims, "default", "primary"); err != nil {
		t.Fatalf("self-hosted upsert = %v, want allowed", err)
	}
}

func TestV2CloudTenantResolverFallsBackToOwnerTenant(t *testing.T) {
	// No organization claim: the session lands in usr:<subject>, the tenant
	// the Gateway signs for the same token, never a requested tenant.
	resolver := v2CloudTenantResolver("")
	tenantID, err := resolver(context.Background(), &oidcclient.Claims{Subject: "auth0|user-1"}, "primary", "ignored-request-tenant")
	if err != nil || tenantID != "usr:auth0|user-1" {
		t.Fatalf("resolver = %q, %v; want owner tenant usr:auth0|user-1", tenantID, err)
	}
}

func TestV2CloudTenantResolverRejectsIdentityWithoutSubject(t *testing.T) {
	resolver := v2CloudTenantResolver("")
	for _, claims := range []*oidcclient.Claims{nil, {}} {
		if tenantID, err := resolver(t.Context(), claims, "primary", ""); err == nil || tenantID != "" {
			t.Fatalf("resolver = %q, %v; want fail-closed empty tenant", tenantID, err)
		}
	}
}

func TestOwnerTenantIDUsesOnlyGatewayNamespace(t *testing.T) {
	const subject = "auth0|user-1"
	if got := canonicalOwnerTenantID(subject); got != "usr:auth0|user-1" {
		t.Fatalf("canonicalOwnerTenantID() = %q", got)
	}
	if !isOwnerTenantID("usr:auth0|user-1", subject) {
		t.Fatal("Gateway owner tenant must be accepted")
	}
	if isOwnerTenantID(subject, subject) {
		t.Fatal("naked subject is not an owner tenant")
	}
	if isOwnerTenantID("usr:auth0|other-user", subject) {
		t.Fatal("foreign personal tenant must be rejected")
	}
}

func TestV2CloudUserUpsertPersistsOnlyResolvedOrgTenant(t *testing.T) {
	store := &stubAuthStore{}
	claims := &oidcclient.Claims{
		Subject: "auth0|user-1",
		Email:   "user-1@kombify.io",
	}
	if err := v2CloudUserUpsert(store, true, "", nil)(context.Background(), claims, "org_acme", "primary"); err != nil {
		t.Fatalf("v2CloudUserUpsert() error = %v", err)
	}
	sawResolvedTenant := false
	for _, tenant := range store.tenants {
		if tenant.ID != "org_acme" || tenant.Kind != "saas" || tenant.ExternalOrgID != "org_acme" {
			t.Fatalf("unexpected tenant projection = %#v", tenant)
		}
		sawResolvedTenant = true
	}
	sawResolvedMembership := false
	for _, membership := range store.memberships {
		if membership.TenantID != "org_acme" {
			t.Fatalf("unexpected cross-tenant membership = %#v", membership)
		}
		sawResolvedMembership = true
	}
	if !sawResolvedTenant || !sawResolvedMembership {
		t.Fatal("resolved tenant and membership must both be materialized")
	}
}

func TestEnrichV2SessionIdentityKeepsThePersonsTenantInSaaS(t *testing.T) {
	now := time.Now().UTC()
	store := &stubAuthStore{memberships: []controlplane.Membership{
		{TenantID: "default", UserID: "auth0|user-1", RoleKey: "member", Status: "active", UpdatedAt: now},
		{TenantID: "org_acme", UserID: "auth0|user-1", RoleKey: "admin", Status: "active", UpdatedAt: now},
	}}
	claims := &authsession.Claims{Subject: "auth0|user-1", Email: "user-1@kombify.io"}
	id := identityFromV2SessionClaims(claims)

	membership, err := enrichV2SessionIdentityFromMembership(context.Background(), store, "default", true, claims, id)
	if err != nil {
		t.Fatalf("enrichV2SessionIdentityFromMembership() error = %v", err)
	}
	if membership != nil {
		t.Fatalf("membership = %#v, want no organization or shared membership", membership)
	}
	applyOwnerTenantFallback(id, true)
	if id.OrgID != "usr:auth0|user-1" {
		t.Fatalf("identity.OrgID = %q, want the person's own tenant", id.OrgID)
	}
}

func TestEnrichV2SessionIdentityKeepsDefaultChainInSelfHosted(t *testing.T) {
	store := &stubAuthStore{membership: &controlplane.Membership{
		TenantID: "default", UserID: "auth0|user-1", RoleKey: "member", Status: "active",
	}}
	claims := &authsession.Claims{Subject: "auth0|user-1"}
	id := identityFromV2SessionClaims(claims)

	membership, err := enrichV2SessionIdentityFromMembership(context.Background(), store, "default", false, claims, id)
	if err != nil {
		t.Fatalf("enrichV2SessionIdentityFromMembership() error = %v", err)
	}
	if membership == nil || membership.TenantID != "default" {
		t.Fatalf("membership = %#v, want default chain untouched in self-hosted mode", membership)
	}
}

type membershipLookupRecorder struct {
	stubAuthStore
	lookedUp []string
}

func (s *membershipLookupRecorder) GetMembership(ctx context.Context, tenantID, userID string) (*controlplane.Membership, error) {
	s.lookedUp = append(s.lookedUp, tenantID)
	return s.stubAuthStore.GetMembership(ctx, tenantID, userID)
}

func TestEnrichIdentityFromMembershipDoesNotCrossSignedTenantContext(t *testing.T) {
	store := &membershipLookupRecorder{}
	id := &identity.Identity{UserID: "auth0|user-1", OrgID: "usr:auth0|user-1"}
	ctx := tenantdb.NewContextWithToken(context.Background(), "opaque-signed-context")

	membership, err := enrichIdentityFromMembership(ctx, store, id, id.OrgID, "default", "default")
	if err != nil {
		t.Fatalf("enrichIdentityFromMembership() error = %v", err)
	}
	if membership != nil {
		t.Fatalf("membership = %#v, want absent signed-tenant membership", membership)
	}
	if len(store.lookedUp) != 1 || store.lookedUp[0] != id.OrgID {
		t.Fatalf("membership lookups = %#v, want only signed tenant %q", store.lookedUp, id.OrgID)
	}
}

func TestV2SessionIdentityMiddlewareResolvesOwnerTenantForOrglessSaaSEdgeIdentity(t *testing.T) {
	// An org-less gateway identity without any control-plane membership must
	// resolve its own subject as tenant — the same tenant on every surface —
	// and get its personal tenant materialized (one-truth rule).
	store := &stubAuthStore{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
	edgeIdentity := &identity.Identity{UserID: "auth0|user-1", Email: "user-1@kombify.io"}
	req = req.WithContext(identity.NewContext(req.Context(), edgeIdentity))
	event := &httpx.Event{Request: req, Response: httptest.NewRecorder()}

	boot := &v2Boot{session: mustSessionManager(t), authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true}
	if err := v2SessionIdentityMiddleware(boot)(event); err != nil {
		t.Fatalf("v2SessionIdentityMiddleware() error = %v", err)
	}
	id := identity.FromContext(event.Request.Context())
	if id == nil || id.OrgID != "usr:auth0|user-1" {
		t.Fatalf("identity = %+v, want owner tenant usr:auth0|user-1", id)
	}
	if len(store.memberships) != 1 || store.memberships[0].TenantID != "usr:auth0|user-1" {
		t.Fatalf("memberships = %#v, want bootstrapped owner-tenant membership", store.memberships)
	}
}

func TestV2SessionIdentityMiddlewareNeverBindsSharedTenantInSaaS(t *testing.T) {
	// A hosted identity with a leftover membership in a shared fallback tenant
	// ("default" or the configured default) never probes or binds it
	// (platform-5oo7ft): an org-less edge identity lands in its owner tenant.
	for _, shared := range []string{"default", "tenant-shared"} {
		store := &stubAuthStore{membership: &controlplane.Membership{
			TenantID: shared, UserID: "auth0|user-1", RoleKey: "member", Status: "active",
		}}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
		edgeIdentity := &identity.Identity{UserID: "auth0|user-1", Email: "user-1@kombify.io"}
		req = req.WithContext(identity.NewContext(req.Context(), edgeIdentity))
		event := &httpx.Event{Request: req, Response: httptest.NewRecorder()}

		boot := &v2Boot{session: mustSessionManager(t), authStore: store, defaultTenant: "tenant-shared", cookieName: "homelab_session", saasMode: true}
		if err := v2SessionIdentityMiddleware(boot)(event); err != nil {
			t.Fatalf("%s: v2SessionIdentityMiddleware() error = %v", shared, err)
		}
		id := identity.FromContext(event.Request.Context())
		if id == nil || id.OrgID != "usr:auth0|user-1" {
			t.Fatalf("%s: identity = %+v, want owner tenant usr:auth0|user-1", shared, id)
		}
		for _, m := range store.memberships {
			if m.TenantID == shared {
				t.Fatalf("%s: projected a membership into the shared tenant: %#v", shared, m)
			}
		}
	}
}

func TestV2SessionIdentityMiddlewareRefusesSharedTenantSessionInSaaS(t *testing.T) {
	// A session or an edge identity bound to a shared fallback tenant is not
	// rebound: the session ends and the person signs in again.
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	for _, shared := range []string{"default", "tenant-shared"} {
		store := &stubAuthStore{membership: &controlplane.Membership{
			TenantID: shared, UserID: "auth0|user-1", RoleKey: "member", Status: "active",
		}}
		boot := &v2Boot{session: mgr, authStore: store, defaultTenant: "tenant-shared", cookieName: "homelab_session", saasMode: true}
		event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{Subject: "auth0|user-1", TenantID: shared})
		err := v2SessionIdentityMiddleware(boot)(event)
		var apiErr *httpx.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			t.Fatalf("%s session: error = %v, want 401 renewal", shared, err)
		}
		if cookie := clearedSessionCookie(t, recorder); cookie == nil || cookie.Value != "" {
			t.Fatalf("%s session: cookie = %+v, want cleared", shared, cookie)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
		req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{UserID: "auth0|user-1", OrgID: shared}))
		edge := &httpx.Event{Request: req, Response: httptest.NewRecorder()}
		if err := v2SessionIdentityMiddleware(boot)(edge); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			t.Fatalf("%s edge: error = %v, want 401 renewal", shared, err)
		}
		if len(store.memberships) != 0 || len(store.tenants) != 0 {
			t.Fatalf("%s: refusal wrote tenants %#v memberships %#v", shared, store.tenants, store.memberships)
		}
	}
}

func TestV2SessionIdentityMiddlewareKeepsDefaultTenantSelfHosted(t *testing.T) {
	store := &stubAuthStore{membership: &controlplane.Membership{
		TenantID: "default", UserID: "auth0|user-1", RoleKey: "member", Status: "active",
	}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
	req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{UserID: "auth0|user-1", Email: "user-1@kombify.io"}))
	event := &httpx.Event{Request: req, Response: httptest.NewRecorder()}
	boot := &v2Boot{session: mustSessionManager(t), authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: false}
	if err := v2SessionIdentityMiddleware(boot)(event); err != nil {
		t.Fatalf("v2SessionIdentityMiddleware() error = %v", err)
	}
	if id := identity.FromContext(event.Request.Context()); id == nil || id.OrgID != "default" {
		t.Fatalf("identity = %+v, want installation tenant default", id)
	}
}

func mustSessionManager(t *testing.T) *authsession.Manager {
	t.Helper()
	mgr, err := authsession.NewManager(authsession.Config{
		Issuer:   "homelab",
		Audience: "homelab-runtime-e2e",
		Secret:   []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// A Cloud membership never contributes a role, even a stored platform role
// that predates the sign-in change; the local owner membership does.
func TestAppendMembershipRoleIgnoresCloudMemberships(t *testing.T) {
	for _, role := range []string{"admin", "owner", "global_admin", "member"} {
		id := &identity.Identity{UserID: "auth0|user-1"}
		appendMembershipRole(id, &controlplane.Membership{RoleKey: role, ProviderKey: "cloud"})
		appendMembershipRole(id, &controlplane.Membership{RoleKey: role, ProviderKey: "Cloud"})
		if len(id.Roles) != 0 {
			t.Fatalf("cloud membership role %q entered the identity: %v", role, id.Roles)
		}
	}
	owner := &identity.Identity{UserID: "breakglass:local-owner"}
	appendMembershipRole(owner, &controlplane.Membership{RoleKey: "admin", ProviderKey: "local"})
	if !owner.HasRole("admin") {
		t.Fatalf("local owner membership lost its admin role: %v", owner.Roles)
	}
}

func TestHostedBreakglassLoginHasNoDataOrMembershipAuthority(t *testing.T) {
	mgr := mustSessionManager(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("synthetic-operator-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	service, err := authlocal.New(authlocal.Config{
		Store:    &memoryBreakglassStore{rec: &authlocal.Record{Email: "operator@example.test", PasswordHash: string(hash), Claimed: true}},
		Sessions: mgr, DefaultTenantID: localAuthTenantID(routeDeps{v2: &v2Boot{saasMode: true, defaultTenant: "default"}}),
		ClaimLocked: true, SessionCookieName: "homelab_session",
	})
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	authlocal.NewHandlers(service, nil).LoginHandler().ServeHTTP(login,
		httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"operator@example.test","password":"synthetic-operator-password"}`)))
	if login.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", login.Code, login.Body)
	}
	var cookie *http.Cookie
	for _, c := range login.Result().Cookies() {
		if c.Name == "homelab_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("login did not issue a session cookie")
	}
	store := &membershipLookupRecorder{}
	boot := &v2Boot{session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true}
	router := httpx.NewRouter()
	router.BindFunc(v2SessionIdentityMiddleware(boot))
	v2.RegisterHTTPX(router, v2.NewServer(v2.WithSession(mgr), v2.WithSessionCookieName("homelab_session")))
	router.POST("/api/v1/auth/logout", func(e *httpx.Event) error {
		authlocal.NewHandlers(service, nil).LogoutHandler().ServeHTTP(e.Response, e.Request)
		return nil
	})
	reached := false
	for _, path := range []string{"/api/v1/stacks", "/api/v1/workers", "/api/v1/internal/tenants", "/api/v1/wallet"} {
		router.GET(path, func(e *httpx.Event) error { reached = true; return nil })
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || reached {
			t.Fatalf("%s: status = %d, reached data = %t", path, rec.Code, reached)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v2/whoami", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var who v2.WhoAmIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &who); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || who.TenantID != operatortenant.ID {
		t.Fatalf("whoami = %d, %+v", rec.Code, who)
	}
	for _, path := range []string{"/api/v1/auth/logout", "/api/v2/auth/logout", "/auth/logout"} {
		e, _ := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
			Subject: "breakglass:" + authlocal.BreakGlassRecordID, TenantID: operatortenant.ID, Provider: authlocal.DefaultProviderID,
		})
		e.Request.URL.Path = path
		if err := v2SessionIdentityMiddleware(boot)(e); err != nil {
			t.Fatalf("GET %s logout refused: %v", path, err)
		}
	}
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.AddCookie(cookie)
	logout := httptest.NewRecorder()
	router.ServeHTTP(logout, logoutReq)
	if c := clearedSessionCookie(t, logout); logout.Code != http.StatusOK || c == nil || c.MaxAge >= 0 {
		t.Fatalf("logout status = %d, cookie = %+v", logout.Code, c)
	}
	if len(store.lookedUp) != 0 || len(store.memberships) != 0 || len(store.tenants) != 0 {
		t.Fatalf("operator projected user authority: %+v", store)
	}
}

func TestHostedOperatorScopeRefusesOtherAuthorities(t *testing.T) {
	mgr := mustSessionManager(t)
	boot := &v2Boot{session: mgr, authStore: &stubAuthStore{}, defaultTenant: "default", cookieName: "homelab_session", saasMode: true}
	for _, claims := range []authsession.Claims{
		{Subject: "auth0|customer", TenantID: operatortenant.ID, Provider: "cloud"},
		{Subject: "breakglass:" + authlocal.BreakGlassRecordID, TenantID: "default", Provider: authlocal.DefaultProviderID},
		{Subject: "breakglass:" + authlocal.BreakGlassRecordID, TenantID: "usr:customer", Provider: authlocal.DefaultProviderID},
		{Subject: "breakglass:" + authlocal.BreakGlassRecordID, TenantID: operatortenant.ID, Provider: "cloud"},
		{Subject: "breakglass:" + authlocal.BreakGlassRecordID, TenantID: operatortenant.ID, OrgID: "org_customer", Provider: authlocal.DefaultProviderID},
	} {
		e, _ := sessionReprojectionTestEvent(t, mgr, claims)
		e.Request.URL.Path = "/api/v2/whoami"
		var apiErr *httpx.APIError
		if err := v2SessionIdentityMiddleware(boot)(e); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("claims %+v: error = %v", claims, err)
		}
	}
	for _, subject := range []string{"auth0|customer", "auth0|tester", "breakglass:" + authlocal.BreakGlassRecordID} {
		t.Setenv("HOMELAB_TEST_SUBJECTS", "auth0|tester")
		claims := &oidcclient.Claims{Subject: subject, Email: "user@example.test", Raw: map[string]any{"org_id": operatortenant.ID}}
		store := &stubAuthStore{}
		if err := v2CloudUserUpsert(store, true, "default", nil)(t.Context(), claims, operatortenant.ID, "cloud"); !errors.Is(err, operatortenant.ErrReserved) || len(store.memberships) != 0 {
			t.Fatalf("upsert %s = %v", subject, err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v2/whoami", nil)
	req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{UserID: "auth0|customer", OrgID: operatortenant.ID}))
	if err := v2SessionIdentityMiddleware(boot)(&httpx.Event{Request: req, Response: httptest.NewRecorder()}); err == nil {
		t.Fatal("edge identity entered operator scope")
	}
}

func TestCloudResolverRefusesOperatorTenant(t *testing.T) {
	for _, tenant := range []string{operatortenant.ID, " OPS:BREAK-GLASS "} {
		claims := &oidcclient.Claims{Subject: "auth0|customer", Raw: map[string]any{"org_id": tenant}}
		if _, err := v2CloudTenantResolver("default")(t.Context(), claims, "cloud", ""); !errors.Is(err, operatortenant.ErrReserved) {
			t.Fatalf("resolver accepted operator tenant: %v", err)
		}
	}
	if got := localAuthTenantID(routeDeps{v2: &v2Boot{defaultTenant: "installation", saasMode: false}}); got != "installation" {
		t.Fatalf("local tenant = %s", got)
	}
}
