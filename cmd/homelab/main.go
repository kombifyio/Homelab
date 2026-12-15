// kombifyHomelab - The Hybrid Infrastructure Unifier
// ==================================================
// This is the Postgres-backed Homelab control-plane entry point.
// The supported HTTP runtime uses the canonical PostgreSQL auth, configuration
// and session authorities without a local PocketBase database.
package main

import (
	"context"
	stdlog "log"
	"os"
	"strings"

	goCloudlogin "github.com/kombifyio/homelab/internal/gocommon/cloudlogin"

	"github.com/kombifyio/homelab/pkg/cloudlogin"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/v2/auth/providers"
)

// defaultProductVersion is the product version of an unversioned development
// build (go run, mise build, test binaries). It is never a release identity:
// the canonical product version is .kombify/VERSION, and every build that ships
// (Dockerfile, Guard release, Windows packager, public self-host publication)
// injects it with -X main.version. Nothing stamps this constant at release time.
const defaultProductVersion = "0.0.0-dev"

func hasAnyAgentMTLSConfig(certFile, keyFile, caFile string) bool {
	return certFile != "" || keyFile != "" || caFile != ""
}

func v2EnabledFromEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("HOMELAB_V2_ENABLED")))
	if v == "" {
		return true
	}
	return v == "true" || v == "1" || v == "yes"
}

func v2FirstEnv(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

func envBoolDefault(key string, fallback bool) bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if value == "" {
		return fallback
	}
	switch value {
	case "1", "true", "yes", "y", "on":
		return true
	case "0", "false", "no", "n", "off":
		return false
	default:
		return fallback
	}
}

func normalizeV2Issuer(raw string) string {
	return config.NormalizeCloudAuthIssuer(raw)
}

func inferV2ProviderKind(issuer string) providers.Kind {
	lower := strings.ToLower(issuer)
	switch {
	case strings.Contains(lower, "auth0"), lower == config.DefaultCloudAuthIssuer:
		return providers.KindAuth0
	case strings.Contains(lower, "pocketid"), strings.Contains(lower, "pocket-id"):
		return providers.KindPocketID
	default:
		return providers.KindGeneric
	}
}

func v2SessionCookieNameFromEnv() string {
	if value := strings.TrimSpace(os.Getenv("HOMELAB_V2_SESSION_COOKIE_NAME")); value != "" {
		return value
	}
	return "homelab_session"
}

func v2SessionAudienceFromEnv() string {
	if value := v2FirstEnv("HOMELAB_V2_SESSION_AUDIENCE", "HOMELAB_V2_AUTH_CLIENT_ID", "HOMELAB_AUTH_CLOUD_CLIENT_ID", "AUTH0_CLIENT_ID"); value != "" {
		return value
	}
	return "homelab-local"
}

func v2AuthProviderFromEnv() (*providers.Provider, error) {
	issuer := normalizeV2Issuer(v2FirstEnv(
		"HOMELAB_V2_AUTH_ISSUER",
		"HOMELAB_AUTH_CLOUD_ISSUER",
		"AUTH0_ISSUER",
		"AUTH0_DOMAIN",
	))
	clientID := v2FirstEnv(
		"HOMELAB_V2_AUTH_CLIENT_ID",
		"HOMELAB_AUTH_CLOUD_CLIENT_ID",
		"AUTH0_CLIENT_ID",
	)
	if issuer == "" && clientID != "" {
		issuer = config.DefaultCloudAuthIssuer
	}
	if issuer == "" || clientID == "" {
		return nil, nil
	}
	kind := providers.Kind(strings.ToLower(strings.TrimSpace(os.Getenv("HOMELAB_V2_AUTH_KIND"))))
	if kind == "" {
		kind = inferV2ProviderKind(issuer)
	}
	providerID := strings.TrimSpace(os.Getenv("HOMELAB_V2_AUTH_PROVIDER_ID"))
	if providerID == "" {
		providerID = "primary"
	}
	return providers.New(providers.Config{
		ID:           providerID,
		Kind:         kind,
		Issuer:       issuer,
		Audience:     strings.TrimSpace(os.Getenv("HOMELAB_V2_AUTH_AUDIENCE")),
		ClientID:     clientID,
		ClientSecret: v2FirstEnv("HOMELAB_V2_AUTH_CLIENT_SECRET", "HOMELAB_AUTH_CLOUD_CLIENT_SECRET", "AUTH0_CLIENT_SECRET"),
		// The interactive sign-in also asks for the person's kombify API access
		// token when this deployment names the Gateway's audience
		// (HOMELAB_V2_AUTH_API_AUDIENCE, device_enroll.go): that token is the one
		// bearer a server program forwards a device enrollment with (v2 §4).
		LoginAudience: v2AuthGatewayAudience(),
	})
}

func v2DefaultProviderID(registry *providers.Registry) string {
	if registry == nil || registry.Len() == 0 {
		return ""
	}
	if providerID := strings.TrimSpace(os.Getenv("HOMELAB_V2_AUTH_PROVIDER_ID")); providerID != "" {
		return providerID
	}
	if registry.Len() == 1 {
		ids := registry.IDs()
		if len(ids) == 1 {
			return ids[0]
		}
	}
	return ""
}

func v2AuthRegistry(ctx context.Context, database *db.DB) (*providers.Registry, string, error) {
	if database != nil {
		registry, err := providers.LoadRegistryFromDB(ctx, database)
		if err != nil {
			return nil, "", err
		}
		if registry.Len() > 0 {
			return registry, "postgres", nil
		}
	}
	provider, err := v2AuthProviderFromEnv()
	if err != nil {
		return nil, "", err
	}
	if provider == nil {
		return nil, "", nil
	}
	registry := providers.NewRegistry()
	registry.Add(provider)
	return registry, "env", nil
}

func applySelfHostedCloudLoginGate(mode config.DeploymentMode, registry *providers.Registry) (*providers.Registry, goCloudlogin.Result) {
	if registry == nil || registry.Len() == 0 || !mode.IsSelfHosted() {
		return registry, goCloudlogin.Result{Enabled: true, Reason: "not_applicable"}
	}
	result := cloudlogin.Evaluate(cloudlogin.OptionsFromEnv(mode))
	if !result.Enabled {
		return nil, result
	}
	return registry, result
}

// agentMTLSConfigOK reports whether an agent gRPC startup configuration is valid for the
// current deployment mode. Returns nil when OK; otherwise an error suitable for exit.
func agentMTLSConfigOK(cfg *config.Config, certFile, keyFile, caFile string) error {
	if cfg == nil || !cfg.IsProduction() {
		return nil // dev/local: anything goes
	}
	if hasAnyAgentMTLSConfig(certFile, keyFile, caFile) {
		return nil // production with certs: mTLS will be required by shouldRequireAgentMTLS
	}
	return nil // production without certs disables agent gRPC instead of starting it insecurely
}

func shouldStartAgentGRPC(cfg *config.Config, certFile, keyFile, caFile string) bool {
	// Production without certs: refuse to start agent gRPC
	// (the caller should already have failed via agentMTLSConfigOK before this).
	if cfg != nil && cfg.IsProduction() && !hasAnyAgentMTLSConfig(certFile, keyFile, caFile) {
		return false
	}
	return true
}

func shouldRequireAgentMTLS(cfg *config.Config, certFile, keyFile, caFile string) bool {
	return cfg != nil && cfg.IsProduction() && hasAnyAgentMTLSConfig(certFile, keyFile, caFile)
}

func main() {
	ctx := context.Background()
	if os.Getenv(parentPipeShutdownEnv) == "1" {
		var cancel context.CancelFunc
		ctx, cancel = parentPipeContext(ctx, os.Stdin)
		defer cancel()
	}
	if err := runHomelab(ctx); err != nil {
		stdlog.Fatal(err)
	}
}
