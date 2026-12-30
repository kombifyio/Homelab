package main

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/frontend"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/internal/routes/sessionreauth"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// buildRouter constructs the httpx.Router, installs the global middleware
// chain, and registers every route group. It is the PB-free replacement for the
// OnServe-bound bindRoutes/bindGlobalMiddleware path.
func buildRouter(deps routeDeps) (*httpx.Router, error) {
	inventoryPolicy, err := inventoryPolicyFromEnvironment(deps.startup.cfg.DeploymentMode)
	if err != nil {
		return nil, fmt.Errorf("initialize inventory authorization: %w", err)
	}
	router := httpx.NewRouter()
	deps.governedDecommission = &governedDecommissionBinding{}
	deps.homeRestore = composeHomeRestore(deps)
	// One discovery record serves the discovery routes and device readiness:
	// an agent's pre-enrollment SSH reaches only a device the person's own scan
	// found (platform-x21l30).
	deps.discovery = routes.NewDiscoveryHandlerForLAN(!deps.startup.cfg.DeploymentMode.IsSaaS()).WithWallet(walletSecretReferences(deps))
	if deps.agentActions, err = agentActionGate(deps.v2); err != nil {
		return nil, err
	}
	bindGlobalMiddleware(router, deps)
	deps.sharedFeatureService()
	state, err := registerVMLeaseRoutes(router, deps)
	if err != nil {
		return nil, err
	}
	deps.homeAssistantEnrollments = bootHomeAssistantEnrollments(deps.startup.cfg, deps)
	deps.homeAssistantMoves = &routes.HomeAssistantMigrationRoutes{}
	metrics := registerCoreRoutes(router, deps, state.runtimeActions.LeaseManager)
	deps.workflowEngine.SetObserver(metrics)
	actionCards := registerRILRoutes(router, deps, inventoryPolicy)
	state.managedRuntimeExpansion = registerRuntimeInventoryRoutes(router, deps, state, inventoryPolicy, actionCards)
	registerNetworkRoutes(router, deps)
	registerFeatureRoutes(router, deps, state)
	registerV2Routes(router, deps)
	registerFrontendFallback(router, deps)
	return router, nil
}

func registerFrontendFallback(router *httpx.Router, deps routeDeps) {
	handler, ok := frontend.Handler(routes.ClientBootstrapJSON(deps.version, deps.startup.cfg.Edition, deps.startup.cfg.DeploymentMode))
	if !ok {
		return
	}
	deps.log.Info("embedded_frontend_registered")
	router.SetNotFound(func(e *httpx.Event) error {
		if !frontendFallbackEligible(e.Request) {
			return httpx.NotFound(e, "Not found")
		}
		handler.ServeHTTP(e.Response, e.Request)
		return nil
	})
}

func frontendFallbackEligible(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	if p == "" {
		return true
	}
	if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/_internal/") {
		return false
	}
	switch p {
	case "/api", "/metrics", "/health", "/healthz", "/livez", "/readyz", "/openapi.json", "/install.sh", "/install.ps1":
		return false
	default:
		return true
	}
}

func bindGlobalMiddleware(router *httpx.Router, deps routeDeps) {
	cfg := deps.startup.cfg
	tenantguard.Configure(cfg.DeploymentMode.IsSaaS())
	if deps.v2 != nil {
		sessionreauth.Configure(deps.v2.cookieName, cfg.IsProduction())
	}
	router.BindFunc(func(e *httpx.Event) (err error) {
		defer func() {
			if r := recover(); r != nil {
				_ = httpx.InternalError(e, "internal server error")
				err = nil
			}
		}()
		return e.Next()
	})
	router.BindFunc(middleware.SentryMiddleware)
	router.BindFunc(middleware.OTelMiddleware)
	router.BindFunc(middleware.GzipMiddleware)
	router.BindFunc(func(e *httpx.Event) error {
		middleware.ApplyRequestSecurityHeaders(e.Response.Header(), e.Request, cfg.DeploymentMode)
		return e.Next()
	})
	router.BindFunc(middleware.RequestIDMiddleware)
	bindCORS(router, cfg)
	if deps.v2 != nil && deps.v2.browserSessions != nil {
		router.BindFunc(func(e *httpx.Event) error {
			admitted := false
			deps.v2.browserSessions.DeviceSessionMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { admitted = true })).ServeHTTP(e.Response, e.Request)
			if !admitted {
				return nil
			}
			return e.Next()
		})
	}
	if hostedRuntime(cfg) && deps.v2 != nil && deps.v2.db != nil {
		router.BindFunc(middleware.EdgeIdentityMiddlewareWithReplayGuard(cfg, deps.v2.edgeReplayGuard))
	} else {
		// Native installations and isolated routers without a database.
		router.BindFunc(middleware.EdgeIdentityMiddlewareFromConfig(cfg))
	}
	router.BindFunc(runtimeSystemRouteAdmission(deps.v2))
	router.BindFunc(secondaryTransportAdmission)
	router.BindFunc(v2SessionIdentityMiddleware(deps.v2))
	router.BindFunc(testIdentityAdmission)
	router.BindFunc(func(e *httpx.Event) error {
		if cfg.DeploymentMode.IsSaaS() {
			middleware.ApplyLocalCloudFrame(e.Response.Header(), e.Request)
		}
		return e.Next()
	})
	router.BindFunc(secondaryHTTPAdmission)
	deps.secondaryExecution.HTTPInstalled()
	bindRateLimiter(router, cfg)
	bindCSRF(router, cfg)
	router.BindFunc(deps.agentActions.Middleware)
}

func bindCSRF(router *httpx.Router, cfg *config.Config) {
	csrfCfg := middleware.DefaultCSRFConfig()
	csrfCfg.Secure = cfg.IsProduction()
	csrfCfg.IgnorePaths = append(csrfCfg.IgnorePaths,
		"/api/v1/health/live",
		"/api/v1/health/ready",
		"/api/v1/health/startup",
		"/api/v1/openapi.yaml",
		localDeviceSessionPath,
		localDeviceChallengePath,
		localDeviceProofPath,
		// The one-click Home Node pairing carries the session cookies, but a
		// cross-site page cannot forge it: it refuses a foreign Origin and needs
		// a JSON body and a DPoP header, which no cross-origin request sends
		// without a preflight this server's CORS policy refuses.
		trust.HomeNodePairingPath,
		// The desktop client's Gateway API token, for the same reasons.
		deviceGatewayTokenPath,
		"/live",
		"/ready",
		"/startup",
	)
	csrfCfg.IgnorePrefixes = append(csrfCfg.IgnorePrefixes,
		"/api/v1/agent/",
		"/api/v1/internal/",
	)
	csrf := middleware.NewCSRFMiddleware(csrfCfg)
	router.BindFunc(csrf.HTTPXMiddleware())
	router.GET("/api/v1/csrf", func(e *httpx.Event) error {
		middleware.CSRFTokenEndpoint(csrfCfg.Secure)(e.Response, e.Request)
		return nil
	})
}

func bindCORS(router *httpx.Router, cfg *config.Config) {
	corsOrigins, corsWarnings := cfg.ValidateCORSOrigins()
	for _, warning := range corsWarnings {
		fmt.Printf("⚠️  CORS: %s\n", warning)
	}
	// local is prod-hard for CORS: only explicitly configured origins, no
	// dev-default merge.
	if !cfg.IsProduction() && !cfg.IsLocal() {
		corsOrigins = mergeCORSOrigins(config.DefaultCORSOrigins(), corsOrigins)
	}
	router.BindFunc(httpx.CORS(httpx.CORSConfig{
		AllowOrigins:     corsOrigins,
		AllowMethods:     []string{"GET", "HEAD", "PUT", "PATCH", "POST", "DELETE"},
		AllowHeaders:     []string{"Accept", "Accept-Language", "Content-Type", "Authorization", "X-CSRF-Token", "X-SSH-Fingerprint", localDeviceSessionHeader, localDeviceProofHeader},
		AllowCredentials: !hasWildcardOrigin(corsOrigins),
		ExposeHeaders:    []string{"X-CSRF-Token", "X-Request-ID", "X-Correlation-ID", "X-Trace-ID", httpx.SessionRenewalHeader},
		MaxAge:           600,
	}))
}

func mergeCORSOrigins(groups ...[]string) []string {
	out := make([]string, 0)
	for _, group := range groups {
		for _, origin := range group {
			if normalized, ok := normalizeCORSOrigin(origin); ok && !containsOrigin(out, normalized) {
				out = append(out, normalized)
			}
		}
	}
	return out
}

// normalizeCORSOrigin trims and sanitizes a single CORS origin. The wildcard
// "*" is preserved verbatim; any other value is run through SanitizeOrigin.
// The bool is false when the origin is empty or fails sanitization.
func normalizeCORSOrigin(origin string) (string, bool) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return "", false
	}
	if origin == "*" {
		return origin, true
	}
	origin = config.SanitizeOrigin(origin)
	if origin == "" {
		return "", false
	}
	return origin, true
}

func containsOrigin(origins []string, candidate string) bool {
	for _, origin := range origins {
		if origin == candidate {
			return true
		}
	}
	return false
}

func hasWildcardOrigin(origins []string) bool {
	for _, origin := range origins {
		if strings.TrimSpace(origin) == "*" {
			return true
		}
	}
	return false
}

func bindRateLimiter(router *httpx.Router, cfg *config.Config) {
	// Each replica runs its own token bucket; divide the configured aggregate
	// budget so scaling out does not multiply the effective allowance.
	replicas := 1
	if cfg != nil && cfg.Server.Replicas > 1 {
		replicas = cfg.Server.Replicas
	}
	mutationRate, mutationBurst := middleware.ReplicaBudget(cfg.Server.RateLimitRPS, cfg.Server.RateLimitBurst, replicas)
	mutationLimiter := middleware.NewRateLimiter(mutationRate, mutationBurst)
	readRate := max(cfg.Server.RateLimitRPS*4, 40)
	readBurst := max(cfg.Server.RateLimitBurst*4, 80)
	readRate, readBurst = middleware.ReplicaBudget(readRate, readBurst, replicas)
	readLimiter := middleware.NewRateLimiter(readRate, readBurst)
	// A service bucket that names no principal carries every user that service
	// acts for (Cloud, the Gateway): it is sized for platform load, ten times a
	// person's budget, so one busy hour of the platform never reads as abuse.
	serviceMutationRate, serviceMutationBurst := middleware.ReplicaBudget(max(cfg.Server.RateLimitRPS*10, 100), max(cfg.Server.RateLimitBurst*10, 200), replicas)
	serviceMutationLimiter := middleware.NewRateLimiter(serviceMutationRate, serviceMutationBurst)
	serviceReadRate, serviceReadBurst := middleware.ReplicaBudget(max(cfg.Server.RateLimitRPS*40, 400), max(cfg.Server.RateLimitBurst*40, 800), replicas)
	serviceReadLimiter := middleware.NewRateLimiter(serviceReadRate, serviceReadBurst)
	// A Guard fetches one Guard release as a few dozen slices as fast as its
	// line allows, so they stay out of the general budget, which the page beside
	// it needs. The handler bounds the requests and the bytes of each signed-in
	// server. Here nobody has signed in yet: this only stops a flood, and holds
	// many servers behind one address.
	artifactRate, artifactBurst := middleware.ReplicaBudget(agentArtifactFloodRPS, agentArtifactFloodBurst, replicas)
	artifactLimiter := middleware.NewRateLimiter(artifactRate, artifactBurst)
	portalRate := cfg.Server.RateLimitRPS
	if portalRate < 2 {
		portalRate = 2
	}
	portalBurst := cfg.Server.RateLimitBurst
	if portalBurst < 8 {
		portalBurst = 8
	}
	portalRate, portalBurst = middleware.ReplicaBudget(portalRate, portalBurst, replicas)
	portalExchangeLimiter := middleware.NewRateLimiter(portalRate, portalBurst)
	router.BindFunc(func(e *httpx.Event) error {
		if portalExchangeRequest(e.Request) {
			if !portalExchangeLimiter.Allow(middleware.RequestRateLimitKey(e.Request)) {
				e.Response.Header().Set("Retry-After", "1")
				return httpx.Error(e, 429, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
			}
			return e.Next()
		}
		if rateLimitBypassEligible(e.Request) {
			return e.Next()
		}
		if agentArtifactRequest(e.Request) {
			if !artifactLimiter.Allow(middleware.RequestRateLimitKey(e.Request)) {
				e.Response.Header().Set("Retry-After", "1")
				return httpx.Error(e, 429, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
			}
			return e.Next()
		}
		key := middleware.RequestRateLimitKey(e.Request)
		shared := middleware.IsSharedServiceRateLimitKey(key)
		limiter := mutationLimiter
		if shared {
			limiter = serviceMutationLimiter
		}
		if e.Request.Method == http.MethodGet || e.Request.Method == http.MethodHead {
			// Dashboard projections intentionally fan out across owner-scoped stacks,
			// servers, services, and operations. Keep those reads rate-limited, but do
			// not let a valid page refresh consume the stricter mutation budget.
			limiter = readLimiter
			if shared {
				limiter = serviceReadLimiter
			}
		}
		if !limiter.Allow(key) {
			e.Response.Header().Set("Retry-After", "1")
			return httpx.Error(e, 429, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
		}
		return e.Next()
	})
}

func rateLimitBypassEligible(r *http.Request) bool {
	if frontendFallbackEligible(r) {
		return true
	}
	if r == nil {
		return false
	}
	// The embedded portal exchange verifies a short-lived, signed kombify Cloud
	// token in its handler. It must not share the anonymous page-bootstrap
	// bucket: a normal iframe loads enough state in parallel to exhaust that
	// bucket before its first authenticated session can be established.
	if portalExchangeRequest(r) {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/auth/mode", "/api/v1/auth/stack-identity", "/api/v1/client/bootstrap", "/api/v2/whoami", "/api/v2/auth/providers":
		return true
	default:
		return false
	}
}

const (
	agentArtifactFloodRPS   = 800
	agentArtifactFloodBurst = 6000
)

// agentArtifactRequest names the Guard's authenticated release downloads.
func agentArtifactRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost {
		return false
	}
	for _, prefix := range []string{"/api/v1/agent/binary/", "/api/v1/agent/stackkit-release/", "/api/v1/agent/release-evidence/"} {
		if strings.HasPrefix(r.URL.Path, prefix) {
			return true
		}
	}
	return false
}

func portalExchangeRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/portal-verify"
}
