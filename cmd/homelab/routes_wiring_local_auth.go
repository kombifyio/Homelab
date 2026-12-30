package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	commonauthlocal "github.com/kombifyio/homelab/internal/gocommon/authlocal"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/breakglass"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	v2 "github.com/kombifyio/homelab/pkg/v2"
	"github.com/kombifyio/homelab/pkg/v2/auth/providers"
	"net/http"
	"os"
	"strings"
)

func mergeLocalAuthHandlers(deps routeDeps) {
	if !config.RunsSharedWork() {
		// Local auth's bootstrap writes break-glass state, which is shared.
		deps.v2.server.MergeAuthHandlers(v2.AuthHandlers{Methods: secondaryAuthMethodsHandler(deps.v2.registry)})
		return
	}
	localSvc, err := newLocalAuthService(deps)
	if err != nil {
		deps.log.Error("v2_local_auth_invalid", "error", err)
		return
	}
	if !deps.v2.saasMode {
		if _, err := localSvc.Bootstrap(context.Background()); err != nil {
			deps.log.Error("v2_local_auth_bootstrap_failed", "error", err)
			return
		}
	}
	handlers := localAuthHandlers(localSvc, deps.v2.registry, deps.log)
	deps.v2.server.MergeAuthHandlers(v2.AuthHandlers{
		Methods:         handlers.MethodsHandler(),
		LocalLogin:      deps.v2.browserSessions.WrapLogin(localOwnerLoginHandler(deps, handlers.LoginHandler())),
		LocalLogout:     deps.v2.browserSessions.WrapLogin(handlers.LogoutHandler()),
		BreakGlassClaim: deps.v2.browserSessions.WrapLogin(handlers.ClaimHandler()),
		BreakGlassReveal: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Use the host-local homelab owner bootstrap command", http.StatusForbidden)
		}),
	})
	deps.log.Info("v2_local_auth_enabled", "breakglass_locked", os.Getenv("HOMELAB_BREAKGLASS_LOCKED") == "true")
}

func newLocalAuthService(deps routeDeps) (*commonauthlocal.Service, error) {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		return nil, fmt.Errorf("local auth requires DATABASE_URL")
	}
	tenantID := localAuthTenantID(deps)
	return commonauthlocal.New(commonauthlocal.Config{
		Store:               breakglassAuthStore(deps),
		Sessions:            deps.v2.session,
		DefaultTenantID:     tenantID,
		BootstrapEmail:      "breakglass@homelab.local",
		SessionCookieName:   deps.v2.cookieName,
		SessionCookieSecure: deps.startup.cfg.IsProduction(),
		ClaimLocked:         deps.v2.saasMode || strings.EqualFold(strings.TrimSpace(os.Getenv("HOMELAB_BREAKGLASS_LOCKED")), "true"),
	})
}

func localSetupProvisioner(deps routeDeps) routes.LocalSetupProvisioner {
	if deps.v2 == nil || deps.v2.session == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		return nil
	}
	localSvc, err := newLocalAuthService(deps)
	if err != nil {
		return nil
	}
	return localSetupProvisionerWithService(localSvc)
}

func localSetupProvisionerWithService(localSvc *commonauthlocal.Service) routes.LocalSetupProvisioner {
	return func(ctx context.Context, req routes.LocalOwnerSetup) error {
		status, err := localSvc.CurrentStatus(ctx)
		if err != nil {
			return err
		}
		if status.Claimed {
			_, err := localSvc.Authenticate(ctx, req.Email, req.Password)
			return err
		}
		return localSvc.Claim(ctx, commonauthlocal.ClaimRequest{
			CurrentPassword: req.CurrentPassword,
			NewEmail:        req.Email,
			NewPassword:     req.Password,
		})
	}
}

func breakglassAuthStore(deps routeDeps) commonauthlocal.Store {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		panic("breakglassAuthStore: DATABASE_URL required — PocketBase fallback removed (PB retirement)")
	}
	tenantID := localAuthTenantID(deps)
	return breakglass.NewPostgres(controlplane.NewPostgresStore(deps.v2.db.DB), tenantID)
}

func optionalLocalOwnerStore(deps routeDeps) commonauthlocal.Store {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		return nil
	}
	return breakglassAuthStore(deps)
}

// localOwnerLoginHandler delegates local owner login entirely to the
// commonauthlocal break-glass handler. The legacy PocketBase users-collection
// authentication path was removed during the PB retirement — local auth is now
// a single authority (go-common/authlocal), so no PB record lookup happens here.
func localOwnerLoginHandler(_ routeDeps, breakglass http.Handler) http.Handler {
	return breakglass
}

func localAuthHandlers(localSvc *commonauthlocal.Service, registry *providers.Registry, log *logger.Logger) *commonauthlocal.Handlers {
	if registry == nil {
		return commonauthlocal.NewHandlers(localSvc, nil, commonauthlocal.WithLoginRedirectPath("/api/v2/auth/login?provider="))
	}
	sharedRegistry, err := registry.ToOIDCClientRegistry()
	if err != nil {
		log.Error("v2_local_auth_provider_registry_invalid", "error", err)
		return commonauthlocal.NewHandlers(localSvc, nil, commonauthlocal.WithLoginRedirectPath("/api/v2/auth/login?provider="))
	}
	return commonauthlocal.NewHandlers(localSvc, sharedRegistry, commonauthlocal.WithLoginRedirectPath("/api/v2/auth/login?provider="))
}

func localDeviceSessionAvailable(deps routeDeps, expectedToken string) bool {
	return deps.v2 != nil && deps.v2.session != nil && deps.startup != nil &&
		deps.startup.cfg != nil && deps.startup.cfg.IsLocal() &&
		deps.startup.cfg.DeploymentMode.IsSelfHosted() && expectedToken != ""
}

func issueLocalDeviceSession(e *httpx.Event, deps routeDeps, store commonauthlocal.Store, expectedToken string, proof *localDeviceChallenge) error {
	localStore := store
	if localStore == nil && deps.v2.db != nil && deps.v2.db.DB != nil {
		localStore = breakglassAuthStore(deps)
	}
	deviceID := sha256.Sum256([]byte(expectedToken))
	claims := authsession.Claims{
		Subject:  fmt.Sprintf("device:%x", deviceID),
		TenantID: localDeviceSessionTenant(deps),
		Email:    localDeviceEmail,
		Provider: localDeviceProvider,
		Role:     "admin",
	}
	if localStore != nil {
		rec, err := localStore.Get(e.Request.Context())
		if err != nil {
			return httpx.InternalError(e, "Local owner lookup failed")
		}
		if rec != nil && rec.Claimed {
			if strings.TrimSpace(rec.Email) == "" {
				return httpx.InternalError(e, "Local owner lookup failed")
			}
			claims.Subject = "breakglass:" + commonauthlocal.BreakGlassRecordID
			claims.Email = strings.TrimSpace(rec.Email)
			claims.Provider = commonauthlocal.DefaultProviderID
		}
	}
	if claims.Provider == localDeviceProvider && deps.v2.authStore != nil {
		if err := projectLocalDeviceOperator(e.Request.Context(), deps.v2.authStore, claims); err != nil {
			return httpx.InternalError(e, "Local device operator could not be projected")
		}
	}
	token, err := deps.v2.session.Issue(claims)
	if err != nil {
		return httpx.InternalError(e, "Local device session could not be issued")
	}
	authsession.SetSessionCookie(e.Response, localDeviceSessionCookieName(deps), token, false)
	deps.v2.browserSessions.StampLogin(e.Response.Header())
	if proof != nil {
		cookies := e.Response.Header().Values("Set-Cookie")
		if len(cookies) != 2 {
			e.Response.Header().Del("Set-Cookie")
			return httpx.InternalError(e, "Local device session could not be issued")
		}
		e.Response.Header().Set(localDeviceProofHeader, localDeviceMAC(expectedToken,
			localDeviceProofMessage("response", proof.origin, proof.clientNonce, proof.serverNonce,
				"200", localDeviceCanonicalCookies(cookies))))
	}
	return httpx.Success(e, http.StatusOK, map[string]any{
		"ok":       true,
		"email":    claims.Email,
		"provider": claims.Provider,
		"source":   "windows-device",
	})
}

// The account-free device uses the same persisted membership authority as
// every authenticated request. Claimed owners retain their own projection.
func projectLocalDeviceOperator(ctx context.Context, store controlplane.AuthStore, claims authsession.Claims) error {
	if _, err := store.UpsertUser(ctx, controlplane.User{
		ID: claims.Subject, PrimaryEmail: claims.Email, DisplayName: "This device", Status: "active",
	}); err != nil {
		return err
	}
	_, err := store.UpsertMembership(ctx, controlplane.Membership{
		ID: claims.TenantID + ":" + claims.Subject, TenantID: claims.TenantID, UserID: claims.Subject,
		RoleKey: "admin", ProviderKey: "local", SubjectID: claims.Subject, Status: "active",
	})
	return err
}

func localDeviceSessionTenant(deps routeDeps) string {
	if deps.v2 != nil && strings.TrimSpace(deps.v2.defaultTenant) != "" {
		return strings.TrimSpace(deps.v2.defaultTenant)
	}
	return "default"
}

func localDeviceSessionCookieName(deps routeDeps) string {
	if deps.v2 != nil && strings.TrimSpace(deps.v2.cookieName) != "" {
		return strings.TrimSpace(deps.v2.cookieName)
	}
	return authsession.DefaultSessionCookieName
}
