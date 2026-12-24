package main

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth/edgeauthtest"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
)

func TestSignedEdgeDemoFirstLoginBootstrapsEmptyAuthProjection(t *testing.T) {
	const (
		edgeSecret = "demo-first-login-edge-secret"
		demoTenant = "tenant-demo"
		demoUser   = "auth0|demo-first-login"
		demoEmail  = "demo@kombified.com"
	)
	t.Setenv("HOMELAB_DEMO_USER_IDS", demoUser)
	t.Setenv("HOMELAB_DEMO_TENANT_ID", demoTenant)

	sessionManager, err := authsession.NewManager(authsession.Config{
		Issuer:   "homelab",
		Audience: "homelab-demo-first-login",
		Secret:   []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &stubAuthStore{}
	cfg := config.DefaultConfig()
	cfg.DeploymentMode = config.ModeSaaS
	cfg.EdgeAuthSecret = edgeSecret

	router := httpx.NewRouter()
	bindGlobalMiddleware(router, routeDeps{
		startup: &startupContext{cfg: cfg},
		v2: &v2Boot{
			session:       sessionManager,
			authStore:     store,
			defaultTenant: "default",
		},
	})
	router.GET("/api/v1/stacks", func(e *httpx.Event) error {
		id := identity.FromContext(e.Request.Context())
		// The retired legacy demo-owner adapter no longer rewrites a demo
		// subject onto the demo tenant id (#3037): the signed edge subject is
		// preserved, the configured demo tenant is the organization.
		if id == nil || id.UserID != demoUser || id.OrgID != demoTenant {
			http.Error(e.Response, "demo edge identity missing", http.StatusUnauthorized)
			return nil
		}
		return e.NoContent(http.StatusNoContent)
	})
	handler := router.BuildMux()

	request := func(nonce string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
		req.Header.Set(commonedgeauth.HeaderEdgeAuth, commonedgeauth.EdgeAuthValueJWT)
		req.Header.Set(commonedgeauth.HeaderUserID, demoUser)
		req.Header.Set(commonedgeauth.HeaderOrgID, demoTenant)
		req.Header.Set(commonedgeauth.HeaderUserEmail, demoEmail)
		req.Header.Set(commonedgeauth.HeaderUserRoles, "user")
		req.Header.Set(commonedgeauth.HeaderEntitlements, "homelab.inventory.read")
		req.Header.Set(commonedgeauth.HeaderKnowledgeTier, "standard")
		signV2EdgeRequestForConfigWiringTestWithNonce(t, req, edgeSecret, nonce)
		return req
	}

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, request("demo-first-login-1"))
	if first.Code != http.StatusNoContent {
		t.Fatalf("first signed-edge request status = %d body=%q, want %d", first.Code, first.Body.String(), http.StatusNoContent)
	}
	if got, want := store.calls, []string{"tenant", "user", "membership"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("bootstrap order = %#v, want %#v", got, want)
	}
	if len(store.tenants) != 1 {
		t.Fatalf("tenant upserts = %#v, want exactly one", store.tenants)
	}
	if tenant := store.tenants[0]; tenant.ID != demoTenant || tenant.ExternalOrgID != demoTenant || tenant.Status != "active" {
		t.Fatalf("tenant = %#v, want active configured demo tenant", tenant)
	}
	if len(store.users) != 1 {
		t.Fatalf("user upserts = %#v, want exactly one", store.users)
	}
	if user := store.users[0]; user.ID != demoUser || user.PrimaryEmail != demoEmail || user.Status != "active" {
		t.Fatalf("user = %#v, want active signed-edge subject", user)
	}
	if len(store.memberships) != 1 {
		t.Fatalf("membership upserts = %#v, want exactly one", store.memberships)
	}
	if membership := store.memberships[0]; membership.ID != demoTenant+":"+demoUser ||
		membership.TenantID != demoTenant || membership.UserID != demoUser ||
		membership.SubjectID != demoUser || membership.ProviderKey != "cloud" ||
		membership.RoleKey != "member" || membership.Status != "active" {
		t.Fatalf("membership = %#v, want owner-aligned active demo membership", membership)
	}

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, request("demo-first-login-2"))
	if second.Code != http.StatusNoContent {
		t.Fatalf("second signed-edge request status = %d body=%q, want %d", second.Code, second.Body.String(), http.StatusNoContent)
	}
	if got, want := store.calls, []string{"tenant", "user", "membership"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("idempotent bootstrap calls = %#v, want no additional upserts after membership exists", got)
	}
}

func TestGlobalMiddlewareUsesHomelabSignedEdgeConfigAndRejectsLegacy(t *testing.T) {
	const (
		secret          = "documented-homelab-edge-secret"
		flagsSecret     = "documented-homelab-flags-secret"
		flagsNextSecret = "documented-homelab-flags-next-secret"
	)
	t.Setenv("KOMBIFY_EDITION", string(config.EditionSelfHostOSS))
	t.Setenv("DEPLOYMENT_MODE", "")
	t.Setenv("HOMELAB_EDGE_AUTH_SECRET", secret)
	t.Setenv("HOMELAB_EDGE_FLAGS_SECRET", flagsSecret)
	t.Setenv("HOMELAB_EDGE_FLAGS_SECRET_NEXT", flagsNextSecret)
	t.Setenv("HOMELAB_EDGE_FLAGS_KEY_ID", "flags-primary")
	t.Setenv("HOMELAB_EDGE_FLAGS_KEY_ID_NEXT", "flags-next")
	// The product contract is HOMELAB_EDGE_AUTH_SECRET. These shared-library
	// fallbacks must stay empty so the test catches broken startup wiring.
	t.Setenv("EDGE_AUTH_SECRET", "")
	t.Setenv("EDGE_AUTH_SECRET_NEXT", "")
	t.Setenv("EDGE_FLAGS_SECRET", "")
	t.Setenv("EDGE_FLAGS_SECRET_NEXT", "")
	t.Setenv("EDGE_FLAGS_KEY_ID", "")
	t.Setenv("EDGE_FLAGS_KEY_ID_NEXT", "")

	configPath := filepath.Join(t.TempDir(), "homelab.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write isolated Homelab Runtime config: %v", err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("load documented Homelab Runtime config: %v", err)
	}
	if cfg.EdgeAuthSecret != secret {
		t.Fatalf("EdgeAuthSecret = %q, want value loaded from HOMELAB_EDGE_AUTH_SECRET", cfg.EdgeAuthSecret)
	}
	if cfg.EdgeFlagsSecret != flagsSecret || cfg.EdgeFlagsNextSecret != flagsNextSecret ||
		cfg.EdgeFlagsKeyID != "flags-primary" || cfg.EdgeFlagsNextKeyID != "flags-next" {
		t.Fatalf("decision keyring not loaded from Homelab Runtime config: %#v", cfg)
	}

	// Hosted editions intentionally require a private build-time gate, which is
	// unavailable in this public unit-test binary. Only the mode is switched;
	// the edge secret still travels through the production config loader.
	cfg.DeploymentMode = config.ModeSaaS

	router := httpx.NewRouter()
	bindGlobalMiddleware(router, routeDeps{startup: &startupContext{cfg: cfg}})
	router.GET("/api/v1/config-wiring-probe", func(e *httpx.Event) error {
		id := identity.FromContext(e.Request.Context())
		if id == nil || id.UserID != "auth0|config-wiring" || id.OrgID != "tenant-config-wiring" {
			http.Error(e.Response, "edge identity missing", http.StatusUnauthorized)
			return nil
		}
		if decisions, _ := commonedgeauth.FlagsFromContext(e.Request.Context()); hasBoundConfigDecision(decisions) {
			credits, binding, err := decisions.VerifiedCloudRuntimeCredits()
			if err != nil || credits.ManagedServers.Mode != commonedgeauth.ManagedServerCreditModeLimited ||
				credits.ManagedServers.Limit != 3 || binding.KeyID != "flags-next" {
				http.Error(e.Response, "request-bound decision missing", http.StatusUnauthorized)
				return nil
			}
			e.Response.Header().Set("X-Test-Decision", "verified")
		}
		return e.NoContent(http.StatusNoContent)
	})

	for _, tc := range []struct {
		name         string
		prepare      func(*http.Request)
		wantDecision bool
		wantDenied   bool
	}{
		{
			name:       "legacy shared secret",
			wantDenied: true,
			prepare: func(req *http.Request) {
				req.Header.Set("X-Edge-Auth-Secret", secret)
			},
		},
		{
			name: "v2 signed envelope",
			prepare: func(req *http.Request) {
				req.Header.Set(commonedgeauth.HeaderEdgeAuth, commonedgeauth.EdgeAuthValueJWT)
				req.Header.Set(commonedgeauth.HeaderEntitlements, "homelab.inventory.read")
				req.Header.Set(commonedgeauth.HeaderKnowledgeTier, "standard")
				signV2EdgeRequestForConfigWiringTest(t, req, secret)
				headers, err := commonedgeauth.SignFlagHeaders(flagsSecret, "flags-primary", map[string]bool{}, map[string]any{}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				for key, values := range headers {
					req.Header[key] = values
				}
			},
		},
		{
			name: "request-bound decision next rotation key",
			prepare: func(req *http.Request) {
				req.Header.Set(commonedgeauth.HeaderEdgeAuth, commonedgeauth.EdgeAuthValueJWT)
				req.Header.Set(commonedgeauth.HeaderEdgeService, "homelab")
				req.Header.Set(commonedgeauth.HeaderPublicPrefix, "/v1/homelab")
				req.Header.Set(commonedgeauth.HeaderRequestID, "request-config-wiring")
				req.Header.Set(commonedgeauth.HeaderEntitlements, "homelab.managed.runtime,homelab.managed.runtime.cloudkit")
				signV2EdgeRequestForConfigWiringTest(t, req, secret)
				decision, err := commonedgeauth.SignDecisionHeaders(commonedgeauth.DecisionSignInput{
					Secret: flagsNextSecret, KeyID: "flags-next",
					Method: req.Method, SignedPath: req.URL.RequestURI(),
					Audience: "homelab", PublicPrefix: "/v1/homelab",
					SubjectID: req.Header.Get(commonedgeauth.HeaderUserID), TenantID: req.Header.Get(commonedgeauth.HeaderOrgID),
					RequestID: req.Header.Get(commonedgeauth.HeaderRequestID), EdgeKeyID: req.Header.Get(commonedgeauth.HeaderEdgeKeyID),
					EdgeTimestamp: req.Header.Get(commonedgeauth.HeaderEdgeTimestamp), EdgeNonce: req.Header.Get(commonedgeauth.HeaderEdgeNonce),
					EdgeSignature: req.Header.Get(commonedgeauth.HeaderEdgeSignature),
					Flags:         map[string]bool{"homelab.managed.runtime": true},
					Budgets: map[string]any{commonedgeauth.CloudRuntimeCreditsBudgetName: map[string]any{
						"managed_servers": map[string]any{"mode": "limited", "limit": 3},
					}},
				})
				if err != nil {
					t.Fatalf("SignDecisionHeaders: %v", err)
				}
				for header, values := range decision {
					for _, value := range values {
						req.Header.Set(header, value)
					}
				}
			},
			wantDecision: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/config-wiring-probe", nil)
			req.Header.Set(commonedgeauth.HeaderUserID, "auth0|config-wiring")
			req.Header.Set(commonedgeauth.HeaderOrgID, "tenant-config-wiring")
			tc.prepare(req)

			rec := httptest.NewRecorder()
			router.BuildMux().ServeHTTP(rec, req)
			want := http.StatusNoContent
			if tc.wantDenied {
				want = http.StatusUnauthorized
			}
			if rec.Code != want {
				t.Fatalf("request status = %d body=%q, want %d", rec.Code, rec.Body.String(), want)
			}
			if got := rec.Header().Get("X-Test-Decision"); (got == "verified") != tc.wantDecision {
				t.Fatalf("decision marker=%q, wantDecision=%t", got, tc.wantDecision)
			}
		})
	}
}

func signV2EdgeRequestForConfigWiringTest(t testing.TB, req *http.Request, secret string) {
	signV2EdgeRequestForConfigWiringTestWithNonce(t, req, secret, "config-wiring-v2")
}

func signV2EdgeRequestForConfigWiringTestWithNonce(t testing.TB, req *http.Request, secret, nonce string) {
	t.Helper()
	nonce += "-" + rand.Text()
	if req.Header.Get(commonedgeauth.HeaderEdgeService) == "" {
		req.Header.Set(commonedgeauth.HeaderEdgeService, "capabilities")
	}
	edgeauthtest.Sign(t, req, edgeauthtest.Config{Version: "v2", Secret: secret, At: time.Now(), Nonce: nonce})
	headers, err := commonedgeauth.SignFlagHeaders(secret, "primary", map[string]bool{}, map[string]any{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for key, values := range headers {
		req.Header[key] = values
	}
}

// D-2026-10-22-02: through the whole global middleware chain, a signed edge
// request reaches a handler only when its subject and tenant are on the same
// side of the test boundary.
func TestSignedEdgeRequestsKeepTestIdentitiesInTestTenants(t *testing.T) {
	const (
		edgeSecret = "test-identity-boundary-edge-secret"
		tester     = "auth0|tester"
		realUser   = "auth0|real-person"
		demoTenant = "tenant-demo"
	)
	t.Setenv("HOMELAB_TEST_SUBJECTS", tester)
	t.Setenv("TEST_RIL_PRO_USER_ID", "")
	t.Setenv("HOMELAB_DEMO_USER_IDS", "auth0|demo-visitor")
	t.Setenv("HOMELAB_DEMO_TENANT_ID", demoTenant)

	sessionManager, err := authsession.NewManager(authsession.Config{
		Issuer:   "homelab",
		Audience: "homelab-test-identity-boundary",
		Secret:   []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DeploymentMode = config.ModeSaaS
	cfg.EdgeAuthSecret = edgeSecret

	store := &stubAuthStore{}
	router := httpx.NewRouter()
	bindGlobalMiddleware(router, routeDeps{
		startup: &startupContext{cfg: cfg},
		v2:      &v2Boot{session: sessionManager, authStore: store, defaultTenant: "default"},
	})
	reached := 0
	router.GET("/api/v1/stacks", func(e *httpx.Event) error {
		reached++
		return e.NoContent(http.StatusNoContent)
	})
	// The global chain ends in the owner's switch for changes by agents:
	// without a readable switch a signed change that is not the person's own
	// (this envelope signs no principal) never reaches its handler.
	router.POST("/api/v1/servers/{serverId}/host/systemd-actions", func(e *httpx.Event) error {
		reached++
		return e.NoContent(http.StatusNoContent)
	})
	handler := router.BuildMux()
	change := httptest.NewRequest(http.MethodPost, "/api/v1/servers/server-1/host/systemd-actions", nil)
	change.Header.Set(commonedgeauth.HeaderEdgeAuth, commonedgeauth.EdgeAuthValueJWT)
	change.Header.Set(commonedgeauth.HeaderUserID, realUser)
	change.Header.Set(commonedgeauth.HeaderOrgID, "usr:"+realUser)
	change.Header.Set(commonedgeauth.HeaderUserEmail, "person@example.test")
	signV2EdgeRequestForConfigWiringTestWithNonce(t, change, edgeSecret, "agent-actions")
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, change)
	if reached != 0 || refused.Code != http.StatusServiceUnavailable || !strings.Contains(refused.Body.String(), "agent_actions_state_unavailable") {
		t.Fatalf("agent change without a readable switch: %d %s", refused.Code, refused.Body.String())
	}

	for i, tc := range []struct {
		name, subject, tenant string
		want                  int
	}{
		{"test identity in its own test tenant", tester, "usr:" + tester, http.StatusNoContent},
		{"test identity in a real organization", tester, "org_real", http.StatusForbidden},
		{"real person in the test identity's tenant", realUser, "usr:" + tester, http.StatusForbidden},
		{"real person in the demo tenant", realUser, demoTenant, http.StatusForbidden},
		{"real person in their own owner tenant", realUser, "usr:" + realUser, http.StatusNoContent},
	} {
		before, writes := reached, len(store.calls)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
		req.Header.Set(commonedgeauth.HeaderEdgeAuth, commonedgeauth.EdgeAuthValueJWT)
		req.Header.Set(commonedgeauth.HeaderUserID, tc.subject)
		req.Header.Set(commonedgeauth.HeaderOrgID, tc.tenant)
		req.Header.Set(commonedgeauth.HeaderUserEmail, "person@example.test")
		req.Header.Set(commonedgeauth.HeaderUserRoles, "user")
		req.Header.Set(commonedgeauth.HeaderEntitlements, "homelab.inventory.read")
		req.Header.Set(commonedgeauth.HeaderKnowledgeTier, "standard")
		signV2EdgeRequestForConfigWiringTestWithNonce(t, req, edgeSecret, "test-identity-boundary-"+strconv.Itoa(i))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != tc.want {
			t.Fatalf("%s: status = %d body=%q, want %d", tc.name, recorder.Code, recorder.Body.String(), tc.want)
		}
		if refused := tc.want == http.StatusForbidden; refused && (reached != before || len(store.calls) != writes) {
			t.Fatalf("%s: a refused request reached the handler or wrote %v", tc.name, store.calls[writes:])
		}
		if tc.want == http.StatusForbidden && !strings.Contains(recorder.Body.String(), "test_identity_tenant_refused") {
			t.Fatalf("%s: refusal body = %q, want test_identity_tenant_refused", tc.name, recorder.Body.String())
		}
	}
}

func TestMembershipEntitlementsDoNotBecomeFeatureFlags(t *testing.T) {
	ctx := contextWithMembershipAuthorization(t.Context(), &controlplane.Membership{Metadata: map[string]any{"entitlements": []string{"self.healing.enabled"}}})
	svc, err := features.NewService(nil, features.ServiceConfig{Edition: config.EditionSaaSStandalone})
	if err != nil {
		t.Fatal(err)
	}
	enabled, err := svc.IsEnabled(ctx, "self_healing", "synthetic-owner")
	if err != nil || enabled {
		t.Fatalf("membership metadata granted feature: enabled=%v err=%v", enabled, err)
	}
	entitlements, ok := middleware.MembershipEntitlementsFromContext(ctx)
	if !ok || !entitlements.Has("self.healing.enabled") {
		t.Fatal("membership authorization was lost")
	}
}

func hasBoundConfigDecision(decisions commonedgeauth.FlagSet) bool {
	_, verified := decisions.VerifiedDecisionBinding()
	return verified
}

func TestGuardReachRejectsSharedServiceSecretAndNext(t *testing.T) {
	t.Setenv("SERVICE_AUTH_SECRET", "shared-primary-secret")
	t.Setenv("SERVICE_AUTH_SECRET_NEXT", "shared-next-secret")

	if guardReachReusesSharedServiceSecret("") {
		t.Fatal("empty secret must not report shared-secret reuse")
	}
	if !guardReachReusesSharedServiceSecret("shared-primary-secret") {
		t.Fatal("SERVICE_AUTH_SECRET reuse was not detected")
	}
	if !guardReachReusesSharedServiceSecret("shared-next-secret") {
		t.Fatal("SERVICE_AUTH_SECRET_NEXT reuse was not detected")
	}
	if guardReachReusesSharedServiceSecret("dedicated-connect-secret") {
		t.Fatal("distinct dedicated secret falsely reported as shared-secret reuse")
	}

	t.Setenv(guardReachGatewayEnv, "https://api.kombify.io")
	t.Setenv(guardReachSecretEnv, "shared-next-secret")
	if gw := bootMaintenanceOriginGateway(logger.Default()); gw != nil {
		t.Fatal("bootMaintenanceOriginGateway admitted SERVICE_AUTH_SECRET_NEXT as dedicated secret")
	}
}
