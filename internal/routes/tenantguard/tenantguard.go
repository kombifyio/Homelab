// Package tenantguard enforces the SaaS one-truth rule for tenant-scoped
// data-plane handlers: a SaaS request without an explicit organization scope
// must fail closed with an actionable denial instead of silently serving the
// legacy path or the shared default tenant (which renders as an empty
// dashboard that contradicts the embedded portal view).
package tenantguard

import (
	"errors"
	"net/http"
	"strings"
	"sync"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

var state struct {
	mu   sync.RWMutex
	saas bool
}

// A stack whose stored settings wait for the owner's choice takes no other
// change; both the routes and the orchestrator answer that the same way.
const (
	ReasonStackSpecCorrectionRequired = "stackspec_correction_required"
	StackSpecCorrectionGuidance       = "The owner accepts the corrected settings on the server page first; then repeat this change."

	// ReasonHomeReachOpen: the home switches between "only at home" and its own
	// address, or that switch did not finish.
	ReasonHomeReachOpen   = "home_reach_open"
	HomeReachOpenGuidance = "Wait until the switch is done, or finish it or take it back on the server page; then repeat this change."

	// ReasonRolledBackSetupUndecided: a rollback undid a change that the saved
	// setup still contains.
	ReasonRolledBackSetupUndecided   = "rolled_back_setup_undecided"
	RolledBackSetupUndecidedGuidance = "The owner confirms the saved setup on the server page, or runs the rollback again to take it back; then repeat this change."
)

// ExecutionRefusal preserves the existing structured403 response for central
// Stage ownership denials, and names the way out while the owner's choice for
// refused settings waits, before a route projects a generic workflow failure.
// It also keeps a definitive authorization refusal (a missing plan, a household
// member, a foreign server) from becoming a retryable outage.
func ExecutionRefusal(err error) *httpx.APIError {
	if refusal := accessRefusal(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, controlplane.ErrSettlementPending) {
		return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, "This server's saved settings wait for the owner's choice to be applied", map[string]any{
			"reason_code": ReasonStackSpecCorrectionRequired, "retryable": false, "guidance": StackSpecCorrectionGuidance,
		})
	}
	if errors.Is(err, controlplane.ErrHomeReachOpen) {
		return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, "This home's address is changing, so nothing else changes until that is finished or taken back", map[string]any{
			"reason_code": ReasonHomeReachOpen, "retryable": true, "guidance": HomeReachOpenGuidance,
		})
	}
	if errors.Is(err, controlplane.ErrRolledBackSetupUndecided) {
		return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, "A rollback undid a change that this home's saved setup still contains, so nothing applies that setup until the owner confirms it", map[string]any{
			"reason_code": ReasonRolledBackSetupUndecided, "retryable": false, "guidance": RolledBackSetupUndecidedGuidance,
		})
	}
	if !errors.Is(err, releasechannel.ErrTenantNotOwned) {
		return nil
	}
	return httpx.NewForbiddenError("This runtime does not admit execution for this test owner", map[string]any{
		"reason_code": "stage_owner_not_admitted", "retryable": false,
	})
}

// Configure sets the deployment posture once at route wiring. Self-hosted
// (the default) keeps every legacy fallback; SaaS activates the fail-closed
// denial for tenant-less requests.
func Configure(saasMode bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.saas = saasMode
}

// Active reports whether the SaaS fail-closed posture is enabled.
func Active() bool {
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.saas
}

// RequireTenant returns the fail-closed denial when SaaS mode is active and
// the request carries no tenant scope; nil otherwise.
func RequireTenant(tenantID, capability string) error {
	if Active() && operatortenant.IsReserved(tenantID) {
		return operatorDenial(capability)
	}
	if !Active() || strings.TrimSpace(tenantID) != "" {
		return nil
	}
	return Denial(capability)
}

// TenantScope resolves the effective tenant for a tenant-scoped handler. In
// SaaS mode only the explicit request tenant counts (fail-closed when
// absent); self-hosted keeps the explicit-then-fallback behavior.
func TenantScope(explicitTenantID, fallback, capability string) (string, error) {
	explicit := strings.TrimSpace(explicitTenantID)
	if Active() {
		if operatortenant.IsReserved(explicit) {
			return "", operatorDenial(capability)
		}
		if explicit == "" {
			return "", Denial(capability)
		}
		return explicit, nil
	}
	if explicit != "" {
		return explicit, nil
	}
	return strings.TrimSpace(fallback), nil
}

// Denial is the structured tenant_context_required error
// (ENTITLEMENTS-ARCHITECTURE.md §13 envelope). The frontend localizes by
// error_code; the embedded strings are the technical fallback.
func Denial(capability string) *httpx.APIError {
	return httpx.NewForbiddenError("Organization context required", map[string]any{
		"error_code":       "tenant_context_required",
		"reason_code":      "tenant_context_missing",
		"capability":       capability,
		"required_context": []string{"org_id"},
		"retryable":        false,
		"user_guidance": map[string]any{
			"title": "Organization context required",
			"body":  "Your session carries no kombify organization, so tenant data cannot be shown. This protects you from seeing different data here than in kombify Cloud.",
			"next_steps": []string{
				"Open Homelab Runtime from your kombify Cloud portal",
				"Choose an organization in kombify Cloud, then return here",
			},
		},
		"remediation":     "Verify the SPA requests an organization-scoped gateway token and the user has an organization membership; check the login tenant-resolver logs.",
		"support_context": map[string]any{"feature_source": "auth0-org/edge-identity", "cost_bearing": false},
	})
}

func operatorDenial(capability string) *httpx.APIError {
	return httpx.NewAPIError(403, "operator_tenant_data_refused", operatortenant.ErrReserved.Error(),
		map[string]any{"reason_code": "operator_tenant_data_refused", "capability": capability, "retryable": false})
}
