package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/jobs"
)

// Node names of a Modern Homelab (see jobs.localExecutionBindings): Home is
// the authority node and keeps its local backup; the Cloud member's
// applications are the ones with the remote copy.
const (
	modernHomeNodeRef  = "home-main"
	modernCloudNodeRef = "cloud-edge"
	// modernCloudSpecPath is the path `fleet join` persists the admitted
	// StackSpec at on the Cloud member (jobs.defaultStackKitSpecPath).
	modernCloudSpecPath = "stack-spec.yaml"
)

// resolveBackupNode addresses the server whose remote copy a backup job
// runs: its agent, kit and applied StackSpec. It resolves at dispatch rather
// than at scan time, because a stack can be re-enrolled between the two and a
// stale agent id would send the backup to a worker that no longer owns the
// node. nodeRef is the store's server within the stack (empty for a one-node
// kit, home-main or cloud-edge for a Modern Homelab: each server's copy runs
// on that server).
//
// Only an approved worker is admissible: dispatching to an unapproved
// enrollment would run a customer's backup against a machine the owner has not
// accepted. Two approved workers claiming one node is a control-plane
// inconsistency; picking one would make the backup land on an arbitrary
// machine, so this refuses and leaves the ambiguity visible.
//
// A Modern Cloud copy also needs Home: the Cloud member's recipient statement
// is countersigned there, so the request carries Home's agent for the relay
// and refuses when it has none. Home's own copy needs no relay: Home signs
// its own statement, as a Basement server does.
func (o *Orchestrator) resolveBackupNode(ctx context.Context, tenantID, ownerID, stackID, nodeRef string) (jobs.StackKitLifecycleRequest, error) {
	refused := jobs.StackKitLifecycleRequest{}
	tenantID, ownerID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), strings.TrimSpace(stackID)
	if o == nil || tenantID == "" || ownerID == "" || stackID == "" {
		return refused, fmt.Errorf("resolving a backup server requires exact tenant, owner and stack identity")
	}
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return refused, err
	}
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return refused, err
	}
	request := jobs.ApplyStackKitRolloutDefaults(jobs.StackKitLifecycleRequest{
		TenantID: tenantID, OwnerID: ownerID, StackID: stackID, StackName: stack.name,
		StackKitInstanceID: strings.TrimSpace(stack.stackKitInstanceID),
	}, stackKitRolloutBinding(stack), stackKitCatalogRef(stack))
	if jobs.NormalizeStackKitRef(request.StackKit) == "modern-homelab" {
		return resolveModernBackupNode(request, bindings, stackID, strings.TrimSpace(nodeRef))
	}
	for _, binding := range bindings {
		if binding.AgentID == "" || !jobs.IsStackKitAuthorityNode(request.StackKit, binding.NodeRef) {
			continue
		}
		if request.AgentID != "" {
			return refused, fmt.Errorf("stack %s has more than one approved agent; refusing to guess which one owns the runtime", stackID)
		}
		request.AgentID, request.NodeID, request.NodeRef = binding.AgentID, binding.NodeID, binding.NodeRef
	}
	if request.AgentID == "" {
		return refused, fmt.Errorf("stack %s %w", stackID, jobs.ErrServerNotConnected)
	}
	return request, nil
}

// resolveModernBackupNode addresses one Modern server's remote copy to that
// server; for the Cloud server it also carries Home's agent for the
// countersign relay. Each node must be owned by exactly one approved agent;
// a node with none refuses before any command is sent.
func resolveModernBackupNode(request jobs.StackKitLifecycleRequest, bindings []stackKitLifecycleAgentBinding, stackID, wantNode string) (jobs.StackKitLifecycleRequest, error) {
	refused := jobs.StackKitLifecycleRequest{}
	var cloud, home *stackKitLifecycleAgentBinding
	for i := range bindings {
		binding := &bindings[i]
		if binding.AgentID == "" {
			continue
		}
		nodeRef, err := jobs.StackKitNodeRefForAgent(request.StackKit, binding.NodeRef)
		if err != nil {
			continue
		}
		switch nodeRef {
		case modernCloudNodeRef:
			if cloud != nil {
				return refused, fmt.Errorf("stack %s has more than one approved agent for its Cloud server; refusing to guess which one owns the runtime", stackID)
			}
			cloud = binding
		case modernHomeNodeRef:
			if home != nil {
				return refused, fmt.Errorf("stack %s has more than one approved agent for its home server; refusing to guess which one countersigns", stackID)
			}
			home = binding
		}
	}
	switch wantNode {
	case modernHomeNodeRef:
		if home == nil {
			return refused, fmt.Errorf("stack %s %w for its home server", stackID, jobs.ErrServerNotConnected)
		}
		request.AgentID, request.NodeID, request.NodeRef = home.AgentID, home.NodeID, modernHomeNodeRef
		return request, nil
	case modernCloudNodeRef:
		if cloud == nil {
			return refused, fmt.Errorf("stack %s %w for its Cloud server", stackID, jobs.ErrServerNotConnected)
		}
		if home == nil {
			return refused, fmt.Errorf("stack %s %w for its home server to countersign the Cloud backup delivery", stackID, jobs.ErrServerNotConnected)
		}
		request.AgentID, request.NodeID, request.NodeRef = cloud.AgentID, cloud.NodeID, modernCloudNodeRef
		request.ModernHomeAgentID = home.AgentID
		// The member joined with the spec `fleet join` persisted; the rollout's
		// bound spec path is Home's, not the member's.
		request.SpecPath, request.BoundSpecPath = modernCloudSpecPath, ""
		return request, nil
	default:
		return refused, fmt.Errorf("stack %s backup job names no Modern server node (%q)", stackID, wantNode)
	}
}
