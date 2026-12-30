package unifier

import (
	"math"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
)

const (
	FitStatusFits       = "fits"
	FitStatusTight      = "tight"
	FitStatusDoesNotFit = "does_not_fit"
	FitStatusPending    = "pending"

	CapacityOriginCatalogSKU        = "catalog_sku"
	CapacityOriginObservedInventory = "observed_inventory"
	CapacityOriginUnmeasured        = "unmeasured"

	RefusalClassHardwareFit         = "hardware_fit"
	RefusalClassUnsupportedRuntime  = "unsupported_runtime"
	RefusalClassUnavailableProvider = "unavailable_provider"
	RefusalClassEntitlement         = "entitlement"
)

type wholeStackBasePolicy struct {
	kitSlug string
	base    stackkitrelease.UseCaseResources
	floor   stackkitrelease.UseCaseHostFloor
}

// wholeStackBase resolves the Advanced base/shared runtime overhead and kit
// host floor for the target StackKit. Cloud Kit and standard Basement Kit share
// the 2 GiB core+OS envelope (wizard_capacity.go) and 4 GiB / 2 vCPU / 20 GB
// kit floor; Basement Kit low profile uses the 2 GiB / 10 GB low compute floor.
func wholeStackBase(request core.WizardRecommendationRequest) wholeStackBasePolicy {
	kit := strings.TrimSpace(request.KitSlug)
	if kit == "" {
		if request.DeploymentLane == wizardRecommendationDeploymentSaaS ||
			(request.ServerFit != nil && strings.TrimSpace(request.ServerFit.ProviderID) != "") {
			kit = "cloud-kit"
		} else {
			kit = "basement-kit"
		}
	}
	if kit == "basement-kit" && strings.EqualFold(strings.TrimSpace(request.ComputeProfile), "low") {
		return wholeStackBasePolicy{
			kitSlug: kit,
			base:    stackkitrelease.UseCaseResources{CPUCores: 0.25, RAMGB: 1.0, StorageGB: 6.0},
			floor:   stackkitrelease.UseCaseHostFloor{MinCPUCores: 2, MinRAMGB: 2, MinStorageGB: 10},
		}
	}
	return wholeStackBasePolicy{
		kitSlug: kit,
		base:    stackkitrelease.UseCaseResources{CPUCores: 0.5, RAMGB: float64(capacityCoreOSMiB) / 1024, StorageGB: 8.0},
		floor:   stackkitrelease.UseCaseHostFloor{MinCPUCores: 2, MinRAMGB: 4, MinStorageGB: 20},
	}
}

// EvaluateServerFit evaluates the whole target stack (Advanced base/shared
// runtime overhead, per-module reservations, data volumes, and pinned
// StackKits feasibility constraints) against either a catalog-declared future
// managed SKU or observed owned-host inventory (Guard, SSH, or substrate).
// It never provisions.
func EvaluateServerFit(request core.WizardRecommendationRequest, inventory WizardRecommendationInventory) *core.WizardServerFit {
	return evaluateServerFit(request, inventory, true)
}

func findOwnedWorker(choice *core.WizardServerFitRequest, workers []core.Worker) (core.Worker, bool) {
	serverID := strings.TrimSpace(choice.ServerID)
	host := strings.ToLower(strings.TrimSpace(choice.Host))
	for _, candidate := range workers {
		if serverID != "" {
			if candidate.ServerID == serverID || candidate.ID == serverID {
				return candidate, true
			}
		}
		if host != "" {
			if strings.EqualFold(strings.TrimSpace(candidate.Name), host) ||
				strings.EqualFold(strings.TrimSpace(candidate.Tags["ip"]), host) ||
				strings.EqualFold(strings.TrimSpace(candidate.Tags["host"]), host) {
				return candidate, true
			}
		}
	}
	return core.Worker{}, false
}

func ownedInventorySource(worker core.Worker, requestedSource string) string {
	switch strings.ToLower(strings.TrimSpace(requestedSource)) {
	case "ssh", "substrate", "guard":
		return strings.ToLower(strings.TrimSpace(requestedSource))
	}
	if src := strings.ToLower(strings.TrimSpace(worker.Tags["inventory_source"])); src != "" {
		return src
	}
	return "guard"
}

func ownedInventoryRevision(inventory WizardRecommendationInventory, worker core.Worker) string {
	parts := []string{}
	if id := strings.TrimSpace(inventory.SnapshotID); id != "" {
		parts = append(parts, id)
	}
	if worker.ServerID != "" {
		parts = append(parts, worker.ServerID)
	} else if worker.ID != "" {
		parts = append(parts, worker.ID)
	}
	if !inventory.ObservedAt.IsZero() {
		parts = append(parts, inventory.ObservedAt.UTC().Format("2006-01-02T15:04:05Z"))
	}
	return strings.Join(parts, ":")
}

func unmeasuredPendingReason(source, serverID string) string {
	if strings.TrimSpace(serverID) != "" {
		return "server_unavailable"
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "substrate", "hypervisor":
		return "substrate_unmeasured"
	case "ssh", "connect-remote":
		return "ssh_unmeasured"
	default:
		return "host_unmeasured"
	}
}

func checkUnsupportedPhotoBackend(catalog stackkitrelease.UseCaseCatalog, request core.WizardRecommendationRequest, fit *core.WizardServerFit) bool {
	backend, _ := request.UseCaseSettings["photos"]["backend"].(string)
	if backend == "" || !slices.Contains(request.Goals, "photos") {
		return false
	}
	photos, ok := catalog.FindUseCase("photos")
	if !ok || backend == photos.DefaultAlternative {
		return false
	}
	if _, installable := photos.InstallingAlternative(backend); !installable {
		fit.Status = FitStatusDoesNotFit
		fit.RefusalClass = RefusalClassUnsupportedRuntime
		fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
			Code:     "photo_backend_unavailable",
			Workload: "photos",
			Goal:     "photos",
		})
		fit.Recovery = &core.WizardServerFitRecovery{
			Action:     "review_selection",
			Goal:       "photos",
			ReasonCode: "photo_backend_unavailable",
		}
		return true
	}
	return false
}

func failUnsupportedProfileFit(catalog stackkitrelease.UseCaseCatalog, request core.WizardRecommendationRequest, fit *core.WizardServerFit) *core.WizardServerFit {
	profile := strings.TrimSpace(request.ComputeProfile)
	if profile == "" {
		profile = "standard"
	}
	firstOmitted := ""
	for _, goal := range request.Goals {
		useCase, found := catalog.FindUseCase(goal)
		if !found {
			continue
		}
		if verdict, declared := useCase.ComputeTiers[profile]; declared && !verdict.Included {
			if firstOmitted == "" {
				firstOmitted = goal
			}
			fit.Deficits = append(fit.Deficits, core.WizardServerFitFact{
				Code:     "profile_unsupported",
				Workload: goal,
				Goal:     goal,
			})
		}
	}
	fit.Status = FitStatusDoesNotFit
	fit.RefusalClass = RefusalClassUnsupportedRuntime
	fit.Recovery = &core.WizardServerFitRecovery{
		Action:     "switch_profile",
		Profile:    "standard",
		Goal:       firstOmitted,
		ReasonCode: "profile_unsupported",
	}
	return fit
}

func deduplicatedWorkloadResources(footprints []stackkitrelease.WorkloadFootprint) stackkitrelease.UseCaseResources {
	var total stackkitrelease.UseCaseResources
	seen := map[string]bool{}
	for _, footprint := range footprints {
		key := footprint.Module + ":" + footprint.ComputeProfile
		if seen[key] {
			continue
		}
		seen[key] = true
		total.CPUCores += footprint.Reservation.CPUCores
		total.RAMGB += footprint.Reservation.RAMGB
		total.StorageGB += footprint.Reservation.StorageGB
	}
	return total
}

func workloadGoalOwners(catalog stackkitrelease.UseCaseCatalog, footprints []stackkitrelease.WorkloadFootprint, goals []string) map[string]string {
	owners := map[string]string{}
	for _, demand := range footprintDemands(catalog, footprints) {
		for _, workload := range demand.Workloads {
			owners[workload] = demand.Goal
		}
	}
	for _, goal := range goals {
		if _, exists := owners[goal]; !exists {
			owners[goal] = goal
		}
	}
	return owners
}

// estimateWholeStackMemoryPeak sums base/shared runtime overhead (or observed
// usage on an active host) with source-bound module peak evidence.
func estimateWholeStackMemoryPeak(
	catalog stackkitrelease.UseCaseCatalog,
	footprints []stackkitrelease.WorkloadFootprint,
	worker core.Worker,
	baseAndUsedRAM float64,
	completeSelection bool,
) core.WizardMemoryPeak {
	unknown := core.WizardMemoryPeak{Status: "unknown"}
	if len(footprints) == 0 || !completeSelection || !worker.UsageObserved || worker.Capabilities.RAM <= 0 {
		return unknown
	}
	peak := baseAndUsedRAM
	seen := map[string]bool{}
	for _, footprint := range footprints {
		key := footprint.Module + ":" + footprint.ComputeProfile
		if seen[key] {
			continue
		}
		seen[key] = true
		mib, ok := stackkitrelease.MeasuredMemoryPeak(catalog, footprint)
		if !ok || footprint.Accelerator != nil {
			return unknown
		}
		peak += mib / 1024
	}
	available := float64(worker.Capabilities.RAM) / 1024
	return memoryPeakResult(peak, available)
}

func memoryPeakResult(peak, available float64) core.WizardMemoryPeak {
	return core.WizardMemoryPeak{
		Status:       "available",
		EstimatedGiB: math.Ceil(peak*100) / 100,
		AvailableGiB: roundMetric(available),
		Warning:      peak > available*1.25,
	}
}

func roundMetric(value float64) float64 {
	return math.Round(value*100) / 100
}
