package stacks

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// wizardRunProjectionWriteBudget bounds the response write for the persisting
// wizard run. Projection and validation run up to two pinned-CLI calls with a
// 2-minute timeout each (pkg/specv2), which exceeds the server-wide 60s write
// timeout; without this bounded extension a slow but successful run is
// disconnected after the side effects already began. The client abort budget
// (app/src/lib/api/wizardRuns.ts) must stay above this value.
const wizardRunProjectionWriteBudget = 5 * time.Minute

func (h wizardRunHandlers) createWizardRun(e *httpx.Event) error {
	_ = httpx.ExtendWriteDeadline(e.Response, wizardRunProjectionWriteBudget)
	ownerID, tenantID, callerErr := wizardRunCaller(e)
	if callerErr != nil {
		return callerErr
	}
	if h.crud.stackStore == nil || h.crud.homelabStore == nil || h.wizardRuns == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Wizard runs require the Postgres control plane", wizardRunDetails(
				"wizard_runs_require_control_plane", false,
				"Control plane unavailable",
				"Wizard runs persist through the Postgres control plane, which is not configured on this instance.",
			))
	}
	run, answered, openErr := h.openWizardRun(e, tenantID, ownerID)
	if answered {
		return openErr
	}
	requestedMode := run.request.Intent.KitAssignment.Mode
	if handled := h.replayWizardRunFromLedger(e, run); handled {
		return nil
	}
	if handled := h.prepareAdmittedWizardRun(e, run); handled {
		return nil
	}
	if refused, err := h.admitWizardManagedRun(e, run, ownerID); refused {
		return err
	}
	if h.refuseNewWikiWithoutAdmission(e, run) {
		return nil
	}
	if handled := h.reserveWizardRun(e, run); handled {
		return nil
	}
	if len(run.blockedCapabilities) > 0 {
		return h.persistBlockedWizardRun(e, run)
	}
	e.Request = e.Request.WithContext(wikiInstallContext(e, ownerID, tenantID))
	return h.dispatchWizardRun(e, run, requestedMode)
}

// wizardRunCaller resolves the signed-in owner and the tenant the run belongs to.
func wizardRunCaller(e *httpx.Event) (string, string, error) {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return "", "", authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.wizard.runs.create")
	if tenantErr != nil {
		return "", "", tenantErr
	}
	return ownerID, tenantID, nil
}

// openWizardRun decodes and admits the request and builds the run state. When
// answered is true the response is already decided and err is the handler's
// return value.
func (h wizardRunHandlers) openWizardRun(e *httpx.Event, tenantID, ownerID string) (run *wizardRunState, answered bool, err error) {
	request, requestedIntent, intentAdjustments, ok := h.decodeWizardRun(e)
	if !ok {
		return nil, true, nil
	}
	if handled := h.admitModernFounding(e, ownerID, request); handled {
		return nil, true, nil
	}
	// The connect-remote target of an agent's request is one a model named,
	// not one the person entered: nothing is stored, queued or connected
	// (platform-x21l30). The person enters it in the wizard; the other
	// transports open no SSH and stay as they are.
	if wizardRunTransport(request) == specv2.TransportConnectRemote && preenrollment.AgentCall(e.Request.Context()) {
		return nil, true, preenrollment.Refuse(e)
	}
	key := createStackIdempotencyKey(e)
	if refused, refusal := refuseWizardRunIdempotencyKey(e, request, key); refused {
		return nil, true, refusal
	}
	run = &wizardRunState{
		runID:             uuid.NewString(),
		tenantID:          tenantID,
		ownerID:           ownerID,
		request:           request,
		requestedIntent:   requestedIntent,
		intentAdjustments: intentAdjustments,
		requestHash:       wizardRunRequestHash(wizardRunRequestWithIntent(request, requestedIntent)),
		key:               key,
	}
	if key != "" {
		// Bind the run identity to the existing tenant/owner/attempt key even
		// when an interrupted first delivery cannot write its failure ledger.
		run.runID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("wizard-run:"+deterministicStackID(tenantID, ownerID, key))).String()
	}
	return run, false, nil
}

func refuseWizardRunIdempotencyKey(e *httpx.Event, request wizardRunRequest, key string) (bool, error) {
	if len(key) > 256 {
		return true, httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"X-Idempotency-Key must not exceed 256 characters", wizardRunDetails(
				"wizard_idempotency_key_invalid", false,
				"Idempotency-Key too long",
				"Use an Idempotency-Key of at most 256 characters.",
			))
	}
	if wizardRunTransport(request) == specv2.TransportHypervisor && key == "" {
		return true, httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "Hypervisor provisioning requires an Idempotency-Key", nil)
	}
	return false, nil
}

// prepareAdmittedWizardRun admits the catalog choices and prepares the run. It
// reports whether the response is already written.
func (h wizardRunHandlers) prepareAdmittedWizardRun(e *httpx.Event, run *wizardRunState) bool {
	// A reservation already admitted these exact wishes. Resume it even if
	// today's catalog retired their profile. Executable workloads still
	// have to bind against today's catalog before preparation.
	sameAttempt := run.priorFailed != nil && run.priorFailed.RequestSHA256 == run.requestHash
	if !admitWizardCatalogChoices(e, &run.request.Intent, sameAttempt) {
		return true
	}
	run.explicitIntent = run.request.Intent
	if handled := h.prepareWizardRun(e, run); handled {
		return true
	}
	return refuseModernLocalOnly(e, run.request)
}

func (h wizardRunHandlers) dispatchWizardRun(e *httpx.Event, run *wizardRunState, mode string) error {
	switch mode {
	case wizardRunKindJoin:
		return h.runWizardJoin(e, run)
	case wizardRunKindExtend:
		return h.runWizardExtend(e, run)
	default:
		return h.runWizardFound(e, run)
	}
}

// admitWizardManagedRun applies the managed provider rules of a run, in order.
// The first refusal answers the request.
func (h wizardRunHandlers) admitWizardManagedRun(e *httpx.Event, run *wizardRunState, ownerID string) (bool, error) {
	stored := storedWizardManagedSelection(run)
	if refused, err := h.refuseWizardManagedRequestShape(e, run); refused {
		return true, err
	}
	if refused, err := reconcileResumedWizardManaged(e, run, stored); refused {
		return true, err
	}
	if refused, err := refuseWizardCloudWithoutProvider(e, run); refused {
		return true, err
	}
	if refused, err := h.admitWizardManagedOrder(e, run); refused {
		return true, err
	}
	if refused, err := admitWizardPhotoBackend(e, run); refused {
		return true, err
	}
	if refused, err := h.admitWizardManagedEntitlement(e, run); refused {
		return true, err
	}
	if h.crud.runtimeFeatures != nil {
		enabled, flagErr := h.crud.runtimeFeatures.IsEnabled(e.Request.Context(), "ionos_standard_photo_memory", ownerID)
		run.ionosMemoryEnabled = flagErr == nil && enabled
	}
	return h.admitWizardServerFit(e, run, ownerID)
}

// wizardManagedSelection is the managed server a resumed founding run already chose.
type wizardManagedSelection struct {
	providerID string
	offeringID string
	region     string
}

func wizardStackRuntimeValue(stack *controlplane.Stack, key string) string {
	return firstNonEmpty(
		fieldString(stack.RuntimeSummary, key),
		fieldString(stack.Config, key),
		runtimeStringFromConfig(stack.Config, key),
	)
}

func storedWizardManagedSelection(run *wizardRunState) wizardManagedSelection {
	if run.resumeStack == nil || run.request.Intent.KitAssignment.Mode != wizardRunKindFound {
		return wizardManagedSelection{}
	}
	stored := wizardManagedSelection{
		providerID: wizardStackRuntimeValue(run.resumeStack, "provider_id"),
		offeringID: wizardStackRuntimeValue(run.resumeStack, "runtime_offering_id"),
		region:     wizardStackRuntimeValue(run.resumeStack, "provider_region"),
	}
	if stored.providerID == monthlyruntime.ProviderIONOS && stored.region != "" {
		// A deployment can have recorded a place no server is built in.
		stored.region = monthlyruntime.NormalizeIONOSDatacenter(stored.region)
	}
	if stored.offeringID == "" && stored.providerID != "" {
		stored.offeringID = string(monthlyruntime.DefaultOfferingID())
	}
	return stored
}

func (h wizardRunHandlers) refuseWizardManagedRequestShape(e *httpx.Event, run *wizardRunState) (bool, error) {
	if managed := run.request.Managed; managed != nil && managed.RunLifetime != nil {
		if !h.cfg.DeploymentMode.IsSaaS() || managed.RunLifetime.Validate() != nil || wizardRunTransport(run.request) != specv2.TransportKombifyCloud || run.request.Intent.KitAssignment.Mode != wizardRunKindFound {
			return true, httpx.BadRequest(e, "run_lifetime requires a new hosted managed deployment and a bounded lifetime")
		}
	}
	if managed := run.request.Managed; managed != nil && (strings.TrimSpace(managed.ProviderID) != managed.ProviderID || strings.TrimSpace(managed.RuntimeOfferingID) != managed.RuntimeOfferingID) {
		return true, httpx.BadRequest(e, "Managed provider and offering must use canonical identifiers")
	}
	return false, nil
}

func refuseWizardResumeChange(e *httpx.Event, message, title, body string) (bool, error) {
	return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
		message, wizardRunDetails("wizard_resume_managed_conflict", false, title, body))
}

// reconcileResumedWizardManaged keeps a resumed founding run on the managed
// server its existing deployment already uses.
func reconcileResumedWizardManaged(e *httpx.Event, run *wizardRunState, stored wizardManagedSelection) (bool, error) {
	if run.resumeStack == nil || run.request.Intent.KitAssignment.Mode != wizardRunKindFound || stored.providerID == "" {
		return false, nil
	}
	if wizardRunTransport(run.request) != specv2.TransportKombifyCloud {
		return refuseWizardResumeChange(e, "Resumed managed deployment cannot change provisioning transport",
			"Deployment transport mismatch",
			"Retry with the same managed provider and offering as the existing deployment.")
	}
	if managed := run.request.Managed; managed != nil {
		return adoptStoredWizardManaged(e, managed, stored)
	}
	run.request.Managed = &wizardRunManagedParams{
		ProviderID:        stored.providerID,
		RuntimeOfferingID: stored.offeringID,
		ProviderRegion:    stored.region,
	}
	if datacenter := wizardStackRuntimeValue(run.resumeStack, "ionos_datacenter"); datacenter != "" {
		run.request.Managed.IONOSDatacenter = monthlyruntime.NormalizeIONOSDatacenter(datacenter)
	}
	return false, nil
}

func adoptStoredWizardManaged(e *httpx.Event, managed *wizardRunManagedParams, stored wizardManagedSelection) (bool, error) {
	if managed.ProviderID != "" && managed.ProviderID != stored.providerID {
		return refuseWizardResumeChange(e, "Resumed managed deployment cannot change provider",
			"Deployment provider mismatch",
			"Retry with the same provider and offering as the existing deployment.")
	}
	if managed.RuntimeOfferingID != "" && stored.offeringID != "" && managed.RuntimeOfferingID != stored.offeringID {
		return refuseWizardResumeChange(e, "Resumed managed deployment cannot change offering",
			"Deployment offering mismatch",
			"Retry with the same provider and offering as the existing deployment.")
	}
	managed.ProviderID = stored.providerID
	managed.RuntimeOfferingID = stored.offeringID
	if managed.ProviderRegion == "" {
		managed.ProviderRegion = stored.region
	}
	requested, requestedErr := monthlyruntime.CanonicalOrderRegion(stored.providerID, managed.ProviderRegion)
	existing, existingErr := monthlyruntime.CanonicalOrderRegion(stored.providerID, stored.region)
	if requestedErr == nil && existingErr == nil && requested != existing {
		return refuseWizardResumeChange(e, "Resumed managed deployment cannot change location",
			"Deployment location mismatch",
			"Retry with the same location as the existing deployment.")
	}
	return false, nil
}

func refuseWizardCloudWithoutProvider(e *httpx.Event, run *wizardRunState) (bool, error) {
	if wizardRunTransport(run.request) == specv2.TransportKombifyCloud &&
		(run.request.Managed == nil || strings.TrimSpace(run.request.Managed.ProviderID) == "") {
		return true, httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Managed provider selection is required", wizardRunDetails(
				"wizard_managed_provider_required", false,
				"Select a managed provider",
				"Choose a managed provider before starting this managed deployment.",
			))
	}
	return false, nil
}

// admitWizardManagedOrder admits the ordered location and fills the default offering.
func (h wizardRunHandlers) admitWizardManagedOrder(e *httpx.Event, run *wizardRunState) (bool, error) {
	if managed := run.request.Managed; managed != nil {
		region, err := monthlyruntime.AdmitOrder(managed.ProviderID, managed.ProviderRegion, managed.IONOSDatacenter,
			middleware.EUResidencyOnly(e.Request.Context(), !h.cfg.DeploymentMode.IsSaaS()))
		if errors.Is(err, monthlyruntime.ErrOrderOutsideEU) {
			return true, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
				"This account can only have servers inside the European Union", wizardRunDetails(
					monthlyruntime.OrderOutsideEUReason, false,
					"Choose a location in the EU",
					"The data protection settings of this account keep servers inside the European Union.",
				))
		}
		if err != nil {
			return true, httpx.BadRequest(e, "The provider creates no managed servers in the selected location")
		}
		if managed.ProviderID != monthlyruntime.ProviderIONOS {
			managed.ProviderRegion = region
		}
	}
	if managed := run.request.Managed; managed != nil && strings.TrimSpace(managed.RuntimeOfferingID) == "" {
		managed.RuntimeOfferingID = string(monthlyruntime.DefaultOfferingID())
	}
	return false, nil
}

// admitWizardPhotoBackend refuses a non-canonical photo backend and an Ente
// Photos founding run the pinned catalog cannot install.
func admitWizardPhotoBackend(e *httpx.Event, run *wizardRunState) (bool, error) {
	if backend, ok := run.request.Intent.UseCaseSettings["photos"]["backend"].(string); ok && backend != strings.TrimSpace(backend) {
		return true, httpx.BadRequest(e, "Photo backend must use a canonical identifier")
	}
	backend, _ := run.request.Intent.UseCaseSettings["photos"]["backend"].(string)
	if !wizardFoundsEntePhotosOnStandardIONOS(run, backend) {
		return false, nil
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The photo catalog is unavailable", nil)
	}
	photos, ok := catalog.FindUseCase("photos")
	_, installable := photos.InstallingAlternative(backend)
	if !ok || !installable {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeValidation, "Ente Photos is not yet available for installation", map[string]any{
			detailsKeyReasonCode:      "photo_backend_unavailable",
			detailsKeyRefusalClass:    unifier.RefusalClassUnsupportedRuntime,
			detailsKeyChoicesRetained: true,
			detailsKeyRequestedIntent: run.request.Intent,
			detailsKeyRetryable:       false,
		})
	}
	return false, nil
}

func wizardFoundsEntePhotosOnStandardIONOS(run *wizardRunState, backend string) bool {
	return backend == "ente-photos" && run.resumeStack == nil && slices.Contains(run.request.Intent.Goals, "photos") &&
		run.request.Intent.KitAssignment.Mode == wizardRunKindFound && run.request.Managed != nil &&
		run.request.Managed.ProviderID == "ionos" && run.request.Managed.RuntimeOfferingID == "monthly-runtime-standard"
}

func (h wizardRunHandlers) admitWizardManagedEntitlement(e *httpx.Event, run *wizardRunState) (bool, error) {
	managed := run.request.Managed
	if managed == nil {
		return false, nil
	}
	providerID := strings.TrimSpace(managed.ProviderID)
	offeringID := strings.TrimSpace(managed.RuntimeOfferingID)
	if offeringID == "" {
		offeringID = string(monthlyruntime.DefaultOfferingID())
	}
	lane := monthlyruntime.DeploymentLaneFromMode(h.crud.deploymentMode)
	decision := monthlyruntime.EvaluateManagedRuntimeCreateEntitlement(e.Request.Context(), h.crud.runtimeFeatures, run.ownerID, lane, providerID, offeringID)
	if !decision.Denied {
		return false, nil
	}
	details := decision.Details()
	if refusalClass, _ := details[detailsKeyRefusalClass].(string); refusalClass == "" {
		details[detailsKeyRefusalClass] = unifier.RefusalClassEntitlement
	}
	details["runtime_offering_id"] = offeringID
	if lane != "" {
		details["deployment_lane"] = string(lane)
	}
	details[detailsKeyChoicesRetained] = true
	details[detailsKeyRequestedIntent] = run.request.Intent
	return true, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, decision.Message, details)
}

// admitWizardServerFit recomputes the fit of the selected server package at
// admission without relying on client-supplied capacity or a preview.
func (h wizardRunHandlers) admitWizardServerFit(e *httpx.Event, run *wizardRunState, ownerID string) (bool, error) {
	managed := run.request.Managed
	if managed == nil || run.request.Intent.KitAssignment.Mode != wizardRunKindFound || managed.ProviderID == "" {
		return false, nil
	}
	lane := monthlyruntime.DeploymentLaneFromMode(h.crud.deploymentMode)
	checkHardwareFit := run.ionosMemoryEnabled
	if h.crud.runtimeFeatures != nil {
		enabled, flagErr := h.crud.runtimeFeatures.IsEnabled(e.Request.Context(), "server_hardware_fit", ownerID)
		checkHardwareFit = checkHardwareFit || (flagErr == nil && enabled)
	}
	if !checkHardwareFit && lane != monthlyruntime.DeploymentLaneSaaS {
		return false, nil
	}
	fit := evaluateWizardServerFit(e, run, managed, lane)
	if fit == nil || fit.Status != unifier.FitStatusDoesNotFit {
		return false, nil
	}
	if refused, err := refuseWizardFitEntitlement(e, run.request.Intent, managed.ProviderID, lane, fit); refused {
		return true, err
	}
	if !checkHardwareFit {
		return false, nil
	}
	return true, refuseWizardHardwareFit(e, run.request.Intent, fit)
}

func evaluateWizardServerFit(e *httpx.Event, run *wizardRunState, managed *wizardRunManagedParams, lane monthlyruntime.DeploymentLane) *core.WizardServerFit {
	ionosMemoryForFit := run.ionosMemoryEnabled
	if run.resumeStack != nil && wizardStackRuntimeValue(run.resumeStack, "admitted_provider_package") == "Memory Cube S" {
		ionosMemoryForFit = true
	}
	intent := run.request.Intent
	offeringID := firstNonEmpty(strings.TrimSpace(managed.RuntimeOfferingID), string(monthlyruntime.DefaultOfferingID()))
	allowedOfferings := monthlyruntime.AllowedOfferingsForRequest(e.Request.Context(), lane, managed.ProviderID)
	return unifier.EvaluateServerFit(core.WizardRecommendationRequest{
		KitSlug:                    intent.KitAssignment.KitSlug,
		DeploymentLane:             string(lane),
		ProviderID:                 managed.ProviderID,
		RuntimeOfferingID:          offeringID,
		ServerFit:                  &core.WizardServerFitRequest{ProviderID: managed.ProviderID, OfferingID: offeringID, Source: "managed"},
		IONOSMemoryEnabled:         ionosMemoryForFit,
		AllowedOfferings:           allowedOfferings,
		OfferingEntitlementChecked: true,
		Goals:                      intent.Goals,
		Services:                   run.request.Services,
		UseCaseSettings:            intent.UseCaseSettings,
		UseCaseCapabilities:        intent.UseCaseCapabilities,
	}, unifier.WizardRecommendationInventory{})
}

// refuseWizardFitEntitlement answers a misfit that only a higher plan's
// offering would resolve.
func refuseWizardFitEntitlement(e *httpx.Event, intent specv2.WizardIntent, providerID string, lane monthlyruntime.DeploymentLane, fit *core.WizardServerFit) (bool, error) {
	if fit.RefusalClass != unifier.RefusalClassEntitlement {
		return false, nil
	}
	for _, deficit := range fit.Deficits {
		if deficit.Code != "entitlement_required" {
			continue
		}
		decision := monthlyruntime.EvaluateManagedRuntimeOfferingEntitlement(e.Request.Context(), lane, providerID, deficit.Module)
		if decision.ReasonCode == monthlyruntime.EntitlementReasonOfferingTierRequired {
			details := decision.Details()
			details["runtime_offering_id"] = deficit.Module
			details["deployment_lane"] = lane
			details[detailsKeyChoicesRetained] = true
			details[detailsKeyRequestedIntent] = intent
			details["server_fit"] = fit
			return true, httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, decision.Message, details)
		}
	}
	return false, nil
}

func refuseWizardHardwareFit(e *httpx.Event, intent specv2.WizardIntent, fit *core.WizardServerFit) error {
	refusalClass := fit.RefusalClass
	if refusalClass == "" {
		refusalClass = unifier.RefusalClassHardwareFit
	}
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeValidation, "Selected workloads exceed the selected server package", map[string]any{
		detailsKeyReasonCode:      "server_hardware_incompatible",
		detailsKeyRefusalClass:    refusalClass,
		detailsKeyChoicesRetained: true,
		detailsKeyRequestedIntent: intent,
		detailsKeyRetryable:       false,
		"server_fit":              fit,
	})
}
