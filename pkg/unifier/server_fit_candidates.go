package unifier

import (
	"math"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func sameTierFittingManagedPackage(
	catalog stackkitrelease.UseCaseCatalog,
	currentProviderID, currentOfferingID string,
	request core.WizardRecommendationRequest,
	basePolicy wholeStackBasePolicy,
	footprints []stackkitrelease.WorkloadFootprint,
) (monthlyruntime.Offering, monthlyruntime.ProviderPackage, bool) {
	standardID := string(monthlyruntime.DefaultOfferingID())
	if currentOfferingID != "" && currentOfferingID != standardID {
		return monthlyruntime.Offering{}, monthlyruntime.ProviderPackage{}, false
	}
	if !offeringAllowedInRequest(request, standardID) {
		return monthlyruntime.Offering{}, monthlyruntime.ProviderPackage{}, false
	}
	offering, ok := monthlyruntime.OfferingByID(monthlyruntime.DefaultOfferingID())
	if !ok {
		return monthlyruntime.Offering{}, monthlyruntime.ProviderPackage{}, false
	}
	providers := []string{currentProviderID}
	if request.ProviderAdmissionChecked {
		providers = request.AdmittedProviders
	}
	for _, providerID := range providers {
		if providerID == "" {
			continue
		}
		pkg, err := resolveManagedPackageForRequest(catalog, nil, request, providerID, standardID)
		if err != nil {
			continue
		}
		effectiveCurrentOffering := currentOfferingID
		if effectiveCurrentOffering == "" {
			effectiveCurrentOffering = standardID
		}
		if pkg.ProviderID == currentProviderID && string(offering.ID) == effectiveCurrentOffering {
			continue
		}
		if packageFitsWholeStack(pkg, basePolicy, footprints) {
			return offering, pkg, true
		}
	}
	return monthlyruntime.Offering{}, monthlyruntime.ProviderPackage{}, false
}

func bestCapableOwnedWorker(
	request core.WizardRecommendationRequest,
	excludeServerID string,
	inventory WizardRecommendationInventory,
) (core.Worker, bool) {
	if len(inventory.Workers) == 0 || strings.EqualFold(strings.TrimSpace(inventory.State), wizardRecommendationInventoryUnavailable) {
		return core.Worker{}, false
	}
	var (
		best  core.Worker
		found bool
	)
	for _, worker := range inventory.Workers {
		candidateID := firstNonEmptyRecommendation(worker.ServerID, worker.ID)
		if candidateID == "" || (excludeServerID != "" && candidateID == excludeServerID) {
			continue
		}
		if inventory.StaleWorkerIDs[worker.ID] || (worker.ServerID != "" && inventory.StaleWorkerIDs[worker.ServerID]) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(worker.Status), "online") || !worker.UsageObserved {
			continue
		}
		if !isOwnedUnboundWorker(worker) {
			continue
		}
		ownedReq := request
		ownedReq.ProviderID = ""
		ownedReq.RuntimeOfferingID = ""
		if ownedReq.KitSlug == "" || ownedReq.KitSlug == "cloud-kit" {
			ownedReq.KitSlug = "basement-kit"
		}
		ownedReq.ServerFit = &core.WizardServerFitRequest{ServerID: candidateID, Source: "guard"}
		fit := evaluateServerFit(ownedReq, inventory, false)
		if fit == nil || fit.Status != FitStatusFits {
			continue
		}
		if !found || worker.Capabilities.RAM < best.Capabilities.RAM ||
			(worker.Capabilities.RAM == best.Capabilities.RAM && candidateID < firstNonEmptyRecommendation(best.ServerID, best.ID)) {
			best, found = worker, true
		}
	}
	return best, found
}

func packageFitsWholeStack(
	pkg monthlyruntime.ProviderPackage,
	basePolicy wholeStackBasePolicy,
	footprints []stackkitrelease.WorkloadFootprint,
) bool {
	workloadTotals := deduplicatedWorkloadResources(footprints)
	dataVolumeFloor := selectionStorageNeed(footprints)
	dataVolumeNeed := math.Max(workloadTotals.StorageGB, dataVolumeFloor)
	needCPU := math.Max(basePolicy.floor.MinCPUCores, basePolicy.base.CPUCores+workloadTotals.CPUCores)
	needRAM := math.Max(basePolicy.floor.MinRAMGB, basePolicy.base.RAMGB+workloadTotals.RAMGB)
	needStorage := math.Max(basePolicy.floor.MinStorageGB, basePolicy.base.StorageGB+dataVolumeNeed)
	for _, footprint := range footprints {
		needCPU = math.Max(needCPU, footprint.HostFloor.MinCPUCores)
		needRAM = math.Max(needRAM, footprint.HostFloor.MinRAMGB)
		needStorage = math.Max(needStorage, footprint.HostFloor.MinStorageGB)
		if footprint.Accelerator != nil {
			return false
		}
		if footprint.HostFloor.MinAMD64MicroarchitectureLevel > 0 && pkg.AMD64Level > 0 && pkg.AMD64Level < footprint.HostFloor.MinAMD64MicroarchitectureLevel {
			return false
		}
		if len(footprint.HostFloor.AllowedArchitectures) > 0 && pkg.Architecture != "" && !slices.Contains(footprint.HostFloor.AllowedArchitectures, pkg.Architecture) {
			return false
		}
	}
	return float64(pkg.VCPUs) >= needCPU && float64(pkg.MemoryMB)/1024 >= needRAM && float64(pkg.DiskGB) >= needStorage
}

func smallestFittingManagedPackage(
	catalog stackkitrelease.UseCaseCatalog,
	providerID, currentOfferingID string,
	request core.WizardRecommendationRequest,
	basePolicy wholeStackBasePolicy,
	footprints []stackkitrelease.WorkloadFootprint,
	allowed bool,
) (monthlyruntime.Offering, monthlyruntime.ProviderPackage, bool) {
	var (
		bestOffering monthlyruntime.Offering
		bestPkg      monthlyruntime.ProviderPackage
		found        bool
	)
	for _, offering := range monthlyruntime.Catalog() {
		if string(offering.ID) == currentOfferingID {
			continue
		}
		if offeringAllowedInRequest(request, string(offering.ID)) != allowed {
			continue
		}
		pkg, err := resolveManagedPackageForRequest(catalog, nil, request, providerID, string(offering.ID))
		if err != nil {
			continue
		}
		if !packageFitsWholeStack(pkg, basePolicy, footprints) {
			continue
		}
		if !found || pkg.MemoryMB < bestPkg.MemoryMB || (pkg.MemoryMB == bestPkg.MemoryMB && pkg.VCPUs < bestPkg.VCPUs) {
			bestOffering, bestPkg, found = offering, pkg, true
		}
	}
	return bestOffering, bestPkg, found
}
