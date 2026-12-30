package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/remoteguard"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// Envelope keys of the wizard preview contract.
const (
	wizardDetailUserGuidanceKey = "user_guidance"
	wizardGuidanceBodyKey       = "body"
	wizardResponseValidKey      = "valid"
	wizardResponseNodeIDKey     = "node_id"
	wizardNoticeTitleField      = "title"
)

// WizardRouteConfig wires the native v2 wizard surface.
type WizardRouteConfig struct {
	Seeds     specv2.SeedSource
	Projector specv2.Projector
	Validator specv2.SpecValidator
	// ReleaseVersion is informational provenance for the response (the
	// pinned StackKits release the validator binary came from).
	ReleaseVersion string
	// RemoteSSHTester performs outbound SSH reachability checks for the
	// connect-remote wizard. It is intentionally separate from LAN discovery.
	RemoteSSHTester wizardRemoteSSHTester
	// ServerReach asks the server over SSH whether it gets a connection back
	// to a Homelab on a computer at home. Nil or a nil answer raises nothing.
	ServerReach func(ctx context.Context, tenantID string, credentials remoteguard.Credentials) error
	// ConnectServer connects the person's server over SSH before a homelab is
	// created on it. Nil answers 503.
	ConnectServer RemoteServerConnector
	Wallet        controlplane.WalletStore
	// KombifyWallet is the central kombify Wallet client. Nil means this
	// deployment reads the built-in (legacy) wallet through Wallet.
	KombifyWallet *kombifywallet.Client
	// KombifyMeAddresses says that a run gives a home on the person's own
	// server a kombify.me address.
	KombifyMeAddresses bool
	// Servers and Services allow the preview endpoint to surface observed
	// applications already running on a selected existing server.
	Servers  controlplane.ServerRuntimeStore
	Services controlplane.ServiceRuntimeStore
	// Stacks serves read-only deployment previews and connect-remote checks.
	Stacks interface {
		stacks.StackReader
		WizardRemoteTargetStacks
	}
	// Features decides the owner's modern_homelab_founding flag; nil keeps it off.
	Features interface {
		IsEnabled(ctx context.Context, featureKey, userID string) (bool, error)
	}
}

type wizardRouteHandlers struct {
	cfg WizardRouteConfig
}

// RegisterWizardRoutes adds the native v2 wizard projection surface.
func RegisterWizardRoutes(r *httpx.Router, cfg WizardRouteConfig) {
	h := wizardRouteHandlers{cfg: cfg}

	// POST /api/v1/wizard/preview - project a WizardIntent onto the pinned
	// kit seed and validate the result with the pinned StackKits CLI. Side
	// effect free; the persisting sibling is POST /api/v1/wizard/runs
	// (internal/routes/stacks/wizard_runs.go).
	r.POST("/api/v1/wizard/preview", h.preview)
	r.POST("/api/v1/wizard/remote/test-ssh", h.testRemoteSSH)
	r.POST("/api/v1/wizard/remote/connect", h.connectRemoteServer)
}

// wizardPreviewRequest is the closed preview contract. base_spec carries the
// current spec for join previews. Extend always verifies the deployment
// server-side, even when the caller provides a base.
type wizardPreviewRequest struct {
	Intent            specv2.WizardIntent     `json:"intent"`
	BaseSpec          map[string]any          `json:"base_spec,omitempty"`
	SmartHomeContext  specv2.SmartHomeContext `json:"smart_home_context,omitempty"`
	intentAdjustments []specv2.IntentAdjustment
}

// wizardProjectionWriteBudget bounds the response write for the preview
// projection. It runs the pinned-CLI validator with a 2-minute timeout
// (pkg/specv2), which exceeds the server-wide 60s write timeout; the
// extension keeps a slow but successful projection from being cut off.
const wizardProjectionWriteBudget = 5 * time.Minute

func (h wizardRouteHandlers) preview(e *httpx.Event) error {
	_ = httpx.ExtendWriteDeadline(e.Response, wizardProjectionWriteBudget)
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}

	request, handled := h.decodeWizardPreview(e)
	if handled {
		return nil
	}
	if pending := request.Intent.PendingUseCaseAccess(); len(pending) > 0 {
		blocked := make([]map[string]string, 0, len(pending))
		for _, slug := range pending {
			decision := request.Intent.UseCaseAccess[slug]
			blocked = append(blocked, map[string]string{"use_case": slug, "capability": "use-case-access", "selection": decision.Mode + "/" + decision.Audience})
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Desired access cannot be projected by this StackKits release", map[string]any{
			inventoryReasonCodeField:          "wizard_desired_projection_blocked",
			managedRuntimeDetailsRetryableKey: false,
			"intent_projection_status":        "blocked", "blocked_capabilities": blocked,
		})
	}
	seed, err := h.previewSeed(e, request)
	if err != nil {
		return err
	}
	mode := request.Intent.KitAssignment.Mode
	existingDeployment := mode == specv2.KitAssignmentJoin || mode == specv2.KitAssignmentExtend
	if mode == specv2.KitAssignmentExtend {
		// An extension keeps the deployment name, just like runWizardExtend.
		metadata, _ := seed["metadata"].(map[string]any)
		if name, _ := metadata["name"].(string); strings.TrimSpace(name) != "" {
			request.Intent.Name = name
		}
	}
	// The preview promises what the run installs: a new Wiki without a
	// current decision is refused here as the Wizard run refuses it.
	if jobs.SelectsManagedWiki(request.Intent.Goals) {
		tenantID, _ := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.wizard.preview")
		existing := false
		if existingDeployment {
			raw, err := json.Marshal(seed)
			if err != nil {
				return httpx.BadRequest(e, "Invalid base StackSpec")
			}
			if existing, err = jobs.ManagedWikiSelectionPresent(raw); err != nil {
				return httpx.BadRequest(e, "Invalid base StackSpec")
			}
		}
		if !existing && !features.ManagedWikiInstallEnabled(e.Request.Context(), ownerID, tenantID) {
			// Same refusal as stacks.managedWikiInstallRefusal.
			return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Managed Wiki installation is not enabled for this selection", map[string]any{"reason_code": "managed_wiki_install_disabled", "retryable": false})
		}
	}

	if h.cfg.Projector == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "StackKits goal authoring is not configured", map[string]any{
			inventoryReasonCodeField:          "wizard_projector_unavailable",
			managedRuntimeDetailsRetryableKey: true,
		})
	}
	// The run registers the install zone of a home without an own domain at
	// kombify.me before projection; the side-effect free preview projects the
	// reserved stand-in and says that the address is pending.
	installZonePending := specv2.RequiresInstallZone(request.Intent) && h.cfg.KombifyMeAddresses
	if installZonePending {
		request.Intent.InstallZone = specv2.InstallZonePreview
	}
	projectCtx := e.Request.Context()
	if h.cfg.Features != nil {
		if enabled, flagErr := h.cfg.Features.IsEnabled(projectCtx, features.ModernHomelabFounding, ownerID); flagErr == nil && enabled {
			projectCtx = specv2.WithModernPublications(projectCtx)
		}
	}
	// An undecided Smart Home is left out before anything is projected, and the
	// answer is never valid: the run refuses the same selection.
	projected := request.Intent
	undecided := specv2.WantsHomeAssistant(projected.Goals, projected.UseCaseSettings["smart-home"]) &&
		!specv2.HomeAssistantOriginChosen(projected.UseCaseSettings["smart-home"]) && !(existingDeployment && specv2.CarriesSmartHome(seed))
	if undecided {
		projected = specv2.WithoutSmartHome(projected)
	}
	projection, projectErr := h.cfg.Projector.Project(projectCtx, seed, projected, projected.HomelabID)
	if projectErr != nil {
		var blocked *specv2.UseCaseAccessProjectionError
		if errors.As(projectErr, &blocked) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, projectErr.Error(), map[string]any{
				inventoryReasonCodeField:          "wizard_desired_projection_blocked",
				managedRuntimeDetailsRetryableKey: false,
				"intent_projection_status":        "blocked", "blocked_capabilities": blocked.Blocked,
			})
		}
		details := map[string]any{
			inventoryReasonCodeField:          "wizard_projection_rejected",
			managedRuntimeDetailsRetryableKey: false,
		}
		var publication *specv2.PublicationProjectionError
		if errors.As(projectErr, &publication) {
			details["publication_service_id"], details["publication_refusal_code"] = publication.ServiceID, publication.Code
		}
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, projectErr.Error(), details)
	}
	if h.cfg.Validator == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "StackKits validator is not configured", map[string]any{
			inventoryReasonCodeField:          "wizard_validator_unavailable",
			managedRuntimeDetailsRetryableKey: true,
			wizardDetailUserGuidanceKey: map[string]any{
				wizardNoticeTitleField: "Validator unavailable",
				wizardGuidanceBodyKey:  "The pinned StackKits release admission is not configured on this instance, so projected specs cannot be validated.",
			},
		})
	}

	response := map[string]any{
		wizardResponseValidKey:  true,
		"kit_slug":              previewKitSlug(seed),
		wizardResponseNodeIDKey: projection.NodeID,
		"spec":                  projection.Spec,
		"unmapped_goals":        projection.UnmappedGoals,
		"unmapped_purpose":      projection.UnmappedPurpose,
	}
	if undecided {
		response["unmapped_goals"] = append(slices.Clone(projection.UnmappedGoals), "smart-home")
	}
	if installZonePending {
		response["install_zone_pending"] = true
	}
	if len(request.intentAdjustments) > 0 {
		response["intent_adjustments"] = request.intentAdjustments
		response["effective_intent"] = request.Intent
	}
	var found serverApps
	if existingServerID := strings.TrimSpace(request.Intent.Server.ExistingServerID); existingServerID != "" {
		tenantID, _ := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.wizard.preview")
		var detectErr error
		found, detectErr = detectExistingServerApps(e.Request.Context(), h.cfg.Servers, h.cfg.Services, tenantID, ownerID, existingServerID)
		if detectErr != nil {
			httpx.RecordDependencyFailure(e, "wizard_preview.detected_apps", detectErr)
		}
		response["existing_app_search"] = found.search(detectErr)
		if len(found.Apps) > 0 {
			response["detected_existing_apps"] = found.Apps
		}
	}
	for _, goal := range request.Intent.Goals {
		if goal == "smart-home" {
			smartHomeCtx := request.SmartHomeContext
			if existingDeployment {
				workloads, _ := seed["workloads"].(map[string]any)
				if _, exists := workloads["smart-home"]; exists {
					smartHomeCtx.Existing = true
				}
			}
			settings := request.Intent.UseCaseSettings["smart-home"]
			smartHomeCtx = applyDetectedSmartHomeContext(smartHomeCtx, settings, found.Apps, found.Linked)
			if !undecided {
				response["smart_home_recommendation"] = specv2.RecommendSmartHome(smartHomeCtx, settings)
			}
			break
		}
	}
	if h.cfg.ReleaseVersion != "" {
		response["release_version"] = h.cfg.ReleaseVersion
	}
	if validateErr := h.cfg.Validator.ValidateSpec(e.Request.Context(), projection.Spec); validateErr != nil {
		// Mirroring the unifier preview: an invalid projection is structured
		// data for the review step, not an HTTP failure.
		response[wizardResponseValidKey] = false
		response["validate_error"] = validateErr.Error()
	} else if undecided {
		response[wizardResponseValidKey] = false
		response["validate_error"] = "Choose whether to use a Home Assistant you already have or to set up a new one"
	}
	return httpx.Success(e, http.StatusOK, response)
}

// decodeWizardPreview reads and validates the request; handled == true means
// the error response was already written.
func (h wizardRouteHandlers) decodeWizardPreview(e *httpx.Event) (wizardPreviewRequest, bool) {
	var request wizardPreviewRequest
	body, tooLarge, readErr := readRequestBodyLimited(e.Request.Body, maxUnifierRequestBodyBytes)
	if readErr != nil {
		_ = httpx.BadRequest(e, "Failed to read request body", nil)
		return request, true
	}
	if tooLarge {
		_ = httpx.Error(e, http.StatusRequestEntityTooLarge, ksapi.ErrCodeBadRequest, "Request body too large", nil)
		return request, true
	}
	if len(body) == 0 {
		_ = httpx.BadRequest(e, "Request body required", nil)
		return request, true
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&request); decodeErr != nil {
		_ = httpx.BadRequest(e, "Invalid wizard preview request: "+decodeErr.Error(), nil)
		return request, true
	}
	request.Intent, request.intentAdjustments = specv2.NormalizeCreationIntent(request.Intent)
	if assignment := request.Intent.KitAssignment; assignment.Mode == specv2.KitAssignmentExtend && strings.TrimSpace(assignment.KitDeploymentID) == "" {
		_ = httpx.NotFound(e, "Stack not found")
		return request, true
	}
	if intentErr := request.Intent.Validate(); intentErr != nil {
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, intentErr.Error(), map[string]any{
			inventoryReasonCodeField:          "wizard_intent_invalid",
			managedRuntimeDetailsRetryableKey: false,
		})
		return request, true
	}
	return request, !stacks.AdmitWizardCatalogChoices(e, &request.Intent)
}

func (h wizardRouteHandlers) previewSeed(e *httpx.Event, request wizardPreviewRequest) (map[string]any, error) {
	switch request.Intent.KitAssignment.Mode {
	case specv2.KitAssignmentExtend:
		return stacks.WizardExtendPreviewSeed(e, h.cfg.Stacks, h.cfg.Seeds, request.Intent, request.BaseSpec)
	case specv2.KitAssignmentJoin:
		if len(request.BaseSpec) == 0 {
			return nil, httpx.NewAPIError(http.StatusBadRequest, ksapi.ErrCodeValidation, "Join previews require base_spec until wizard runs resolve deployments server-side", map[string]any{
				inventoryReasonCodeField:          "wizard_join_preview_requires_base_spec",
				managedRuntimeDetailsRetryableKey: false,
			})
		}
		return request.BaseSpec, nil
	}
	if h.cfg.Seeds == nil {
		return nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "StackKits seed templates are not configured", map[string]any{
			inventoryReasonCodeField:          "wizard_seed_templates_unavailable",
			managedRuntimeDetailsRetryableKey: true,
		})
	}
	seed, seedErr := h.cfg.Seeds.Seed(request.Intent.KitAssignment.KitSlug)
	if seedErr != nil {
		return nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to load the kit seed: "+seedErr.Error(), map[string]any{
			inventoryReasonCodeField:          "wizard_seed_unavailable",
			managedRuntimeDetailsRetryableKey: true,
		})
	}
	return seed, nil
}

func previewKitSlug(seed map[string]any) string {
	kit, _ := seed["kit"].(map[string]any)
	slug, _ := kit["slug"].(string)
	return slug
}
