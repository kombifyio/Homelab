package routes

import (
	"context"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/availability"
	"github.com/kombifyio/homelab/pkg/controlplane"
	kscore "github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// Provenance of a worker's availability class.
const (
	workerAvailabilitySourceTransitions = "server-transitions"
	workerAvailabilitySourceConfirmed   = "user-confirmed"
	workerAvailabilitySourceNone        = "none"
)

// unifierUsageFreshness is how old the Guard's last host report may be before
// its usage no longer counts as an observation: a reading from a node that has
// been silent for longer is history, not the node's load.
const unifierUsageFreshness = wizardRecommendationInventoryTTL

// unifierWorkerFromRecordAt maps one registry record onto the Unifier's worker,
// reading usage freshness against now. Everything it states is something the
// record carries; what the Guard did not report stays absent (an empty vendor,
// level 0, a nil fact) because the consumers read those as "unknown" and never
// as a shortfall.
func unifierWorkerFromRecordAt(record controlplane.Worker, now time.Time) kscore.Worker {
	tags := unifierWorkerTags(record.Tags)
	if ip := strings.TrimSpace(record.IP); ip != "" {
		tags["ip"] = ip
	}
	if stackID := strings.TrimSpace(record.StackID); stackID != "" {
		tags["stack_id"] = stackID
	}
	if leaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(record.Capabilities)); leaseID != "" {
		tags["lease_id"] = leaseID
		tags["source"] = managedRuntimeInventorySource
	}
	worker := kscore.Worker{
		ID:       record.ID,
		Name:     record.Hostname,
		Type:     record.Type,
		Provider: record.Provider,
		Status:   record.Status,
		StackID:  strings.TrimSpace(record.StackID),
		Capabilities: kscore.WorkerCapabilities{
			CPU:            record.CPUCores,
			RAM:            record.RAMMB,
			Disk:           record.DiskGB,
			Arch:           record.Arch,
			OS:             record.OS,
			DockerVersion:  record.DockerVersion,
			HasNVMe:        record.HasNVME,
			HasHWTranscode: record.HasHWTranscode,
		},
		Tags: tags,
	}
	host, _ := record.Resources[workerInventoryHostKey].(map[string]any)
	hardware := hostHardwareFromMap(host)
	if gpu := strings.TrimSpace(record.GPU); gpu != "" {
		worker.Capabilities.GPU = &kscore.GPUInfo{Model: gpu}
	}
	if hardware != nil {
		applyHardwareFacts(&worker.Capabilities, hardware)
	}
	worker.Capabilities.Volumes = storageVolumesFromHost(host)
	worker.Capabilities.StorageCapacity = storageCapacityFromHost(host)
	worker.ObservedOS = observedOSFromHost(host)
	if record.LastSeenAt != nil && now.Sub(record.LastSeenAt.UTC()) <= unifierUsageFreshness {
		worker.Usage, worker.UsageObserved = workerUsageFromHost(host, worker.Capabilities)
	}
	if worker.Type == "" {
		worker.Type = "worker"
	}
	if worker.Provider == "" {
		worker.Provider = "local"
	}
	return worker
}

// observedOSFromHost reads the Guard's os-release fact back out of the stored
// host map. The os and os_version labels beside it are no substitute.
func observedOSFromHost(host map[string]any) *kscore.ObservedOS {
	row, _ := host[workerInventoryObservedOSKey].(map[string]any)
	clean := httpguard.SanitizeHostObservedOS(&httpguard.HostObservedOS{
		Family:       stringFromAny(row["family"]),
		Distribution: stringFromAny(row["distribution"]),
		Version:      stringFromAny(row["version"]),
	})
	if clean == nil {
		return nil
	}
	return &kscore.ObservedOS{Family: clean.Family, Distribution: clean.Distribution, Version: clean.Version}
}

func storageCapacityFromHost(host map[string]any) *kscore.StorageCapacityFact {
	if host == nil {
		return nil
	}
	row, ok := host["storage_capacity"].(map[string]any)
	if !ok || len(row) == 0 {
		return nil
	}
	freeGiB := 0.0
	switch v := row["free_gib"].(type) {
	case float64:
		freeGiB = v
	case int:
		freeGiB = float64(v)
	case int64:
		freeGiB = float64(v)
	}
	supportsOwnership, _ := row["supports_ownership"].(bool)
	clean := httpguard.SanitizeHostStorageCapacity(&httpguard.HostStorageCapacity{
		SourceRef:         stringFromAny(row["source_ref"]),
		Path:              stringFromAny(row["path"]),
		FreeGiB:           freeGiB,
		FilesystemType:    stringFromAny(row["filesystem_type"]),
		FilesystemClass:   stringFromAny(row["filesystem_class"]),
		SupportsOwnership: supportsOwnership,
	})
	if clean == nil {
		return nil
	}
	return &kscore.StorageCapacityFact{
		SourceRef:         clean.SourceRef,
		Path:              clean.Path,
		FreeGiB:           clean.FreeGiB,
		FilesystemType:    clean.FilesystemType,
		FilesystemClass:   clean.FilesystemClass,
		SupportsOwnership: clean.SupportsOwnership,
	}
}

// storageVolumesFromHost reads the Guard's data volumes back out of the stored
// host map. Sanitize drops anything that is not a customer data filesystem.
func storageVolumesFromHost(host map[string]any) []kscore.StorageVolume {
	if host == nil {
		return nil
	}
	raw, ok := host["volumes"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	parsed := make([]httpguard.HostVolume, 0, len(raw))
	for _, item := range raw {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		external, _ := row["external"].(bool)
		parsed = append(parsed, httpguard.HostVolume{
			MountPoint: stringFromAny(row["mount_point"]),
			SizeGB:     intFromAnyMap(row, "size_gb"),
			FreeGB:     intFromAnyMap(row, "free_gb"),
			Filesystem: stringFromAny(row["filesystem"]),
			Label:      stringFromAny(row["label"]),
			External:   external,
		})
	}
	clean := httpguard.SanitizeHostVolumes(parsed)
	if len(clean) == 0 {
		return nil
	}
	out := make([]kscore.StorageVolume, 0, len(clean))
	for _, volume := range clean {
		out = append(out, kscore.StorageVolume{
			MountPoint: volume.MountPoint,
			SizeGB:     volume.SizeGB,
			FreeGB:     volume.FreeGB,
			Filesystem: volume.Filesystem,
			Label:      volume.Label,
			External:   volume.External,
		})
	}
	return out
}

// applyHardwareFacts adds the Guard probe's machine facts to the capabilities.
// A GPU keeps the model the registration named and gains the vendor and the
// driver major the probe read; a driver major of 0 stays 0, which every reader
// treats as unknown.
func applyHardwareFacts(capabilities *kscore.WorkerCapabilities, hardware *httpguard.HostHardware) {
	capabilities.AMD64MicroarchitectureLevel = hardware.AMD64Level
	if gpu := hardware.GPU; gpu != nil {
		info := kscore.GPUInfo{Vendor: gpu.Vendor, DriverMajor: gpu.DriverMajor}
		if capabilities.GPU != nil {
			info.Model = capabilities.GPU.Model
		}
		capabilities.GPU = &info
	}
	if fact := hardware.Media; fact != nil {
		capabilities.Media = &kscore.HardwareFact{Class: fact.Class, Source: fact.Source}
		capabilities.HasHWTranscode = capabilities.HasHWTranscode || fact.Class == "hardware-transcode"
	}
	if fact := hardware.DiskClass; fact != nil {
		capabilities.DiskClass = &kscore.HardwareFact{Class: fact.Class, Source: fact.Source}
		capabilities.HasNVMe = capabilities.HasNVMe || fact.Class == "nvme"
	}
	if fact := hardware.PowerClass; fact != nil {
		capabilities.PowerClass = &kscore.HardwareFact{Class: fact.Class, Source: fact.Source}
	}
}

// workerUsageFromHost turns the Guard's last host report into absolute usage:
// each reported percentage times the node's capacity, rounded up so a reading
// never overstates the free room. A figure the Guard did not report stays 0.
// Only a report with all three figures is an observation; a measured zero counts.
func workerUsageFromHost(host map[string]any, capacity kscore.WorkerCapabilities) (kscore.WorkerUsage, bool) {
	sample, ok := controlplane.HostMetricSample(host)
	if !ok {
		return kscore.WorkerUsage{}, false
	}
	var usage kscore.WorkerUsage
	observed := true
	absolute := func(percent *float64, total int) int {
		if percent == nil || total <= 0 {
			observed = false
			return 0
		}
		return int(math.Ceil(*percent / 100 * float64(total)))
	}
	usage.CPU = absolute(sample.CPU, capacity.CPU)
	usage.RAM = absolute(sample.Memory, capacity.RAM)
	usage.Disk = absolute(sample.Disk, capacity.Disk)
	return usage, observed
}

// unifierServerEvidence is the canonical server rows and connection history of
// one tenant, read once per inventory so every worker is enriched from the same
// observation.
type unifierServerEvidence struct {
	now      time.Time
	byWorker map[string]controlplane.ServerRuntime
	byID     map[string]controlplane.ServerRuntime
	// historyRead is true only when the transition history was read. Without
	// it "no transitions" would claim the current state held for the whole
	// window, which is evidence the read never produced.
	historyRead bool
	transitions map[string][]controlplane.ServerStateTransition
}

// serverEvidence reads the tenant's servers and their connection transitions
// over the planning window. It is best effort by design: a failed read leaves
// the evidence out, which the planner reads as "no evidence", and never fails
// the recommendation that asked for the inventory.
func (api *UnifierAPI) serverEvidence(ctx context.Context, tenantID string, now time.Time) unifierServerEvidence {
	evidence := unifierServerEvidence{now: now}
	if api.servers == nil {
		return evidence
	}
	servers, err := api.servers.ListServerRuntimesByTenant(ctx, tenantID, "")
	if err != nil {
		slog.Warn("unifier_server_evidence_unavailable", "error", err.Error())
		return evidence
	}
	evidence.byWorker = make(map[string]controlplane.ServerRuntime, len(servers))
	evidence.byID = make(map[string]controlplane.ServerRuntime, len(servers))
	for _, server := range servers {
		if controlplane.ServerHiddenFromCurrentInventory(server) {
			continue
		}
		evidence.byID[server.ID] = server
		if workerID := strings.TrimSpace(server.WorkerID); workerID != "" {
			if current, taken := evidence.byWorker[workerID]; !taken || server.UpdatedAt.After(current.UpdatedAt) {
				evidence.byWorker[workerID] = server
			}
		}
	}
	if api.transitions == nil {
		return evidence
	}
	window := availability.NodeEvidenceWindow(now)
	rows, err := api.transitions.ListServerTransitionsSince(ctx, tenantID, "connection", window.Start, 0)
	if err != nil {
		slog.Warn("unifier_availability_evidence_unavailable", "error", err.Error())
		return evidence
	}
	evidence.historyRead = true
	evidence.transitions = make(map[string][]controlplane.ServerStateTransition)
	for _, row := range rows {
		evidence.transitions[row.ServerID] = append(evidence.transitions[row.ServerID], row)
	}
	return evidence
}

// apply adds the canonical server identity and the availability evidence to a
// worker mapped from its registry record. The server is the row bound to the
// worker (servers.worker_id); a worker whose runtime id is only named by its
// own capabilities falls back to that row.
func (e unifierServerEvidence) apply(worker *kscore.Worker, record controlplane.Worker) {
	server, found := e.byWorker[record.ID]
	if !found {
		server, found = e.byID[stringFromAny(record.Capabilities[workerFieldServerID])]
	}
	if !found {
		return
	}
	worker.ServerID = server.ID
	// The site of a server is what its enrollment recorded (owner-declared
	// pairing or a managed lease), never a provider name or a worker tag.
	worker.EnvironmentClass = string(serverregistry.NormalizeRuntimeTarget(server.RuntimeTarget).EnvironmentClass)
	worker.PublicAddressReady = publicAddressReady(server.Metadata)
	if stack := strings.TrimSpace(server.StackID); stack != "" {
		worker.StackID = stack
		if worker.Tags == nil {
			worker.Tags = map[string]string{}
		}
		worker.Tags["stack_id"] = stack
	}
	if leaseID := strings.TrimSpace(server.LeaseID); leaseID != "" {
		if worker.Tags == nil {
			worker.Tags = map[string]string{}
		}
		worker.Tags["lease_id"] = leaseID
		if string(server.RuntimeTarget.EnvironmentClass) == "cloud" || worker.Tags["source"] == "" {
			worker.Tags["source"] = managedRuntimeInventorySource
		}
	}
	if !e.historyRead {
		// The owner's word needs no history; an observation does.
		if confirmation, confirmed := controlplane.ServerAvailabilityConfirmationOf(server); confirmed {
			worker.Availability = &kscore.WorkerAvailability{
				Class: confirmation.Class, Source: workerAvailabilitySourceConfirmed, Confirmed: true,
				WindowDays: availability.NodeEvidenceWindowDays,
			}
		}
		return
	}
	worker.Availability = workerAvailabilityFor(server, e.transitions[server.ID], e.now)
}

// workerAvailabilityFor folds one server's connection history over the planning
// window into the class the Layout Planner reads. Observed evidence stays on
// the result even when the owner confirmed a class, so a surface can show the
// owner what the machine did next to what they said. The class itself is the
// owner's word once confirmed; before that it is only ever what the history
// supports, and "unknown" in every case it does not settle.
func workerAvailabilityFor(server controlplane.ServerRuntime, transitions []controlplane.ServerStateTransition, now time.Time) *kscore.WorkerAvailability {
	return workerAvailabilityFrom(server, nodeAvailabilityReport(server, transitions, now))
}

// nodeAvailabilityReport folds a server's connection transitions over the
// planning window; the server was enrolled when its row was created.
func nodeAvailabilityReport(server controlplane.ServerRuntime, transitions []controlplane.ServerStateTransition, now time.Time) availability.ServerReport {
	return availability.BuildServerReport(availability.NodeEvidenceWindow(now), availability.Input{
		ServerID: server.ID, EnrolledAt: server.CreatedAt, CurrentState: server.ConnectionState, Transitions: transitions,
	})
}

// workerAvailabilityFrom states the class for a folded report and the owner's
// confirmation, if any.
func workerAvailabilityFrom(server controlplane.ServerRuntime, report availability.ServerReport) *kscore.WorkerAvailability {
	result := &kscore.WorkerAvailability{
		Class:           availability.ClassifyNode(report),
		Source:          workerAvailabilitySourceTransitions,
		UptimeRatio:     report.UptimeRatio,
		ObservedSeconds: report.ObservedSeconds,
		WindowDays:      availability.NodeEvidenceWindowDays,
	}
	if report.ObservedSeconds == 0 {
		result.Source = workerAvailabilitySourceNone
	}
	if confirmation, confirmed := controlplane.ServerAvailabilityConfirmationOf(server); confirmed {
		result.Class, result.Source, result.Confirmed = confirmation.Class, workerAvailabilitySourceConfirmed, true
	}
	return result
}

// workers maps the owner's registry records, enriched from the tenant's
// canonical servers. records must already be filtered to the owner.
func (e unifierServerEvidence) workers(records []controlplane.Worker) []kscore.Worker {
	workers := make([]kscore.Worker, 0, len(records))
	for _, record := range records {
		worker := unifierWorkerFromRecordAt(record, e.now)
		e.apply(&worker, record)
		workers = append(workers, worker)
	}
	return workers
}

// An enrolled server may still be waiting for its first home. Only use
// new-home app choices if both sides of the binding agree. This does not
// authorize assignment, adoption, or installation.
func (e unifierServerEvidence) unassignedTarget(tenantID, ownerID, target string, records []controlplane.Worker) bool {
	server, found := e.byID[target]
	if !found || target == "" || server.ID != target || server.LeaseID != "" ||
		e.byWorker[server.WorkerID].ID != target || stringFromAnyMap(server.Metadata, "server_node_role") == "substrate" {
		return false
	}
	for _, worker := range records {
		if worker.ID != server.WorkerID {
			continue
		}
		if worker.StackID != "" || worker.Type == "substrate" || worker.LastSeenAt == nil ||
			e.now.Sub(worker.LastSeenAt.UTC()) > wizardRecommendationInventoryTTL ||
			validateWorkerRuntimeAssignment(server, worker, tenantID, ownerID, "") != nil {
			return false
		}
		id, err := assignmentServerID(worker)
		return err == nil && id == target && !serverCapabilitiesFromWorker(worker).holdsOwnHome()
	}
	return false
}
