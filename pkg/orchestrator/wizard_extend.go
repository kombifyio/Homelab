package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// PrepareWizardExtend resolves changed workload placements onto the existing
// canonical servers and reads their pinned PLAN binding before desired state is
// saved. It neither provisions resources nor dispatches mutating commands.
func (o *Orchestrator) PrepareWizardExtend(ctx context.Context, tenantID, ownerID, stackID, runID, requestDigest string, before, candidate map[string]any) ([]jobs.StackKitLifecycleRequest, error) {
	return o.prepareWizardUseCaseChange(ctx, tenantID, ownerID, stackID, runID, requestDigest, before, candidate, nil)
}

// Removal uses the same canonical server admission, PLAN binding and durable
// Advanced group. Only its exact catalog-bound retired members may disappear.
func (o *Orchestrator) PrepareWizardUseCaseRemoval(ctx context.Context, tenantID, ownerID, stackID, runID, requestDigest string, before, candidate map[string]any, removal stackkitcommand.UseCaseRemoval) ([]jobs.StackKitLifecycleRequest, error) {
	if err := removal.Validate(); err != nil {
		return nil, err
	}
	return o.prepareWizardUseCaseChange(ctx, tenantID, ownerID, stackID, runID, requestDigest, before, candidate, removal.WorkloadRefs())
}

func (o *Orchestrator) prepareWizardUseCaseChange(ctx context.Context, tenantID, ownerID, stackID, runID, requestDigest string, before, candidate map[string]any, retired []string) ([]jobs.StackKitLifecycleRequest, error) {
	if o == nil || o.jobStore == nil || o.StackKitCommander() == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return nil, err
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID || stack.stackKitInstanceID == "" {
		return nil, ErrStackKitLifecycleUnavailable
	}
	targets, err := changedWizardNodesForRetirement(before, candidate, retired)
	if err != nil || len(targets) == 0 {
		return nil, err
	}
	store := o.canonicalServerRuntimeStore()
	if store == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	servers, err := store.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if err != nil {
		return nil, err
	}
	if err := admitHomeOperation(stack, ""); err != nil {
		return nil, err
	}
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(candidate)
	if err != nil {
		return nil, err
	}
	committed, err := registrySpecJSON(stack.config["stack_spec_v2"])
	if err != nil {
		return nil, err
	}
	wikiAdmission, err := jobs.PrepareManagedWikiChange(ctx, tenantID, ownerID, stackID, committed, raw, slices.Contains(retired, jobs.ManagedWikiWorkload))
	if err != nil {
		return nil, err
	}
	if raw, err = jobs.TerramateGenerationCandidate(raw); err != nil {
		return nil, err
	}
	o.mu.RLock()
	issuer := o.cfg.AdvancedIssuer
	o.mu.RUnlock()
	requests := make([]jobs.StackKitLifecycleRequest, 0, len(targets))
	for _, nodeRef := range targets {
		var selected *stackKitLifecycleAgentBinding
		serverID := ""
		for _, binding := range bindings {
			for _, server := range servers {
				if server.OwnerSubjectID != ownerID || server.WorkerID != binding.WorkerID || server.ID != binding.ServerID ||
					server.DecommissionedAt != nil || (server.ConnectionState != "connected" && server.ConnectionState != "degraded") {
					continue
				}
				ref, _ := server.Metadata["spec_node_id"].(string)
				if ref == "" {
					ref, _ = jobs.StackKitNodeRefForAgent(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)), binding.NodeRef)
				}
				if ref != nodeRef {
					continue
				}
				if selected != nil {
					return nil, fmt.Errorf("%w: node %s has multiple approved runtime bindings", ErrStackKitLifecycleUnavailable, nodeRef)
				}
				copy := binding
				selected, serverID = &copy, server.ID
			}
		}
		if selected == nil {
			return nil, fmt.Errorf("%w: node %s has no connected canonical approved server", ErrStackKitLifecycleUnavailable, nodeRef)
		}
		if err := o.authorizeApplicationOperation(ctx, tenantID, ownerID, serverID); err != nil {
			return nil, err
		}
		if err := o.AdmitExistingServerFirstSetup(ctx, tenantID, ownerID, stackID, serverID); err != nil {
			return nil, err
		}
		request := jobs.ApplyStackKitRolloutDefaults(jobs.StackKitLifecycleRequest{
			TenantID: tenantID, OwnerID: ownerID, StackID: stackID, StackKitInstanceID: stack.stackKitInstanceID,
			AgentID: selected.AgentID, NodeID: selected.NodeID, NodeRef: nodeRef,
			Operation: jobs.StackKitLifecycleAdvancedChangeSet, OwnerApproved: true, CandidateSpecJSON: raw,
			WizardExtend: &jobs.WizardExtendBinding{RunID: runID, RequestDigest: requestDigest},
		}, stackKitRolloutBinding(stack), stackKitCatalogRef(stack))
		request.WikiInstallAdmission = wikiAdmission
		request, err = jobs.PrepareWizardExtend(ctx, o.StackKitCommander(), issuer, request)
		if err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	jobIDs := make([]string, 0, len(requests))
	for _, request := range requests {
		jobIDs = append(jobIDs, request.DurableJobID)
	}
	for index := range requests {
		requests[index].WizardExtend.JobIDs = append([]string(nil), jobIDs...)
	}
	return requests, nil
}

// A plan tuple never moves the action to another server. The approved Guard
// still has to own this exact canonical node in the receiving stack.
func (o *Orchestrator) admitWizardExecutionNode(ctx context.Context, stack *orchestratorStack, request jobs.StackKitLifecycleRequest, binding stackKitLifecycleAgentBinding) error {
	if request.WizardExtend == nil || request.WizardExtend.ExecutionBinding == nil {
		return nil
	}
	if binding.ServerID == "" || request.WizardExtend.ExecutionBinding.NodeRef != request.NodeRef {
		return ErrStackKitLifecycleUnavailable
	}
	store := o.canonicalServerRuntimeStore()
	if store == nil {
		return ErrStackKitLifecycleUnavailable
	}
	server, err := store.GetServerRuntime(ctx, request.TenantID, binding.ServerID)
	if err != nil || server == nil || server.StackID != stack.id || server.TenantID != request.TenantID || server.OwnerSubjectID != request.OwnerID ||
		server.WorkerID != binding.WorkerID || server.DecommissionedAt != nil || server.DesiredState == "decommissioned" {
		return ErrStackKitLifecycleUnavailable
	}
	nodeRef, _ := server.Metadata["spec_node_id"].(string)
	if nodeRef == "" {
		nodeRef, _ = jobs.StackKitNodeRefForAgent(request.StackKit, binding.NodeRef)
	}
	if nodeRef != request.NodeRef {
		return ErrStackKitLifecycleUnavailable
	}
	return nil
}
