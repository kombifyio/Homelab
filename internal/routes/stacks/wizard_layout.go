package stacks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/layoutadvice"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const (
	wizardRunKindExtend              = specv2.KitAssignmentExtend
	wizardRunStateAccepted           = "accepted"
	wizardRunLayoutRecommendationKey = "layout_recommendation_id"
)

// layoutAcceptanceHook accepts the shown layout recommendation after the
// run's own projection and before the pinned CLI validates it: the record is
// revalidated against a fresh snapshot (owner decision D2) and only then are
// the accepted nodeRefs written into the proposal. A material change stops the
// run with the replacement recommendation so the owner is asked again.
func (h wizardRunHandlers) layoutAcceptanceHook(e *httpx.Event, run *wizardRunState, stackID string) func(*specv2.Projection) bool {
	acceptance := run.request.Intent.LayoutRecommendation
	if acceptance == nil {
		return nil
	}
	return func(projection *specv2.Projection) bool {
		if h.cfg.LayoutAdvice == nil {
			_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"The recommended distribution cannot be checked right now", wizardRunDetails(
					"layout_recommendations_unavailable", true, "Try again",
					"The recommendation could not be revalidated, so nothing was changed. Retry in a moment."))
			return true
		}
		scope := layoutadvice.Scope{TenantID: run.tenantID, OwnerID: run.ownerID,
			CloudPlacement: h.modernFoundingEnabled(e.Request.Context(), run.ownerID)}
		flow := layoutadvice.FlowAddServer
		if run.request.Intent.KitAssignment.Mode == wizardRunKindExtend {
			flow = layoutadvice.FlowAddUseCase
		}
		result, err := h.cfg.LayoutAdvice.AcceptForRun(e.Request.Context(), scope, *acceptance, stackID, flow, projection, run.runID)
		switch {
		case errors.Is(err, actions.ErrRecommendationNotFound), errors.Is(err, layoutadvice.ErrSelectionMismatch),
			errors.Is(err, actions.ErrRecommendationDigest), errors.Is(err, actions.ErrRecommendationState):
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"The recommended distribution is no longer current", wizardRunDetails(
					"layout_recommendation_stale", false, "Review the distribution again",
					"The distribution you accepted no longer matches this homelab. Nothing was changed."))
			return true
		case errors.Is(err, specv2.ErrLayoutSitesChanged):
			// Checked before the record is accepted: nothing was accepted.
			logger.Default().Warn("layout_recommendation_sites_changed", "error", err, "recommendation_id", acceptance.ID)
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The distribution no longer matches where your apps go",
				wizardRunDetails("layout_recommendation_sites_changed", false, "Review the distribution again",
					"Where an app goes changed since the distribution was shown. Nothing was changed."))
			return true
		case errors.Is(err, specv2.ErrLayoutInapplicable):
			logger.Default().Warn("layout_recommendation_inapplicable", "error", err, "recommendation_id", acceptance.ID)
			_ = layoutInapplicable(e)
			return true
		case errors.Is(err, layoutadvice.ErrUnverifiable):
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"The recommended distribution cannot be checked against your servers right now", wizardRunDetails(
					"layout_recommendation_unverifiable", true, "Review the distribution again",
					"Your servers changed or cannot be checked right now, so the distribution was not applied. Nothing was changed."))
			return true
		case err != nil:
			logger.Default().Warn("layout_recommendation_revalidation_failed", "error", err, "recommendation_id", acceptance.ID)
			_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Recommendation revalidation failed", wizardRunDetails(
				"layout_recommendation_unavailable", true, "Try again",
				"The recommended distribution could not be revalidated, so nothing was changed."))
			return true
		case result.Replacement != nil:
			details := wizardRunDetails("layout_recommendation_superseded", false, "Review the new distribution",
				"Your homelab changed since the distribution was shown. Review the updated recommendation and confirm again; nothing was changed.")
			details["layout_recommendation"] = result.Replacement
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The recommended distribution changed", details)
			return true
		}
		if err := specv2.ApplyLayoutNodeRefs(projection.Spec, result.Assignments); err != nil {
			logger.Default().Warn("layout_recommendation_inapplicable", "error", err, "recommendation_id", acceptance.ID)
			_ = layoutInapplicable(e)
			return true
		}
		if result.Record != nil {
			run.layoutRecommendationID = result.Record.ID
		}
		return false
	}
}

// linkLayoutExecution binds the accepted record to the job carrying it out.
func (h wizardRunHandlers) linkLayoutExecution(e *httpx.Event, run *wizardRunState, jobID string) {
	if run.layoutRecommendationID == "" || strings.TrimSpace(jobID) == "" || h.cfg.LayoutAdvice == nil {
		return
	}
	scope := layoutadvice.Scope{TenantID: run.tenantID, OwnerID: run.ownerID}
	if err := h.cfg.LayoutAdvice.MarkExecuting(e.Request.Context(), scope, run.layoutRecommendationID, jobID); err != nil {
		logger.Default().Warn("layout_recommendation_execution_link_failed", "error", err, "recommendation_id", run.layoutRecommendationID, "job_id", jobID)
	}
}

// runWizardExtend adds use cases to an existing kit deployment without a new
// node. The accepted distribution places the new workloads on the
// deployment's own nodes; the run persists the CLI-validated proposal as the
// desired StackSpec and starts the rollout where the deployment is not
// already running. A running deployment applies a changed desired state
// through the governed Day-2 path, never through a second apply here.
func (h wizardRunHandlers) runWizardExtend(e *httpx.Event, run *wizardRunState) error {
	stack, findErr := h.crud.findOwnedStoreStack(e, run.request.Intent.KitAssignment.KitDeploymentID)
	if findErr != nil {
		return findErr
	}
	base, ok := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if !ok || specv2.RequireCanonicalV2(base) != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This homelab has no canonical setup to extend yet", wizardRunDetails(
				"wizard_extend_requires_v2", false, "Finish the first rollout",
				"Use cases can be added once the homelab has its first validated setup; nothing was changed."))
	}
	if run.key == "" {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Adding use cases requires an Idempotency-Key", wizardRunDetails(
				"wizard_projection_identity_requires_key", false, "Retry this attempt",
				"Submit the attempt with its Idempotency-Key; nothing was changed."))
	}
	if refusal := tenantguard.ExecutionRefusal(controlplane.RequireNoPendingSettlement(stack.Config)); refusal != nil {
		return refusal
	}
	if run.priorFailed == nil || run.priorFailed.Result[wizardExtendCheckpointKey] == nil {
		// A failed Modern change is finished by its retry before another
		// change starts; a new deploy would move both servers past it.
		if refused, err := h.refuseUnfinishedModernChange(e, stack); refused {
			return err
		}
	}
	if strings.TrimSpace(stack.Status) == "running" || (run.priorFailed != nil && run.priorFailed.Result[wizardExtendCheckpointKey] != nil) {
		return h.runWizardRunningExtend(e, run, stack, base)
	}
	if status := strings.TrimSpace(stack.Status); status == "provisioning" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The homelab is still being set up", wizardRunDetails(
				"wizard_extend_deployment_busy", true, "Try again when the setup finished",
				"Use cases can be added once the running setup finished; nothing was changed."))
	}
	// A home that a rollout brought up before still runs, also in error.
	if HomeRuns(stack) {
		if refusal := tenantguard.RequireChangePlan(e.Request.Context(), run.tenantID, run.ownerID); refusal != nil {
			return refusal
		}
	}
	// Rights and owner access come first, exactly as a deploy checks them, so
	// a refusal never leaves a changed desired setup behind.
	deploy := strings.TrimSpace(stack.Status) != "running" && h.crud.orch != nil
	var access ownerSpecBootstrapAccess
	if deploy {
		if walletErr := h.crud.requireWalletCreateRight(e, run.ownerID); walletErr != nil {
			return walletErr
		}
		var accessErr error
		if access, accessErr = h.crud.ownerSpecBootstrapAccessForStoreDeploy(e.Request.Context(), stack); accessErr != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to issue owner bootstrap token", nil)
		}
	}
	intent := run.request.Intent
	if metadata, ok := base["metadata"].(map[string]any); ok {
		if name, ok := metadata["name"].(string); ok && strings.TrimSpace(name) != "" {
			intent.Name = name // extending never renames the deployment
		}
	}
	projection, handled := h.projectAndValidate(e, base, intent, run, h.layoutAcceptanceHook(e, run, stack.ID))
	if handled {
		return nil
	}
	run.captureGoalActivations(projection)
	if homelabHandled := h.ensureWizardHomelab(e, run, stack.Name); homelabHandled {
		return nil
	}
	newConfig := map[string]any{}
	for key, value := range stack.Config {
		newConfig[key] = value
	}
	newConfig[stackConfigKeySpecV2] = projection.Spec
	committed, _ := stack.Config[stackConfigKeySpecV2].(map[string]any)
	proof, err := managedWikiCommitProof(e, run.tenantID, run.ownerID, stack.ID, committed, projection.Spec, false)
	if err != nil {
		return err
	}
	updated, err := h.crud.stackStore.CompareAndSwapStackConfig(e.Request.Context(), controlplane.StackConfigCAS{
		ManagedWikiCommit: proof,
		TenantID:          run.tenantID, StackID: stack.ID, ExpectedUpdatedAt: stack.UpdatedAt, Config: newConfig,
	})
	if errors.Is(err, controlplane.ErrManagedWikiInstallNotAdmitted) {
		return managedWikiInstallRefusal(e)
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The homelab changed while the use cases were being added", wizardRunDetails(
				"wizard_extend_config_changed", true, "Deployment changed", "Reload and add the use cases again; nothing was changed."))
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to save the extended setup", nil)
	}
	if intentErr := h.persistWizardHomelabIntent(e.Request.Context(), run, stack.ID, projection); intentErr != nil {
		return h.failWizardIntentProjection(e, run, stack.ID, projection, intentErr)
	}
	state, jobID := wizardRunStateAccepted, ""
	if deploy {
		jobID, err = h.crud.orch.DeployStackWithOptions(stack.ID, orchestrator.ProvisionStackOptions{
			RequestContext: e.Request.Context(), TenantID: updated.TenantID, OwnerID: updated.OwnerSubjectID,
			StackName: updated.Name, IdempotencyKey: run.key, OwnerSpecBootstrap: ownerSpecRuntimeBootstrap(access),
		})
		if err != nil {
			return h.crud.deployStartError(e, stack.ID, err)
		}
		state = wizardRunStateProvisioning
		h.linkLayoutExecution(e, run, jobID)
	}
	data := map[string]any{
		"run_kind":            run.effectiveKind,
		"requested_run_kind":  run.request.Intent.RunKind,
		"coerced":             run.coerced(),
		"homelab_id":          run.homelab.ID,
		"kit_assignment_mode": wizardRunKindExtend,
		"kit_slug":            wizardRunKitSlug(run.request, projection),
		creationStackIDField:  stack.ID,
		"node_id":             projection.NodeID,
		creationNameField:     stack.Name,
		wizardRunStateField:   state,
		"accepted_at":         time.Now().UTC(),
	}
	if jobID != "" {
		data[creationJobIDField] = jobID
	}
	if run.layoutRecommendationID != "" {
		data[wizardRunLayoutRecommendationKey] = run.layoutRecommendationID
	}
	addWizardProjectionFields(data, projection, h.cfg.ReleaseVersion)
	if err := h.recordWizardRun(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.ID, NodeID: projection.NodeID, JobID: jobID}, data); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wizard outcome could not be recorded; retry with the same Idempotency-Key", nil)
	}
	response := map[string]any{"run_id": run.runID}
	for key, value := range data {
		response[key] = value
	}
	return httpx.Success(e, http.StatusAccepted, response)
}

func firstNonEmptyWizardJob(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// modernFoundingEnabled reads the owner's modern_homelab_founding flag; an
// unreadable flag is off.
func (h wizardRunHandlers) modernFoundingEnabled(ctx context.Context, ownerID string) bool {
	if h.crud.runtimeFeatures == nil {
		return false
	}
	enabled, err := h.crud.runtimeFeatures.IsEnabled(ctx, features.ModernHomelabFounding, ownerID)
	return err == nil && enabled
}

// layoutRecommendationRequired refuses an extend run of a Modern Homelab
// with a Cloud server that names no verified layout recommendation: where a
// use case goes, and whether its data may stay on the Cloud, is decided only
// through one.
func layoutRecommendationRequired(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Adding use cases here needs the recommended distribution",
		wizardRunDetails("layout_recommendation_required", false, "Review the distribution again",
			"This homelab has a cloud server, so use cases are added with the recommended distribution. Nothing was changed."))
}

func layoutInapplicable(e *httpx.Event) error {
	return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "The accepted distribution does not fit this run",
		wizardRunDetails("layout_recommendation_inapplicable", false, "Review the distribution again",
			"The accepted distribution does not match this run; nothing was changed."))
}

// applyLayoutCloudPlacement authors a run with the Cloud sites of the
// accepted layout record and admits the person's consent only for the record's
// cloud_data assignments. The client never names a site, and consent never
// reaches past the record. Without the modern_homelab_founding flag a record
// with a Cloud placement is refused before anything is projected.
func (h wizardRunHandlers) applyLayoutCloudPlacement(e *httpx.Event, run *wizardRunState, seed map[string]any, intent specv2.WizardIntent, enabled bool) (specv2.WizardIntent, bool) {
	if h.cfg.LayoutAdvice == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"The recommended distribution cannot be checked right now", wizardRunDetails(
				"layout_recommendations_unavailable", true, "Try again",
				"The recommendation could not be revalidated, so nothing was changed. Retry in a moment."))
		return intent, true
	}
	scope := layoutadvice.Scope{TenantID: run.tenantID, OwnerID: run.ownerID, CloudPlacement: enabled}
	view, err := h.cfg.LayoutAdvice.Get(e.Request.Context(), scope, intent.LayoutRecommendation.ID)
	switch {
	case errors.Is(err, actions.ErrRecommendationNotFound):
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The recommended distribution is no longer current", wizardRunDetails(
				"layout_recommendation_stale", false, "Review the distribution again",
				"The distribution you accepted no longer matches this homelab. Nothing was changed."))
		return intent, true
	case err != nil:
		logger.Default().Warn("layout_recommendation_read_failed", "error", err, "recommendation_id", intent.LayoutRecommendation.ID)
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Recommendation revalidation failed", wizardRunDetails(
			"layout_recommendation_unavailable", true, "Try again",
			"The recommended distribution could not be revalidated, so nothing was changed."))
		return intent, true
	}
	// A join run's new node is checked on the site it joins, as the
	// projection declares it; every other node must be one the spec declares.
	layoutSpec, err := specv2.LayoutSpec(seed, intent)
	if err != nil {
		logger.Default().Warn("layout_recommendation_inapplicable", "error", err, "recommendation_id", intent.LayoutRecommendation.ID)
		_ = layoutInapplicable(e)
		return intent, true
	}
	sites, err := specv2.LayoutWorkloadSites(layoutSpec, layoutadvice.ViewAssignments(view))
	if err != nil {
		logger.Default().Warn("layout_recommendation_inapplicable", "error", err, "recommendation_id", intent.LayoutRecommendation.ID)
		_ = layoutInapplicable(e)
		return intent, true
	}
	if len(sites) > 0 && !enabled {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Apps on your cloud server are not available yet", wizardRunDetails(
				"modern_cloud_placement_unavailable", false, "Review the distribution again",
				"This distribution puts an app on your cloud server, which is not available yet. Nothing was changed."))
		return intent, true
	}
	allowed := layoutadvice.CloudDataWorkloads(view)
	for _, id := range intent.CloudDataConsent {
		if !enabled || !allowed[id] || sites[id] == "" {
			details := wizardRunDetails("cloud_data_consent_unexpected", false, "Review the distribution again",
				"Consent to keep data on your cloud server was given for an app the distribution does not put there. Nothing was changed.")
			details["workload"] = id
			_ = httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "Cloud data consent does not match the distribution", details)
			return intent, true
		}
	}
	if len(sites) > 0 {
		intent.WorkloadSites = sites
	}
	return intent, false
}

// cloudPlacementRefusal answers the typed refusals of a Cloud placement:
// StackKits' missing consent, a release without the flags and a consented
// binding that already lives on another site. Nothing was written.
func cloudPlacementRefusal(e *httpx.Event, err error) bool {
	var consent *specv2.CloudDataConsentRequiredError
	var conflict *specv2.CloudDataBindingConflictError
	switch {
	case errors.As(err, &consent):
		details := wizardRunDetails("cloud_data_consent_required", false, "Review the distribution again",
			"An app would keep its data on your cloud server without your consent. Nothing was changed.")
		details["workload"] = consent.Workload
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Consent to keep data on your cloud server is missing", details)
	case errors.Is(err, specv2.ErrCloudPlacementReleaseRequired):
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Apps on your cloud server need a newer StackKits release", wizardRunDetails(
			"modern_cloud_placement_release_required", false, "Review the distribution again",
			"This Homelab's StackKits release cannot place apps on your cloud server yet. Nothing was changed."))
	case errors.As(err, &conflict):
		details := wizardRunDetails("cloud_data_binding_conflict", false, "Review the distribution again",
			"This app's data is already kept on another server, so it cannot move to your cloud server here. Nothing was changed.")
		details["binding"] = conflict.Binding
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The app's data already lives elsewhere", details)
	default:
		return false
	}
	return true
}
