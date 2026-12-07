package stacks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// wizardInstallZoneBudget bounds the kombify.me registration inside the
// run's projection budget; the client retries 5xx and 429 within it.
const wizardInstallZoneBudget = 90 * time.Second

// assignWizardInstallZone gives a found run that needs one
// (specv2.RequiresInstallZone: a remote Basement on the person's own server
// without an own domain) its kombify.me install zone before projection, so
// the spec reaches `stackkit init` with <base>.kombify.me as its identity
// origin.
//
// The zone is the base kombify.me binds to the run's keyed stack (platform
// identity, owner and stack binding, the request managed installs and Guard
// reach send). The stack id is derived from the Idempotency-Key, so a retry or
// rerun of the same attempt gets the same base back; a persisted stack keeps
// the origin it was created with and is never registered again. When
// kombify.me cannot be reached, the run is held and reported retryable; it
// never falls back to lab.home. No deployment, homelab, server or job is
// persisted before the zone is assigned; only the keyed run reservation
// (reserveWizardRun) already exists, so a retry with the same key finds it. It
// reports whether it wrote the response.
func (h wizardRunHandlers) assignWizardInstallZone(e *httpx.Event, run *wizardRunState) bool {
	if !specv2.RequiresInstallZone(run.request.Intent) {
		return false
	}
	if run.resumeStack != nil {
		// The origin is immutable: passkeys and sign-in bind to it. A
		// persisted stack keeps it even when zones were switched off since.
		committed := committedStackDomainBase(run.resumeStack.Config)
		if !specv2.IsInstallZone(committed) || committed == specv2.InstallZonePreview {
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The stack already has a different address", installZoneDetails(
				"wizard_identity_origin_conflict", false,
				"The stack of this attempt was created with another address, which stays its identity origin."))
			return true
		}
		run.request.Intent.InstallZone = committed
		return false
	}
	if !kombifyme.InstallZoneRegistrationAvailable() {
		// Without zones the run is refused for its missing domain, as before.
		return false
	}
	if run.key == "" {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "A kombify.me address requires an Idempotency-Key", installZoneDetails(
			"wizard_install_zone_requires_idempotency_key", false,
			"Send a stable Idempotency-Key so a retry keeps the same kombify.me address."))
		return true
	}
	stackID := deterministicStackID(run.tenantID, run.ownerID, run.key)
	address, err := kombifyme.NewManagedAddress(run.tenantID, run.ownerID, stackID)
	if err != nil {
		_ = httpx.InternalError(e, "The stack's kombify.me binding could not be derived")
		return true
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), wizardInstallZoneBudget)
	defer cancel()
	zone, err := kombifyme.EnsureInstallZoneBase(ctx, kombifyme.NewClient(kombifyme.DefaultConfigFromEnv()), address, "kombify StackKit install zone")
	if err != nil {
		status, details := installZoneFailure(err)
		logger.Default().Warn("wizard_install_zone_held", "run_id", run.runID, "stack_id", stackID,
			"reason_code", details[detailsKeyReasonCode], "error", err)
		_ = httpx.Error(e, status, installZoneErrorCode(status), "The kombify.me address could not be registered", details)
		return true
	}
	logger.Default().Info("wizard_install_zone_registered", "run_id", run.runID, "stack_id", stackID, "zone", zone)
	run.request.Intent.InstallZone = zone
	return false
}

// installZoneFailure maps a registration failure to the held run's answer.
// Unreachable or failing kombify.me, a transient rate limit and an unproven
// answer are retryable holds; a refusal kombify.me states (binding_conflict, or
// quota_exceeded when the owner's base limit is reached) is not.
func installZoneFailure(err error) (int, map[string]any) {
	var upstream *kombifyme.UpstreamError
	switch {
	case errors.Is(err, kombifyme.ErrInstallZoneFlat):
		return http.StatusConflict, installZoneDetails("wizard_install_zone_layout_conflict", false,
			"kombify.me holds this stack's address in a layout that cannot become its install zone.")
	case errors.As(err, &upstream) && (upstream.Status < http.StatusInternalServerError && upstream.Status != http.StatusTooManyRequests ||
		upstream.Status == http.StatusTooManyRequests && upstreamErrorCode(upstream) == "quota_exceeded"):
		details := installZoneDetails("wizard_install_zone_refused", false,
			"kombify.me refused the stack's address registration.")
		if code := upstreamErrorCode(upstream); code != "" {
			details["upstream_error_code"] = code
		}
		return http.StatusConflict, details
	default:
		return http.StatusServiceUnavailable, installZoneDetails("wizard_install_zone_unavailable", true,
			"kombify.me is unavailable. Nothing was created; retry with the same Idempotency-Key.")
	}
}

func upstreamErrorCode(upstream *kombifyme.UpstreamError) string {
	body, _ := upstream.Body.(map[string]any)
	code, _ := body["error_code"].(string)
	return code
}

func installZoneErrorCode(status int) ksapi.ErrorCode {
	if status == http.StatusServiceUnavailable {
		return ksapi.ErrCodeUnavailable
	}
	return ksapi.ErrCodeConflict
}

func installZoneDetails(reasonCode string, retryable bool, body string) map[string]any {
	details := wizardRunDetails(reasonCode, retryable, "kombify.me address", body)
	details["step"] = "install_zone"
	details["choices_retained"] = true
	details["creation_started"] = false
	return details
}

// committedStackDomainBase reads network.domain.base of a persisted stack's
// Architecture v2 spec.
func committedStackDomainBase(config map[string]any) string {
	spec, _ := config[stackConfigKeySpecV2].(map[string]any)
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	base, _ := domain["base"].(string)
	return strings.TrimSpace(base)
}
