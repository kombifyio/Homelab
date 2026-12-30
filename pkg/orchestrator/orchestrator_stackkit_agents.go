package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

func (o *Orchestrator) admitStackKitLifecycleAgent(ctx context.Context, stack *orchestratorStack, requestedAgentID string) (stackKitLifecycleAgentBinding, error) {
	return o.admitStackKitLifecycleAgentOnServer(ctx, stack, requestedAgentID, "")
}

func (o *Orchestrator) admitStackKitLifecycleAgentOnServer(ctx context.Context, stack *orchestratorStack, requestedAgentID, requestedServerID string) (stackKitLifecycleAgentBinding, error) {
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return stackKitLifecycleAgentBinding{}, err
	}
	requestedAgentID = strings.TrimSpace(requestedAgentID)
	requestedServerID = strings.TrimSpace(requestedServerID)
	for _, binding := range bindings {
		if binding.AgentID == requestedAgentID && (requestedServerID == "" || binding.ServerID == requestedServerID) {
			return binding, nil
		}
	}
	return stackKitLifecycleAgentBinding{}, fmt.Errorf("%w: requested agent and server are not an approved worker binding of this stack", ErrStackKitLifecycleUnavailable)
}

type stackKitLifecycleAgentBinding struct {
	WorkerID string
	NodeRef  string
	NodeID   string
	ServerID string
	AgentID  string
	// StackKitCapabilities is the Guard's stored heartbeat list.
	StackKitCapabilities []string
	// Facts carries Guard-observed hardware/network facts for this node.
	Facts *jobs.StackKitNodeInventoryFacts
}

func workerObservedInventoryFacts(worker controlplane.Worker) *jobs.StackKitNodeInventoryFacts {
	facts := &jobs.StackKitNodeInventoryFacts{
		Arch:     strings.TrimSpace(worker.Arch),
		CPUCores: worker.CPUCores,
		// A server reports slightly less than its nominal size. StackKits
		// rounds its own measurement the same way.
		RAMGB:     (worker.RAMMB + 512) / 1024,
		StorageGB: worker.DiskGB,
	}
	if host, ok := worker.Resources["host"].(map[string]any); ok {
		if hw, ok := host["hardware"].(map[string]any); ok {
			switch v := hw["amd64_level"].(type) {
			case float64:
				facts.AMD64Level = int(v)
			case int:
				facts.AMD64Level = v
			case int64:
				facts.AMD64Level = int(v)
			}
		}
	}
	if facts.Arch == "" && facts.CPUCores <= 0 && facts.RAMGB <= 0 && facts.StorageGB <= 0 && facts.AMD64Level <= 0 {
		return nil
	}
	return facts
}

// storedStackKitCapabilities reads a worker's stored stackkit_capabilities;
// anything that is not a list of strings reads as none.
func storedStackKitCapabilities(stored any) []string {
	raw, err := json.Marshal(stored)
	var reported []string
	if err != nil || json.Unmarshal(raw, &reported) != nil {
		return nil
	}
	return reported
}

func (o *Orchestrator) approvedStackKitLifecycleAgentBindings(ctx context.Context, stack *orchestratorStack) ([]stackKitLifecycleAgentBinding, error) {
	kit := firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack))
	return o.stackKitAgentBindings(ctx, stack, jobs.NormalizeStackKitRef(kit) == modernHomelabKit)
}

// stackKitAgentBindings lists the approved agents of a stack. A server of a
// Modern Homelab is the node it was bound to at the setup, whatever its host is
// called; only a server without that binding is known by its host name.
func (o *Orchestrator) stackKitAgentBindings(ctx context.Context, stack *orchestratorStack, modern bool) ([]stackKitLifecycleAgentBinding, error) {
	if o.workerStore == nil {
		return nil, fmt.Errorf("%w: worker store is not configured", ErrStackKitLifecycleUnavailable)
	}
	workers, err := o.workerStore.ListWorkersByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: list stack workers: %v", ErrStackKitLifecycleUnavailable, err)
	}
	boundNodes := map[string]string{}
	if store := o.canonicalServerRuntimeStore(); modern && store != nil {
		servers, listErr := store.ListServerRuntimesByTenant(ctx, stack.tenantID, stack.id)
		if listErr != nil {
			return nil, fmt.Errorf("%w: list stack servers: %v", ErrStackKitLifecycleUnavailable, listErr)
		}
		for _, server := range servers {
			boundNodes[server.ID] = strings.TrimSpace(stringFromAny(server.Metadata["spec_node_id"]))
		}
	}
	bindings := make([]stackKitLifecycleAgentBinding, 0, len(workers))
	for _, worker := range workers {
		if worker.StackID != stack.id || worker.OwnerSubjectID != stack.ownerID || !worker.Approved ||
			strings.EqualFold(strings.TrimSpace(worker.Status), "revoked") ||
			strings.EqualFold(strings.TrimSpace(worker.Status), "rejected") {
			continue
		}
		serverID := strings.TrimSpace(stringFromAny(worker.Capabilities["server_id"]))
		bindings = append(bindings, stackKitLifecycleAgentBinding{
			WorkerID: worker.ID,
			NodeRef:  firstNonEmptyString(boundNodes[serverID], strings.TrimSpace(worker.Hostname)), ServerID: serverID,
			NodeID:               firstNonEmptyString(stringFromAny(worker.Capabilities["node_id"]), serverID, worker.Hostname),
			AgentID:              firstNonEmptyString(stringFromAny(worker.Capabilities["runtime_agent_id"]), worker.ID),
			StackKitCapabilities: storedStackKitCapabilities(worker.Capabilities["stackkit_capabilities"]),
			Facts:                workerObservedInventoryFacts(worker),
		})
	}
	return bindings, nil
}

// resolveStackKitNodeAgent returns the approved agent that owns one node of a
// Modern Homelab, with its server and stored Guard capabilities. A node with no
// agent, or with two, is refused instead of guessed.
func (o *Orchestrator) resolveStackKitNodeAgent(ctx context.Context, tenantID, ownerID, stackID, nodeRef string) (jobs.StackKitNodeAgent, error) {
	bindings, err := o.stackKitAgentBindings(ctx, &orchestratorStack{id: stackID, tenantID: tenantID, ownerID: ownerID}, true)
	if err != nil {
		return jobs.StackKitNodeAgent{}, err
	}
	var agent jobs.StackKitNodeAgent
	for _, binding := range bindings {
		if !strings.EqualFold(binding.NodeRef, strings.TrimSpace(nodeRef)) || binding.AgentID == "" {
			continue
		}
		if agent.AgentID != "" {
			return jobs.StackKitNodeAgent{}, fmt.Errorf("node %q of stack %s has more than one approved agent; refusing to guess", nodeRef, stackID)
		}
		agent = jobs.StackKitNodeAgent{
			AgentID: binding.AgentID, ServerID: binding.ServerID,
			StackKitCapabilities: binding.StackKitCapabilities,
			Facts:                binding.Facts,
		}
	}
	return agent, nil
}

// stackKitServerPublicIPv4 reads a tenant server's public IPv4 from its
// canonical runtime record, refusing a server of another owner.
func (o *Orchestrator) stackKitServerPublicIPv4(ctx context.Context, tenantID, ownerID, serverID string) (netip.Addr, bool, error) {
	store := o.canonicalServerRuntimeStore()
	if store == nil {
		return netip.Addr{}, false, ErrStackKitLifecycleUnavailable
	}
	server, err := store.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil {
		return netip.Addr{}, false, err
	}
	if server == nil || server.ID != serverID || server.TenantID != tenantID || server.OwnerSubjectID != ownerID {
		return netip.Addr{}, false, ErrStackKitLifecycleUnavailable
	}
	address, ok := jobs.ServerPublicIPv4(server.Metadata)
	if !ok {
		jobs.ObserveMissingCloudAddress(ctx, server)
	}
	return address, ok, nil
}

func advertisesStackKitCapabilities(worker *controlplane.Worker, required ...string) bool {
	if worker == nil {
		return false
	}
	raw, err := json.Marshal(worker.Capabilities["stackkit_capabilities"])
	var advertised []string
	if err != nil || json.Unmarshal(raw, &advertised) != nil {
		return false
	}
	return !slices.ContainsFunc(required, func(capability string) bool { return !slices.Contains(advertised, capability) })
}
