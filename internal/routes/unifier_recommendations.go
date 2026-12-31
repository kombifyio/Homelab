package routes

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	kscore "github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

func (api *UnifierAPI) handleRecommendations(e *httpx.Event) error {
	ownerID, err := requireUnifierAuth(e)
	if err != nil {
		return err
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.unifier.recommendations")
	if tenantErr != nil {
		return tenantErr
	}
	body, tooLarge, readErr := readRequestBodyLimited(e.Request.Body, maxUnifierRequestBodyBytes)
	if readErr != nil {
		return httpx.BadRequest(e, "failed to read recommendation request")
	}
	if tooLarge {
		return httpx.Error(e, http.StatusRequestEntityTooLarge, ksapi.ErrCodeBadRequest, "request body exceeds size limit", nil)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return httpx.BadRequest(e, "recommendation request cannot be empty")
	}

	var envelope struct {
		kscore.WizardRecommendationRequest
		SmartHomeContext  specv2.SmartHomeContext `json:"smart_home_context,omitempty"`
		SmartHomeSettings map[string]any          `json:"smart_home_settings,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&envelope); decodeErr != nil {
		return httpx.BadRequest(e, "invalid recommendation request: "+decodeErr.Error())
	}
	var trailing any
	if decodeErr := decoder.Decode(&trailing); decodeErr != io.EOF {
		if decodeErr == nil {
			return httpx.BadRequest(e, "recommendation request must contain one JSON object")
		}
		return httpx.BadRequest(e, "invalid recommendation request: "+decodeErr.Error())
	}
	request := envelope.WizardRecommendationRequest
	request.LANReachable = envelope.SmartHomeContext.LANReachable
	// A recommendation never preselects a use case this person cannot
	// receive in full (jobs.UnofferedUseCases); the catalog does not offer it.
	// An unreadable catalog still withholds the Wiki itself.
	offerCatalog, _ := stackkitrelease.ResolveUseCaseCatalog()
	wikiEnabled := features.ManagedWikiInstallEnabled(e.Request.Context(), ownerID, tenantID)
	unoffered := jobs.UnofferedUseCases(offerCatalog, wikiEnabled)
	request.AvailableGoals = slices.DeleteFunc(slices.Clone(request.AvailableGoals), func(goal string) bool {
		return slices.Contains(unoffered, strings.ToLower(strings.TrimSpace(goal)))
	})
	modernFounding := false
	if api.features != nil {
		if memoryEnabled, flagErr := api.features.IsEnabled(e.Request.Context(), "ionos_standard_photo_memory", ownerID); flagErr == nil {
			request.IONOSMemoryEnabled = memoryEnabled
		}
		if enabled, flagErr := api.features.IsEnabled(e.Request.Context(), features.ModernHomelabFounding, ownerID); flagErr == nil {
			modernFounding = enabled
		}
	}
	existingServerID := strings.TrimSpace(request.ExistingServerID)
	if existingServerID == "" && request.ServerFit != nil {
		existingServerID = strings.TrimSpace(request.ServerFit.ServerID)
	}
	serverLane := monthlyruntime.DeploymentLaneFromMode(api.deploymentMode)
	showHardwareFit := request.IONOSMemoryEnabled
	if request.ServerFit != nil {
		source := strings.ToLower(strings.TrimSpace(request.ServerFit.Source))
		isManagedFit := strings.TrimSpace(request.ServerFit.ProviderID) != "" ||
			strings.TrimSpace(request.ServerFit.OfferingID) != "" ||
			source == "managed" ||
			source == "managed-runtime"
		if !isManagedFit && source != "" && existingServerID == "" {
			request.OwnServerTarget = true
		}
		fitEnabled := false
		if api.features != nil {
			var err error
			fitEnabled, err = api.features.IsEnabled(e.Request.Context(), "server_hardware_fit", ownerID)
			if err != nil {
				fitEnabled = false
			}
		}
		showHardwareFit = showHardwareFit || fitEnabled
		if !showHardwareFit && (serverLane != monthlyruntime.DeploymentLaneSaaS || strings.TrimSpace(request.ServerFit.ProviderID) == "") {
			if existingServerID != "" && strings.TrimSpace(request.ExistingServerID) == "" {
				request.ExistingServerID = existingServerID
			}
			request.ServerFit = nil
		}
	}
	if validationErr := validateWizardRecommendationRequest(request); validationErr != "" {
		return httpx.BadRequest(e, validationErr)
	}
	if serverLane != "" {
		request.DeploymentLane = string(serverLane)
	} else {
		request.DeploymentLane = ""
	}
	if (request.ServerFit != nil && strings.TrimSpace(request.ServerFit.ProviderID) != "") ||
		(serverLane == monthlyruntime.DeploymentLaneSaaS && strings.TrimSpace(request.ProviderID) != "") {
		request.LANReachable = false
	}
	entitlementProviderID := ""
	if request.ServerFit != nil {
		entitlementProviderID = strings.TrimSpace(request.ServerFit.ProviderID)
	}
	if entitlementProviderID == "" {
		entitlementProviderID = strings.TrimSpace(request.ProviderID)
	}
	allowedOfferings := monthlyruntime.AllowedOfferingsForRequest(e.Request.Context(), serverLane, entitlementProviderID)
	request.AllowedOfferings = allowedOfferings
	request.OfferingEntitlementChecked = true
	request.AllYouNeedEntitled = slices.Contains(allowedOfferings, "monthly-runtime-premium")
	if serverLane == monthlyruntime.DeploymentLaneSaaS {
		admitted := make([]string, 0, 3)
		var featureChecker monthlyruntime.FeatureChecker
		if api.features != nil {
			featureChecker = api.features
		}
		for _, pid := range monthlyruntime.DefaultProviderOrder("") {
			if decision := monthlyruntime.EvaluateManagedRuntimeEntitlement(e.Request.Context(), featureChecker, ownerID, pid); !decision.Denied {
				admitted = append(admitted, pid)
			}
		}
		request.AdmittedProviders = admitted
		request.ProviderAdmissionChecked = true
	} else if serverLane == "" {
		request.AdmittedProviders = []string{}
		request.ProviderAdmissionChecked = true
	}

	inventory, unassigned, inventoryErr := api.fetchRecommendationInventory(e.Request.Context(), tenantID, ownerID, existingServerID)
	if inventoryErr != nil {
		// The recommendation remains a useful answer when registry evidence is
		// unavailable, but the authority must expose the degraded state instead
		// of silently treating an empty list as a healthy inventory.
		inventory.State = "unavailable"
	}
	authority := api.recommendations
	if authority == nil {
		var catalog unifier.StackKitCatalog
		if api.engine != nil {
			catalog = api.engine
		}
		authority = unifier.NewWizardRecommendationAuthority(catalog)
	}
	disclosure, disclosureUpdatedAt := api.loadSelfDisclosure(e.Request.Context(), tenantID, ownerID)
	response := authority.Recommend(unifier.WizardRecommendationEvaluation{
		Request:                 request,
		TenantID:                tenantID,
		OwnerID:                 ownerID,
		Inventory:               inventory,
		SelfDisclosure:          disclosure,
		SelfDisclosureUpdatedAt: disclosureUpdatedAt,
		ModernFoundingEnabled:   modernFounding,
	})
	if !showHardwareFit && response.ServerFit != nil && response.ServerFit.RefusalClass != unifier.RefusalClassEntitlement {
		response.ServerFit = nil
	}
	if len(unoffered) > 0 {
		for id, starter := range response.ProStarters {
			starter.StartsWith = slices.DeleteFunc(slices.Clone(starter.StartsWith), func(goal string) bool {
				return slices.Contains(unoffered, strings.ToLower(strings.TrimSpace(goal)))
			})
			starter.DeferredGoals = slices.DeleteFunc(slices.Clone(starter.DeferredGoals), func(goal string) bool {
				return slices.Contains(unoffered, strings.ToLower(strings.TrimSpace(goal)))
			})
			response.ProStarters[id] = starter
		}
	}
	needsMemoryCheck := response.ServerFit != nil && response.ServerFit.Template == "Memory Cube S"
	if !needsMemoryCheck {
		for _, starter := range response.ProStarters {
			if starter.Fit != nil && starter.Fit.Template == "Memory Cube S" {
				needsMemoryCheck = true
				break
			}
		}
	}
	if needsMemoryCheck && (api.memoryAvailability == nil || api.memoryAvailability.IONOSStandardMemoryAvailable(e.Request.Context()) != nil) {
		if response.ServerFit != nil && response.ServerFit.Template == "Memory Cube S" {
			markMemoryCubeSPending(response.ServerFit)
		}
		for id, starter := range response.ProStarters {
			if starter.Fit != nil && starter.Fit.Template == "Memory Cube S" {
				markMemoryCubeSPending(starter.Fit)
				starter.RecommendedFull = false
				starter.RequiresConfirmation = true
				if !slices.Contains(starter.ConfirmationReasons, "provider_package_unavailable") {
					starter.ConfirmationReasons = append(starter.ConfirmationReasons, "provider_package_unavailable")
				}
				response.ProStarters[id] = starter
			}
		}
	}
	if response.ServerFit != nil && response.ServerFit.ProviderID != "" && api.features != nil {
		decision := monthlyruntime.EvaluateManagedRuntimeEntitlement(e.Request.Context(), api.features, ownerID, response.ServerFit.ProviderID)
		if decision.Denied {
			if response.ServerFit.RefusalClass == "" {
				response.ServerFit.RefusalClass = unifier.RefusalClassEntitlement
			}
			hasAdvisory := false
			for _, adv := range response.ServerFit.Advisories {
				if adv.Code == "entitlement_required" {
					hasAdvisory = true
					break
				}
			}
			if !hasAdvisory {
				response.ServerFit.Advisories = append(response.ServerFit.Advisories, kscore.WizardServerFitFact{Code: "entitlement_required"})
			}
		}
	}
	found, err := detectExistingServerApps(e.Request.Context(), api.servers, api.services, tenantID, ownerID, existingServerID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "unifier_recommendations.detected_apps", err)
	}
	search := ""
	if existingServerID != "" {
		search = found.search(err)
	}
	undecided := false
	var smartHome *specv2.SmartHomeRecommendation
	settings := request.UseCaseSettings
	for _, goal := range request.Goals {
		if goal == "smart-home" {
			smartHomeSettings := envelope.SmartHomeSettings
			if len(smartHomeSettings) == 0 {
				smartHomeSettings = settings["smart-home"]
			} else {
				// Use the very same values for advice and the card. Do not
				// change the original request or any other use case.
				settings = make(map[string]map[string]any, len(request.UseCaseSettings)+1)
				maps.Copy(settings, request.UseCaseSettings)
				settings["smart-home"] = smartHomeSettings
			}
			smartHomeCtx := applyDetectedSmartHomeContext(envelope.SmartHomeContext, smartHomeSettings, found.Apps, found.Linked)
			// Neither a finding nor its absence answers for the person.
			undecided = specv2.WantsHomeAssistant(request.Goals, smartHomeSettings) && !specv2.HomeAssistantOriginChosen(smartHomeSettings)
			if !undecided {
				value := specv2.RecommendSmartHome(smartHomeCtx, smartHomeSettings)
				smartHome = &value
			}
			break
		}
	}
	// Reuse the offered catalog and the read-only authoring selection. No
	// CLI invocation, draft update or installation is needed for a card.
	preview := specv2.PreviewGoalSelection(specv2.WizardIntent{
		Goals: request.Goals, UseCaseSettings: settings, UseCaseCapabilities: request.UseCaseCapabilities,
	}, jobs.OfferedUseCaseCatalog(offerCatalog, wikiEnabled), existingServerID != "" && !unassigned)
	if undecided && preview != nil {
		if _, offered := preview.Goals["smart-home"]; offered {
			preview.Goals["smart-home"] = specv2.GoalPreview{Status: "decision"}
		}
	}
	return httpx.Success(e, http.StatusOK, struct {
		kscore.WizardRecommendationResponse
		SetupPreview         *specv2.GoalSelectionPreview    `json:"setup_preview,omitempty"`
		SmartHome            *specv2.SmartHomeRecommendation `json:"smart_home_recommendation,omitempty"`
		DetectedExistingApps []DetectedExistingApp           `json:"detected_existing_apps,omitempty"`
		ExistingAppSearch    string                          `json:"existing_app_search,omitempty"`
	}{response, preview, smartHome, found.Apps, search})
}

func validateWizardRecommendationRequest(request kscore.WizardRecommendationRequest) string {
	if request.ConcurrentWorkloads < 0 || request.ConcurrentWorkloads > 2 {
		return "concurrent_workloads must be 1 or 2 when specified"
	}
	if len(request.Goals) > 32 {
		return "at most 32 goals may be assessed"
	}
	if host := request.ServerCapacity; host != nil && (host.RAMMB <= 0 || host.RAMMB > 1048576 || host.CPUCores < 0 || host.CPUCores > 1024 || host.DiskGB < 0 || host.DiskGB > 1048576) {
		return "server_capacity must contain a positive bounded ram_mb and non-negative cpu_cores and disk_gb"
	}
	if fit := request.ServerFit; fit != nil {
		provider, offering, server := strings.TrimSpace(fit.ProviderID), strings.TrimSpace(fit.OfferingID), strings.TrimSpace(fit.ServerID)
		source := strings.ToLower(strings.TrimSpace(fit.Source))
		managed := provider != "" || offering != ""
		ownedSource := source == "guard" || source == "ssh" || source == "substrate" || source == "install-command" || source == "existing"
		if managed {
			if provider == "" || offering == "" || server != "" || fit.ObservedCapacity != nil {
				return "server_fit requires either provider_id and offering_id or an owned server target"
			}
		} else if server == "" && !ownedSource {
			return "server_fit requires either provider_id and offering_id or server_id"
		}
		if obs := fit.ObservedCapacity; obs != nil {
			if obs.CPUCores < 0 || obs.CPUCores > 1024 || obs.MemoryMB < 0 || obs.MemoryMB > 1048576 || obs.DiskGB < 0 || obs.DiskGB > 1048576 || obs.FreeDiskGB < 0 || obs.FreeDiskGB > 1048576 {
				return "server_fit observed_capacity must contain non-negative bounded cpu_cores, memory_mb, disk_gb and free_disk_gb"
			}
		}
	}
	if _, err := unifier.ResolveWizardStorageNeed(request.StorageNeed); err != nil {
		return err.Error()
	}
	if lane := strings.ToLower(strings.TrimSpace(request.DeploymentLane)); lane != "saas" && lane != "self-hosted" {
		return "deployment_lane must be saas or self-hosted"
	}
	if surface := strings.ToLower(strings.TrimSpace(request.Surface)); surface != "easy" && surface != "techie" {
		return "surface must be easy or techie"
	}
	return ""
}

func markMemoryCubeSPending(fit *kscore.WizardServerFit) {
	if fit == nil {
		return
	}
	fit.Status = unifier.FitStatusPending
	fit.PendingReason = "provider_package_unavailable"
	fit.RefusalClass = unifier.RefusalClassUnavailableProvider
	fit.Template, fit.SKU, fit.Location = "", "", ""
	fit.Specs = kscore.WizardServerFitSpecs{}
	fit.MemoryPeak = kscore.WizardMemoryPeak{Status: "unknown"}
	fit.Deficits = nil
	fit.Unknowns = append(fit.Unknowns, kscore.WizardServerFitFact{Code: "provider_package_unavailable"})
	fit.Recovery = &kscore.WizardServerFitRecovery{Action: "review_selection", ReasonCode: "provider_package_unavailable"}
}
