//nolint:goconst
package stacks

import (
	"errors"
	"github.com/kombifyio/homelab/internal/routes/auth"
	"net/http"
	"strings"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/unifier"
)

const (
	stackModeEasy                    = "easy"
	stackModeTechie                  = "techie"
	runtimeModeKombifyCloud          = "kombify-cloud"
	runtimeModeMonthlyRuntime        = "monthly-runtime"
	runtimeModeManagedCloud          = "managed-cloud"
	runtimeModeUserOwned             = "user-owned"
	runtimeProvisioningConnectRemote = "connect-remote"
	runtimeProvisioningInstall       = "install-command"
	managedRuntimeCapacityTopic      = "system.service-degraded"
	managedServersBudgetKey          = "cloud.runtime.credits#managed_servers"
	managedRuntimeCapacitySource     = "homelab"
)

type crudRouteHandlers struct {
	authRuntime        auth.RuntimeStore
	orch               *orchestrator.Orchestrator
	deploymentMode     config.DeploymentMode
	stackStore         controlplane.StackStore
	homelabStore       controlplane.HomelabStore
	jobStore           controlplane.JobStore
	walletStore        controlplane.WalletStore
	activityStore      controlplane.ActivityStore
	serverStore        controlplane.ServerRuntimeStore
	serviceStore       controlplane.ServiceRuntimeStore
	routingStore       stackrouting.Store
	routingLeases      stackrouting.ManagedLeaseLister
	routingDispatch    stackrouting.RolloutDispatcher
	runtimeFeatures    managedRuntimeFeatureChecker
	managedLeases      jobs.ManagedLeaseManager
	notificationOutbox productnotifications.ProductEventEnqueuer
	specMigrator       specv2.SpecMigrator
	// kombifyWallet is the central kombify Wallet client; nil keeps the
	// built-in (legacy) wallet.
	kombifyWallet *kombifywallet.Client
}

type createStackRequest struct {
	Name               string                 `json:"name"`
	Mode               string                 `json:"mode"`
	StackSpec          map[string]interface{} `json:"stack_spec"`
	UserConfig         map[string]interface{} `json:"user_config"`
	UserConfigRaw      string                 `json:"user_config_raw"`
	UserConfigFormat   string                 `json:"user_config_format"`
	ProviderID         string                 `json:"provider_id"`
	LeaseProvider      string                 `json:"lease_provider"`
	SimulateProviderID string                 `json:"simulate_provider_id"`
	Provider           string                 `json:"provider"`
	Services           []string               `json:"services"`
	Options            map[string]interface{} `json:"options"`
}

type normalizedCreateStackRequest struct {
	RunLifetime      *vmlease.RunLifetime
	Name             string
	Mode             string
	UserConfig       map[string]interface{}
	UserConfigRaw    string
	UserConfigFormat string
	Options          map[string]interface{}
	ProviderID       string
	// HomelabID is resolved to the owner's canonical umbrella by the control
	// plane persistence boundary. StackSpecV2 is set by the wizard-run facade
	// and persisted under config_json.stack_spec_v2.
	HomelabID             string
	StackSpecV2           map[string]interface{}
	importValidation      *specv2.CandidateValidation
	importInventorySHA256 string
	importInventory       string
	ProviderPackage       string
	ProviderReplayOnly    bool
	// HomeAddressEmail is set by the wizard run alone, from the answer of the
	// home's own server: who confirmed its kombify.me address.
	HomeAddressEmail string
	// PendingHomeAddress marks a hypervisor-created Basement home whose new
	// Proxmox VE guest asks for its own kombify.me address right after boot
	// (platform-7rni.10.122).
	PendingHomeAddress bool
}

// createStackDispatch bundles the persisted-stack inputs the create flow hands
// to the orchestrator/legacy start paths, keeping those functions below the
// 4-argument threshold instead of threading id/name/spec/access separately.
type createStackDispatch struct {
	importValidation *specv2.CandidateValidation
	tenantID         string
	stackID          string
	serverID         string
	name             string
	spec             map[string]interface{}
	ownerSpecAccess  ownerSpecBootstrapAccess
	preparedLease    *jobs.ManagedLeaseRequest
}

// queuedJobParams bundles the persistence inputs for createQueuedJob so the
// queue-creation call site stays below the 4-argument threshold.
type queuedJobParams struct {
	tenantID    string
	jobType     string
	stackID     string
	currentStep string
	stackStatus string
}

func (h crudRouteHandlers) listStacks(e *httpx.Event) error {
	ownerID, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.list")
	if tenantErr != nil {
		return tenantErr
	}
	if h.stackStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack authority is temporarily unavailable", map[string]any{
				"reason_code": "stack_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.listStacksFromStore(e, ownerID, tenantID)
}

// listStacksFromStore serves the control-plane (Postgres) list path, filtered to
// the authenticated owner within the tenant.
func (h crudRouteHandlers) listStacksFromStore(e *httpx.Event, ownerID, tenantID string) error {
	result, err := h.ownedStackItems(e.Request.Context(), ownerID, tenantID)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to list stacks", nil)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h crudRouteHandlers) getStack(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.read")
	if tenantErr != nil {
		return tenantErr
	}
	if h.stackStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack authority is temporarily unavailable", map[string]any{
				"reason_code": "stack_authority_unavailable",
				"retryable":   true,
			})
	}
	stack, err := h.stackStore.GetStack(e.Request.Context(), tenantID, strings.TrimSpace(e.Request.PathValue("id")))
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NewNotFoundError("Stack not found", nil)
	}
	if err != nil {
		return httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Another owner's stack answers exactly like a missing one so a tenant
		// member cannot confirm a guessed id (platform-s95wlq).
		return httpx.NewNotFoundError("Stack not found", nil)
	}
	return httpx.Success(e, http.StatusOK, stackListItemFromStore(*stack))
}

func (h crudRouteHandlers) createStack(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.create")
	if tenantErr != nil {
		return tenantErr
	}

	req, decodeErr := decodeCreateStackRequest(e.Request.Body)
	if decodeErr != nil {
		return httpx.BadRequest(e, "Invalid JSON")
	}
	if rejected, entitlementErr := h.rejectUnauthorizedManagedRuntimePreValidate(e, ownerID, req); rejected || entitlementErr != nil {
		return entitlementErr
	}
	normalized, msg := normalizeCreateStackRequest(req)
	if msg != "" {
		return httpx.BadRequest(e, msg)
	}
	if requestsModernHomelab(normalized) {
		return refuseModernOutsideWizard(e)
	}
	if laneMsg := validateDeploymentLane(normalized, h.deploymentMode); laneMsg != "" {
		return httpx.BadRequest(e, laneMsg)
	}
	if rejected, entitlementErr := h.rejectUnauthorizedManagedRuntime(e, ownerID, normalized); rejected || entitlementErr != nil {
		return entitlementErr
	}
	normalized, denial := resolveCreateOwnerBootstrap(normalized, h.ownerBootstrapContextForCreate(e, ownerID, normalized))
	if denial != nil {
		return denial.write(e)
	}
	return h.createNormalizedStack(e, ownerID, tenantID, normalized)
}

// ownerBootstrapContextForCreate builds the resolve context for the create
// flow, attaching only the server-side profile authority selected by the
// request. Neither source accepts identity fields from request JSON.
// requestsModernHomelab reports whether a create or import request names
// Modern Homelab in any of its kit fields, the raw user config included.
func requestsModernHomelab(normalized normalizedCreateStackRequest) bool {
	sources := []map[string]interface{}{normalized.Options}
	configs := []map[string]interface{}{normalized.UserConfig}
	if raw, ok := parseRawUserConfigMap(normalized.UserConfigRaw); ok {
		configs = append(configs, raw)
	}
	for _, config := range configs {
		if config == nil {
			continue
		}
		sources = append(sources, config)
		for _, key := range []string{"metadata", "options"} {
			if nested, ok := config[key].(map[string]interface{}); ok {
				sources = append(sources, nested)
			}
		}
	}
	// Judged on the value later code resolves: a kit reference may carry an
	// @version suffix (stackkit@1.1.0).
	modern := func(value string) bool {
		value, _, _ = strings.Cut(strings.TrimSpace(value), "@")
		return strings.TrimSpace(value) != "" && unifier.CanonicalStackKitName(value) == unifier.StackKitModernHomelab
	}
	for _, source := range sources {
		for _, key := range []string{"kit", "stackkit", "stackkit_foundation", "stackkit_catalog_ref"} {
			if value, _ := source[key].(string); modern(value) {
				return true
			}
		}
		// A StackSpec v2 names its kit as kit.slug.
		if kit, ok := source["kit"].(map[string]interface{}); ok {
			if slug, _ := kit["slug"].(string); modern(slug) {
				return true
			}
		}
	}
	return false
}

// refuseModernOutsideWizard: Modern Homelab is founded only through the
// wizard run, which binds a home server and a cloud server and admits the
// founding; a create or import request cannot name either server.
func refuseModernOutsideWizard(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
		"Modern Homelab is founded through the wizard run", wizardRunDetails(
			"modern_homelab_wizard_run_required", false,
			"Found Modern Homelab in the wizard",
			"Modern Homelab joins a home server and a cloud server; choose both in the creation wizard.",
		))
}

func (h crudRouteHandlers) ownerBootstrapContextForCreate(e *httpx.Event, ownerID string, normalized normalizedCreateStackRequest) ownerBootstrapContext {
	ctx := ownerBootstrapContextFromRequest(e)
	if requestsCloudLinkedOwner(normalized) {
		ctx.CloudLink = runtimeCloudLinkForOwner(e.Request.Context(), h.authRuntime, tenantIDFromRequest(e), ownerID)
	}
	if requestsAutomaticCloudOwner(normalized) {
		ctx.CurrentProfile = runtimeVerifiedCloudProfile(e.Request.Context(), h.authRuntime, tenantIDFromRequest(e), ownerID)
	}
	return ctx
}

func writeManagedRuntimeEntitlementDenial(e *httpx.Event, decision monthlyruntime.ManagedRuntimeEntitlementDecision) error {
	details := decision.Details()
	refusalClass := decision.RefusalClass
	if refusalClass == "" {
		refusalClass = unifier.RefusalClassEntitlement
	}
	details["refusal_class"] = refusalClass
	details["choices_retained"] = true
	return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, decision.Message, details)
}

func (h crudRouteHandlers) rejectUnauthorizedManagedRuntimePreValidate(e *httpx.Event, ownerID string, req createStackRequest) (bool, error) {
	if !createRequestTargetsManagedRuntime(req) || h.deploymentMode.IsSelfHosted() {
		return false, nil
	}
	if decision := monthlyruntime.EvaluateManagedRuntimeBaseEntitlement(e.Request.Context(), h.runtimeFeatures, ownerID); decision.Denied {
		return true, writeManagedRuntimeEntitlementDenial(e, decision)
	}
	return false, nil
}

func (h crudRouteHandlers) rejectUnauthorizedManagedRuntime(e *httpx.Event, ownerID string, normalized normalizedCreateStackRequest) (bool, error) {
	if decision := evaluateManagedRuntimeEntitlement(e.Request.Context(), normalized, ownerID, h.runtimeFeatures, h.deploymentMode); decision.Denied {
		return true, writeManagedRuntimeEntitlementDenial(e, decision)
	}
	fields := runtimeFieldsFromConfig(runtimePolicyConfigFromRequest(normalized))
	_, regionErr := monthlyruntime.AdmitOrderRegion(
		fieldString(fields, providercatalog.ProviderIDField), fieldString(fields, "provider_region"),
		middleware.EUResidencyOnly(e.Request.Context(), !h.deploymentMode.IsSaaS()),
	)
	if errors.Is(regionErr, monthlyruntime.ErrOrderOutsideEU) {
		return true, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This account can only have servers inside the European Union", map[string]any{
				"reason_code": monthlyruntime.OrderOutsideEUReason, "retryable": false,
			})
	}
	if regionErr != nil {
		return true, httpx.BadRequest(e, "The provider creates no managed servers in the selected location")
	}
	return false, nil
}
