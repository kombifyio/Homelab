package routes

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// canonicalServersByStack loads the canonical serverregistry read model for
// the tenant and groups it by stack. A missing or failing canonical store is
// not an error here: the legacy projection then falls back to its historical
// `nodes` + `workers` composition until the Wave 2 cutover removes it.
func (h registryRouteHandlers) canonicalServersByStack(ctx context.Context, tenantID, ownerID string) map[string][]controlplane.ServerRuntime {
	if h.serverStore == nil {
		return nil
	}
	runtimes, err := h.serverStore.ListServerRuntimesByTenant(ctx, tenantID, "")
	if err != nil {
		return nil
	}
	return ownedServersByStack(runtimes, ownerID)
}

func ownedServersByStack(runtimes []controlplane.ServerRuntime, ownerID string) map[string][]controlplane.ServerRuntime {
	byStack := make(map[string][]controlplane.ServerRuntime, len(runtimes))
	for _, runtime := range runtimes {
		// Same owner filter as /api/v1/servers. Keeping it identical is what
		// makes the two routes return the same server set; a row this owner
		// cannot see canonically must not appear in the legacy list either.
		if runtime.OwnerSubjectID != ownerID {
			continue
		}
		stackID := strings.TrimSpace(runtime.StackID)
		byStack[stackID] = append(byStack[stackID], runtime)
	}
	for stackID := range byStack {
		servers := byStack[stackID]
		sort.SliceStable(servers, func(i, j int) bool { return servers[i].ID < servers[j].ID })
	}
	return byStack
}

// registryServersForStack composes the legacy server list for one stack. The
// canonical aggregate is authoritative for identity, lifecycle, connection,
// health, heartbeat, lease, and stack association; the legacy `nodes` row only
// contributes the shape fields that have no canonical equivalent yet
// (hostname, role, role_label). Nodes without a canonical counterpart keep the
// historical worker-heartbeat composition so an un-migrated deployment does
// not lose its server list; that fallback disappears with the legacy tables in
// kombify-Techstack-nzy1.7.
//
// The returned map resolves every server reference a stored service can carry
// (legacy node id or canonical server id) to that server's hosting class, so a
// service on a node linked by worker or lease identity reports the class of
// the canonical server the node matched.
func registryServersForStack(
	runtimes []controlplane.ServerRuntime,
	nodes []controlplane.Node,
	workersByID map[string]controlplane.Worker,
	now time.Time,
) ([]registryServer, map[string]string) {
	servers := make([]registryServer, 0, len(runtimes)+len(nodes))
	classByServerRef := make(map[string]string, len(runtimes)+len(nodes))
	consumed := make(map[string]bool, len(runtimes))
	for _, node := range nodes {
		runtime, ok := matchCanonicalServerForNode(runtimes, consumed, node)
		var server registryServer
		if ok {
			consumed[runtime.ID] = true
			server = registryServerFromCanonical(runtime, node)
		} else {
			server = serverRegistryRecordFromStoreWithHealth(node, workersByID[node.WorkerID], now)
		}
		servers = append(servers, server)
		classByServerRef[node.ID] = server.EnvironmentClass
		classByServerRef[server.ID] = server.EnvironmentClass
	}
	for _, runtime := range runtimes {
		if consumed[runtime.ID] {
			continue
		}
		server := registryServerFromCanonical(runtime, controlplane.Node{})
		servers = append(servers, server)
		classByServerRef[server.ID] = server.EnvironmentClass
	}
	return servers, classByServerRef
}

// registryServerEnvironmentClass serves the same class as /api/v1/servers and
// never an empty value: a target without a class is unknown, not local.
func registryServerEnvironmentClass(runtime controlplane.ServerRuntime) string {
	if class := servedRuntimeTarget(runtime).EnvironmentClass; class != "" {
		return string(class)
	}
	return string(serverregistry.EnvironmentUnknown)
}

// registryServiceEnvironmentClass resolves a service's server reference to its
// server's class. A reference no listed server claims has no placement
// evidence (unknown); a service without any server has no class at all.
func registryServiceEnvironmentClass(serverID string, classByServerRef map[string]string) string {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return ""
	}
	if class, ok := classByServerRef[serverID]; ok && class != "" {
		return class
	}
	return string(serverregistry.EnvironmentUnknown)
}

// matchCanonicalServerForNode binds a legacy node row to its canonical
// aggregate. The Guard inventory path already writes the node under the
// canonical server identity, so identity equality is the primary match; worker
// and lease identity cover rows written before that convention.
func matchCanonicalServerForNode(runtimes []controlplane.ServerRuntime, consumed map[string]bool, node controlplane.Node) (controlplane.ServerRuntime, bool) {
	nodeID := strings.TrimSpace(node.ID)
	nodeWorkerID := strings.TrimSpace(node.WorkerID)
	nodeLeaseID := strings.TrimSpace(stringFromAnyMap(node.Metadata, runtimeLeaseIDKey))
	for _, match := range []func(controlplane.ServerRuntime) bool{
		func(runtime controlplane.ServerRuntime) bool { return nodeID != "" && runtime.ID == nodeID },
		func(runtime controlplane.ServerRuntime) bool {
			return nodeWorkerID != "" && strings.TrimSpace(runtime.WorkerID) == nodeWorkerID
		},
		func(runtime controlplane.ServerRuntime) bool {
			return nodeLeaseID != "" && strings.TrimSpace(runtime.LeaseID) == nodeLeaseID
		},
	} {
		for _, runtime := range runtimes {
			if consumed[runtime.ID] || !match(runtime) {
				continue
			}
			return runtime, true
		}
	}
	return controlplane.ServerRuntime{}, false
}

// registryServerFromCanonical maps the canonical aggregate onto the Registry
// Services BFF Node projection. Documented mapping (canonical -> projection):
//
//	id            <- Aggregate.ID                (same value as /api/v1/servers `id`)
//	kit_deployment_id <- Aggregate.StackID
//	name          <- Aggregate.Name
//	worker_id     <- Aggregate.WorkerID
//	lease_id      <- Aggregate.LeaseID
//	last_seen     <- Aggregate.LastHeartbeatAt   (RFC3339Nano, same instant as
//	                                              connection.last_heartbeat_at)
//	status        <- serverregistry.LegacyServerState(connection, health)
//	health_state  <- same value as status; the BFF shape carries the single
//	                 collapsed state twice and clients read both
//	rollout_ready <- serverregistry.LegacyRolloutReady(lifecycle, connection, health)
//
// Fields with no canonical equivalent are taken from the legacy node row and
// are never invented: `hostname`, `role`, and `role_label` stay node-derived,
// and `role` keeps its historical "foundation" default when the node carries
// none. Nothing here recomputes freshness — persisted canonical state is the
// only source, per kombify-Techstack-nzy1.4 / #577.
func registryServerFromCanonical(runtime controlplane.ServerRuntime, node controlplane.Node) registryServer {
	role := strings.TrimSpace(node.Role)
	if role == "" {
		role = registryFoundationRole
	}
	name := firstNonEmptyString(runtime.Name, node.Name, runtime.WorkerID, runtime.ID)
	health, _ := runtime.ShownHealth()
	state := serverregistry.LegacyServerState(runtime.ConnectionState, string(health))
	return registryServer{
		ID:              runtime.ID,
		KitDeploymentID: firstNonEmptyString(runtime.StackID, node.StackID),
		Name:            name,
		Hostname:        firstNonEmptyString(node.Name, name),
		Role:            role,
		RoleLabel:       registryRoleLabel(role),
		WorkerID:        firstNonEmptyString(runtime.WorkerID, node.WorkerID),
		LeaseID:         firstNonEmptyString(runtime.LeaseID, stringFromAnyMap(node.Metadata, runtimeLeaseIDKey)),
		Status:          string(state),
		HealthState:     string(state),
		LastSeen:        formatOptionalTime(runtime.LastHeartbeatAt),
		RolloutReady:    serverregistry.LegacyRolloutReady(runtime.LifecycleState, runtime.ConnectionState, runtime.HealthState),

		EnvironmentClass: registryServerEnvironmentClass(runtime),
	}
}

// serverRegistryRecordFromStoreWithHealth shapes a legacy `nodes` row that has
// no canonical server aggregate behind it.
//
// Wave 2 (kombify-Techstack-nzy1.7) collapsed the read here: it no longer
// recomputes freshness from the satellite `workers.last_seen_at` at request
// time. `nodes` and `workers` are read-only satellites now — they contribute
// identity and shape (hostname, role), never a runtime verdict. A row without
// an aggregate projects as `provisioned` and is never rollout-ready, so the
// Registry Services can still show that the server exists without claiming a
// health state nothing persisted. The row itself is untouched.
func serverRegistryRecordFromStoreWithHealth(node controlplane.Node, worker controlplane.Worker, _ time.Time) registryServer {
	role := strings.TrimSpace(node.Role)
	if role == "" {
		role = registryFoundationRole
	}
	name := firstNonEmptyString(node.Name, node.WorkerID, node.ID)
	state := serverregistry.LegacySatelliteState()
	return registryServer{
		ID:              node.ID,
		KitDeploymentID: node.StackID,
		Name:            name,
		Hostname:        name,
		Role:            role,
		RoleLabel:       registryRoleLabel(role),
		WorkerID:        node.WorkerID,
		LeaseID:         firstNonEmptyString(stringFromAnyMap(node.Metadata, "lease_id"), stringFromAnyMap(worker.Capabilities, "lease_id")),
		Status:          string(state),
		HealthState:     string(state),
		LastSeen:        formatOptionalTime(worker.LastSeenAt),
		RolloutReady:    state == runtimehealth.ServerHealthy,

		EnvironmentClass: string(serverregistry.EnvironmentUnknown),
	}
}

// serverRegistryRecordFromWorkerStore shapes a `workers` row that has neither a
// canonical aggregate nor a `nodes` row. Same Wave 2 collapse as above: the
// worker heartbeat is satellite evidence, not a persisted runtime verdict, so
// it is reported as `last_seen` and nothing more.
func serverRegistryRecordFromWorkerStore(worker controlplane.Worker) registryServer {
	role := strings.TrimSpace(worker.Type)
	if role == "" {
		role = registryFoundationRole
	}
	name := firstNonEmptyString(worker.Hostname, worker.ID)
	state := serverregistry.LegacySatelliteState()
	return registryServer{
		ID:              worker.ID,
		KitDeploymentID: worker.StackID,
		Name:            name,
		Hostname:        name,
		Role:            role,
		RoleLabel:       registryRoleLabel(role),
		WorkerID:        worker.ID,
		LeaseID:         stringFromAnyMap(worker.Capabilities, "lease_id"),
		Status:          string(state),
		HealthState:     string(state),
		LastSeen:        formatOptionalTime(worker.LastSeenAt),
		RolloutReady:    worker.Approved && state == runtimehealth.ServerHealthy,

		EnvironmentClass: string(serverregistry.EnvironmentUnknown),
	}
}

func registryRoleLabel(role string) string {
	switch role {
	case registryFoundationRole, "main", "standalone", "control-plane":
		return "Foundation Node"
	case "storage":
		return "Storage Node"
	default:
		return "Worker Node"
	}
}
