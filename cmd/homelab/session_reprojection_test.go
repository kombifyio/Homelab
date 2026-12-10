package main

// Classification-matrix tests for the silent session-recovery seam
// (kombify-Techstack-nzy1.14): a signature-valid v2 session whose
// identity/tenant projection cannot resolve must first be re-projected
// server-side and only fail with the retryable 401
// session renewal signal (reason session_reprojection, plus a cleared session cookie) when
// unrecoverable. Genuine resource-level denials keep their 403 semantics
// (covered in internal/routes inventory tests).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/sessionreauth"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func sessionReprojectionTestEvent(t *testing.T, mgr *authsession.Manager, claims authsession.Claims) (*httpx.Event, *httptest.ResponseRecorder) {
	t.Helper()
	token, err := mgr.Issue(claims)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
	req.AddCookie(&http.Cookie{Name: "homelab_session", Value: token})
	recorder := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: recorder}, recorder
}

func clearedSessionCookie(t *testing.T, recorder *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == "homelab_session" {
			return cookie
		}
	}
	return nil
}

// Matrix row 1: a valid projection passes through untouched - no error, no
// cookie mutation, identity keeps the session tenant.
func TestSessionReprojectionMatrixValidProjectionPassesThrough(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	store := &stubAuthStore{membership: &controlplane.Membership{
		TenantID: "org_alive", UserID: "auth0|user-1", RoleKey: "member", Status: "active",
	}}
	event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
		Subject: "auth0|user-1", TenantID: "org_alive",
	})

	if err := v2SessionIdentityMiddleware(&v2Boot{session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true})(event); err != nil {
		t.Fatalf("middleware error = %v, want pass-through", err)
	}
	id := identity.FromContext(event.Request.Context())
	if id == nil || id.OrgID != "org_alive" {
		t.Fatalf("identity = %+v, want session tenant org_alive", id)
	}
	if cookie := clearedSessionCookie(t, recorder); cookie != nil {
		t.Fatalf("session cookie mutated on valid projection: %+v", cookie)
	}
}

// Matrix row 2a: recoverable via membership re-derivation - the session is
// bound to a since-removed tenant, but the user still holds an active org
// membership; the request recovers in place without any client involvement.
func TestSessionReprojectionMatrixRecoversViaMembershipRederivation(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	store := &stubAuthStore{memberships: []controlplane.Membership{{
		TenantID: "org_alive", UserID: "auth0|user-1", RoleKey: "member", Status: "active",
	}}}
	event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
		Subject: "auth0|user-1", TenantID: "org_gone",
	})

	if err := v2SessionIdentityMiddleware(&v2Boot{session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true})(event); err != nil {
		t.Fatalf("middleware error = %v, want in-place recovery", err)
	}
	id := identity.FromContext(event.Request.Context())
	if id == nil || id.OrgID != "org_alive" {
		t.Fatalf("identity = %+v, want recovered tenant org_alive", id)
	}
	if cookie := clearedSessionCookie(t, recorder); cookie != nil {
		t.Fatalf("session cookie mutated on recovered projection: %+v", cookie)
	}
}

// Matrix row 2b: recoverable via owner-tenant bootstrap - the user has no
// remaining memberships at all (the runtime-db incident shape); SaaS rebinds
// the session to the canonical personal owner tenant and materializes it.
func TestSessionReprojectionMatrixRecoversViaOwnerTenantBootstrap(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	store := &stubAuthStore{}
	event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
		Subject: "auth0|user-1", TenantID: "org_gone",
	})

	if err := v2SessionIdentityMiddleware(&v2Boot{session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true})(event); err != nil {
		t.Fatalf("middleware error = %v, want owner-tenant bootstrap recovery", err)
	}
	id := identity.FromContext(event.Request.Context())
	if id == nil || id.OrgID != "usr:auth0|user-1" {
		t.Fatalf("identity = %+v, want owner tenant usr:auth0|user-1", id)
	}
	if len(store.tenants) == 0 || store.tenants[0].ID != "usr:auth0|user-1" {
		t.Fatalf("bootstrapped tenants = %#v, want owner tenant materialized", store.tenants)
	}
	if len(store.memberships) == 0 || store.memberships[0].TenantID != "usr:auth0|user-1" {
		t.Fatalf("bootstrapped memberships = %#v, want owner membership", store.memberships)
	}
	if cookie := clearedSessionCookie(t, recorder); cookie != nil {
		t.Fatalf("session cookie mutated on recovered projection: %+v", cookie)
	}
}

// Matrix row 3: unrecoverable - no memberships and no SaaS owner fallback.
// The middleware answers 401 + error_code=session_renewal_required (reason session_reprojection) +
// retryable=true and clears the v2 session cookie so the client's central
// interceptor can silently re-enter SSO.
func TestSessionReprojectionMatrixUnrecoverableSignals401AndClearsCookie(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	store := &stubAuthStore{}
	event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
		Subject: "auth0|user-1", TenantID: "org_gone",
	})

	err := v2SessionIdentityMiddleware(&v2Boot{session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: false})(event)
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("middleware error = %v, want 401 session_renewal_required", err)
	}
	details, ok := apiErr.Details.(map[string]any)
	if apiErr.Code != httpx.SessionRenewalErrorCode || !ok ||
		details["error_code"] != string(httpx.SessionRenewalErrorCode) ||
		details["reason"] != sessionreauth.ReasonCode ||
		details["renew_url"] != httpx.SessionRenewalURL {
		t.Fatalf("denial = %#v, want session_renewal_required with reason %q and renew_url", apiErr, sessionreauth.ReasonCode)
	}
	if details["retryable"] != true {
		t.Fatalf("denial retryable = %#v, want true", details["retryable"])
	}
	if _, hasGuidance := details["user_guidance"]; !hasGuidance {
		t.Fatalf("denial details = %#v, want user_guidance per FEATURE-ENTITLEMENT-UX-STANDARD", apiErr.Details)
	}
	cookie := clearedSessionCookie(t, recorder)
	if cookie == nil || cookie.Value != "" || cookie.MaxAge != -1 {
		t.Fatalf("session cookie = %+v, want cleared homelab_session", cookie)
	}
}

// The tenant-labeled counter must observe both outcomes through the
// registered hook (the visibility half of the bead's acceptance).
func TestSessionReprojectionMatrixEmitsTenantLabeledCounter(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	type observation struct{ tenant, outcome string }
	var observed []observation
	sessionreauth.SetCounterHook(func(tenantID, outcome string) {
		observed = append(observed, observation{tenant: tenantID, outcome: outcome})
	})
	defer sessionreauth.SetCounterHook(nil)

	mgr := mustSessionManager(t)

	recoveredEvent, _ := sessionReprojectionTestEvent(t, mgr, authsession.Claims{Subject: "auth0|user-1", TenantID: "org_gone"})
	if err := v2SessionIdentityMiddleware(&v2Boot{session: mgr, authStore: &stubAuthStore{}, defaultTenant: "default", cookieName: "homelab_session", saasMode: true})(recoveredEvent); err != nil {
		t.Fatalf("recovered case error = %v", err)
	}

	deniedEvent, _ := sessionReprojectionTestEvent(t, mgr, authsession.Claims{Subject: "auth0|user-1", TenantID: "org_gone"})
	if err := v2SessionIdentityMiddleware(&v2Boot{session: mgr, authStore: &stubAuthStore{}, defaultTenant: "default", cookieName: "homelab_session", saasMode: false})(deniedEvent); err == nil {
		t.Fatal("denied case error = nil, want 401 signal")
	}

	if len(observed) != 2 ||
		observed[0] != (observation{tenant: "org_gone", outcome: "recovered"}) ||
		observed[1] != (observation{tenant: "org_gone", outcome: "reauth_required"}) {
		t.Fatalf("counter observations = %#v, want tenant-labeled recovered + reauth_required", observed)
	}
}

// contextErrAuthStore answers GetMembership with a context error. Other
// methods keep the empty-store behavior, so an owner-tenant bootstrap would
// still be visible if the middleware treated the lookup as absence.
type contextErrAuthStore struct {
	stubAuthStore
	err error
}

func (s *contextErrAuthStore) GetMembership(context.Context, string, string) (*controlplane.Membership, error) {
	return nil, s.err
}

func sessionReprojectionReason(err error) string {
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) {
		return ""
	}
	details, _ := apiErr.Details.(map[string]any)
	if apiErr.Code != httpx.SessionRenewalErrorCode {
		return ""
	}
	reason, _ := details["reason"].(string)
	return reason
}

type projectionFaultStore struct {
	stubAuthStore
	operation string
	err       error
}

func (s *projectionFaultStore) UpsertTenant(ctx context.Context, tenant controlplane.Tenant) (*controlplane.Tenant, error) {
	if s.operation == "tenant" {
		return nil, s.err
	}
	return s.stubAuthStore.UpsertTenant(ctx, tenant)
}

func (s *projectionFaultStore) UpsertUser(ctx context.Context, user controlplane.User) (*controlplane.User, error) {
	if s.operation == "user" {
		return nil, s.err
	}
	return s.stubAuthStore.UpsertUser(ctx, user)
}

func (s *projectionFaultStore) UpsertMembership(ctx context.Context, membership controlplane.Membership) (*controlplane.Membership, error) {
	if s.operation == "membership" {
		return nil, s.err
	}
	return s.stubAuthStore.UpsertMembership(ctx, membership)
}

func (s *projectionFaultStore) ListMembershipsByUser(ctx context.Context, userID string) ([]controlplane.Membership, error) {
	if s.operation == "list" {
		return nil, s.err
	}
	return s.stubAuthStore.ListMembershipsByUser(ctx, userID)
}

func TestSessionProjectionStoreFaultKeepsSession(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	for _, tc := range []struct {
		name       string
		tenant     string
		operation  string
		edge       bool
		selfHosted bool
		membership *controlplane.Membership
	}{
		{name: "owner tenant write", tenant: "usr:auth0|user-1", operation: "tenant"},
		{name: "owner user write", tenant: "usr:auth0|user-1", operation: "user"},
		{name: "owner membership write", tenant: "usr:auth0|user-1", operation: "membership"},
		{name: "recovery tenant write", tenant: "org_gone", operation: "tenant"},
		{name: "recovery user write", tenant: "org_gone", operation: "user"},
		{name: "recovery membership write", tenant: "org_gone", operation: "membership"},
		{name: "recovery membership lookup", tenant: "org_gone", operation: "list"},
		{name: "edge owner write", tenant: "usr:auth0|user-1", operation: "user", edge: true},
		// Copying a default-tenant membership into the signed tenant remains only
		// on a self-hosted installation: a hosted identity never probes the
		// shared tenant (platform-5oo7ft).
		{name: "edge tenant write", tenant: "org_alive", operation: "tenant", edge: true, selfHosted: true,
			membership: &controlplane.Membership{TenantID: "default", UserID: "auth0|user-1", Status: "active"}},
		{name: "edge membership write", tenant: "org_alive", operation: "membership", edge: true, selfHosted: true,
			membership: &controlplane.Membership{TenantID: "default", UserID: "auth0|user-1", Status: "active"}},
		{name: "session tenant write", tenant: "org_alive", operation: "tenant",
			membership: &controlplane.Membership{TenantID: "default", UserID: "auth0|user-1", Status: "active"}},
		{name: "session membership write", tenant: "org_alive", operation: "membership",
			membership: &controlplane.Membership{TenantID: "default", UserID: "auth0|user-1", Status: "active"}},
	} {
		for _, fault := range []error{context.Canceled, context.DeadlineExceeded, errors.New("database unavailable")} {
			t.Run(tc.name+"/"+fault.Error(), func(t *testing.T) {
				var observations []string
				sessionreauth.SetCounterHook(func(tenantID, outcome string) {
					wantTenant := tc.tenant
					if wantTenant == "" {
						wantTenant = "unknown"
					}
					if tenantID != wantTenant {
						t.Errorf("counter tenant = %q, want %q", tenantID, wantTenant)
					}
					observations = append(observations, outcome)
				})
				t.Cleanup(func() { sessionreauth.SetCounterHook(nil) })
				store := &projectionFaultStore{operation: tc.operation, err: fault}
				store.membership = tc.membership
				event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
					Subject: "auth0|user-1", TenantID: tc.tenant,
				})
				if tc.edge {
					event.Request = event.Request.WithContext(identity.NewContext(event.Request.Context(), &identity.Identity{
						UserID: "auth0|user-1", OrgID: tc.tenant,
					}))
				}
				err := v2SessionIdentityMiddleware(&v2Boot{
					session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: !tc.selfHosted,
				})(event)
				var apiErr *httpx.APIError
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
					t.Errorf("middleware error = %v, want 503 service fault", err)
				}
				if reason := sessionReprojectionReason(err); reason != "" {
					t.Errorf("renewal reason = %q, want none", reason)
				}
				if cookie := clearedSessionCookie(t, recorder); cookie != nil {
					t.Errorf("session cookie mutated on store fault: %+v", cookie)
				}
				if len(observations) != 1 || observations[0] != "store_unavailable" {
					t.Errorf("counter observations = %v, want one store_unavailable", observations)
				}
				id := identity.FromContext(event.Request.Context())
				if tc.edge {
					if id == nil || id.OrgID != tc.tenant {
						t.Errorf("edge identity = %+v, want original tenant %q", id, tc.tenant)
					}
				} else if id != nil {
					t.Errorf("identity = %+v, want no unconfirmed authorization", id)
				}
				if tc.operation == "list" && len(store.tenants) != 0 {
					t.Errorf("lookup fault bootstrapped another tenant: %+v", store.tenants)
				}
			})
		}
	}
}

func TestLegacySessionMembershipFaultStopsRecovery(t *testing.T) {
	store := &projectionFaultStore{operation: "list", err: context.DeadlineExceeded}
	claims := &authsession.Claims{Subject: "auth0|user-1"}
	id := identityFromV2SessionClaims(claims)
	membership, err := enrichV2SessionIdentityFromMembership(context.Background(), store, "default", true, claims, id)
	if membership != nil || !errors.Is(err, errSessionProjectionStore) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("membership = %+v, error = %v, want preserved store failure", membership, err)
	}
	if id.OrgID != "" || len(store.tenants) != 0 {
		t.Fatalf("failed lookup changed tenant: identity=%+v tenants=%+v", id, store.tenants)
	}
}

func TestSessionProjectionRetriesWithOriginalCookie(t *testing.T) {
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	store := &projectionFaultStore{operation: "membership", err: context.DeadlineExceeded}
	event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
		Subject: "auth0|user-1", TenantID: "usr:auth0|user-1",
	})
	middleware := v2SessionIdentityMiddleware(&v2Boot{
		session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true,
	})
	err := middleware(event)
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("failed write = %v, want service fault", err)
	}
	if cookie := clearedSessionCookie(t, recorder); cookie != nil {
		t.Fatalf("session cookie mutated on store fault: %+v", cookie)
	}
	store.operation = ""
	if err := middleware(event); err != nil {
		t.Fatalf("retry with original cookie = %v, want recovery without login", err)
	}
	id := identity.FromContext(event.Request.Context())
	if id == nil || id.OrgID != "usr:auth0|user-1" || id.UserID != "auth0|user-1" {
		t.Fatalf("retry identity = %+v, want original owner and tenant", id)
	}
	if cookie := clearedSessionCookie(t, recorder); cookie != nil {
		t.Fatalf("session cookie mutated on recovery: %+v", cookie)
	}
}

// A membership read that did not answer — canceled, deadline-exceeded or a
// store fault — is not proof the membership is gone. A signed-in person keeps
// the session cookie, is never told to re-project, and the request names the
// service fault (503) instead (workspace AUTHENTICATION.md §6).
func TestFailedMembershipLookupDoesNotReprojectSession(t *testing.T) {
	t.Setenv(config.EnvReleaseChannel, "stable")
	sessionreauth.Configure("homelab_session", false)
	mgr := mustSessionManager(t)
	claims := authsession.Claims{Subject: "auth0|user-1", TenantID: "org_alive"}

	for _, lookupErr := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		fmt.Errorf("set tenant guc: %w", context.Canceled),
		errors.New("controlplane: database is not reachable"),
	} {
		t.Run(lookupErr.Error(), func(t *testing.T) {
			sessionreauth.SetCounterHook(func(tenantID, outcome string) {
				t.Errorf("reprojection counter tenant=%s outcome=%s", tenantID, outcome)
			})
			t.Cleanup(func() { sessionreauth.SetCounterHook(nil) })

			store := &contextErrAuthStore{err: lookupErr}
			event, recorder := sessionReprojectionTestEvent(t, mgr, claims)
			event.Request.URL.Path = "/api/v2/auth/providers"

			err := v2SessionIdentityMiddleware(&v2Boot{
				session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true,
			})(event)
			if err == nil {
				t.Fatal("middleware returned nil, want interrupted lookup rather than a signed-in continuation")
			}
			if reason := sessionReprojectionReason(err); reason == sessionreauth.ReasonCode {
				t.Fatalf("reason_code = %q, want no %s", reason, sessionreauth.ReasonCode)
			}
			var apiErr *httpx.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable || apiErr.Code == sessionreauth.ReasonCode {
				t.Fatalf("middleware error = %#v, want a 503 service fault, not session denial", err)
			}
			if cookie := clearedSessionCookie(t, recorder); cookie != nil {
				t.Fatalf("session cookie = %+v, want it left in place", cookie)
			}
			if id := identity.FromContext(event.Request.Context()); id != nil {
				t.Fatalf("identity = %+v, want no signed-in projection after an interrupted lookup", id)
			}
			if len(store.tenants) != 0 || len(store.memberships) != 0 {
				t.Fatalf("store mutated on interrupted lookup: tenants=%#v memberships=%#v", store.tenants, store.memberships)
			}
		})
	}

	t.Run("edge identity canceled lookup keeps cookie", func(t *testing.T) {
		sessionreauth.SetCounterHook(func(tenantID, outcome string) {
			t.Errorf("reprojection counter tenant=%s outcome=%s", tenantID, outcome)
		})
		t.Cleanup(func() { sessionreauth.SetCounterHook(nil) })

		store := &contextErrAuthStore{err: context.Canceled}
		event, recorder := sessionReprojectionTestEvent(t, mgr, claims)
		event.Request.URL.Path = "/api/v2/auth/providers"
		event.Request = event.Request.WithContext(identity.NewContext(event.Request.Context(), &identity.Identity{
			UserID: "auth0|user-1", OrgID: "org_alive",
		}))

		err := v2SessionIdentityMiddleware(&v2Boot{
			session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: true,
		})(event)
		if err == nil {
			t.Fatal("middleware returned nil, want interrupted lookup rather than a signed-in continuation")
		}
		if reason := sessionReprojectionReason(err); reason == sessionreauth.ReasonCode {
			t.Fatalf("reason_code = %q, want no %s", reason, sessionreauth.ReasonCode)
		}
		var apiErr *httpx.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable || apiErr.Code == sessionreauth.ReasonCode {
			t.Fatalf("middleware error = %#v, want a 503 service fault, not session denial", err)
		}
		if cookie := clearedSessionCookie(t, recorder); cookie != nil {
			t.Fatalf("session cookie = %+v, want it left in place", cookie)
		}
		if id := identity.FromContext(event.Request.Context()); id == nil || id.OrgID != "org_alive" {
			t.Fatalf("identity = %+v, want the edge tenant left unrebound", id)
		}
		if len(store.tenants) != 0 || len(store.memberships) != 0 {
			t.Fatalf("store mutated on interrupted lookup: tenants=%#v memberships=%#v", store.tenants, store.memberships)
		}
	})

	t.Run("missing membership still denies", func(t *testing.T) {
		store := &stubAuthStore{}
		event, recorder := sessionReprojectionTestEvent(t, mgr, authsession.Claims{
			Subject: "auth0|user-1", TenantID: "org_gone",
		})
		event.Request.URL.Path = "/api/v2/auth/providers"

		err := v2SessionIdentityMiddleware(&v2Boot{
			session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: false,
		})(event)
		var apiErr *httpx.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			t.Fatalf("middleware error = %v, want 401 session_renewal_required", err)
		}
		if reason := sessionReprojectionReason(err); reason != sessionreauth.ReasonCode {
			t.Fatalf("reason_code = %q, want %s", reason, sessionreauth.ReasonCode)
		}
		cookie := clearedSessionCookie(t, recorder)
		if cookie == nil || cookie.Value != "" || cookie.MaxAge != -1 {
			t.Fatalf("session cookie = %+v, want cleared homelab_session", cookie)
		}
	})

	t.Run("inactive membership still denies", func(t *testing.T) {
		store := &stubAuthStore{membership: &controlplane.Membership{
			TenantID: "org_alive", UserID: "auth0|user-1", RoleKey: "member", Status: "inactive",
		}}
		event, recorder := sessionReprojectionTestEvent(t, mgr, claims)
		event.Request.URL.Path = "/api/v2/auth/providers"

		err := v2SessionIdentityMiddleware(&v2Boot{
			session: mgr, authStore: store, defaultTenant: "default", cookieName: "homelab_session", saasMode: false,
		})(event)
		var apiErr *httpx.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			t.Fatalf("middleware error = %v, want 401 session_renewal_required", err)
		}
		if reason := sessionReprojectionReason(err); reason != sessionreauth.ReasonCode {
			t.Fatalf("reason_code = %q, want %s", reason, sessionreauth.ReasonCode)
		}
		cookie := clearedSessionCookie(t, recorder)
		if cookie == nil || cookie.Value != "" || cookie.MaxAge != -1 {
			t.Fatalf("session cookie = %+v, want cleared homelab_session", cookie)
		}
	})
}
