package unifier

import (
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func classifyFitRefusal(deficits []core.WizardServerFitFact) string {
	for _, fact := range deficits {
		switch fact.Code {
		case "photo_backend_unavailable", "profile_unsupported", "cpu_architecture", "cpu_microarchitecture":
			return RefusalClassUnsupportedRuntime
		}
	}
	return RefusalClassHardwareFit
}

func buildFitRecovery(
	catalog stackkitrelease.UseCaseCatalog,
	request core.WizardRecommendationRequest,
	fit *core.WizardServerFit,
	basePolicy wholeStackBasePolicy,
	footprints []stackkitrelease.WorkloadFootprint,
	inventory WizardRecommendationInventory,
) *core.WizardServerFitRecovery {
	primaryReason := "hardware_fit"
	deficitGoal := ""
	for _, fact := range fit.Deficits {
		if primaryReason == "hardware_fit" && fact.Code != "" {
			primaryReason = fact.Code
		}
		if deficitGoal == "" && fact.Goal != "" {
			deficitGoal = fact.Goal
		}
	}
	if fit.Status == FitStatusTight {
		primaryReason = "memory_peak"
	}
	if fit.RefusalClass == RefusalClassEntitlement {
		primaryReason = monthlyruntime.EntitlementReasonOfferingTierRequired
	}

	canResolveCapacityOrTier := fit.RefusalClass == "" || fit.RefusalClass == RefusalClassHardwareFit || fit.RefusalClass == RefusalClassEntitlement

	// 1. Check an allowed same-tier managed option across admitted providers
	// first when it retains all chosen functions without a tier upgrade.
	if fit.CapacityOrigin == CapacityOriginCatalogSKU && fit.ProviderID != "" && canResolveCapacityOrTier {
		if offering, pkg, ok := sameTierFittingManagedPackage(catalog, fit.ProviderID, fit.OfferingID, request, basePolicy, footprints); ok {
			action := "switch_offering"
			if pkg.ProviderID != fit.ProviderID {
				action = "switch_provider"
			}
			return &core.WizardServerFitRecovery{
				Action:           action,
				ReasonCode:       primaryReason,
				ProviderID:       pkg.ProviderID,
				OfferingID:       string(offering.ID),
				OfferingName:     offering.Name,
				OfferingSKU:      pkg.DisplaySKU(),
				OfferingMemoryMB: pkg.MemoryMB,
				Goal:             deficitGoal,
			}
		}
	}

	// 2. Offer a viable capable owned server in inventory without forcing a
	// commerce upgrade.
	if canResolveCapacityOrTier {
		if worker, ok := bestCapableOwnedWorker(request, fit.ServerID, inventory); ok {
			return &core.WizardServerFitRecovery{
				Action:     "use_owned_server",
				ReasonCode: primaryReason,
				ServerID:   firstNonEmptyRecommendation(worker.ServerID, worker.ID),
				ServerName: firstNonEmptyRecommendation(worker.Name, worker.ServerID, worker.ID),
				Goal:       deficitGoal,
			}
		}
	}

	// 3. For managed catalog SKUs with a hardware fit / tight / entitlement
	// verdict, suggest the smallest admitted and entitled larger (or standard)
	// package from the same provider that fits.
	if fit.CapacityOrigin == CapacityOriginCatalogSKU && fit.ProviderID != "" && canResolveCapacityOrTier {
		if !request.ProviderAdmissionChecked || slices.Contains(request.AdmittedProviders, fit.ProviderID) {
			if offering, pkg, ok := smallestFittingManagedPackage(catalog, fit.ProviderID, fit.OfferingID, request, basePolicy, footprints, true); ok {
				return &core.WizardServerFitRecovery{
					Action:           "switch_offering",
					ReasonCode:       primaryReason,
					ProviderID:       pkg.ProviderID,
					OfferingID:       string(offering.ID),
					OfferingName:     offering.Name,
					OfferingSKU:      pkg.DisplaySKU(),
					OfferingMemoryMB: pkg.MemoryMB,
					Goal:             deficitGoal,
				}
			}
		}
	}

	// 3b. When refused for offering-tier entitlement, ALWAYS surface an entitled
	// offering recovery (monthly-runtime-standard) before falling back to
	// profile or goal edits that would still 403 on the unentitled tier.
	if fit.RefusalClass == RefusalClassEntitlement && fit.CapacityOrigin == CapacityOriginCatalogSKU && fit.ProviderID != "" {
		if recovery, ok := entitledStandardOfferingRecovery(catalog, request, fit.ProviderID, fit.OfferingID, primaryReason, deficitGoal); ok {
			return recovery
		}
	}

	// 4. If full Photos (Immich) exceeds memory and a lighter catalog-admitted
	// Photos alternative (Immich Lite or Ente Photos) is available, offer
	// switching Photos to that lighter profile.
	if fit.RefusalClass != RefusalClassEntitlement && slices.Contains(request.Goals, "photos") {
		backend, _ := request.UseCaseSettings["photos"]["backend"].(string)
		if backend != "immich-lite" && backend != "ente-photos" {
			if photos, ok := catalog.FindUseCase("photos"); ok {
				if deficitGoal == "photos" || primaryReason == "selection_memory" || primaryReason == "memory" || primaryReason == "memory_peak" {
					for _, candidate := range []string{"ente-photos", "immich-lite"} {
						if _, installable := photos.InstallingAlternative(candidate); installable {
							return &core.WizardServerFitRecovery{
								Action:     "switch_profile",
								Profile:    candidate,
								Goal:       "photos",
								ReasonCode: primaryReason,
							}
						}
					}
				}
			}
		}
	}

	// 5. When multiple use cases are selected and one specific goal drives the
	// deficit, offer leaving out that single use case.
	if fit.RefusalClass != RefusalClassEntitlement && len(request.Goals) > 1 {
		targetGoal := deficitGoal
		if targetGoal == "" {
			targetGoal = heaviestGoal(catalog, footprints, request.Goals)
		}
		if targetGoal != "" {
			return &core.WizardServerFitRecovery{
				Action:     "omit_use_case",
				Goal:       targetGoal,
				ReasonCode: primaryReason,
			}
		}
	}

	// 6. Otherwise keep selection intact and guide the operator to review it.
	return &core.WizardServerFitRecovery{
		Action:     "review_selection",
		Goal:       deficitGoal,
		ReasonCode: primaryReason,
	}
}

func entitledStandardOfferingRecovery(
	catalog stackkitrelease.UseCaseCatalog,
	request core.WizardRecommendationRequest,
	currentProviderID, currentOfferingID, primaryReason, deficitGoal string,
) (*core.WizardServerFitRecovery, bool) {
	standardID := string(monthlyruntime.DefaultOfferingID())
	if currentOfferingID == standardID || !offeringAllowedInRequest(request, standardID) {
		return nil, false
	}
	offering, ok := monthlyruntime.OfferingByID(monthlyruntime.DefaultOfferingID())
	if !ok {
		return nil, false
	}
	providers := []string{currentProviderID}
	if request.ProviderAdmissionChecked {
		providers = []string{}
		if slices.Contains(request.AdmittedProviders, currentProviderID) {
			providers = append(providers, currentProviderID)
		}
		for _, pid := range request.AdmittedProviders {
			if pid != currentProviderID {
				providers = append(providers, pid)
			}
		}
	}
	for _, providerID := range providers {
		if strings.TrimSpace(providerID) == "" {
			continue
		}
		pkg, err := resolveManagedPackageForRequest(catalog, nil, request, providerID, standardID)
		if err != nil {
			continue
		}
		action := "switch_offering"
		if pkg.ProviderID != currentProviderID {
			action = "switch_provider"
		}
		return &core.WizardServerFitRecovery{
			Action:           action,
			ReasonCode:       primaryReason,
			ProviderID:       pkg.ProviderID,
			OfferingID:       string(offering.ID),
			OfferingName:     offering.Name,
			OfferingSKU:      pkg.DisplaySKU(),
			OfferingMemoryMB: pkg.MemoryMB,
			Goal:             deficitGoal,
		}, true
	}
	return nil, false
}

func offeringAllowedInRequest(request core.WizardRecommendationRequest, offeringID string) bool {
	trimmed := strings.TrimSpace(offeringID)
	if !request.OfferingEntitlementChecked && len(request.AllowedOfferings) == 0 {
		switch strings.ToLower(strings.TrimSpace(request.DeploymentLane)) {
		case wizardRecommendationDeploymentSaaS:
			return trimmed == string(monthlyruntime.DefaultOfferingID())
		case wizardRecommendationDeploymentSelfHosted:
			return true
		default:
			return false
		}
	}
	return slices.Contains(request.AllowedOfferings, trimmed)
}

func heaviestGoal(catalog stackkitrelease.UseCaseCatalog, footprints []stackkitrelease.WorkloadFootprint, goals []string) string {
	owners := workloadGoalOwners(catalog, footprints, goals)
	byGoal := map[string]float64{}
	for _, fp := range footprints {
		goal := owners[fp.Workload]
		if goal == "" {
			continue
		}
		byGoal[goal] += math.Max(fp.Reservation.RAMGB, fp.HostFloor.MinRAMGB)
	}
	type pair struct {
		goal string
		ram  float64
	}
	ranked := make([]pair, 0, len(byGoal))
	for goal, ram := range byGoal {
		ranked = append(ranked, pair{goal: goal, ram: ram})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].ram == ranked[j].ram {
			return ranked[i].goal < ranked[j].goal
		}
		return ranked[i].ram > ranked[j].ram
	})
	if len(ranked) == 0 {
		return ""
	}
	return ranked[0].goal
}
