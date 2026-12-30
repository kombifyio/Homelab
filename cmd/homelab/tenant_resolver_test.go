package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/gocommon/authlocal"
	authsession "github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/v2"
	"golang.org/x/crypto/bcrypt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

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
