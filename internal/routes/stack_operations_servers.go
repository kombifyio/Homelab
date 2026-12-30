//nolint:goconst
package routes

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func (h stackOperationsRouteHandlers) operationServersFromStoreWithReads(ctx context.Context, ownerID, tenantID, stackID string, reads *stackOperationReads) ([]stackOperationServer, []stackCustodyLease, error) {
	inventory, err := h.operationServerInventoryFromStoreWithReads(ctx, ownerID, tenantID, stackID, reads)
	if err != nil {
		return nil, nil, err
	}
	return inventory.Servers, inventory.CustodyLeases, nil
}

func (h stackOperationsRouteHandlers) operationServerInventoryFromStoreWithReads(ctx context.Context, ownerID, tenantID, stackID string, reads *stackOperationReads) (operationServerInventory, error) {
	var (
		allManagedItems []managedRuntimeInventoryItem
		err             error
	)
	if reads != nil && reads.tenantID == tenantID && reads.ownerID == ownerID {
		records, leaseErr := reads.managedLeases(ctx, h)
		if leaseErr != nil {
			return operationServerInventory{}, leaseErr
		}
		allManagedItems = projectManagedRuntimeLeaseSnapshot(records, stackID)
	} else {
		allManagedItems, err = projectManagedRuntimeLeasesChecked(ctx, h.managedRuntimeLeases, tenantID, ownerID, stackID)
		if err != nil {
			return operationServerInventory{}, err
		}
	}
	canonical, terminal, err := h.canonicalOperationServersWithReads(ctx, ownerID, tenantID, stackID, reads)
	if err != nil {
		return operationServerInventory{}, err
	}
	// A lease only becomes a server with positive machine evidence. Everything
	// else is reported separately so a deleted VM cannot keep presenting as
	// infrastructure.
	managedRuntimeItems, custodyLeases := splitManagedRuntimeLeasesByMachineEvidence(allManagedItems, canonical, terminal)
	terminal = retiredOperationServersWithoutActiveSlot(canonical, terminal)
	servers := h.appendAssignableWorkersWithReads(ctx, nil, ownerID, tenantID, stackID, reads)
	servers = h.appendManagedRuntimeLeaseProjections(ctx, servers, managedRuntimeItems, len(canonical) == 0)
	return operationServerInventory{
		Servers:        h.finalizeOperationServersWithReads(ctx, tenantID, stackID, canonical, terminal, servers, managedRuntimeItems, reads),
		RetiredServers: terminal,
		CustodyLeases:  custodyLeases,
	}, nil
}

func retiredOperationServersWithoutActiveSlot(active, retired []stackOperationServer) []stackOperationServer {
	activeSlots := map[string]struct{}{}
	for _, server := range active {
		if slot, _ := server.Capabilities["runtime_slot_key"].(string); strings.TrimSpace(slot) != "" {
			activeSlots[strings.TrimSpace(slot)] = struct{}{}
		}
	}
	visible := make([]stackOperationServer, 0, len(retired))
	for _, server := range retired {
		slot, _ := server.Capabilities["runtime_slot_key"].(string)
		if _, replaced := activeSlots[strings.TrimSpace(slot)]; strings.TrimSpace(slot) != "" && replaced {
			continue
		}
		visible = append(visible, server)
	}
	return visible
}

// appendAssignableWorkersWithReads keeps unassigned Guard agents available to
// the stack assignment action without treating assigned worker rows as server
// authority. Workers whose credentials were revoked or whose canonical server
// is decommissioned, decommissioning, or already bound to a stack are excluded
// so removing one homelab never leaks its retired server onto another homelab.
func (h stackOperationsRouteHandlers) appendAssignableWorkersWithReads(ctx context.Context, servers []stackOperationServer, ownerID, tenantID, stackID string, reads *stackOperationReads) []stackOperationServer {
	var (
		workers []controlplane.Worker
		err     error
	)
	if reads != nil && reads.tenantID == tenantID {
		workers, err = reads.workersList(ctx, h)
	} else {
		workers, err = h.workerStore.ListWorkersByTenant(ctx, tenantID)
	}
	if err != nil {
		return servers
	}
	excludedWorkers := map[string]struct{}{}
	excludedLeases := map[string]struct{}{}
	if h.serverStore != nil {
		runtimes, rtErr := reads.listServerRuntimes(ctx, h, tenantID, "")
		if rtErr != nil {
			return servers
		}
		for _, runtime := range runtimes {
			hidden := controlplane.ServerHiddenFromCurrentInventory(runtime) ||
				strings.EqualFold(strings.TrimSpace(runtime.LifecycleState), string(serverregistry.LifecycleDecommissioning))
			assigned := strings.TrimSpace(runtime.StackID) != ""
			if !hidden && !assigned {
				continue
			}
			if workerID := strings.TrimSpace(runtime.WorkerID); workerID != "" {
				excludedWorkers[workerID] = struct{}{}
			}
			if leaseID := strings.TrimSpace(runtime.LeaseID); leaseID != "" {
				excludedLeases[leaseID] = struct{}{}
			}
		}
	}
	for index := range workers {
		worker := &workers[index]
		if worker.OwnerSubjectID != ownerID || strings.TrimSpace(worker.StackID) != "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(worker.Status), "revoked") {
			continue
		}
		if _, excluded := excludedWorkers[strings.TrimSpace(worker.ID)]; excluded {
			continue
		}
		if leaseID := managedLeaseIDForWorker(*worker); leaseID != "" {
			if _, excluded := excludedLeases[leaseID]; excluded {
				continue
			}
		}
		servers = append(servers, h.operationServerFromControlPlaneWorker(ctx, ownerID, stackID, worker))
	}
	return servers
}

// splitManagedRuntimeLeasesByMachineEvidence separates leases that back a real
// machine from custody-only records. A canonical server row bound to the lease
// is the strongest evidence; anything else must satisfy the lease-side
// evidence rule. The lease of a server that is decommissioned, whose provider
// resource is gone, is history once nobody can do anything about it.
func splitManagedRuntimeLeasesByMachineEvidence(
	items []managedRuntimeInventoryItem,
	canonical, retired []stackOperationServer,
) ([]managedRuntimeInventoryItem, []stackCustodyLease) {
	retiredLeases := make(map[string]struct{}, len(retired))
	for i := range retired {
		if leaseID := strings.TrimSpace(retired[i].LeaseID); leaseID != "" {
			retiredLeases[leaseID] = struct{}{}
		}
	}
	canonicalLeases := make(map[string]struct{}, len(canonical))
	for _, server := range canonical {
		if leaseID := strings.TrimSpace(server.LeaseID); leaseID != "" &&
			server.Capabilities["lifecycle_state"] != string(serverregistry.LifecycleDecommissioned) {
			canonicalLeases[leaseID] = struct{}{}
		}
	}
	backed := make([]managedRuntimeInventoryItem, 0, len(items))
	custody := []stackCustodyLease{}
	for _, item := range items {
		if item.CustodyResolved {
			continue
		}
		_, hasCanonical := canonicalLeases[item.LeaseID]
		if isMachine, reason := managedRuntimeLeaseMachineEvidence(item, hasCanonical); isMachine {
			backed = append(backed, item)
		} else {
			actions := managedRuntimeCustodyActions(item)
			if _, gone := retiredLeases[item.LeaseID]; gone && len(actions) == 0 {
				continue
			}
			custody = append(custody, stackCustodyLease{
				LeaseID:        item.LeaseID,
				ServerID:       item.ID,
				Label:          item.Hostname,
				Provider:       item.Provider,
				Reason:         reason,
				Status:         item.Status,
				LastKnownIP:    item.IP,
				UpdatedAt:      item.UpdatedAt,
				AllowedActions: actions,
			})
		}
	}
	return backed, custody
}

func managedRuntimeCustodyActions(item managedRuntimeInventoryItem) []string {
	isProviderControl := vmleases.IsHomelabProviderControlExecutionAuthority(vmleases.LeaseExecutionAuthority(item.ExecutionAuthority))
	if item.NativeActive && isProviderControl {
		return []string{"decommission"}
	}
	if !isProviderControl {
		return []string{"resolve_custody"}
	}
	return nil
}

func (h stackOperationsRouteHandlers) finalizeOperationServersWithReads(ctx context.Context, tenantID, stackID string, canonical, terminal, projections []stackOperationServer, managedRuntimeItems []managedRuntimeInventoryItem, reads *stackOperationReads) []stackOperationServer {
	servers := mergeCanonicalOperationServers(canonical, terminal, projections)
	markNonCanonicalOperationServerHealthUnverified(servers)
	// Execution authority is an immutable lease boundary. Apply it after the
	// canonical merge so a fresh Guard row cannot make a quarantined lease
	// actionable again.
	applyManagedRuntimeAuthorityToServers(servers, managedRuntimeItems)
	servers = h.enrichOperationServersWithReads(ctx, tenantID, stackID, servers, reads)
	sort.SliceStable(servers, func(i, j int) bool {
		if servers[i].Assignment != servers[j].Assignment {
			return servers[i].Assignment < servers[j].Assignment
		}
		return strings.ToLower(servers[i].Hostname) < strings.ToLower(servers[j].Hostname)
	})
	return servers
}

func markNonCanonicalOperationServerHealthUnverified(servers []stackOperationServer) {
	for index := range servers {
		server := &servers[index]
		if server.Source == "canonical-server" {
			continue
		}
		server.Health.State = "unknown"
		server.Health.CPUPercent = metricUnknown("%")
		server.Health.MemoryPercent = metricUnknown("%")
		server.Health.DiskPercent = metricUnknown("%")
		server.Health.UptimeSeconds = metricUnknown("s")
		server.Health.Notes = appendUniqueString(server.Health.Notes, "current health requires canonical Guard evidence")
	}
}

// canonicalServerPreCheckState derives a truthful pre-check projection from
// the runtime state instead of a perpetual "pending" literal: provider-managed
// servers are vetted by the lease lane, an active Guard enrollment has passed
// its checks, and terminal lifecycle states are reported as such.
func canonicalServerPreCheckState(runtime controlplane.ServerRuntime) string {
	if strings.TrimSpace(runtime.LeaseID) != "" {
		return managedRuntimePreCheckManaged
	}
	switch runtime.LifecycleState {
	case string(serverregistry.LifecycleActive):
		return "passed"
	case string(serverregistry.LifecycleFailed):
		return "failed"
	case string(serverregistry.LifecycleDecommissioning), string(serverregistry.LifecycleDecommissioned):
		return "not_applicable"
	default:
		return "pending"
	}
}

func (h stackOperationsRouteHandlers) canonicalOperationServersWithReads(ctx context.Context, ownerID, tenantID, stackID string, reads *stackOperationReads) ([]stackOperationServer, []stackOperationServer, error) {
	if h.serverStore == nil {
		return nil, nil, nil
	}
	runtimes, err := reads.listServerRuntimes(ctx, h, tenantID, stackID)
	if err != nil {
		return nil, nil, err
	}
	observedAt := time.Now().UTC()
	servers := make([]stackOperationServer, 0, len(runtimes))
	terminal := make([]stackOperationServer, 0)
	for _, runtime := range runtimes {
		if runtime.OwnerSubjectID != ownerID {
			continue
		}
		// The operations dashboard is the current, actionable inventory. A
		// decommissioned aggregate remains available through /api/v1/servers/{id}
		// and its transition history, but must not keep contributing a server
		// card, KPI, or readiness input after lifecycle completion.
		if runtime.LifecycleState == string(serverregistry.LifecycleDecommissioned) {
			terminal = append(terminal, terminalOperationServer(runtime, observedAt))
			continue
		}
		// Persisted canonical state is the truth. The registry sweeper is the
		// demotion authority: heartbeat freshness becomes a durable
		// connection/health write through ApplyServerEvent, so the cockpit,
		// /api/v1/servers, the transitions log, and the aggregate head all
		// report the same state (kombify-Techstack-nzy1.4, builds on #577).
		connection := runtime.ConnectionState
		shownHealth, _ := runtime.ShownHealth()
		health := string(shownHealth)
		lastSeen := ""
		var heartbeatAt *time.Time
		if runtime.LastHeartbeatAt != nil {
			heartbeatObservedAt := runtime.LastHeartbeatAt.UTC()
			heartbeatAt = &heartbeatObservedAt
			lastSeen = heartbeatObservedAt.Format(time.RFC3339Nano)
		}
		dashboardHealth := health
		if connection == string(serverregistry.ConnectionStale) || connection == string(serverregistry.ConnectionOffline) {
			dashboardHealth = connection
		}
		server := stackOperationServer{
			ID: runtime.ID, ServerID: runtime.ID, Hostname: firstNonEmptyString(serverRuntimeDisplayName(runtime, serverregistry.NormalizeRuntimeTarget(runtime.RuntimeTarget)), runtime.ID), Role: "primary",
			Status: connection, Assignment: "stack", KitDeploymentID: runtime.StackID, AgentID: runtime.WorkerID,
			LastSeen: lastSeen, Approved: runtime.LifecycleState == string(serverregistry.LifecycleActive),
			PreCheck: canonicalServerPreCheckState(runtime), Source: "canonical-server", LeaseID: runtime.LeaseID,
			DesiredState: runtime.DesiredState, Assignable: false,
			LastOutcome: outcome.Clone(runtime.LastOutcome),
			Capabilities: map[string]any{
				"lifecycle_state": runtime.LifecycleState, "connection_state": connection,
				"health_state": health, "reason_code": runtime.ReasonCode,
				"inventory_revision": runtime.InventoryRevision, "channels": runtime.Channels,
				"provider": runtime.ProviderRef, "worker_id": runtime.WorkerID,
			},
			Health: stackServerHealth{
				State: dashboardHealth, Source: "canonical-server", UpdatedAt: lastSeen,
				CPUPercent: metricUnknown("%"), MemoryPercent: metricUnknown("%"),
				DiskPercent: metricUnknown("%"), UptimeSeconds: metricUnknown("s"),
			},
			heartbeatAt: heartbeatAt,
			observedAt:  observedAt,
		}
		server.Capabilities = workerOperationCapabilitiesFromMetadata(server.Capabilities, runtime.Metadata)
		applyManagedRuntimeIdentityCapabilities(server.Capabilities, runtime.Metadata)
		applyServerInventoryMetadata(&server, runtime.Metadata, "canonical-server")
		if label := serverregistry.HostingerServerLabel(serverRuntimeDisplayName(runtime, serverregistry.NormalizeRuntimeTarget(runtime.RuntimeTarget))); label != "" {
			server.Hostname = label
		}
		servers = append(servers, server)
	}
	return servers, terminal, nil
}

func terminalOperationServer(runtime controlplane.ServerRuntime, observedAt time.Time) stackOperationServer {
	role := nodehandoff.NormalizeNodeRole(nodehandoff.StringFromMap(runtime.Metadata, nodehandoff.KeyServerNodeRole))
	if role == "" {
		role = nodehandoff.NormalizeNodeRole(nodehandoff.StringFromMap(runtime.Metadata, "node_role"))
	}
	if role == "" {
		role = "worker"
	}
	capabilities := map[string]any{
		"lifecycle_state":  runtime.LifecycleState,
		"connection_state": runtime.ConnectionState,
		"health_state":     runtime.HealthState,
		"reason_code":      runtime.ReasonCode,
		"provider":         runtime.ProviderRef,
	}
	applyManagedRuntimeIdentityCapabilities(capabilities, runtime.Metadata)
	return stackOperationServer{
		ID: runtime.ID, ServerID: runtime.ID, Hostname: firstNonEmptyString(runtime.Name, runtime.ID),
		Role: role, Status: string(serverregistry.LifecycleDecommissioned), Assignment: "stack",
		KitDeploymentID: runtime.StackID, AgentID: runtime.WorkerID, Approved: false,
		PreCheck: "not_applicable", Source: "canonical-tombstone", LeaseID: runtime.LeaseID,
		DesiredState: runtime.DesiredState, Assignable: false, Capabilities: capabilities,
		LastOutcome: outcome.Clone(runtime.LastOutcome),
		Health: stackServerHealth{
			State: "unknown", Source: "canonical-tombstone",
			CPUPercent: metricUnknown("%"), MemoryPercent: metricUnknown("%"),
			DiskPercent: metricUnknown("%"), UptimeSeconds: metricUnknown("s"),
			Notes: []string{"server generation is decommissioned"},
		},
		observedAt: observedAt,
	}
}

func applyManagedRuntimeIdentityCapabilities(capabilities map[string]any, metadata map[string]any) {
	for _, key := range []string{"runtime_slot_key", "runtime_slot_id", "runtime_slot_generation", "runtime_offering_id", "stackkit"} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			capabilities[key] = value
		}
	}
}

func mergeCanonicalOperationServers(canonical, terminal, legacy []stackOperationServer) []stackOperationServer {
	if len(canonical) == 0 {
		result := make([]stackOperationServer, 0, len(legacy))
		for _, candidate := range legacy {
			if !operationServerMatchesAny(candidate, terminal) {
				result = append(result, candidate)
			}
		}
		return dedupeOperationServers(result)
	}
	result := append([]stackOperationServer{}, canonical...)
	for _, candidate := range legacy {
		if operationServerMatchesAny(candidate, terminal) {
			continue
		}
		representedAt := -1
		for index, runtime := range canonical {
			if sameOperationServerIdentity(candidate, runtime) {
				representedAt = index
				break
			}
		}
		if representedAt < 0 {
			result = append(result, candidate)
			continue
		}
		mergeOperationServerFallback(&result[representedAt], candidate)
	}
	return dedupeOperationServers(result)
}

func operationServerMatchesAny(candidate stackOperationServer, references []stackOperationServer) bool {
	for _, reference := range references {
		if sameOperationServerIdentity(candidate, reference) {
			return true
		}
	}
	return false
}

func dedupeOperationServers(servers []stackOperationServer) []stackOperationServer {
	result := make([]stackOperationServer, 0, len(servers))
	for _, candidate := range servers {
		representedAt := -1
		for index := range result {
			if sameOperationServerIdentity(result[index], candidate) {
				representedAt = index
				break
			}
		}
		if representedAt < 0 {
			candidate.ServerID = operationServerCanonicalID(candidate)
			candidate.LeaseID = operationServerLeaseID(candidate)
			result = append(result, candidate)
			continue
		}
		mergeOperationServerFallback(&result[representedAt], candidate)
	}
	return result
}

func sameOperationServerIdentity(left, right stackOperationServer) bool {
	if left.ID != "" && left.ID == right.ID {
		return true
	}
	leftServerID, rightServerID := operationServerCanonicalID(left), operationServerCanonicalID(right)
	if leftServerID != "" && leftServerID == rightServerID {
		return true
	}
	leftLeaseID, rightLeaseID := operationServerLeaseID(left), operationServerLeaseID(right)
	if leftLeaseID != "" && leftLeaseID == rightLeaseID {
		return true
	}
	return left.AgentID != "" && left.AgentID == right.AgentID
}

func operationServerCanonicalID(server stackOperationServer) string {
	if serverID := firstNonEmptyString(server.ServerID, stringFromAnyMap(server.Capabilities, "server_id")); serverID != "" {
		return serverID
	}
	if leaseID := operationServerLeaseID(server); leaseID != "" {
		return runtimeidentity.LeaseServerID(leaseID)
	}
	if strings.HasPrefix(strings.TrimSpace(server.ID), "server_") {
		return strings.TrimSpace(server.ID)
	}
	return ""
}

func operationServerLeaseID(server stackOperationServer) string {
	return firstNonEmptyString(server.LeaseID, stringFromAnyMap(server.Capabilities, "lease_id"), stringFromAnyMap(server.Capabilities, "runtime_lease_id"))
}

// mergeOperationServerFallback keeps the first row authoritative. Callers put
// canonical/agent-observed rows first; lease projections may only fill missing
// inventory and unknown metrics.
func mergeOperationServerFallback(primary *stackOperationServer, fallback stackOperationServer) {
	if primary == nil {
		return
	}
	primary.ServerID = firstNonEmptyString(operationServerCanonicalID(*primary), operationServerCanonicalID(fallback))
	primary.LeaseID = firstNonEmptyString(operationServerLeaseID(*primary), operationServerLeaseID(fallback))
	primary.IP = firstServerAddress(primary.IP, fallback.IP)
	primary.HostAddresses = mergeServerAddresses(primary.HostAddresses, fallback.HostAddresses)
	primary.OS = firstNonEmptyString(primary.OS, fallback.OS)
	primary.OSVersion = firstNonEmptyString(primary.OSVersion, fallback.OSVersion)
	primary.Arch = firstNonEmptyString(primary.Arch, fallback.Arch)
	primary.Domains = mergeUniqueStrings(primary.Domains, fallback.Domains)
	primary.ServiceEndpoints = mergeServerEndpoints(primary.ServiceEndpoints, fallback.ServiceEndpoints)
	primary.StackKit = mergeServerStackKit(primary.StackKit, fallback.StackKit)
	primary.AgentID = firstNonEmptyString(primary.AgentID, fallback.AgentID)
	primary.ApprovedAt = firstNonEmptyString(primary.ApprovedAt, fallback.ApprovedAt)
	if primary.PreCheck == "" {
		primary.PreCheck = fallback.PreCheck
	}
	primary.Capabilities = mergeAnyMaps(fallback.Capabilities, primary.Capabilities)
	if primary.Health.CPUPercent.Status == "unknown" && fallback.Health.CPUPercent.Status != "unknown" {
		primary.Health.CPUPercent = fallback.Health.CPUPercent
	}
	if primary.Health.MemoryPercent.Status == "unknown" && fallback.Health.MemoryPercent.Status != "unknown" {
		primary.Health.MemoryPercent = fallback.Health.MemoryPercent
	}
	if primary.Health.DiskPercent.Status == "unknown" && fallback.Health.DiskPercent.Status != "unknown" {
		primary.Health.DiskPercent = fallback.Health.DiskPercent
	}
	if primary.Health.UptimeSeconds.Status == "unknown" && fallback.Health.UptimeSeconds.Status != "unknown" {
		primary.Health.UptimeSeconds = fallback.Health.UptimeSeconds
	}
}
