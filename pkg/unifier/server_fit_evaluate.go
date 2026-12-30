package unifier

import (
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// serverFitEvaluation keeps the selected host and catalog together while the
// evaluation records facts in order. The request is local to this evaluation.
type serverFitEvaluation struct {
	request           core.WizardRecommendationRequest
	inventory         WizardRecommendationInventory
	catalog           stackkitrelease.UseCaseCatalog
	catalogErr        error
	fit               *core.WizardServerFit
	worker            core.Worker
	pendingReason     string
	hostMeasured      bool
	entitlementDenied bool
	managed           bool
}

func evaluateServerFit(request core.WizardRecommendationRequest, inventory WizardRecommendationInventory, allowRecovery bool) *core.WizardServerFit {
	choice := request.ServerFit
	if choice == nil {
		return nil
	}
	fit := &core.WizardServerFit{
		MemoryPeak: core.WizardMemoryPeak{Status: "unknown"},
		Status:     FitStatusPending,
		Scope:      "whole_stack",
		Advisories: []core.WizardServerFitFact{},
		Deficits:   []core.WizardServerFitFact{},
		Unknowns:   []core.WizardServerFitFact{},
	}
	catalog, catalogErr := stackkitrelease.ResolveUseCaseCatalog()
	if catalogErr == nil {
		fit.CatalogSource = "stackkits-release-footprints:" + catalog.Release.Tag
	}

	e := serverFitEvaluation{
		request: request, inventory: inventory, catalog: catalog, catalogErr: catalogErr, fit: fit,
		managed: strings.TrimSpace(choice.ProviderID) != "" || strings.TrimSpace(choice.OfferingID) != "",
	}
	if e.managed {
		if !e.resolveManagedHost() {
			return fit
		}
	} else {
		e.resolveOwnedHost()
	}
	cap := e.worker.Capabilities
	fit.Specs = core.WizardServerFitSpecs{
		CPUCores:     cap.CPU,
		MemoryMB:     cap.RAM,
		DiskGB:       cap.Disk,
		Architecture: cap.Arch,
		AMD64Level:   cap.AMD64MicroarchitectureLevel,
	}

	footprints := e.selectWorkloads()
	if len(footprints) == 0 {
		return fit
	}
	basePolicy := wholeStackBase(e.request)
	demand := calculateStackDemand(basePolicy, footprints, fit)
	if !e.hostMeasured {
		e.awaitInventory(e.pendingReason)
		return fit
	}
	load := e.hostLoad(basePolicy)
	e.checkWorkloads(footprints, demand.dataVolumeFloor, load)
	e.checkCompute(basePolicy, demand.totals, load)
	e.checkStorage(basePolicy, demand.dataVolumeNeed, load.disk)
	fit.MemoryPeak = estimateWholeStackMemoryPeak(catalog, footprints, e.worker, load.ram, len(e.request.Services) == 0)
	e.decide(basePolicy, footprints, allowRecovery)
	return fit
}

func (e *serverFitEvaluation) addUnknown(code, workload, module string) {
	e.fit.Unknowns = append(e.fit.Unknowns, core.WizardServerFitFact{Code: code, Workload: workload, Module: module})
}

func (e *serverFitEvaluation) addAdvisory(code, workload, module string) {
	e.fit.Advisories = append(e.fit.Advisories, core.WizardServerFitFact{Code: code, Workload: workload, Module: module})
}

func (e *serverFitEvaluation) awaitInventory(reason string) {
	e.fit.Status = FitStatusPending
	e.fit.PendingReason = reason
	e.fit.Recovery = &core.WizardServerFitRecovery{Action: "refresh_inventory", ReasonCode: reason}
}

func (e *serverFitEvaluation) resolveOwnedHost() {
	choice, inventory, fit := e.request.ServerFit, e.inventory, e.fit
	fit.Evidence = "observed"
	fit.ServerID = strings.TrimSpace(choice.ServerID)
	matched, found := findOwnedWorker(choice, inventory.Workers)
	switch {
	case found:
		e.useInventoryWorker(matched)
	case choice.ObservedCapacity != nil && (choice.ObservedCapacity.CPUCores > 0 || choice.ObservedCapacity.MemoryMB > 0 || choice.ObservedCapacity.DiskGB > 0):
		e.useObservedCapacity()
	default:
		fit.CapacityOrigin = CapacityOriginUnmeasured
		fit.InventorySource = firstNonEmptyRecommendation(strings.TrimSpace(choice.Source), "unknown")
		e.pendingReason = unmeasuredPendingReason(choice.Source, choice.ServerID)
		e.addUnknown(e.pendingReason, "", "")
	}
}

func (e *serverFitEvaluation) useInventoryWorker(worker core.Worker) {
	choice, inventory, fit := e.request.ServerFit, e.inventory, e.fit
	e.hostMeasured = true
	if fit.ServerID == "" {
		fit.ServerID = firstNonEmptyRecommendation(worker.ServerID, worker.ID)
	}
	fit.CapacityOrigin = CapacityOriginObservedInventory
	fit.InventorySource = ownedInventorySource(worker, choice.Source)
	fit.InventoryRevision = ownedInventoryRevision(inventory, worker)
	if strings.EqualFold(strings.TrimSpace(inventory.State), wizardRecommendationInventoryUnavailable) {
		e.pendingReason = "inventory_unavailable"
	} else if inventory.StaleWorkerIDs[worker.ID] || (worker.ServerID != "" && inventory.StaleWorkerIDs[worker.ServerID]) {
		e.pendingReason = "inventory_stale"
	} else if !strings.EqualFold(strings.TrimSpace(worker.Status), "online") {
		e.pendingReason = "host_offline"
	} else if !worker.UsageObserved {
		worker.Usage = core.WorkerUsage{}
		e.pendingReason = "usage_unobserved"
		e.addUnknown("usage", "", "")
	}
	e.worker = worker
}

func (e *serverFitEvaluation) useObservedCapacity() {
	choice, fit := e.request.ServerFit, e.fit
	obs := choice.ObservedCapacity
	e.hostMeasured = true
	fit.CapacityOrigin = CapacityOriginObservedInventory
	fit.InventorySource = firstNonEmptyRecommendation(obs.Source, choice.Source, "substrate")
	fit.InventoryRevision = firstNonEmptyRecommendation(obs.ObservedAt, "scoped:"+fit.InventorySource)
	diskGB := obs.DiskGB
	if obs.FreeDiskGB > 0 && (diskGB <= 0 || obs.FreeDiskGB < diskGB) {
		diskGB = obs.FreeDiskGB
	}
	e.worker = core.Worker{
		ID:            firstNonEmptyRecommendation(strings.TrimSpace(choice.Host), fit.InventorySource),
		Status:        "online",
		UsageObserved: obs.UsageObserved || strings.EqualFold(fit.InventorySource, "substrate"),
		Capabilities: core.WorkerCapabilities{
			CPU:                         obs.CPUCores,
			RAM:                         obs.MemoryMB,
			Disk:                        diskGB,
			Arch:                        strings.TrimSpace(obs.Architecture),
			AMD64MicroarchitectureLevel: obs.AMD64Level,
		},
	}
	if obs.Stale {
		e.pendingReason = "inventory_stale"
	}
}

func (e *serverFitEvaluation) resolveManagedHost() bool {
	choice, fit := e.request.ServerFit, e.fit
	catalog, catalogErr := e.catalog, e.catalogErr
	fit.Evidence = "projected"
	fit.CapacityOrigin = CapacityOriginCatalogSKU
	fit.InventorySource = CapacityOriginCatalogSKU
	fit.ProviderID = strings.TrimSpace(choice.ProviderID)
	fit.OfferingID = strings.TrimSpace(choice.OfferingID)
	// The wizard authors managed workloads at the standard tier; a client
	// preview hint cannot select a smaller package or relax admission.
	if fit.ProviderID == monthlyruntime.ProviderIONOS && fit.OfferingID == "monthly-runtime-standard" {
		e.request.ComputeProfile = ""
		if catalogErr != nil {
			e.catalogUnavailable()
			return false
		}
		if checkUnsupportedPhotoBackend(catalog, e.request, fit) {
			return false
		}
	}
	pkg, err := resolveManagedPackageForRequest(catalog, catalogErr, e.request, fit.ProviderID, fit.OfferingID)
	if err != nil {
		fit.Status = FitStatusDoesNotFit
		fit.RefusalClass = RefusalClassUnavailableProvider
		e.addUnknown("provider_package_unavailable", "", "")
		fit.Recovery = &core.WizardServerFitRecovery{Action: "review_selection", ReasonCode: "provider_package_unavailable"}
		return false
	}
	if !offeringAllowedInRequest(e.request, fit.OfferingID) {
		e.entitlementDenied = true
		e.addAdvisory("entitlement_required", "", fit.OfferingID)
	}
	e.hostMeasured = true
	fit.Template = pkg.Template
	fit.SKU = pkg.DisplaySKU()
	fit.Location = pkg.Location
	fit.InventoryRevision = "sku:" + fit.ProviderID + ":" + fit.OfferingID + ":" + fit.SKU
	if catalogErr == nil && catalog.Release.Tag != "" {
		fit.InventoryRevision += "@" + catalog.Release.Tag
	}
	e.worker = core.Worker{
		ID:            "planned",
		Status:        "online",
		UsageObserved: true,
		Capabilities: core.WorkerCapabilities{
			CPU:                         pkg.VCPUs,
			RAM:                         pkg.MemoryMB,
			Disk:                        pkg.DiskGB,
			Arch:                        pkg.Architecture,
			AMD64MicroarchitectureLevel: pkg.AMD64Level,
		},
	}
	return true
}

func (e *serverFitEvaluation) catalogUnavailable() {
	e.addUnknown("catalog_footprint_unavailable", "", "")
	e.awaitInventory("catalog_footprint_unavailable")
}

func (e *serverFitEvaluation) selectWorkloads() []stackkitrelease.WorkloadFootprint {
	request, catalog, fit := e.request, e.catalog, e.fit
	if len(request.Goals) == 0 {
		fit.Status = FitStatusPending
		fit.PendingReason = "no_goals"
		e.addUnknown("no_goals", "", "")
		return nil
	}
	if e.catalogErr != nil {
		e.catalogUnavailable()
		return nil
	}
	// The entitlement refusal is a deficit only for an evaluation that can
	// leave pending, so it is recorded after the no_goals and catalog
	// early returns and never travels with a pending result.
	if e.entitlementDenied {
		fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
			Code:   "entitlement_required",
			Module: fit.OfferingID,
		})
	}
	if checkUnsupportedPhotoBackend(catalog, request, fit) {
		return nil
	}

	footprints, err := selectedFootprints(catalog, request.Goals, request.ComputeProfile, request.UseCaseSettings, request.UseCaseCapabilities)
	if err != nil {
		if errors.Is(err, stackkitrelease.ErrWorkloadOmittedOnProfile) {
			failUnsupportedProfileFit(catalog, request, fit)
			return nil
		}
		fit.Deficits = []core.WizardServerFitFact{}
		e.catalogUnavailable()
		return nil
	}
	if len(footprints) == 0 {
		fit.Deficits = []core.WizardServerFitFact{}
		fit.Status = FitStatusPending
		fit.PendingReason = "catalog_footprint_unavailable"
		e.addUnknown("catalog_footprint_unavailable", "", "")
		return nil
	}
	if len(request.Services) > 0 {
		e.addAdvisory("selected_services", "", "")
	}
	return footprints
}

type stackDemand struct {
	totals                          stackkitrelease.UseCaseResources
	dataVolumeFloor, dataVolumeNeed float64
}

func calculateStackDemand(basePolicy wholeStackBasePolicy, footprints []stackkitrelease.WorkloadFootprint, fit *core.WizardServerFit) stackDemand {
	workloadTotals := deduplicatedWorkloadResources(footprints)
	dataVolumeFloor := selectionStorageNeed(footprints)
	dataVolumeNeed := math.Max(workloadTotals.StorageGB, dataVolumeFloor)

	budget := &core.WizardServerFitBudget{
		KitSlug:             basePolicy.kitSlug,
		BaseCPUCores:        roundMetric(basePolicy.base.CPUCores),
		BaseRAMGiB:          roundMetric(basePolicy.base.RAMGB),
		BaseStorageGB:       roundMetric(basePolicy.base.StorageGB),
		WorkloadCPUCores:    roundMetric(workloadTotals.CPUCores),
		WorkloadRAMGiB:      roundMetric(workloadTotals.RAMGB),
		WorkloadStorageGB:   roundMetric(workloadTotals.StorageGB),
		TotalCPUCores:       roundMetric(basePolicy.base.CPUCores + workloadTotals.CPUCores),
		TotalRAMGiB:         roundMetric(basePolicy.base.RAMGB + workloadTotals.RAMGB),
		TotalStorageGB:      roundMetric(math.Max(basePolicy.floor.MinStorageGB, basePolicy.base.StorageGB+dataVolumeNeed)),
		DataVolumeStorageGB: roundMetric(dataVolumeNeed),
		KitFloorCPUCores:    basePolicy.floor.MinCPUCores,
		KitFloorRAMGiB:      basePolicy.floor.MinRAMGB,
		KitFloorStorageGB:   basePolicy.floor.MinStorageGB,
	}
	fit.Budget = budget
	return stackDemand{totals: workloadTotals, dataVolumeFloor: dataVolumeFloor, dataVolumeNeed: dataVolumeNeed}
}

type serverFitLoad struct {
	cpu, ram, disk float64
}

func (e *serverFitEvaluation) hostLoad(basePolicy wholeStackBasePolicy) serverFitLoad {
	worker, fit := e.worker, e.fit
	cpuUsed, ramUsed, diskUsed := 0.0, 0.0, 0.0
	if worker.UsageObserved {
		cpuUsed, ramUsed, diskUsed = float64(worker.Usage.CPU), float64(worker.Usage.RAM)/1024, float64(worker.Usage.Disk)
	}
	// On a projected SKU or idle host, base stack overhead is added directly.
	// On an observed host with live OS usage, max(base, observed) avoids
	// double-counting the running OS while preserving the platform floor.
	baseAndUsedCPU := basePolicy.base.CPUCores
	baseAndUsedRAM := basePolicy.base.RAMGB
	if fit.CapacityOrigin == CapacityOriginObservedInventory && worker.UsageObserved {
		baseAndUsedCPU = math.Max(basePolicy.base.CPUCores, cpuUsed)
		baseAndUsedRAM = math.Max(basePolicy.base.RAMGB, ramUsed)
	}
	return serverFitLoad{cpu: baseAndUsedCPU, ram: baseAndUsedRAM, disk: diskUsed}
}

func (e *serverFitEvaluation) checkWorkloads(footprints []stackkitrelease.WorkloadFootprint, dataVolumeFloor float64, load serverFitLoad) {
	worker, fit := e.worker, e.fit
	cap := worker.Capabilities
	goalOwners := workloadGoalOwners(e.catalog, footprints, e.request.Goals)
	for _, footprint := range footprints {
		goal := goalOwners[footprint.Workload]
		short, missing := footprintFits(footprint, worker, stackkitrelease.UseCaseResources{}, dataVolumeFloor)
		for _, code := range short {
			if code == "accelerator" && cap.GPU == nil && fit.CapacityOrigin == CapacityOriginObservedInventory {
				e.addUnknown("accelerator", footprint.Workload, footprint.Module)
				continue
			}
			fact := core.WizardServerFitFact{Code: code, Workload: footprint.Workload, Goal: goal, Module: footprint.Module}
			switch code {
			case "cpu":
				fact.Required = roundMetric(math.Max(footprint.HostFloor.MinCPUCores, footprint.Reservation.CPUCores+load.cpu))
				fact.Available = float64(cap.CPU)
				fact.Unit = "cores"
			case "memory":
				fact.Required = roundMetric(math.Max(footprint.HostFloor.MinRAMGB, footprint.Reservation.RAMGB+load.ram))
				fact.Available = roundMetric(float64(cap.RAM) / 1024)
				fact.Unit = "GiB"
			case "storage":
				fact.Required = roundMetric(math.Max(footprint.HostFloor.MinStorageGB, footprint.Reservation.StorageGB+load.disk))
				fact.Available = float64(cap.Disk)
				fact.Unit = "GB"
			}
			fit.Deficits = append(fit.Deficits, fact)
		}
		for _, code := range missing {
			// When a module declares a host CPU floor but omits a per-container
			// CPU reservation, keep it as an advisory rather than blocking fit.
			if code == "cpu_reservation" && footprint.HostFloor.MinCPUCores > 0 {
				e.addAdvisory(code, footprint.Workload, footprint.Module)
				continue
			}
			e.addUnknown(code, footprint.Workload, footprint.Module)
		}
	}
}

func (e *serverFitEvaluation) checkCompute(basePolicy wholeStackBasePolicy, workloadTotals stackkitrelease.UseCaseResources, load serverFitLoad) {
	cap, fit := e.worker.Capabilities, e.fit
	// Whole-stack CPU check (kit floor + base/shared runtime + workloads).
	requiredCPU := math.Max(basePolicy.floor.MinCPUCores, load.cpu+workloadTotals.CPUCores)
	if cap.CPU > 0 && requiredCPU > float64(cap.CPU) {
		fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
			Code:      "selection_cpu",
			Required:  roundMetric(requiredCPU),
			Available: float64(cap.CPU),
			Unit:      "cores",
		})
	} else if cap.CPU <= 0 {
		e.addUnknown("cpu", "", "")
	}

	// Whole-stack memory check (kit floor + base/shared runtime + workloads).
	availableRAM := float64(cap.RAM) / 1024
	requiredRAM := math.Max(basePolicy.floor.MinRAMGB, load.ram+workloadTotals.RAMGB)
	if cap.RAM > 0 && requiredRAM > availableRAM {
		fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
			Code:      "selection_memory",
			Required:  roundMetric(requiredRAM),
			Available: roundMetric(availableRAM),
			Unit:      "GiB",
		})
	} else if cap.RAM <= 0 {
		e.addUnknown("memory", "", "")
	}
}

func (e *serverFitEvaluation) checkStorage(basePolicy wholeStackBasePolicy, dataVolumeNeed, diskUsed float64) {
	cap, fit := e.worker.Capabilities, e.fit
	budget := fit.Budget
	// Whole-stack storage check: base OS/platform stays on root disk; data
	// volumes may sit on a qualifying external volume when root disk is smaller.
	rootDisk := float64(cap.Disk)
	rootNeed := basePolicy.base.StorageGB + diskUsed
	externalUsed := false
	if dataVolumeNeed > 0 && (rootDisk < basePolicy.base.StorageGB+dataVolumeNeed+diskUsed || rootDisk < basePolicy.floor.MinStorageGB) {
		if volume, ok := largestFittingVolume(cap.Volumes, dataVolumeNeed); ok {
			externalUsed = true
			budget.ExternalDataVolumeGB = volume.SizeGB
			budget.ExternalDataMount = volume.MountPoint
			volUsed := externalVolumeUsedGB(volume)
			if dataVolumeNeed+volUsed > float64(volume.SizeGB) {
				fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
					Code:      "selection_storage",
					Required:  roundMetric(dataVolumeNeed + volUsed),
					Available: float64(volume.SizeGB),
					Unit:      "GB",
				})
			}
			if rootDisk > 0 && rootNeed > rootDisk {
				fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
					Code:      "selection_storage",
					Required:  roundMetric(rootNeed),
					Available: rootDisk,
					Unit:      "GB",
				})
			}
		}
	}
	if !externalUsed {
		combinedStorageNeed := math.Max(basePolicy.floor.MinStorageGB, basePolicy.base.StorageGB+dataVolumeNeed) + diskUsed
		if rootDisk > 0 && combinedStorageNeed > rootDisk {
			fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
				Code:      "selection_storage",
				Required:  roundMetric(combinedStorageNeed),
				Available: rootDisk,
				Unit:      "GB",
			})
		} else if rootDisk <= 0 {
			e.addUnknown("storage", "", "")
		}
	}
}

func (e *serverFitEvaluation) decide(basePolicy wholeStackBasePolicy, footprints []stackkitrelease.WorkloadFootprint, allowRecovery bool) {
	fit := e.fit
	switch {
	case e.entitlementDenied:
		fit.Status = FitStatusDoesNotFit
		fit.RefusalClass = RefusalClassEntitlement
	case len(fit.Deficits) > 0:
		fit.Status = FitStatusDoesNotFit
		e.classifyDeficits(basePolicy, footprints)
	case e.pendingReason != "":
		fit.MemoryPeak = core.WizardMemoryPeak{Status: "unknown"}
		e.awaitInventory(e.pendingReason)
		return
	case len(fit.Unknowns) > 0:
		e.awaitInventory(fit.Unknowns[0].Code)
		return
	case fit.MemoryPeak.Warning:
		fit.Status = FitStatusTight
	default:
		fit.Status = FitStatusFits
		return
	}
	if allowRecovery {
		fit.Recovery = buildFitRecovery(e.catalog, e.request, fit, basePolicy, footprints, e.inventory)
	}
}

func (e *serverFitEvaluation) classifyDeficits(basePolicy wholeStackBasePolicy, footprints []stackkitrelease.WorkloadFootprint) {
	request, catalog, fit := e.request, e.catalog, e.fit
	fit.RefusalClass = classifyFitRefusal(fit.Deficits)
	cpuDeficit := slices.ContainsFunc(fit.Deficits, func(fact core.WizardServerFitFact) bool {
		return fact.Code == "cpu" || fact.Code == "selection_cpu"
	})
	if e.managed && fit.RefusalClass == RefusalClassHardwareFit &&
		cpuDeficit && request.DeploymentLane == wizardRecommendationDeploymentSaaS && fit.OfferingID == string(monthlyruntime.DefaultOfferingID()) {
		_, _, sameTierFits := sameTierFittingManagedPackage(catalog, fit.ProviderID, fit.OfferingID, request, basePolicy, footprints)
		if !sameTierFits {
			if needed, _, deniedTierFits := smallestFittingManagedPackage(catalog, fit.ProviderID, fit.OfferingID, request, basePolicy, footprints, false); deniedTierFits {
				fit.RefusalClass = RefusalClassEntitlement
				fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{Code: "entitlement_required", Module: string(needed.ID)})
			}
		}
	}
}
