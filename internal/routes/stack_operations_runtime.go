//nolint:goconst
package routes

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
)

func (h stackOperationsRouteHandlers) appendManagedRuntimeLeaseProjections(ctx context.Context, servers []stackOperationServer, items []managedRuntimeInventoryItem, includeAll bool) []stackOperationServer {
	for _, item := range items {
		if !includeAll && managedRuntimeLeaseRepresented(servers, item) {
			continue
		}
		server := stackServerFromManagedRuntime(item)
		h.applyManagedRuntimeMetrics(ctx, &server)
		servers = append(servers, server)
	}
	applyManagedRuntimeAuthorityToServers(servers, items)
	return servers
}

func applyManagedRuntimeAuthorityToServers(servers []stackOperationServer, items []managedRuntimeInventoryItem) {
	for _, item := range items {
		if item.NativeActive {
			continue
		}
		for index := range servers {
			if !managedRuntimeLeaseRepresentsServer(servers[index], item) {
				continue
			}
			server := &servers[index]
			server.Status = item.Status
			server.Approved = false
			server.Assignable = false
			server.PreCheck = "blocked"
			server.Health.State = item.Status
			server.Health.Notes = append(server.Health.Notes, "provider actions disabled: execution authority is "+firstNonEmptyString(item.AuthorityState, "unknown"))
			if server.Capabilities == nil {
				server.Capabilities = map[string]any{}
			}
			server.Capabilities["execution_authority"] = item.ExecutionAuthority
			server.Capabilities["authority_state"] = item.AuthorityState
		}
	}
}

func managedRuntimeLeaseRepresented(servers []stackOperationServer, item managedRuntimeInventoryItem) bool {
	for _, server := range servers {
		if managedRuntimeLeaseRepresentsServer(server, item) {
			return true
		}
	}
	return false
}

func managedRuntimeLeaseRepresentsServer(server stackOperationServer, item managedRuntimeInventoryItem) bool {
	leaseID := strings.TrimSpace(item.LeaseID)
	if leaseID != "" && (strings.TrimSpace(server.LeaseID) == leaseID || stringFromAnyMap(server.Capabilities, "lease_id") == leaseID) {
		return true
	}
	if item.IP != "" && server.IP == item.IP {
		return true
	}
	return item.RuntimeHost != "" && (server.IP == item.RuntimeHost || stringFromAnyMap(server.Capabilities, "runtime_ssh_host") == item.RuntimeHost)
}

// applyManagedRuntimeMetrics overlays measured telemetry onto a managed-runtime
// projection server. A managed lease projection carries no telemetry of its own,
// so without this overlay it always reports "unknown" health behind the honest
// "provisioned" placeholder. Once the runtime worker reports node_*{agent_id}
// samples into the TSDB (the same worker-heartbeat path manual nodes use), the
// real CPU/RAM/disk/uptime replace the placeholders.
func (h stackOperationsRouteHandlers) applyManagedRuntimeMetrics(ctx context.Context, server *stackOperationServer) {
	if h.backend == nil {
		return
	}
	overlayManagedRuntimeMetrics(server, func(query string) (float64, bool) {
		return h.queryInstantFloat(ctx, query)
	})
}

// overlayManagedRuntimeMetrics is the backend-agnostic core of
// applyManagedRuntimeMetrics: given an instant-query func it overlays the four
// dashboard metrics keyed by the node's agent_id. When at least one value is
// measured it marks the source promql, drops the "no live telemetry" note, and
// promotes a "provisioned" placeholder to measured "healthy". With no samples the
// honest lease-state projection is left untouched.
func overlayManagedRuntimeMetrics(server *stackOperationServer, query func(string) (float64, bool)) {
	if server == nil || query == nil {
		return
	}
	agentID := promLabelValue(server.AgentID)
	if agentID == "" {
		return
	}
	metricQueries := []struct {
		expr   string
		target *stackMetricValue
	}{
		{fmt.Sprintf(`avg(node_cpu_usage_percent{agent_id="%s"})`, agentID), &server.Health.CPUPercent},
		{fmt.Sprintf(`avg(node_memory_usage_percent{agent_id="%s"})`, agentID), &server.Health.MemoryPercent},
		{fmt.Sprintf(`max(node_disk_usage_percent{agent_id="%s"})`, agentID), &server.Health.DiskPercent},
		{fmt.Sprintf(`max(node_uptime_seconds{agent_id="%s"})`, agentID), &server.Health.UptimeSeconds},
	}
	measured := false
	for _, mq := range metricQueries {
		value, ok := query(mq.expr)
		if !ok {
			continue
		}
		*mq.target = metricKnown(value, mq.target.Unit)
		measured = true
	}
	if !measured {
		return
	}
	server.Health.Source = "promql"
	server.Health.Notes = dropManagedNoTelemetryNotes(server.Health.Notes)
	if server.Status == managedRuntimeStatusProvisioned {
		server.Status = "healthy"
		server.Health.State = "healthy"
	}
}

// dropManagedNoTelemetryNotes removes the "no live telemetry" projection note
// once real telemetry has been overlaid, so the placeholder note cannot
// contradict measured values.
func dropManagedNoTelemetryNotes(notes []string) []string {
	if len(notes) == 0 {
		return notes
	}
	filtered := make([]string, 0, len(notes))
	for _, note := range notes {
		if strings.Contains(note, "no live telemetry") {
			continue
		}
		filtered = append(filtered, note)
	}
	return filtered
}

func (h stackOperationsRouteHandlers) operationServerFromControlPlaneWorker(ctx context.Context, ownerID, stackID string, worker *controlplane.Worker) stackOperationServer {
	if worker == nil {
		return stackOperationServer{}
	}
	workerStackID := strings.TrimSpace(worker.StackID)
	assignment := "unassigned"
	if workerStackID == stackID {
		assignment = "stack"
	}
	role := strings.TrimSpace(worker.Type)
	if role == "" {
		role = "worker"
	}
	lastSeen := formatOptionalTime(worker.LastSeenAt)
	approvedAt := formatOptionalTime(worker.ApprovedAt)
	tags := controlPlaneWorkerTags(worker)
	metadata := nodehandoff.MergeMetadata(nodehandoff.MergeMetadata(worker.Resources, worker.Capabilities), nodehandoff.MetadataFromTags(tags))
	capabilities := workerOperationCapabilitiesFromMetadata(map[string]any{
		"cpu_cores":        worker.CPUCores,
		"ram_mb":           worker.RAMMB,
		"disk_gb":          worker.DiskGB,
		"gpu":              worker.GPU,
		"has_nvme":         worker.HasNVME,
		"has_hw_transcode": worker.HasHWTranscode,
		"docker_version":   worker.DockerVersion,
		"provider":         worker.Provider,
		"tags":             tags,
		"tenant_id":        worker.TenantID,
	}, metadata)

	server := stackOperationServer{
		ID:              worker.ID,
		Hostname:        firstNonEmptyString(worker.Hostname, worker.ID),
		Role:            role,
		Status:          controlPlaneWorkerConnectivityStatus(worker),
		Assignment:      assignment,
		KitDeploymentID: workerStackID,
		AgentID:         worker.ID,
		IP:              firstServerAddress(worker.IP),
		OS:              worker.OS,
		Arch:            worker.Arch,
		LastSeen:        lastSeen,
		Approved:        worker.Approved,
		ApprovedAt:      approvedAt,
		PreCheck:        registryUnknownStatus,
		Source:          workerRegistryInventorySource,
		Assignable:      true,
		Capabilities:    capabilities,
		Health:          h.controlPlaneWorkerHealth(ctx, worker),
	}
	applyServerInventoryMetadata(&server, metadata, workerRegistryInventorySource)
	return server
}

func workerOperationCapabilitiesFromMetadata(base map[string]any, metadata map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		base[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(role)
		base["node_role"] = nodehandoff.NormalizeNodeRole(role)
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		base[nodehandoff.KeyRequestedServices] = services
		base["services"] = services
	}
	for _, key := range []string{
		nodehandoff.KeyServerRemoteHost,
		nodehandoff.KeyServerRemoteUser,
		nodehandoff.KeyServerRemoteAuthMethod,
		nodehandoff.KeyServerRemoteCredential,
		nodehandoff.KeyServerRemoteSSHKey,
	} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			base[key] = value
		}
	}
	if port := nodehandoff.IntFromMap(metadata, nodehandoff.KeyServerRemotePort); port > 0 {
		base[nodehandoff.KeyServerRemotePort] = port
	}
	if nodehandoff.BoolFromMap(metadata, nodehandoff.KeyServerRemoteUseSudo) {
		base[nodehandoff.KeyServerRemoteUseSudo] = true
	}
	return base
}

func controlPlaneWorkerConnectivityStatus(worker *controlplane.Worker) string {
	if worker == nil || !worker.Approved {
		return "pending"
	}
	return string(runtimehealth.DeriveServerState(runtimehealth.ServerInput{Now: time.Now().UTC(), HeartbeatAt: worker.LastSeenAt}))
}

func (h stackOperationsRouteHandlers) controlPlaneWorkerHealth(ctx context.Context, worker *controlplane.Worker) stackServerHealth {
	state := controlPlaneWorkerConnectivityStatus(worker)
	updatedAt := ""
	if worker != nil {
		updatedAt = formatOptionalTime(worker.LastSeenAt)
	}
	health := stackServerHealth{
		State:         state,
		Source:        "worker-registry",
		CPUPercent:    metricUnknown("%"),
		MemoryPercent: metricUnknown("%"),
		DiskPercent:   metricUnknown("%"),
		UptimeSeconds: metricUnknown("s"),
		UpdatedAt:     updatedAt,
	}
	if h.backend != nil && worker != nil {
		agentID := promLabelValue(worker.ID)
		source := "worker-registry"
		metricQueries := map[string]*stackMetricValue{
			fmt.Sprintf(`avg(node_cpu_usage_percent{agent_id="%s"})`, agentID):    &health.CPUPercent,
			fmt.Sprintf(`avg(node_memory_usage_percent{agent_id="%s"})`, agentID): &health.MemoryPercent,
			fmt.Sprintf(`max(node_disk_usage_percent{agent_id="%s"})`, agentID):   &health.DiskPercent,
			fmt.Sprintf(`max(node_uptime_seconds{agent_id="%s"})`, agentID):       &health.UptimeSeconds,
		}
		for query, target := range metricQueries {
			value, ok := h.queryInstantFloat(ctx, query)
			if !ok {
				continue
			}
			*target = metricKnown(value, target.Unit)
			source = "promql"
		}
		health.Source = source
		if source != "promql" {
			health.Notes = []string{"metrics unknown"}
		}
		return health
	}
	health.Notes = []string{"metrics unavailable"}
	return health
}

func controlPlaneWorkerTags(worker *controlplane.Worker) string {
	if worker == nil || len(worker.Tags) == 0 {
		return ""
	}
	if raw, ok := worker.Tags["raw"].(string); ok {
		return raw
	}
	values := make([]string, 0, len(worker.Tags))
	for key := range worker.Tags {
		values = append(values, key)
	}
	sort.Strings(values)
	return strings.Join(values, ",")
}
