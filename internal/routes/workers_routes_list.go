package routes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"net/http"
	"sort"
	"strings"
	"time"
)

func (h workerRouteHandlers) list(e *httpx.Event) error {
	ownerID, err := requireWorkerOwner(e)
	if err != nil || ownerID == "" {
		return err
	}
	return h.listFromStore(e, ownerID)
}

func (h workerRouteHandlers) listFromStore(e *httpx.Event, ownerID string) error {
	pagination := ksapi.ParsePagination(e.Request)
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.list")
	if tenantErr != nil {
		return tenantErr
	}
	workers, err := h.wst.ListWorkersByTenant(e.Request.Context(), tenantID)
	if err != nil {
		// The 500 hides why the read failed; record the cause and its class so
		// the report tells an outage, a database restart and a data fault apart.
		httpx.RecordDependencyFailure(e, "workers.list.store", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch workers", nil)
	}
	tenantManagedRuntimeRecords, err := listTenantManagedRuntimeLeasesChecked(e.Request.Context(), h.managedRuntimeLeases, tenantID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "workers.list.managed_runtime", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch managed runtime inventory", nil)
	}
	managedRuntimeRecords := visibleManagedRuntimeLeases(tenantManagedRuntimeRecords, tenantID, ownerID)
	managedRuntimeLeases := managedRuntimeLeasesFromInventory(managedRuntimeRecords)
	tenantAttachmentAuthorities := nativeActiveManagedRuntimeLeases(tenantManagedRuntimeRecords)
	visibleAttachmentAuthorities := nativeActiveManagedRuntimeLeases(managedRuntimeRecords)
	managedRuntimeRecordByID := make(map[string]vmleases.LeaseInventoryRecord, len(managedRuntimeRecords))
	for index, lease := range managedRuntimeLeases {
		managedRuntimeRecordByID[string(lease.ID)] = managedRuntimeRecords[index]
	}
	_, _, duplicateAuthorityLeaseIDs := managedRuntimeLeaseAuthorityIDs(tenantManagedRuntimeRecords)
	if len(duplicateAuthorityLeaseIDs) > 0 {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Managed runtime authority returned duplicate leases", nil)
	}
	activeManagedLeaseIDs, inactiveManagedLeaseIDs, _ := managedRuntimeLeaseAuthorityIDs(managedRuntimeRecords)
	managedRuntimeLeaseGenerationDigests := managedRuntimeLeaseGenerationDigestProofs(tenantID, managedRuntimeLeases)
	attachmentConflictLeaseIDs := managedRuntimeAttachmentConflictLeaseIDs(workers, tenantAttachmentAuthorities, visibleAttachmentAuthorities, ownerID)
	response := make([]map[string]any, 0, len(workers))
	persistedManagedLeases := make(map[string]int)
	persistedManagedWorkers := make(map[string]controlplane.Worker)
	persistedManagedLeaseCounts := make(map[string]int)
	for _, worker := range workers {
		if worker.OwnerSubjectID == ownerID {
			leaseID := managedLeaseIDForWorker(worker)
			row := workerStoreResponse(worker)
			annotateManagedRuntimeWorkerAuthority(row, leaseID, managedRuntimeRecordByID)
			if leaseID != "" {
				persistedManagedLeaseCounts[leaseID]++
			}
			if existingIndex, exists := persistedManagedLeases[leaseID]; leaseID != "" && exists {
				if preferManagedLeaseWorker(worker, persistedManagedWorkers[leaseID]) {
					response[existingIndex] = row
					persistedManagedWorkers[leaseID] = worker
				}
				continue
			}
			if leaseID != "" {
				persistedManagedLeases[leaseID] = len(response)
				persistedManagedWorkers[leaseID] = worker
			}
			response = append(response, row)
		}
	}
	managedRuntimeItems := projectManagedRuntimeLeaseSnapshot(managedRuntimeRecords, "")
	for _, item := range managedRuntimeItems {
		if _, exists := persistedManagedLeases[item.LeaseID]; exists {
			continue
		}
		response = append(response, managedRuntimeWorkerResponse(item))
	}
	// Pagination is consumed as release evidence. Sort by the globally unique
	// worker id before slicing so page boundaries remain deterministic across
	// Postgres, MemoryStore, and appended managed-runtime projections.
	sort.Slice(response, func(i, j int) bool {
		return stringFromAny(response[i]["id"]) < stringFromAny(response[j]["id"])
	})
	duplicateManagedLeaseIDSet := make(map[string]struct{})
	for leaseID, count := range persistedManagedLeaseCounts {
		if count > 1 {
			duplicateManagedLeaseIDSet[leaseID] = struct{}{}
		}
	}
	duplicateManagedLeaseIDs := make([]string, 0, len(duplicateManagedLeaseIDSet))
	for leaseID := range duplicateManagedLeaseIDSet {
		duplicateManagedLeaseIDs = append(duplicateManagedLeaseIDs, leaseID)
	}
	sort.Strings(duplicateManagedLeaseIDs)
	workerInventorySHA256, err := workerInventoryBindingSHA256(
		response,
		activeManagedLeaseIDs,
		inactiveManagedLeaseIDs,
		duplicateManagedLeaseIDs,
		attachmentConflictLeaseIDs,
		managedRuntimeLeaseGenerationDigests,
	)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to attest worker inventory", nil)
	}
	canonicalizeWorkerInventoryResponse(response)
	total := len(response)
	start := pagination.Offset
	if start > len(response) {
		start = len(response)
	}
	end := start + pagination.PerPage
	if end > len(response) {
		end = len(response)
	}
	meta := ksapi.NewPaginatedMeta(total, pagination.Page, pagination.PerPage)
	managedRuntimeInventoryComplete := h.managedRuntimeLeases != nil
	meta.ManagedRuntimeInventoryComplete = &managedRuntimeInventoryComplete
	meta.WorkerInventorySHA256 = workerInventorySHA256
	meta.ManagedRuntimeActiveLeaseIDs = &activeManagedLeaseIDs
	meta.ManagedRuntimeInactiveLeaseIDs = &inactiveManagedLeaseIDs
	meta.ManagedRuntimeLeaseGenerationDigests = &managedRuntimeLeaseGenerationDigests
	meta.ManagedRuntimeDuplicateLeaseIDs = &duplicateManagedLeaseIDs
	meta.ManagedRuntimeAttachmentConflictLeaseIDs = &attachmentConflictLeaseIDs
	return httpx.SuccessWithMeta(e, http.StatusOK, response[start:end], meta)
}

func canonicalizeWorkerInventoryResponse(workers []map[string]any) {
	for _, worker := range workers {
		kitDeploymentID := strings.TrimSpace(stringFromAny(worker["stack_id"]))
		delete(worker, "stack_id")
		if kitDeploymentID != "" {
			worker["kit_deployment_id"] = kitDeploymentID
		}
	}
}

func managedRuntimeLeaseAuthorityIDs(records []vmleases.LeaseInventoryRecord) (active, inactive, duplicate []string) {
	active = make([]string, 0)
	inactive = make([]string, 0)
	duplicate = make([]string, 0)
	counts := make(map[string]int, len(records))
	activeByID := make(map[string]bool, len(records))
	for _, record := range records {
		lease := record.Lease
		leaseID := string(lease.ID)
		counts[leaseID]++
		if record.NativeActive() {
			activeByID[leaseID] = true
		} else if _, exists := activeByID[leaseID]; !exists {
			activeByID[leaseID] = false
		}
	}
	for leaseID, count := range counts {
		if activeByID[leaseID] {
			active = append(active, leaseID)
		} else {
			inactive = append(inactive, leaseID)
		}
		if count > 1 {
			duplicate = append(duplicate, leaseID)
		}
	}
	sort.Strings(active)
	sort.Strings(inactive)
	sort.Strings(duplicate)
	return active, inactive, duplicate
}

func managedRuntimeLeasesFromInventory(records []vmleases.LeaseInventoryRecord) []vmlease.Lease {
	leases := make([]vmlease.Lease, 0, len(records))
	for _, record := range records {
		leases = append(leases, record.Lease)
	}
	return leases
}

func nativeActiveManagedRuntimeLeases(records []vmleases.LeaseInventoryRecord) []vmlease.Lease {
	leases := make([]vmlease.Lease, 0, len(records))
	for _, record := range records {
		if record.NativeActive() {
			leases = append(leases, record.Lease)
		}
	}
	return leases
}

func managedRuntimeLeaseGenerationDigestProofs(tenantID string, leases []vmlease.Lease) []ksapi.ManagedRuntimeLeaseGenerationDigest {
	proofs := make([]ksapi.ManagedRuntimeLeaseGenerationDigest, 0, len(leases))
	for _, lease := range leases {
		digest, err := vmleases.ResourceGenerationDigest(tenantID, lease)
		if err != nil {
			// Keep the ordinary inventory readable for legacy or not-yet-enrolled
			// leases. Destructive proof consumers require exact 1:1 coverage and
			// therefore fail closed when any visible lease is omitted here.
			continue
		}
		proofs = append(proofs, ksapi.ManagedRuntimeLeaseGenerationDigest{
			LeaseID:                  strings.TrimSpace(string(lease.ID)),
			ResourceGenerationDigest: digest,
		})
	}
	sort.Slice(proofs, func(i, j int) bool {
		return proofs[i].LeaseID < proofs[j].LeaseID
	})
	return proofs
}

func annotateManagedRuntimeWorkerAuthority(row map[string]any, leaseID string, records map[string]vmleases.LeaseInventoryRecord) {
	if leaseID == "" {
		return
	}
	row["runtime_lane"] = serverruntime.RuntimeLaneMonthly
	record, ok := records[leaseID]
	if !ok {
		row["managed_runtime_lease_authority_state"] = "missing"
		row["approved"] = false
		row["approved_at"] = nil
		row["assignable"] = false
		return
	}
	lease := record.Lease
	row["desired_state"] = string(lease.DesiredState)
	row["execution_authority"] = string(record.ExecutionAuthority)
	row["managed_runtime_lease_authority_state"] = string(record.AuthorityState)
	if !record.NativeActive() {
		row["approved"] = false
		row["approved_at"] = nil
		row["assignable"] = false
		row["status"] = managedRuntimeAuthorityStatus(record)
	}
}

// managedRuntimeAttachmentConflictLeaseIDs attests tenant-wide attachments
// against caller-visible lease identities. Hidden leases and workers may mark
// a visible lease as conflicted when they share its stack, but their own ids or
// details never cross the response boundary.
func managedRuntimeAttachmentConflictLeaseIDs(workers []controlplane.Worker, tenantLeases, visibleLeases []vmlease.Lease, ownerID string) []string {
	visibility := newManagedRuntimeAttachmentVisibility(visibleLeases)
	visibility.markHiddenTenantLeaseConflicts(tenantLeases)
	for _, worker := range workers {
		visibility.markWorkerConflict(worker, ownerID)
	}
	return visibility.sortedConflictLeaseIDs()
}

type managedRuntimeAttachmentVisibility struct {
	visibleLeaseByID         map[string]vmlease.Lease
	visibleLeaseIDByServerID map[string]string
	visibleLeaseIDsByStackID map[string][]string
	conflicts                map[string]struct{}
}

func newManagedRuntimeAttachmentVisibility(visibleLeases []vmlease.Lease) *managedRuntimeAttachmentVisibility {
	visibility := &managedRuntimeAttachmentVisibility{
		visibleLeaseByID:         make(map[string]vmlease.Lease, len(visibleLeases)),
		visibleLeaseIDByServerID: make(map[string]string, len(visibleLeases)),
		visibleLeaseIDsByStackID: make(map[string][]string),
		conflicts:                make(map[string]struct{}),
	}
	for _, lease := range visibleLeases {
		leaseID := strings.TrimSpace(string(lease.ID))
		if leaseID == "" {
			continue
		}
		visibility.visibleLeaseByID[leaseID] = lease
		visibility.visibleLeaseIDByServerID[runtimeidentity.LeaseServerID(leaseID)] = leaseID
		if stackID := strings.TrimSpace(lease.Metadata["stack_id"]); stackID != "" {
			visibility.visibleLeaseIDsByStackID[stackID] = append(visibility.visibleLeaseIDsByStackID[stackID], leaseID)
		}
	}

	for stackID := range visibility.visibleLeaseIDsByStackID {
		sort.Strings(visibility.visibleLeaseIDsByStackID[stackID])
	}
	return visibility
}

func (v *managedRuntimeAttachmentVisibility) markConflict(leaseID string) {
	if _, visible := v.visibleLeaseByID[leaseID]; visible {
		v.conflicts[leaseID] = struct{}{}
	}
}

func (v *managedRuntimeAttachmentVisibility) markStackConflicts(stackID string) {
	for _, leaseID := range v.visibleLeaseIDsByStackID[strings.TrimSpace(stackID)] {
		v.markConflict(leaseID)
	}
}

func (v *managedRuntimeAttachmentVisibility) markHiddenTenantLeaseConflicts(tenantLeases []vmlease.Lease) {
	// A caller must not be allowed to prove a visible stack unattached while a
	// private active lease in the same tenant still protects it. Bind that
	// hidden fact only to caller-visible ids for the shared stack.
	for _, lease := range tenantLeases {
		leaseID := strings.TrimSpace(string(lease.ID))
		if _, visible := v.visibleLeaseByID[leaseID]; visible || !managedRuntimeLeaseActive(lease) {
			continue
		}
		v.markStackConflicts(lease.Metadata["stack_id"])
	}
}

func (v *managedRuntimeAttachmentVisibility) markWorkerConflict(worker controlplane.Worker, ownerID string) {
	ownerID = strings.TrimSpace(ownerID)
	rawLeaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(worker.Capabilities))
	rawServerID := stringFromAny(worker.Capabilities["server_id"])
	rawStackID := strings.TrimSpace(worker.StackID)
	foreignOrUnowned := strings.TrimSpace(worker.OwnerSubjectID) != ownerID

	lease, rawLeaseVisible := v.visibleLeaseByID[rawLeaseID]
	serverLeaseID, serverMatchesVisibleLease := v.visibleLeaseIDByServerID[rawServerID]

	if rawLeaseVisible {
		expectedServerID := runtimeidentity.LeaseServerID(rawLeaseID)
		authorityStackID := strings.TrimSpace(lease.Metadata["stack_id"])
		if foreignOrUnowned ||
			(rawServerID != "" && rawServerID != expectedServerID) ||
			(authorityStackID != "" && rawStackID != "" && rawStackID != authorityStackID) {
			v.markConflict(rawLeaseID)
		}
	}

	if serverMatchesVisibleLease && (foreignOrUnowned || !rawLeaseVisible || rawLeaseID != serverLeaseID) {
		v.markConflict(serverLeaseID)
	}
	// Stack-only evidence cannot select one lease when several visible leases
	// share the stack. Mark every candidate instead of silently accepting an
	// ambiguous destructive proof.
	if !rawLeaseVisible && !serverMatchesVisibleLease {
		v.markStackConflicts(rawStackID)
	}
}

func (v *managedRuntimeAttachmentVisibility) sortedConflictLeaseIDs() []string {
	leaseIDs := make([]string, 0, len(v.conflicts))
	for leaseID := range v.conflicts {
		leaseIDs = append(leaseIDs, leaseID)
	}
	sort.Strings(leaseIDs)
	return leaseIDs
}

func workerInventoryBindingSHA256(workers []map[string]any, activeLeaseIDs, inactiveLeaseIDs, duplicateLeaseIDs, attachmentConflictLeaseIDs []string, generationDigests []ksapi.ManagedRuntimeLeaseGenerationDigest) (string, error) {
	bindings := make([]map[string]any, 0, len(workers))
	for _, worker := range workers {
		bindings = append(bindings, map[string]any{
			"id":                                    worker["id"],
			"stack_id":                              worker["stack_id"],
			"lease_id":                              worker["lease_id"],
			"source":                                worker["source"],
			"runtime_lane":                          worker["runtime_lane"],
			"desired_state":                         worker["desired_state"],
			"managed_runtime_lease_authority_state": worker["managed_runtime_lease_authority_state"],
			"status":                                worker["status"],
			"created":                               worker["created"],
			"last_seen":                             worker["last_seen"],
			"decommissioned_at":                     worker["decommissioned_at"],
			"deleted_at":                            worker["deleted_at"],
		})
	}
	snapshot := struct {
		Workers                    []map[string]any                            `json:"workers"`
		ActiveLeaseIDs             []string                                    `json:"active_lease_ids"`
		InactiveLeaseIDs           []string                                    `json:"inactive_lease_ids"`
		DuplicateIDs               []string                                    `json:"duplicate_lease_ids"`
		AttachmentConflictLeaseIDs []string                                    `json:"attachment_conflict_lease_ids"`
		LeaseGenerationDigests     []ksapi.ManagedRuntimeLeaseGenerationDigest `json:"lease_generation_digests"`
	}{
		Workers:                    bindings,
		ActiveLeaseIDs:             activeLeaseIDs,
		InactiveLeaseIDs:           inactiveLeaseIDs,
		DuplicateIDs:               duplicateLeaseIDs,
		AttachmentConflictLeaseIDs: attachmentConflictLeaseIDs,
		LeaseGenerationDigests:     generationDigests,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func workerStoreResponse(worker controlplane.Worker) map[string]any {
	tags := ""
	if raw, ok := worker.Tags["raw"].(string); ok {
		tags = raw
	}
	leaseID := managedLeaseIDForWorker(worker)
	return map[string]any{
		"id":               worker.ID,
		"server_id":        workerServerID(worker, leaseID),
		"lease_id":         leaseID,
		"hostname":         worker.Hostname,
		"ip":               worker.IP,
		"os":               worker.OS,
		"arch":             worker.Arch,
		"stack_id":         worker.StackID,
		"approved":         worker.Approved,
		"approved_at":      worker.ApprovedAt,
		"last_seen":        worker.LastSeenAt,
		"created":          worker.CreatedAt,
		"cpu_cores":        worker.CPUCores,
		"ram_mb":           worker.RAMMB,
		"disk_gb":          worker.DiskGB,
		"gpu":              worker.GPU,
		"has_nvme":         worker.HasNVME,
		"has_hw_transcode": worker.HasHWTranscode,
		"docker_version":   worker.DockerVersion,
		"type":             worker.Type,
		"provider":         worker.Provider,
		"tags":             tags,
		"tenant_id":        worker.TenantID,
		"connected_at":     worker.CreatedAt,
		"status":           worker.Status,
		"source":           workerRegistryInventorySource,
		"assignable":       true,
	}
}

func managedLeaseIDForWorker(worker controlplane.Worker) string {
	leaseID := runtimeLeaseIDFromMetadata(worker.Capabilities)
	if leaseID == "" {
		return ""
	}
	if reportedServerID := stringFromAny(worker.Capabilities["server_id"]); reportedServerID != "" && reportedServerID != runtimeidentity.LeaseServerID(leaseID) {
		return ""
	}
	return leaseID
}

func workerServerID(worker controlplane.Worker, leaseID string) string {
	return firstNonEmpty(
		runtimeidentity.LeaseServerID(leaseID),
		stringFromAny(worker.Capabilities["server_id"]),
		runtimeServerIDForWorker(worker.ID),
	)
}

func preferManagedLeaseWorker(candidate, current controlplane.Worker) bool {
	candidateObservedAt := workerObservedAt(candidate)
	currentObservedAt := workerObservedAt(current)
	if !candidateObservedAt.Equal(currentObservedAt) {
		return candidateObservedAt.After(currentObservedAt)
	}
	return candidate.ID < current.ID
}

func workerObservedAt(worker controlplane.Worker) time.Time {
	if worker.LastSeenAt != nil {
		return worker.LastSeenAt.UTC()
	}
	if !worker.UpdatedAt.IsZero() {
		return worker.UpdatedAt.UTC()
	}
	return worker.CreatedAt.UTC()
}
