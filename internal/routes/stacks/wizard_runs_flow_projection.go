package stacks

import (
	"encoding/json"
	"errors"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
	"net/http"
	"slices"
)

// projectFoundSpec seeds, projects, and CLI-validates the new deployment's
// spec. Validation runs BEFORE any persistence: a rejected projection is a
// 422 and leaves no state behind (inverse of the preview contract).
func (h wizardRunHandlers) projectFoundSpec(e *httpx.Event, run *wizardRunState) (*specv2.Projection, bool) {
	if h.cfg.Seeds == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Kit seed templates are not configured", wizardRunDetails(
				"wizard_seed_templates_unavailable", true,
				"Server missing seed templates",
				"The server has no HOMELAB_STACKKIT_SPEC_TEMPLATES configured; wizard runs cannot project a kit spec.",
			))
		return nil, true
	}
	seed, seedErr := h.cfg.Seeds.Seed(run.request.Intent.KitAssignment.KitSlug)
	if seedErr != nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Kit seed unavailable", wizardRunDetails(
				"wizard_seed_unavailable", true,
				"Kit seed unavailable",
				"The requested kit's seed template could not be read: "+seedErr.Error(),
			))
		return nil, true
	}
	runtimeIntent, capacityErr := initialManagedCapacityIntent(run)
	if errors.Is(capacityErr, unifier.ErrInitialCapacityCore) {
		_ = httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "The chosen server cannot host the required StackKit core", map[string]any{
			"reason_code":      "capacity_core_memory",
			"refusal_class":    unifier.RefusalClassHardwareFit,
			"choices_retained": true,
			"requested_intent": run.request.Intent,
			"retryable":        false,
		})
		return nil, true
	}
	if capacityErr != nil {
		// Unavailable advisory estimates do not become a new creation gate. The
		// unchanged desired selection still passes every pinned runtime admission.
		logger.Default().Warn("wizard_capacity_assessment_unavailable", "error", capacityErr, "run_id", run.runID)
		runtimeIntent = run.request.Intent
		run.capacityFailures = nil
	}
	// Validate all desired choices before removing a memory-only failure. The
	// subset must never hide a rejected access, capability or compiler input.
	if len(run.capacityFailures) > 0 {
		if _, handled := h.projectAndValidate(e, seed, run.request.Intent, run); handled {
			return nil, true
		}
	}
	projection, handled := h.projectAndValidate(e, seed, runtimeIntent, run)
	if !handled {
		run.captureGoalActivations(projection)
	}
	return projection, handled
}

// projectAndValidate runs the shared projection + pinned-CLI validation gate
// for both lanes.
func (h wizardRunHandlers) projectAndValidate(e *httpx.Event, seed map[string]any, intent specv2.WizardIntent, run *wizardRunState, beforeValidate ...func(*specv2.Projection) bool) (*specv2.Projection, bool) {
	if h.cfg.Projector == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"StackKits goal authoring is not configured", wizardRunDetails(
				"wizard_projector_unavailable", true,
				"Projector unavailable",
				"The pinned StackKits goal author is not admitted on this server; wizard runs fail closed without it.",
			))
		return nil, true
	}
	var committedValue any
	stackID := run.request.Intent.KitAssignment.KitDeploymentID
	if run.resumeStack != nil {
		stackID = run.resumeStack.ID
		committedValue = run.resumeStack.Config[stackConfigKeySpecV2]
	} else if stackID != "" {
		if h.crud.stackStore == nil {
			_ = httpx.InternalError(e, "Committed stack authority is unavailable")
			return nil, true
		}
		stack, err := h.crud.stackStore.GetStack(e.Request.Context(), run.tenantID, stackID)
		if err != nil || stack == nil || stack.OwnerSubjectID != run.ownerID {
			_ = httpx.InternalError(e, "Committed stack authority is unavailable")
			return nil, true
		}
		committedValue = stack.Config[stackConfigKeySpecV2]
	}
	committed, ok := committedValue.(map[string]any)
	if committedValue != nil && !ok {
		_ = httpx.BadRequest(e, "Invalid committed StackSpec")
		return nil, true
	}
	committedRaw, err := json.Marshal(committed)
	if err != nil {
		_ = httpx.BadRequest(e, "Invalid committed StackSpec")
		return nil, true
	}
	existingWiki, err := jobs.ManagedWikiSelectionPresent(committedRaw)
	if err != nil {
		_ = httpx.BadRequest(e, "Invalid committed StackSpec")
		return nil, true
	}
	projectionIntent := intent
	wikiAllowed := jobs.ManagedWikiInstallAdmitted(e.Request.Context(), run.tenantID, run.ownerID)
	if !wikiAllowed {
		var wikiSelected bool
		projectionIntent, wikiSelected = withoutManagedWikiIntent(intent)
		// The catalog does not offer a Wiki this person cannot receive. A
		// selection of a new one is refused before anything is projected,
		// never dropped while the other goals install. An existing Wiki is
		// carried by preserveExistingWikiOnly below.
		if wikiSelected && !existingWiki {
			_ = managedWikiInstallRefusal(e)
			return nil, true
		}
	}
	projectCtx := e.Request.Context()
	modernEnabled := h.modernFoundingEnabled(projectCtx, run.ownerID)
	if modernEnabled {
		projectCtx = specv2.WithModernPublications(projectCtx)
	}
	if projectionIntent.LayoutRecommendation == nil && intent.KitAssignment.Mode == specv2.KitAssignmentExtend && specv2.ModernCloudNode(seed) {
		_ = layoutRecommendationRequired(e)
		return nil, true
	}
	if projectionIntent.LayoutRecommendation != nil {
		var handled bool
		if projectionIntent, handled = h.applyLayoutCloudPlacement(e, run, seed, projectionIntent, modernEnabled); handled {
			return nil, true
		}
	}
	projection, projErr := h.cfg.Projector.Project(projectCtx, seed, projectionIntent, run.homelabID)
	if projErr != nil {
		if cloudPlacementRefusal(e, projErr) {
			return nil, true
		}
		var blocked *specv2.UseCaseAccessProjectionError
		if errors.As(projErr, &blocked) {
			run.blockedCapabilities = blocked.Blocked
			if err := h.persistBlockedWizardRun(e, run); err != nil {
				var apiErr *httpx.APIError
				if errors.As(err, &apiErr) {
					_ = httpx.Error(e, apiErr.Status, apiErr.Code, apiErr.Message, apiErr.Details)
				} else {
					_ = httpx.InternalError(e, "Blocked wizard run could not be saved")
				}
			}
			return nil, true
		}
		details := wizardRunDetails(
			"wizard_projection_rejected", false,
			"This Node could not be added",
			"The wizard intent cannot be projected onto the kit spec.",
		)
		details["refusal_class"] = unifier.RefusalClassUnsupportedRuntime
		details["choices_retained"] = true
		details["projection_error"] = projErr.Error()
		var publication *specv2.PublicationProjectionError
		if errors.As(projErr, &publication) {
			details["publication_service_id"], details["publication_refusal_code"] = publication.ServiceID, publication.Code
		}
		addWizardRejectedIntent(details, intent, nil, h.cfg.ReleaseVersion)
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Wizard projection rejected: "+projErr.Error(), details)
		return nil, true
	}

	for _, hook := range beforeValidate {
		if hook != nil && hook(projection) {
			return nil, true
		}
	}
	// Apply preservation after layout hooks as well as goal authoring. An
	// extension carries existing Wiki; removal uses the explicit removal route.
	if err := preserveExistingWikiOnly(projection.Spec, committed, wikiAllowed && jobs.SelectsManagedWiki(intent.Goals)); err != nil {
		_ = managedWikiInstallRefusal(e)
		return nil, true
	}
	if stackID == "" {
		stackID = deterministicStackID(run.tenantID, run.ownerID, run.key)
	}
	if err := requireManagedWikiChange(e, run.tenantID, run.ownerID, stackID, committed, projection.Spec, false); err != nil {
		return nil, true
	}
	h.applyStackBrandProjection(e.Request.Context(), run.tenantID, run.ownerID, projection.Spec)
	if err := h.applyStackBootstrapLevel(e.Request.Context(), run.tenantID, run.ownerID, projection.Spec, committed); err != nil {
		logger.Default().Error("wizard_bootstrap_level_unavailable", "error", err, "run_id", run.runID)
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Your setup preference could not be read", wizardRunDetails(
				"wizard_setup_autonomy_unavailable", true,
				"Setup preference unavailable",
				"Your saved setup depth could not be read, so nothing was created. Try again in a moment.",
			))
		return nil, true
	}
	if h.cfg.Validator == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"StackKits validator is not configured", wizardRunDetails(
				"wizard_validator_unavailable", true,
				"Validator unavailable",
				"The pinned StackKits CLI is not admitted on this server; wizard runs fail closed without it.",
			))
		return nil, true
	}
	if validateErr := h.cfg.Validator.ValidateSpec(e.Request.Context(), projection.Spec); validateErr != nil {
		details := wizardRunDetails(
			"wizard_spec_rejected", false,
			"Spec rejected by StackKits",
			"The selected configuration was rejected by the pinned StackKits release. Your choices are retained; review them and submit again. Nothing was persisted or applied.",
		)
		details["refusal_class"] = unifier.RefusalClassUnsupportedRuntime
		details["choices_retained"] = true
		details["validate_error"] = validateErr.Error()
		addWizardRejectedIntent(details, intent, projection.UnmappedGoals, h.cfg.ReleaseVersion)
		_ = httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
			"Projected spec failed StackKits validation", details)
		return nil, true
	}
	return projection, false
}

// addWizardRejectedIntent returns the desired, secret-free intent for review.
// Unfulfilled goals describe the rejected creation as a whole, not a guess at
// which individual workload caused the CLI error. Release-declared recorded
// goals remain separate; a validation failure never turns an installation
// request into a recorded preference or consumes its idempotency key.
func addWizardRejectedIntent(details map[string]any, intent specv2.WizardIntent, recorded []string, releaseVersion string) {
	unfulfilled := make([]string, 0, len(intent.Goals))
	for _, goal := range intent.Goals {
		if !slices.Contains(recorded, goal) {
			unfulfilled = append(unfulfilled, goal)
		}
	}
	details["requested_intent"] = intent
	details["unfulfilled_goals"] = unfulfilled
	details["recorded_goals"] = recorded
	details["release_version"] = releaseVersion
	details["creation_started"] = false
	details["remediation"] = "review_configuration_and_resubmit"
}

// normalizeFoundRequest synthesizes the create-stack request from the wizard
// run and passes it through the exact create-core gates: normalize,
// deployment lane, managed entitlement (fail closed), owner bootstrap.
func (h wizardRunHandlers) normalizeFoundRequest(e *httpx.Event, run *wizardRunState) (normalizedCreateStackRequest, bool) {
	req := h.synthesizeCreateRequest(run)
	normalized, msg := normalizeCreateStackRequest(req)
	if msg != "" {
		_ = httpx.BadRequest(e, msg)
		return normalized, true
	}
	if laneMsg := validateDeploymentLane(normalized, h.crud.deploymentMode); laneMsg != "" {
		_ = httpx.BadRequest(e, laneMsg)
		return normalized, true
	}
	if rejected, entitlementErr := h.crud.rejectUnauthorizedManagedRuntime(e, run.ownerID, normalized); rejected || entitlementErr != nil {
		return normalized, true
	}
	normalized, denial := resolveCreateOwnerBootstrap(normalized, h.crud.ownerBootstrapContextForCreate(e, run.ownerID, normalized))
	if denial != nil {
		_ = denial.write(e)
		return normalized, true
	}
	canonicalConfig, providerErr := canonicalizeFreshProvisionSpec(runtimePolicyConfigFromRequest(normalized))
	if providerErr != nil {
		_ = httpx.BadRequest(e, "Invalid provider selection: "+providerErr.Error(), nil)
		return normalized, true
	}
	if providerID := fieldString(canonicalConfig, "provider_id"); providerID != "" {
		normalized.ProviderID = providerID
		applyCanonicalProviderID(normalized.UserConfig, providerID)
	}
	return normalized, false
}

func isAllowedWizardOwnerOptionKey(key string) bool {
	switch key {
	case "owner_bootstrap_mode",
		"owner_source",
		"owner_email",
		"owner_username",
		"owner_display_name",
		"recovery_passphrase_hash":
		return true
	default:
		return false
	}
}
