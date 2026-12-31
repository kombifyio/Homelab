package unifier

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const (
	storageHostHome   = "home_server"
	storageHostRental = "rental"
	// Catalog footprints, provider packages and Guard inventory count whole
	// "GB" that server fit compares as one unit. Use the same unit here so
	// both answers agree on the same numbers.
	storageGBBytes = 1_000_000_000
	// Keeps every byte sum inside int64 and exact in a JSON number.
	storageNeedMaxBytes = int64(1) << 50
)

// ResolveWizardStorageNeed validates a household estimate and turns counts
// into bytes, with the assumptions of capacityfit.HouseholdNeed.
func ResolveWizardStorageNeed(input *core.WizardStorageNeed) (core.WizardStorageNeed, error) {
	if input == nil {
		return core.WizardStorageNeed{}, nil
	}
	need := *input
	for _, value := range []*int64{need.InventoryBytes, need.EstimatedBytes, &need.GrowthBytes, &need.BackupHistoryBytes, &need.GrowthBytesPerDay} {
		if value != nil && (*value < 0 || *value > storageNeedMaxBytes) {
			return core.WizardStorageNeed{}, fmt.Errorf("storage_need byte values must be between 0 and %d", storageNeedMaxBytes)
		}
	}
	if need.Counts == nil {
		return need, nil
	}
	if need.EstimatedBytes != nil {
		return core.WizardStorageNeed{}, fmt.Errorf("storage_need takes either estimated_bytes or counts")
	}
	counts := *need.Counts
	for size, standard := range map[*int64]int64{
		&counts.BytesPerPhoto: 4_000_000, &counts.BytesPerFilm: 5_000_000_000, &counts.BytesPerFile: 1_000_000,
		// Continuous 2 Mbit/s recording, before any motion filtering.
		&counts.BytesPerCameraDay: 21_600_000_000,
	} {
		if *size == 0 {
			*size = standard
		}
	}
	if counts.Cameras < 0 || counts.RetentionDays < 0 || (counts.Cameras == 0 && counts.RetentionDays != 0) ||
		(counts.Cameras > 0 && counts.RetentionDays > storageNeedMaxBytes/counts.Cameras) {
		return core.WizardStorageNeed{}, fmt.Errorf("storage_need counts carry an invalid camera retention")
	}
	var total int64
	for _, item := range []struct{ count, size int64 }{
		{counts.Photos, counts.BytesPerPhoto}, {counts.Films, counts.BytesPerFilm}, {counts.Files, counts.BytesPerFile},
		{counts.Cameras * counts.RetentionDays, counts.BytesPerCameraDay},
	} {
		if item.count < 0 || item.size <= 0 || item.count > (storageNeedMaxBytes-total)/item.size {
			return core.WizardStorageNeed{}, fmt.Errorf("storage_need counts are negative or too large")
		}
		total += item.count * item.size
	}
	need.Counts = &counts
	if total > 0 {
		need.EstimatedBytes = &total
	}
	return need, nil
}

// storagePool is one free-space pool on one host. Mounts that share the pool
// are further refs of the same entry, never further free space.
type storagePool struct {
	refs              []string
	nodeRef           string
	volumeRef         string
	host              string
	medium            string
	source            string
	free              *int64
	capacity          *int64
	reserved          int64
	eligible          bool
	mountPoint        string
	sizeGB, freeGB    int
	label, filesystem string
}

type storageDemand struct {
	need core.WizardStorageNeed
	// Root keeps the platform next to the data. A separate data volume holds
	// the data alone.
	reservedRoot, reservedVolume int64
}

// RecommendWizardStorage answers whether the chosen server can hold the
// selected use cases and the household's library, and where else it would
// fit. It reads released footprints, the provider package and measured
// inventory. Unknown free space stays unknown.
func RecommendWizardStorage(request core.WizardRecommendationRequest, inventory WizardRecommendationInventory) *core.WizardStorageRecommendation {
	providerID, offeringID := "", ""
	if fit := request.ServerFit; fit != nil {
		providerID, offeringID = strings.TrimSpace(fit.ProviderID), strings.TrimSpace(fit.OfferingID)
	} else if request.DeploymentLane == wizardRecommendationDeploymentSaaS && strings.TrimSpace(request.ExistingServerID) == "" {
		providerID, offeringID = request.ProviderID, strings.TrimSpace(request.RuntimeOfferingID)
	}
	managed := providerID != "" && offeringID != ""
	// Managed standard workloads are authored at the standard tier (server fit).
	if managed && providerID == monthlyruntime.ProviderIONOS && offeringID == "monthly-runtime-standard" {
		request.ComputeProfile = ""
	}
	catalog, catalogErr := stackkitrelease.ResolveUseCaseCatalog()
	demand, ok := wizardStorageDemand(catalog, catalogErr, request)
	if !ok {
		return nil
	}

	var pools []storagePool
	selected := ""
	switch {
	case managed:
		pkg, err := resolveManagedPackageForRequest(catalog, catalogErr, request, providerID, offeringID)
		if err != nil || pkg.DiskGB <= 0 {
			return nil
		}
		pools = []storagePool{rentalPool(providerID, offeringID, pkg.DiskGB, demand)}
		selected = pools[0].refs[0]
	default:
		choice := request.ServerFit
		if choice == nil && strings.TrimSpace(request.ExistingServerID) != "" {
			choice = &core.WizardServerFitRequest{ServerID: strings.TrimSpace(request.ExistingServerID)}
		}
		if choice == nil {
			if request.ServerCapacity == nil {
				return nil
			}
			choice = &core.WizardServerFitRequest{Source: "declared"}
		}
		pools, selected = ownedPools(choice, request.ServerCapacity, inventory, demand)
	}

	result := &core.WizardStorageRecommendation{SelectedTarget: selected, Need: demand.need, DraftAllowed: true,
		Reasons: []string{}, Actions: []string{}, Alternatives: []core.WizardStorageAlternative{}, Uncertainty: []string{}}
	var chosen core.WizardStorageEvidence
	for _, pool := range pools {
		evidence := pool.evidence(demand.need, inventory.StorageForecasts)
		result.Evidence = append(result.Evidence, evidence)
		if slices.Contains(evidence.TargetRefs, selected) {
			chosen = evidence
			continue
		}
		if evidence.Status == "pass" {
			result.Alternatives = append(result.Alternatives, core.WizardStorageAlternative{Host: evidence.Host, TargetRef: evidence.TargetRefs[0], Action: "select-target", RemainingBytes: evidence.RemainingBytes})
		}
	}
	result.NodeRef, result.Status = chosen.NodeRef, chosen.Status
	result.Reasons = []string{chosen.Reason}
	result.Uncertainty = chosen.Uncertainty
	// A reading nobody took proves nothing. Apply measures the server itself.
	result.ApplyBlocked = chosen.Status == "fail"
	if chosen.PlannedDataBytes == nil {
		result.Actions = append(result.Actions, "estimate-or-measure-library")
	}
	if chosen.FreeBytes == nil {
		result.Actions = append(result.Actions, "observe-resolved-storage-free-space")
	}
	if chosen.Reason == "DATA_CAPACITY_UNSATISFIED" {
		result.Actions = append(result.Actions, "reduce-data-budget-or-provide-storage")
		if chosen.Host == storageHostRental {
			result.Reasons = append(result.Reasons, "RENTAL_STORAGE_LIMIT")
		}
	}
	rental := chosen.Host == storageHostRental
	if rental {
		// A rental's storage is its package. A drive plugged into it or a
		// backup destination is never offered as a place for its data.
		result.Alternatives = []core.WizardStorageAlternative{}
	}
	if chosen.Status != "fail" {
		return result
	}
	result.Actions = append(result.Actions, "choose-primary-storage")
	result.Alternatives = append(result.Alternatives, otherHomeServers(chosen.NodeRef, rental, inventory, demand)...)
	slices.SortStableFunc(result.Alternatives, func(a, b core.WizardStorageAlternative) int {
		return cmp.Or(cmp.Compare(*b.RemainingBytes, *a.RemainingBytes), cmp.Compare(a.TargetRef, b.TargetRef))
	})
	if !slices.ContainsFunc(result.Alternatives, func(a core.WizardStorageAlternative) bool { return a.Host == storageHostHome }) {
		// No measured home server holds it. Never invent one that does.
		result.Alternatives = append(result.Alternatives, core.WizardStorageAlternative{Host: storageHostHome, Action: "measure-larger-host"})
	}
	if managed {
		if larger, found := largerRentalPool(catalog, catalogErr, request, providerID, offeringID, demand); found {
			evidence := larger.evidence(demand.need, nil)
			result.Alternatives = append(result.Alternatives, core.WizardStorageAlternative{Host: storageHostRental, TargetRef: larger.refs[0], Action: "select-target", RemainingBytes: evidence.RemainingBytes})
		}
	}
	return result
}

// wizardStorageDemand joins the released footprints of the selection with the
// household's own estimate. The estimate comes on top of what the apps
// reserve; without one the footprints are the whole need.
func wizardStorageDemand(catalog stackkitrelease.UseCaseCatalog, catalogErr error, request core.WizardRecommendationRequest) (storageDemand, bool) {
	need, err := ResolveWizardStorageNeed(request.StorageNeed)
	if err != nil {
		return storageDemand{}, false
	}
	dataGB := 0.0
	if len(request.Goals) > 0 {
		if catalogErr != nil {
			return storageDemand{}, false
		}
		footprints, err := selectedFootprints(catalog, request.Goals, request.ComputeProfile, request.UseCaseSettings, request.UseCaseCapabilities)
		if err != nil {
			return storageDemand{}, false
		}
		dataGB = math.Max(deduplicatedWorkloadResources(footprints).StorageGB, selectionStorageNeed(footprints))
	}
	policy := wholeStackBase(request)
	data := gbBytes(dataGB)
	if need.InventoryBytes != nil || need.EstimatedBytes != nil || need.Counts != nil {
		return storageDemand{need: need, reservedVolume: data,
			reservedRoot: max(gbBytes(policy.base.StorageGB)+data, gbBytes(policy.floor.MinStorageGB))}, true
	}
	if data == 0 && need.GrowthBytes == 0 && need.BackupHistoryBytes == 0 {
		return storageDemand{}, false
	}
	if data > 0 {
		need.EstimatedBytes = &data
	}
	return storageDemand{need: need, reservedRoot: max(gbBytes(policy.base.StorageGB), gbBytes(policy.floor.MinStorageGB)-data)}, true
}

func gbBytes(gb float64) int64 { return int64(math.Round(gb * storageGBBytes)) }

func rentalPool(providerID, offeringID string, diskGB int, demand storageDemand) storagePool {
	node := "rental:" + providerID + ":" + offeringID
	disk := int64(diskGB) * storageGBBytes
	return storagePool{refs: []string{node + ":internal"}, nodeRef: node, volumeRef: "root", host: storageHostRental, medium: "internal",
		source: "provider-package", free: &disk, capacity: &disk, reserved: demand.reservedRoot, eligible: true}
}

func largerRentalPool(catalog stackkitrelease.UseCaseCatalog, catalogErr error, request core.WizardRecommendationRequest, providerID, offeringID string, demand storageDemand) (storagePool, bool) {
	var best storagePool
	found := false
	for _, offering := range monthlyruntime.Catalog() {
		id := string(offering.ID)
		if id == offeringID || !offeringAllowedInRequest(request, id) {
			continue
		}
		pkg, err := resolveManagedPackageForRequest(catalog, catalogErr, request, providerID, id)
		if err != nil || pkg.DiskGB <= 0 {
			continue
		}
		pool := rentalPool(providerID, id, pkg.DiskGB, demand)
		if pool.evidence(demand.need, nil).Status == "pass" && (!found || *pool.capacity < *best.capacity) {
			best, found = pool, true
		}
	}
	return best, found
}

// ownedPools lists the data root and every further filesystem of the chosen
// server, and names the one the data goes to: an external volume only when
// the root cannot hold the need and that volume can (as server fit places it).
func ownedPools(choice *core.WizardServerFitRequest, declared *core.WizardServerCapacity, inventory WizardRecommendationInventory, demand storageDemand) ([]storagePool, string) {
	worker, found := findOwnedWorker(choice, inventory.Workers)
	if found {
		pools := workerPools(worker, inventory, demand)
		return pools, selectedPool(pools, worker.Capabilities.Volumes, demand)
	}
	node := firstNonEmptyRecommendation(choice.ServerID, choice.Host, choice.Source, "server")
	root := storagePool{refs: []string{node + ":internal"}, nodeRef: node, volumeRef: "root", host: storageHostHome, medium: "internal",
		source: firstNonEmptyRecommendation(choice.Source, "unmeasured"), reserved: demand.reservedRoot, eligible: true}
	if observed := choice.ObservedCapacity; observed != nil && !observed.Stale {
		root.source = firstNonEmptyRecommendation(observed.Source, choice.Source, "substrate")
		root.capacity = positiveGB(observed.DiskGB)
		root.free = positiveGB(observed.FreeDiskGB)
	} else if observed == nil && declared != nil {
		root.capacity = positiveGB(declared.DiskGB)
	}
	return []storagePool{root}, root.refs[0]
}

func positiveGB(gb int) *int64 {
	if gb <= 0 {
		return nil
	}
	bytes := int64(gb) * storageGBBytes
	return &bytes
}

func workerPools(worker core.Worker, inventory WizardRecommendationInventory, demand storageDemand) []storagePool {
	node := firstNonEmptyRecommendation(worker.ServerID, worker.ID)
	host := storageHostHome
	if !isOwnedNonManagedWorker(worker) {
		host = storageHostRental
	}
	// A stale or offline reading is no measurement of the free space now.
	current := !strings.EqualFold(strings.TrimSpace(inventory.State), wizardRecommendationInventoryUnavailable) &&
		!inventory.StaleWorkerIDs[worker.ID] && (worker.ServerID == "" || !inventory.StaleWorkerIDs[worker.ServerID]) &&
		strings.EqualFold(strings.TrimSpace(worker.Status), "online")
	capabilities := worker.Capabilities
	root := storagePool{refs: []string{node + ":internal"}, nodeRef: node, volumeRef: "root", host: host, medium: "internal",
		source: "guard-inventory", capacity: positiveGB(capabilities.Disk), reserved: demand.reservedRoot, eligible: true}
	dataRoot := ""
	if fact := capabilities.StorageCapacity; fact != nil {
		dataRoot = fact.Path
		if current && fact.FreeGiB > 0 {
			root.free = new(int64(fact.FreeGiB * (1 << 30)))
			root.source = "guard-data-root"
		}
	} else if current && worker.UsageObserved && capabilities.Disk >= worker.Usage.Disk {
		root.free = new(int64(capabilities.Disk-worker.Usage.Disk) * storageGBBytes)
		root.source = "guard-disk-usage"
	}

	var pools []storagePool
	for _, volume := range capabilities.Volumes {
		ref := node + ":volume:" + volume.MountPoint
		if index := slices.IndexFunc(pools, func(pool storagePool) bool {
			// Two mounts of one labelled filesystem report the same size and
			// free space. Count that pool once.
			return volume.Label != "" && pool.label == volume.Label && pool.filesystem == volume.Filesystem &&
				pool.sizeGB == volume.SizeGB && pool.freeGB == volume.FreeGB
		}); index >= 0 {
			pools[index].refs = append(pools[index].refs, ref)
			continue
		}
		pool := storagePool{refs: []string{ref}, nodeRef: node, volumeRef: firstNonEmptyRecommendation(volume.Label, volume.MountPoint), host: host,
			medium: "internal", source: "guard-volume", capacity: positiveGB(volume.SizeGB), reserved: demand.reservedVolume,
			eligible: usableExternalVolume(volume, 0), mountPoint: volume.MountPoint,
			sizeGB: volume.SizeGB, freeGB: volume.FreeGB, label: volume.Label, filesystem: volume.Filesystem}
		if volume.External {
			pool.medium = "usb"
		}
		// Zero is how an unread free space arrives. It stays unknown.
		if current && volume.FreeGB > 0 && volume.FreeGB <= volume.SizeGB {
			pool.free = positiveGB(volume.FreeGB)
		}
		pools = append(pools, pool)
	}
	// A data root on one of those filesystems is that pool, not a second one.
	under := -1
	for index, pool := range pools {
		for _, ref := range pool.refs {
			mount := strings.TrimPrefix(ref, node+":volume:")
			if dataRoot != "" && (dataRoot == mount || strings.HasPrefix(dataRoot, strings.TrimSuffix(mount, "/")+"/")) &&
				(under < 0 || len(mount) > len(pools[under].mountPoint)) {
				under = index
			}
		}
	}
	if under < 0 {
		return append([]storagePool{root}, pools...)
	}
	pools[under].refs = append(root.refs, pools[under].refs...)
	pools[under].reserved, pools[under].eligible = root.reserved, true
	if root.free != nil {
		pools[under].free, pools[under].source = root.free, root.source
	}
	return pools
}

func selectedPool(pools []storagePool, volumes []core.StorageVolume, demand storageDemand) string {
	root := pools[0]
	for _, pool := range pools {
		if slices.ContainsFunc(pool.refs, func(ref string) bool { return strings.HasSuffix(ref, ":internal") }) {
			root = pool
		}
	}
	data := demand.reservedVolume + demand.need.GrowthBytes + demand.need.BackupHistoryBytes
	if planned := cmp.Or(demand.need.InventoryBytes, demand.need.EstimatedBytes); planned != nil {
		data += *planned
	}
	bound := cmp.Or(root.free, root.capacity)
	if bound == nil || *bound >= root.reserved-demand.reservedVolume+data {
		return root.refs[0]
	}
	volume, ok := largestFittingVolume(volumes, float64(data)/storageGBBytes)
	if !ok {
		return root.refs[0]
	}
	for _, pool := range pools {
		if slices.Contains(pool.refs, root.nodeRef+":volume:"+volume.MountPoint) {
			return pool.refs[0]
		}
	}
	return root.refs[0]
}

// otherHomeServers offers the person's other free, measured home servers.
// For a rental only their built-in disk counts.
func otherHomeServers(selectedNode string, internalOnly bool, inventory WizardRecommendationInventory, demand storageDemand) []core.WizardStorageAlternative {
	var alternatives []core.WizardStorageAlternative
	for _, worker := range inventory.Workers {
		if !isOwnedUnboundWorker(worker) || firstNonEmptyRecommendation(worker.ServerID, worker.ID) == selectedNode {
			continue
		}
		var best *core.WizardStorageAlternative
		for _, pool := range workerPools(worker, inventory, demand) {
			evidence := pool.evidence(demand.need, inventory.StorageForecasts)
			if evidence.Status != "pass" || (internalOnly && evidence.Medium != "internal") {
				continue
			}
			if best == nil || *evidence.RemainingBytes > *best.RemainingBytes {
				best = &core.WizardStorageAlternative{Host: storageHostHome, TargetRef: evidence.TargetRefs[0], Action: "select-target", RemainingBytes: evidence.RemainingBytes}
			}
		}
		if best != nil {
			alternatives = append(alternatives, *best)
		}
	}
	return alternatives
}

// evidence is the byte budget of capacityfit: reserve, kept growth and the
// planned data against measured free space. Without a free-space reading
// only the size of the pool can prove a shortfall, and nothing proves a fit.
func (p storagePool) evidence(need core.WizardStorageNeed, forecasts map[string]core.WizardStorageForecast) core.WizardStorageEvidence {
	e := core.WizardStorageEvidence{NodeRef: p.nodeRef, VolumeRef: p.volumeRef, TargetRefs: p.refs, Host: p.host, Medium: p.medium,
		Source: p.source, FreeBytes: p.free, CapacityBytes: p.capacity, ReservedBytes: p.reserved,
		RetainedGrowthBytes: need.GrowthBytes + need.BackupHistoryBytes, PlannedDataBytes: need.InventoryBytes, Uncertainty: []string{}}
	// Cameras without a retention leave a lower bound. It can prove a
	// shortfall and never a fit.
	partial := need.Counts != nil && need.Counts.Cameras > 0 && need.Counts.RetentionDays == 0
	if e.PlannedDataBytes == nil && !partial {
		e.PlannedDataBytes = need.EstimatedBytes
	}
	minimum := p.reserved + e.RetainedGrowthBytes
	if e.PlannedDataBytes != nil {
		minimum += *e.PlannedDataBytes
		e.RequiredBytes = &minimum
		if p.free != nil {
			e.RemainingBytes = new(*p.free - minimum)
		}
	} else {
		if need.EstimatedBytes != nil {
			minimum += *need.EstimatedBytes
		}
		e.Uncertainty = append(e.Uncertainty, "DATA_SIZE_UNKNOWN")
	}
	switch {
	case p.free == nil:
		e.Uncertainty = append(e.Uncertainty, "FREE_SPACE_UNKNOWN")
		e.Status, e.Reason = "unverified", "DATA_CAPACITY_UNVERIFIED"
		if p.capacity != nil && *p.capacity < minimum {
			e.Status, e.Reason = "fail", "DATA_CAPACITY_UNSATISFIED"
		}
	case *p.free < minimum:
		e.Status, e.Reason = "fail", "DATA_CAPACITY_UNSATISFIED"
	case e.PlannedDataBytes == nil:
		e.Status, e.Reason = "unverified", "DATA_CAPACITY_INTENT_MISSING"
	default:
		e.Status, e.Reason = "pass", "DATA_CAPACITY_PASS"
	}
	if !p.eligible {
		e.Status, e.Reason = "fail", "PRIMARY_STORAGE_UNSUITABLE"
	}
	if need.InventoryBytes == nil && e.PlannedDataBytes != nil {
		e.Uncertainty = append(e.Uncertainty, "DATA_SIZE_ESTIMATED")
	}
	if need.GrowthBytesPerDay > 0 && e.RemainingBytes != nil && *e.RemainingBytes >= 0 {
		e.PlanningDays = new(float64(*e.RemainingBytes) / float64(need.GrowthBytesPerDay))
	}
	for _, ref := range p.refs {
		if forecast, ok := forecasts[ref]; ok && p.free != nil && measuredStorageTrend(forecast) {
			e.Forecast, e.DaysRemaining = &forecast, &forecast.Exhaustion.EarliestDays
			return e
		}
	}
	e.Uncertainty = append(e.Uncertainty, "NO_RELIABLE_TREND")
	return e
}

// measuredStorageTrend admits only a steady measured growth that fills the
// filesystem within 90 days, as capacityfit does.
func measuredStorageTrend(f core.WizardStorageForecast) bool {
	if f.State != "growing" || f.Reason != "" || f.BucketCount < 5 || f.ObservedFrom.IsZero() ||
		f.LatestAt.Sub(f.ObservedFrom) < 4*24*time.Hour || f.Exhaustion == nil ||
		!(f.GrowthBytesPerDay > 0) || math.IsInf(f.GrowthBytesPerDay, 0) {
		return false
	}
	lo, hi := f.Exhaustion.EarliestDays, f.Exhaustion.LatestDays
	return lo > 0 && lo <= 90 && (hi == nil || (*hi >= lo && *hi <= 90))
}
