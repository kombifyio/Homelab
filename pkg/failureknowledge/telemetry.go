package failureknowledge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/dataprofile"
	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// ReasonInvalidOrigin is an origin that is not an https URL with a host
	// and no userinfo, query, fragment or extra path.
	ReasonInvalidOrigin = "invalid_origin"
	// ReasonMissingEd25519SigningKey is an absent SERVICE_AUTH_ED25519_PRIVATE_KEY.
	ReasonMissingEd25519SigningKey = "missing_ed25519_signing_key"
	// ReasonInvalidEd25519SigningKey is a malformed Ed25519 environment.
	// The parse error itself is not returned: it must not carry key material.
	ReasonInvalidEd25519SigningKey = "invalid_ed25519_signing_key"
)

// Disabled is why NewTelemetry built no client. Reason is one of the fixed
// codes above and Error never includes configuration values.
type Disabled struct {
	Reason string
}

func (e *Disabled) Error() string {
	if e == nil || e.Reason == "" {
		return "failure telemetry disabled"
	}
	return "failure telemetry disabled: " + e.Reason
}

type Telemetry struct {
	profileURL string
	client     *servicecall.Client
}

// NewTelemetry builds the Cloud data-profile client for failure telemetry.
// The client signs only with this process's Ed25519 key. An unusable origin,
// a missing signing key or a malformed Ed25519 environment returns Disabled
// and no client.
func NewTelemetry(origin string) (*Telemetry, error) {
	endpoint, err := url.Parse(origin)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, &Disabled{Reason: ReasonInvalidOrigin}
	}
	client, err := serviceauth.NewOwnKeyClient(servicecall.Config{
		ServiceName: "homelab", Target: "cloud", Scope: "data-profile.read", TokenTTL: time.Minute,
	})
	if err != nil {
		reason := ReasonInvalidEd25519SigningKey
		if errors.Is(err, serviceauth.ErrNoSigningKey) {
			reason = ReasonMissingEd25519SigningKey
		}
		return nil, &Disabled{Reason: reason}
	}
	endpoint.Path = "/api/v1/internal/data-profile"
	return &Telemetry{profileURL: endpoint.String(), client: client.WithHTTPClient(&http.Client{
		Timeout:       time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})}, nil
}

var releaseVersion = regexp.MustCompile(`^v?[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$`)

func PlaybookAction(signature string) string {
	switch signature {
	case "container-stopped", "container-oom", "adguard-dns-down":
		return "restart-service"
	case "image-digest-drift":
		return "reconcile-compose"
	case "router-stale":
		return "reload-router"
	case "tls-cert-expiring":
		return "renew-tls"
	case "appsetup-degraded":
		return "retry-appsetup"
	case "coolify-proxy-port-drift":
		return "reconcile-coolify-proxy"
	default:
		return ""
	}
}

func telemetryErrorCode(code string) string {
	switch code = strings.ToLower(code); code {
	case "internal_error", "not_found", "bad_request", "unauthorized", "forbidden", "conflict", "validation_error",
		"rate_limited", "service_unavailable", "method_not_allowed", "timeout", "disk_floor", "clock_skew", "custody_missing":
		return code
	default:
		return "operation_failed"
	}
}

func (t *Telemetry) allowed(ctx context.Context, subject string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, t.profileURL, nil)
	if err != nil {
		return false
	}
	response, err := t.client.Do(ctx, request, &servicecall.OnBehalfOf{Sub: subject})
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	var profile dataprofile.Profile
	return err == nil && len(body) <= 4096 && json.Unmarshal(body, &profile) == nil && profile.Validate() == nil &&
		profile.Loc == dataprofile.LocalityHosted && profile.Scope == dataprofile.ScopeAccount && !profile.Strictest().Zero()
}

func (t *Telemetry) Emit(ctx context.Context, subject, code, version, playbook string, succeeded bool, duration time.Duration, stillEnabled func() bool) {
	if t == nil || subject == "" || !t.allowed(ctx, subject) || !stillEnabled() {
		return
	}
	action := PlaybookAction(playbook)
	event, outcome := "homelab.failure_signature", "failed"
	if action != "" {
		event = "homelab.playbook_outcome"
		if succeeded {
			outcome = "succeeded"
		}
	} else {
		playbook = ""
	}
	code = telemetryErrorCode(code)
	if succeeded {
		code = ""
	}
	signatureCode := code
	if action != "" {
		signatureCode = ""
	}
	attrs := []attribute.KeyValue{
		attribute.String("signatureId", Signature("homelab.telemetry/v1", "", "", signatureCode, playbook)),
		attribute.String("outcome", outcome),
	}
	if code != "" {
		attrs = append(attrs, attribute.String("errorCode", code))
	}
	if action != "" {
		attrs = append(attrs, attribute.String("playbookAction", action))
	}
	if releaseVersion.MatchString(version) {
		attrs = append(attrs, attribute.String("stackkitVersion", version))
	}
	if duration > 0 {
		attrs = append(attrs, attribute.Int64("durationMs", duration.Milliseconds()))
	}
	_, span := otel.Tracer("kombify.homelab.failure-telemetry").Start(context.Background(), event, trace.WithAttributes(attrs...))
	span.End()
}
