package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// useCaseAuthoringRequest resolves an installed workload to its already
// approved physical Guard. The compiler cannot select or provision a target.
func (o *Orchestrator) useCaseAuthoringRequest(ctx context.Context, tenantID, ownerID, stackID, workloadRef string, authorize func(context.Context, string, string, string) error) (jobs.StackKitLifecycleRequest, error) {
	var empty jobs.StackKitLifecycleRequest
	if o == nil || o.StackKitCommander() == nil {
		return empty, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return empty, err
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID || stack.stackKitInstanceID == "" {
		return empty, ErrStackKitLifecycleUnavailable
	}
	// The persisted canonical desired spec supplies placement; the receiving
	// CLI supplies the current canonical baseline and its native spec hash.
	spec, ok := stack.config["stack_spec_v2"].(map[string]any)
	if !ok {
		return empty, ErrStackKitLifecycleUnavailable
	}
	workloads, _ := spec["workloads"].(map[string]any)
	entry, ok := workloads[workloadRef].(map[string]any)
	if !ok {
		return empty, fmt.Errorf("selected workload is not installed")
	}
	kit := strings.TrimSpace(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)))
	modern := strings.EqualFold(kit, modernHomelabKit)
	var targetRefs []string
	if modern {
		// On a Modern Homelab, Home holds the single authoritative canonical
		// StackSpec for every workload (including home workloads placed by
		// siteRefs without nodeRefs and cloud-placed workloads on cloud-edge).
		targetRefs = []string{modernHomeNodeRef}
	} else {
		placement, _ := entry["placement"].(map[string]any)
		refs, _ := placement["nodeRefs"].([]any)
		nodes, _ := spec["nodes"].([]any)
		for _, raw := range refs {
			if ref, ok := raw.(string); ok && ref != "" {
				targetRefs = append(targetRefs, ref)
			}
		}
		if len(targetRefs) == 0 && len(nodes) == 1 {
			node, _ := nodes[0].(map[string]any)
			if ref, ok := node["id"].(string); ok {
				targetRefs = append(targetRefs, ref)
			}
		}
		if len(targetRefs) == 0 {
			return empty, fmt.Errorf("selected workload has no exact installed node")
		}
		sort.Strings(targetRefs)
	}
	if err := admitHomeOperation(stack, ""); err != nil {
		return empty, err
	}
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return empty, err
	}
	store := o.canonicalServerRuntimeStore()
	if store == nil {
		return empty, ErrStackKitLifecycleUnavailable
	}
	servers, err := store.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if err != nil {
		return empty, err
	}
	var selected *stackKitLifecycleAgentBinding
	serverID := ""
	for _, binding := range bindings {
		for _, server := range servers {
			if server.OwnerSubjectID != ownerID || server.WorkerID != binding.WorkerID || server.ID != binding.ServerID || server.DecommissionedAt != nil || (server.ConnectionState != "connected" && server.ConnectionState != "degraded") {
				continue
			}
			ref, _ := server.Metadata["spec_node_id"].(string)
			if ref == "" {
				ref, _ = jobs.StackKitNodeRefForAgent(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)), binding.NodeRef)
			}
			if ref != targetRefs[0] {
				continue
			}
			if selected != nil {
				return empty, fmt.Errorf("selected workload node has multiple approved runtime bindings")
			}
			copy := binding
			selected = &copy
			serverID = server.ID
		}
	}
	if selected == nil {
		return empty, ErrStackKitLifecycleUnavailable
	}
	if err := authorize(ctx, tenantID, ownerID, serverID); err != nil {
		return empty, err
	}
	request := jobs.ApplyStackKitRolloutDefaults(jobs.StackKitLifecycleRequest{TenantID: tenantID, OwnerID: ownerID, StackID: stackID, StackKitInstanceID: stack.stackKitInstanceID, AgentID: selected.AgentID, NodeID: selected.NodeID, NodeRef: targetRefs[0]}, stackKitRolloutBinding(stack), stackKitCatalogRef(stack))
	if modern {
		if linkStore := o.federationLinks(); linkStore != nil {
			link, linkErr := linkStore.GetFederationLink(ctx, tenantID, stackID)
			if linkErr != nil && !errors.Is(linkErr, controlplane.ErrNotFound) {
				return empty, fmt.Errorf("read which StackSpec the home server holds: %w", linkErr)
			}
			if linkErr == nil && link != nil {
				if held := strings.TrimSpace(link.HomeSpecPath); held != "" {
					request.SpecPath = held
				}
			}
		}
	}
	return request, nil
}

func (o *Orchestrator) ConfigureUseCaseInspectionAuthorization(authorize func(context.Context, string, string, string) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.useCaseInspectAuthorize = authorize
}

func (o *Orchestrator) InspectUseCaseConfiguration(ctx context.Context, tenantID, ownerID, stackID, workloadRef, moduleRef string) (stackkitcommand.UseCaseConfigurationEvidence, error) {
	if o == nil {
		return stackkitcommand.UseCaseConfigurationEvidence{}, ErrStackKitLifecycleUnavailable
	}
	o.mu.RLock()
	authorize := o.useCaseInspectAuthorize
	o.mu.RUnlock()
	if authorize == nil {
		return stackkitcommand.UseCaseConfigurationEvidence{}, ErrStackKitLifecycleUnavailable
	}
	request, err := o.useCaseAuthoringRequest(ctx, tenantID, ownerID, stackID, workloadRef, authorize)
	if err != nil {
		return stackkitcommand.UseCaseConfigurationEvidence{}, err
	}
	inspection := stackkitcommand.UseCaseConfiguration{WorkloadSlug: workloadRef, ModuleRef: moduleRef}
	return jobs.AuthorUseCaseConfiguration(ctx, o.StackKitCommander(), request, inspection)
}

func (o *Orchestrator) AuthorUseCaseConfiguration(ctx context.Context, tenantID, ownerID, stackID string, configuration stackkitcommand.UseCaseConfiguration) (stackkitcommand.UseCaseConfigurationEvidence, error) {
	request, err := o.useCaseAuthoringRequest(ctx, tenantID, ownerID, stackID, configuration.WorkloadSlug, o.authorizeApplicationOperation)
	if err != nil {
		return stackkitcommand.UseCaseConfigurationEvidence{}, err
	}
	return jobs.AuthorUseCaseConfiguration(ctx, o.StackKitCommander(), request, configuration)
}

func (o *Orchestrator) AuthorUseCaseRemoval(ctx context.Context, tenantID, ownerID, stackID string, removal stackkitcommand.UseCaseRemoval) (stackkitcommand.UseCaseRemovalEvidence, error) {
	if err := removal.Validate(); err != nil {
		return stackkitcommand.UseCaseRemovalEvidence{}, err
	}
	request, err := o.useCaseAuthoringRequest(ctx, tenantID, ownerID, stackID, removal.WorkloadRefs()[0], o.authorizeApplicationOperation)
	if err != nil {
		return stackkitcommand.UseCaseRemovalEvidence{}, err
	}
	return jobs.AuthorUseCaseRemoval(ctx, o.StackKitCommander(), request, removal)
}
