package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	commonauthflow "github.com/kombifyio/homelab/internal/gocommon/authflow"

	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/failureknowledge"
	"github.com/kombifyio/homelab/pkg/fulllocal"
	"github.com/kombifyio/homelab/pkg/logger"
	v2 "github.com/kombifyio/homelab/pkg/v2"
	"github.com/kombifyio/homelab/pkg/v2/auth/providers"
	"github.com/kombifyio/homelab/pkg/v2/auth/session"
)

func bootCanonicalV2(ctx context.Context, cfg *config.Config, log *logger.Logger) *v2Boot {
	boot := &v2Boot{}
	if !v2EnabledFromEnv() {
		return boot
	}
	boot.defaultTenant = v2DefaultTenantIDFromEnv()
	boot.saasMode = cfg.DeploymentMode.IsSaaS()
	if endpoint, _, err := fulllocal.OTLPTraceEndpoint(os.Getenv, fulllocal.Active()); err == nil && endpoint != "" &&
		boot.saasMode && cfg.Edition.IsSaaS() && !fulllocal.Active() {
		origin := strings.TrimSpace(os.Getenv("HOMELAB_FAILURE_TELEMETRY_CLOUD_ORIGIN"))
		if origin == "" && cfg.Edition != config.EditionPreview && !config.SecondaryChannel() {
			origin = "https://kombify.io"
		}
		telemetry, terr := failureknowledge.NewTelemetry(origin)
		if terr != nil {
			log.Warn("failure_telemetry_disabled", "reason", failureTelemetryDisabledReason(terr))
		} else {
			boot.failureTelemetry = telemetry
		}
	}

	options := []v2.Option{}
	boot.db, boot.dbRefusal = openV2DB(ctx, cfg, log)
	if boot.db != nil {
		options = append(options, v2.WithDB(boot.db))
		boot.authStore = controlplane.NewPostgresStore(boot.db.DB)
	}

	boot.cookieName = v2SessionCookieNameFromEnv()
	options = append(options, v2.WithSessionCookieName(boot.cookieName))
	configureV2Auth(ctx, cfg, log, boot, &options)
	boot.server = v2.NewServer(options...)
	return boot
}

// failureTelemetryDisabledReason is a fixed code. The underlying error is
// never logged: a parse failure must not echo key material.
func failureTelemetryDisabledReason(err error) string {
	var disabled *failureknowledge.Disabled
	if errors.As(err, &disabled) {
		switch disabled.Reason {
		case failureknowledge.ReasonMissingEd25519SigningKey,
			failureknowledge.ReasonInvalidEd25519SigningKey,
			failureknowledge.ReasonInvalidOrigin:
			return disabled.Reason
		}
	}
	return "disabled"
}

func openV2DB(ctx context.Context, cfg *config.Config, log *logger.Logger) (*db.DB, error) {
	if !hostedRuntime(cfg) {
		if err := checkNativeServingCustody(); err != nil {
			log.Error("v2_db_runtime_role_refused", "error", err)
			return nil, err
		}
	}
	dbCfg, err := db.ConfigFromEnv()
	if err != nil {
		log.Error("v2_db_config_invalid", "error", err)
		return nil, err
	}
	if dbCfg.Backend != db.StoreBackendPostgres {
		return nil, nil
	}
	// Hosted runtimes never run DDL and serve only through a bounded
	// application login (D-2026-10-22-02), in production and in the
	// non-production instance alike (D-2026-10-22-04).
	posture := db.RuntimeRoleLocalOwner
	if err := db.VerifyHostedRuntimeMigrationMode(); err != nil {
		log.Error("v2_db_runtime_role_refused", "error", err)
		return nil, err
	}
	if hostedRuntime(cfg) {
		posture = db.RuntimeRoleHosted
		dbCfg = db.ApplyHostedApplicationPoolLimits(dbCfg)
	}
	opened, err := db.Open(dbCfg)
	if err != nil {
		log.Error("v2_db_open_failed", "error", err)
		return nil, err
	}
	if err := db.VerifyRuntimeRolePosture(ctx, opened.DB, posture); err != nil {
		log.Error("v2_db_runtime_role_refused", "error", err)
		_ = opened.Close()
		return nil, err
	}
	if err := opened.Migrate(ctx); err != nil {
		log.Error("v2_db_migrate_failed", "error", err)
		_ = opened.Close()
		return nil, err
	}
	log.Info("v2_db_ready", "backend", string(opened.Backend()))
	return opened, nil
}

// hostedRuntime is every hosted Homelab: the SaaS deployment, its Preview
// and Early Access release channels and any non-production deployment on
// kombify-stg-pg.
func hostedRuntime(cfg *config.Config) bool {
	return config.SecondaryChannel() || (cfg != nil && cfg.DeploymentMode.IsSaaS())
}

func ensureDefaultControlPlaneTenant(ctx context.Context, cfg *config.Config, boot *v2Boot) error {
	const (
		selfHostedTenantKind = "self_hosted"
		saasTenantKind       = "saas"
		activeStatus         = "active"
	)
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return fmt.Errorf("control-plane database is required")
	}
	tenantID := strings.TrimSpace(boot.defaultTenant)
	if tenantID == "" {
		tenantID = v2DefaultTenantIDFromEnv()
		boot.defaultTenant = tenantID
	}
	tenantKind := selfHostedTenantKind
	if cfg != nil && cfg.DeploymentMode.IsSaaS() {
		tenantKind = saasTenantKind
	}
	if !config.RunsSharedWork() {
		if cfg != nil && cfg.DeploymentMode.IsSaaS() {
			// Hosted secondary HTTP resolves each verified identity's tenant
			// at login/request time. An unrelated global default row is not
			// an admission prerequisite, and this boot creates none.
			return nil
		}
		_, err := controlplane.NewPostgresStore(boot.db.DB).GetTenant(ctx, tenantID)
		return err
	}
	_, err := controlplane.NewPostgresStore(boot.db.DB).EnsureTenant(ctx, controlplane.Tenant{
		ID: tenantID, DisplayName: tenantID, Kind: tenantKind, Status: activeStatus,
	})
	return err
}

func configureV2Auth(ctx context.Context, cfg *config.Config, log *logger.Logger, boot *v2Boot, options *[]v2.Option) {
	secret := strings.TrimSpace(os.Getenv("HOMELAB_V2_SESSION_SECRET"))
	if secret == "" {
		return
	}
	sessionCfg := sessionpolicy.BrowserSessionConfig(
		v2SessionAudienceFromEnv(),
		[]byte(secret),
	)
	mgr, err := session.NewManager(sessionCfg)
	if err != nil {
		log.Error("v2_session_manager_invalid", "error", err)
		return
	}

	boot.session = mgr
	*options = append(*options, v2.WithSession(mgr))
	browserSessions, err := sessionpolicy.NewBrowser(sessionCfg, mgr, boot.cookieName, cfg.IsProduction())
	if err != nil {
		log.Error("v2_browser_session_policy_invalid", "error", err)
		return
	}
	if boot.saasMode {
		browserSessions.SetHomeTenant(personTenantID)
	}
	boot.browserSessions = browserSessions

	registry, source, err := v2AuthRegistry(ctx, boot.db)
	if err != nil {
		log.Error("v2_auth_provider_invalid", "error", err)
		return
	}
	registry, enabled := gatedV2Registry(cfg, log, registry)
	if !enabled || registry == nil || registry.Len() == 0 {
		return
	}

	boot.registry = registry
	defaultProviderID := v2DefaultProviderID(registry)
	sharedRegistry, err := registry.ToOIDCClientRegistry()
	if err != nil {
		log.Error("v2_auth_provider_registry_invalid", "error", err)
		return
	}
	var authStore controlplane.AuthStore
	if boot.db != nil && boot.db.DB != nil {
		authStore = controlplane.NewPostgresStore(boot.db.DB)
	}
	boot.authStore = authStore
	// SaaS logins resolve the tenant the Gateway signs for the same identity,
	// so standalone sessions land on the same tenant as Gateway requests
	// (one-truth rule). Self-hosted keeps the requested/default tenant flow.
	var tenantResolver commonauthflow.TenantResolver
	if boot.saasMode {
		tenantResolver = v2CloudTenantResolver(boot.defaultTenant)
	}
	userUpsert := v2CloudUserUpsert(authStore, boot.saasMode, boot.defaultTenant, newAdministrationEntitlements())
	// The store of the sign-in's own Gateway API tokens (device_enroll.go): nil
	// unless this deployment asks for that audience (HOMELAB_V2_AUTH_API_AUDIENCE).
	gatewayIssuer := ""
	if provider, providerErr := sharedRegistry.Get(defaultProviderID); providerErr == nil {
		gatewayIssuer = strings.TrimSpace(provider.Issuer())
	}
	gatewayTokens := newInteractiveGatewayTokens(gatewayIssuer, &http.Client{Timeout: deviceExchangeTimeout})
	authFlow, err := commonauthflow.NewService(commonauthflow.Config{
		PublicBaseURL:       config.PublicOriginFromEnv(),
		Providers:           sharedRegistry,
		Sessions:            mgr,
		StateSecret:         []byte(secret),
		DefaultProviderID:   defaultProviderID,
		DefaultTenantID:     boot.defaultTenant,
		DefaultReturnTo:     "/dashboard",
		LoginErrorPath:      "/login",
		CallbackPath:        config.CanonicalAuthCallbackPath,
		SessionCookieName:   boot.cookieName,
		SessionCookieSecure: cfg.IsProduction(),
		TenantResolver:      tenantResolver,
		UserUpsert:          userUpsert,
		// The sign-in's own Gateway API token, kept only while it carries the fresh
		// interactive authentication a device enrollment needs (device_enroll.go,
		// v2 §4). Nil unless this deployment asks for that audience.
		Exchanger: newRotatingOIDCCodeExchanger(nil, v2FirstEnv(homelabAuthCloudClientSecretNext)).
			withGatewayTokens(gatewayTokens),
	})
	if err != nil {
		log.Error("v2_auth_flow_invalid", "error", err)
		return
	}
	nativeLogin, nativeAttempts := newNativeLoginHandlers(boot, config.PublicOriginFromEnv(), gatewayTokens)
	var deviceSignInHandler, deviceGatewayTokenHandler, deviceEnrollHandler, homeNodePairingHandler http.Handler
	if provider, providerErr := sharedRegistry.Get(defaultProviderID); providerErr == nil {
		deviceSignInHandler = newDeviceSignInHandler(boot, provider, tenantResolver, userUpsert,
			config.PublicOriginFromEnv(), cfg.IsProduction())
		deviceGatewayTokenHandler = newDeviceGatewayTokenHandler(boot, provider, config.PublicOriginFromEnv())
		deviceEnrollHandler = newDeviceEnrollHandler(boot, provider, config.PublicOriginFromEnv(), gatewayTokens)
		homeNodePairingHandler = newHomeNodePairingHandler(boot, provider, config.PublicOriginFromEnv())
	}
	var refuseSilent func(*http.Request, string) (string, bool)
	if nativeAttempts != nil {
		refuseSilent = nativeAttempts.refuse
	}
	*options = append(*options, v2.WithAuthHandlers(v2.AuthHandlers{
		Providers: authFlow.ProvidersHandler(),
		Login: v2AuthBindLoginState(
			v2AuthForwardLoginPrompt(
				v2AuthPublicOriginHandler(authFlow.LoginHandler(), config.PublicOriginFromEnv()),
				config.CanonicalAuthCallbackPath, cfg.IsProduction(),
			),
			config.CanonicalAuthCallbackPath, cfg.IsProduction(),
		),
		Callback: v2AuthSilentRefusal(
			gatewayTokens.captureLogin(boot.browserSessions.WrapLogin(v2AuthRequireLoginStateBinding(
				v2AuthPublicOriginHandler(authFlow.CallbackHandler(), config.PublicOriginFromEnv()),
				config.CanonicalAuthCallbackPath, "/login", cfg.IsProduction(),
			)), boot.browserSessions, boot.cookieName),
			config.CanonicalAuthCallbackPath, cfg.IsProduction(), refuseSilent,
		),
		Logout:             boot.browserSessions.WrapLogin(authFlow.LogoutHandler()),
		NativeStart:        nativeLogin.NativeStart,
		NativeHandoff:      nativeLogin.NativeHandoff,
		NativeRedeem:       nativeLogin.NativeRedeem,
		DeviceSignIn:       deviceSignInHandler,
		DeviceGatewayToken: deviceGatewayTokenHandler,
		DeviceEnroll:       deviceEnrollHandler,
		HomeNodePairing:    homeNodePairingHandler,
	}))
	log.Info("v2_auth_enabled", "providers", registry.Len(), "source", source, "default_provider", defaultProviderID, "default_tenant", boot.defaultTenant)
}

func v2AuthPublicOriginHandler(next http.Handler, publicOrigin string) http.Handler {
	if next == nil {
		return nil
	}
	origin := config.SanitizeOrigin(v2AuthPublicOrigin(publicOrigin))
	if origin == "" {
		return next
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isRenderPreviewAuthHost(r) {
			next.ServeHTTP(w, r)
			return
		}
		req := r.Clone(r.Context())
		req.Host = parsed.Host
		req.URL.Scheme = parsed.Scheme
		req.URL.Host = parsed.Host
		req.Header = r.Header.Clone()
		req.Header.Set("X-Forwarded-Proto", parsed.Scheme)
		req.Header.Set("X-Forwarded-Host", parsed.Host)
		next.ServeHTTP(w, req)
	})
}

func v2AuthPublicOrigin(publicOrigin string) string {
	if origin := renderPreviewPublicOriginFromEnv(); origin != "" {
		return origin
	}
	return publicOrigin
}

func renderPreviewPublicOriginFromEnv() string {
	edition := strings.ToLower(strings.TrimSpace(v2FirstEnv("KOMBIFY_EDITION", "PUBLIC_KOMBIFY_EDITION")))
	if edition != string(config.EditionPreview) {
		return ""
	}
	for _, key := range []string{
		"RENDER_EXTERNAL_URL",
		"RENDER_PREVIEW_ORIGIN",
		"RENDER_PREVIEW_URL",
		"HOMELAB_RENDER_PREVIEW_ORIGIN",
		"HOMELAB_RENDER_PREVIEW_URL",
	} {
		origin := config.SanitizeOrigin(os.Getenv(key))
		if isRenderPreviewOrigin(origin) {
			return origin
		}
	}
	return ""
}

func isRenderPreviewAuthHost(r *http.Request) bool {
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	return isRenderPreviewHost(host)
}

func isRenderPreviewOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return isRenderPreviewHost(parsed.Host)
}

func isRenderPreviewHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(host, ":"); i > -1 {
		host = host[:i]
	}
	return strings.Contains(host, "-pr-") && strings.HasSuffix(host, ".onrender.com")
}

func v2DefaultTenantIDFromEnv() string {
	defaultTenantID := v2FirstEnv("HOMELAB_V2_DEFAULT_TENANT_ID", "HOMELAB_AUTH_CLOUD_PROJECT_ID")
	if defaultTenantID == "" {
		return "default"
	}
	return defaultTenantID
}

func gatedV2Registry(cfg *config.Config, log *logger.Logger, registry *providers.Registry) (*providers.Registry, bool) {
	registry, gateResult := applySelfHostedCloudLoginGate(cfg.DeploymentMode, registry)
	if !gateResult.Enabled {
		log.Info("v2_auth_cloud_login_disabled", "reason", gateResult.Reason)
		return nil, false
	}
	return registry, true
}
