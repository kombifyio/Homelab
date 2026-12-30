package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// replayWizardExtend returns the original accepted job before reading mutable
// worker bindings. An HTTP retry never dispatches again: RequeuePendingJobs
// alone takes up a pending row that a restart left without a process.
func (o *Orchestrator) replayWizardExtend(ctx context.Context, request jobs.StackKitLifecycleRequest) (string, bool, error) {
	if request.WizardExtend == nil {
		return "", false, nil
	}
	if _, err := jobs.NormalizeStackKitLifecycleRequest(request); err != nil {
		return "", false, err
	}
	if o == nil || o.jobStore == nil {
		return "", false, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, request.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: request.TenantID, OwnerID: request.OwnerID})
	if err != nil {
		return "", false, err
	}
	if stack.ownerID != request.OwnerID || stack.tenantID != request.TenantID {
		return "", false, controlplane.ErrNotFound
	}
	existing, err := o.jobStore.GetJob(ctx, request.TenantID, request.DurableJobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if existing.StackID != request.StackID || existing.Type != string(jobs.JobTypeStackKitLifecycle) || !jobs.MatchesWizardExtendReceipt(existing.Result, request) {
		return "", false, fmt.Errorf("%w: wizard extension belongs to another accepted request", controlplane.ErrConflict)
	}
	if strings.EqualFold(existing.State, persistentStatePending) && jobs.IsWizardExtendRunRolledBack(stack.config, request.WizardExtend.RunID) {
		return "", false, fmt.Errorf("%w: wizard extension run %s was rolled back", controlplane.ErrConflict, request.WizardExtend.RunID)
	}
	return existing.ID, true, nil
}

func changedWizardNodesForRetirement(before, candidate map[string]any, retired []string) ([]string, error) {
	old, _ := before["workloads"].(map[string]any)
	next, _ := candidate["workloads"].(map[string]any)
	nodes, _ := candidate["nodes"].([]any)
	defaultNode := ""
	if len(nodes) == 1 {
		node, _ := nodes[0].(map[string]any)
		defaultNode, _ = node["id"].(string)
	}

	changed := map[string]bool{}
	allowedRetired := map[string]bool{}
	for _, ref := range retired {
		if allowedRetired[ref] {
			return nil, fmt.Errorf("retired workload selection is duplicated")
		}
		if _, exists := old[ref]; !exists {
			return nil, fmt.Errorf("retired workload %s is not installed", ref)
		}
		if _, exists := next[ref]; exists {
			return nil, fmt.Errorf("retired workload %s remains selected", ref)
		}
		allowedRetired[ref] = true
	}
	markPlacement := func(workload string, value any) error {
		entry, _ := value.(map[string]any)
		placement, _ := entry["placement"].(map[string]any)
		refs, _ := placement["nodeRefs"].([]any)
		if len(refs) == 0 && defaultNode != "" {
			changed[defaultNode] = true
			return nil
		}
		if len(refs) == 0 {
			return fmt.Errorf("workload %s requires an accepted node placement", workload)
		}
		for _, raw := range refs {
			ref, _ := raw.(string)
			if strings.TrimSpace(ref) == "" {
				return fmt.Errorf("workload %s has invalid node placement", workload)
			}
			changed[ref] = true
		}
		return nil
	}
	for workload, value := range next {
		oldJSON, _ := json.Marshal(old[workload])
		nextJSON, _ := json.Marshal(value)
		if string(oldJSON) != string(nextJSON) {
			if err := markPlacement(workload, value); err != nil {
				return nil, err
			}
		}
	}
	for workload, value := range old {
		if _, kept := next[workload]; kept {
			continue
		}
		if !allowedRetired[workload] {
			return nil, fmt.Errorf("adding use cases cannot remove existing workload %s", workload)
		}
		if err := markPlacement(workload, value); err != nil {
			return nil, err
		}
	}
	// Foundation, platform, route and capability changes may affect hosts
	// outside the newly placed workload. Reconcile all declared nodes for a
	// non-workload delta; the pinned CLI retains ownership of layer planning.
	foundationChanged := false
	for key, value := range candidate {
		if key == "workloads" {
			continue
		}
		oldJSON, _ := json.Marshal(before[key])
		nextJSON, _ := json.Marshal(value)
		if string(oldJSON) != string(nextJSON) {
			foundationChanged = true
			break
		}
	}
	// An already desired workload can still be absent on the host after a
	// failed operation. Reconcile it rather than report a saved spec as an
	// installed application; StackKits decides which unchanged units to skip.
	if len(changed) == 0 || foundationChanged {
		for _, raw := range nodes {
			node, _ := raw.(map[string]any)
			if enabled, set := node["enabled"].(bool); set && !enabled {
				continue
			}
			if ref, _ := node["id"].(string); ref != "" {
				changed[ref] = true
			}
		}
	}
	out := make([]string, 0, len(changed))
	for node := range changed {
		out = append(out, node)
	}
	sort.Strings(out)
	return out, nil
}
