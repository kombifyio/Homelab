package routes

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/fulllocal"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// clientBootstrapSentry is the browser Sentry section of the bootstrap payload.
type clientBootstrapSentry struct {
	DSN         string `json:"dsn"`
	Environment string `json:"environment"`
	Release     string `json:"release"`
}

// clientBootstrapPostHog is the browser PostHog section of the bootstrap payload.
type clientBootstrapPostHog struct {
	Key         string `json:"key"`
	Host        string `json:"host"`
	Environment string `json:"environment"`
}

// clientBootstrapTelemetry groups the telemetry toggles of the bootstrap payload.
type clientBootstrapTelemetry struct {
	Sentry  clientBootstrapSentry  `json:"sentry"`
	PostHog clientBootstrapPostHog `json:"posthog"`
}

// clientBootstrapDataProfile is the boot data protection profile of a
// self-hosted edition, which every product shows (DATA-ARCHITECTURE.md §5.4).
// A hosted account's profile is per user and comes from the authenticated
// GET /api/v1/data-profile, never from this public, cached payload.
type clientBootstrapDataProfile struct {
	Res string `json:"res"`
	Ret string `json:"ret"`
	Loc string `json:"loc"`
}

// clientBootstrapResponse is the public runtime config served to the SPA.
type clientBootstrapResponse struct {
	Edition              string                      `json:"edition"`
	DeploymentMode       string                      `json:"deployment_mode"`
	KombifyEdition       string                      `json:"kombify_edition"`
	Version              string                      `json:"version"`
	PublicOrigin         string                      `json:"public_origin"`
	ReleaseChannel       string                      `json:"release_channel"`
	ContextDevLogolinkID string                      `json:"context_dev_logolink_id"`
	Telemetry            clientBootstrapTelemetry    `json:"telemetry"`
	DataProfile          *clientBootstrapDataProfile `json:"data_profile,omitempty"`
}

// RegisterClientBootstrapRoutes adds GET /api/v1/client/bootstrap, the
// runtime config of the static SPA (ADR-033 OQ2 web convergence).
//
// The SvelteKit frontend is built once as a static bundle and embedded into
// the Go binary, so runtime-varying public configuration can no longer be
// injected through `$env/dynamic/public` at Node startup. This endpoint is the
// replacement: it is unauthenticated, loopback- and public-safe, and returns
// only non-secret public config. Telemetry values are empty unless the
// operator or deployer sets them explicitly, which keeps selfhost-oss and
// local postures telemetry-free by default.
func RegisterClientBootstrapRoutes(r *httpx.Router, version string, edition config.Edition, mode config.DeploymentMode) {
	r.GET("/api/v1/client/bootstrap", func(e *httpx.Event) error {
		e.Response.Header().Set("Cache-Control", "public, max-age=300")
		return httpx.Success(e, http.StatusOK, clientBootstrapPayload(version, edition, mode))
	})
}

// ClientBootstrapJSON is the payload of GET /api/v1/client/bootstrap for the
// page itself: the SPA starts with it in its document and needs no request for
// it. It is the same public, account-free configuration.
func ClientBootstrapJSON(version string, edition config.Edition, mode config.DeploymentMode) []byte {
	encoded, err := json.Marshal(clientBootstrapPayload(version, edition, mode))
	if err != nil {
		return nil
	}
	return encoded
}

func clientBootstrapPayload(version string, edition config.Edition, mode config.DeploymentMode) clientBootstrapResponse {
	normalizedEdition, normalizedMode := normalizeRuntimeIdentity(edition, mode)
	profile := fulllocal.Profile()
	response := clientBootstrapResponse{
		Edition:              string(normalizedEdition),
		DeploymentMode:       string(normalizedMode),
		KombifyEdition:       firstNonEmptyEnv("PUBLIC_KOMBIFY_EDITION", "KOMBIFY_EDITION"),
		Version:              version,
		PublicOrigin:         config.PublicOriginFromEnv(),
		ReleaseChannel:       db.ReleaseChannel(),
		ContextDevLogolinkID: firstNonEmptyEnv("PUBLIC_CONTEXT_DEV_LOGOLINK_ID", "CONTEXT_DEV_LOGOLINK_ID"),
		Telemetry: clientBootstrapTelemetry{
			Sentry: clientBootstrapSentry{
				DSN:         firstNonEmptyEnv("PUBLIC_SENTRY_DSN", "SENTRY_DSN_FRONTEND"),
				Environment: firstNonEmptyEnv("PUBLIC_SENTRY_ENVIRONMENT", "SENTRY_ENVIRONMENT"),
				Release:     firstNonEmptyEnv("PUBLIC_SENTRY_RELEASE", "SENTRY_RELEASE", "HOMELAB_RELEASE", "RENDER_GIT_COMMIT", "GIT_COMMIT"),
			},
			PostHog: clientBootstrapPostHog{
				Key:         firstNonEmptyEnv("PUBLIC_POSTHOG_KEY"),
				Host:        firstNonEmptyEnv("PUBLIC_POSTHOG_HOST"),
				Environment: firstNonEmptyEnv("PUBLIC_POSTHOG_ENVIRONMENT", "PUBLIC_POSTHOG_ENV"),
			},
		},
	}
	if !normalizedMode.IsSaaS() {
		response.DataProfile = &clientBootstrapDataProfile{Res: string(profile.Res), Ret: string(profile.Ret), Loc: string(profile.Loc)}
	}
	// Boot already refuses these settings under Full Local; the browser
	// must not reach a third party even if one slipped through.
	if fulllocal.Active() {
		response.ContextDevLogolinkID = ""
		response.Telemetry = clientBootstrapTelemetry{}
	}
	return response
}

func firstNonEmptyEnv(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}
