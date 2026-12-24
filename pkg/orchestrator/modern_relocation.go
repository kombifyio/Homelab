package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Moves of an application between the Home and the Cloud server of one Modern
// Homelab (kombify-StackKits-q9rr): who may move, and the saved setup that
// follows the application.

// ErrRelocatedSetupNotApplied refuses a move while the saved setup holds a
// change the servers do not run: the move would bring that change along.
var ErrRelocatedSetupNotApplied = errors.New("a saved change of this homelab does not run on its servers yet; finish it before you move an application")

// admitModernRelocation turns the two sides of a move inside one deployment
// into Home and its joined Cloud member and refuses every other such move
// before a job exists. The Cloud server's first step alone would not name the
// capability, so both Guards are checked here.
func (o *Orchestrator) admitModernRelocation(ctx context.Context, tenant, owner string, source, destination *jobs.WorkloadRelocationNode) error {
	for _, node := range []*jobs.WorkloadRelocationNode{source, destination} {
		if jobs.NormalizeStackKitRef(node.StackKit) != jobs.ModernHomelabStackKit {
			return fmt.Errorf("%w: an application moves inside one deployment only in a Modern Homelab", ErrStackKitLifecycleUnavailable)
		}
	}
	if !jobs.ModernRelocationNodes(source.NodeRef, destination.NodeRef) {
		return fmt.Errorf("%w: an application moves only between the Home and the Cloud server of a Modern Homelab", ErrStackKitLifecycleUnavailable)
	}
	stack, err := o.findStackForJob(ctx, source.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenant, OwnerID: owner})
	if err != nil {
		return err
	}
	for _, node := range []*jobs.WorkloadRelocationNode{source, destination} {
		binding, err := o.admitStackKitLifecycleAgent(ctx, stack, node.AgentID)
		if err != nil {
			return err
		}
		if !slices.Contains(binding.StackKitCapabilities, stackkitcommand.ApplicationRelocationCapability) {
			return fmt.Errorf("%w: server %s needs a newer StackKits and Guard to move applications inside this homelab", ErrStackKitLifecycleUnavailable, node.NodeRef)
		}
		if node.NodeRef == modernCloudNodeRef {
			// The Cloud server is a member: it signs as itself and keeps the
			// StackSpec where `fleet join` stored it.
			node.OwnerRef, node.SpecPath = jobs.ModernCloudMemberOwnerRef(), modernCloudSpecPath
		}
	}
	return nil
}

// AdmitRelocatedPlacement implements jobs.RelocatedPlacementStore.
func (o *Orchestrator) AdmitRelocatedPlacement(ctx context.Context, placement jobs.RelocatedPlacement) error {
	stack, err := o.relocatedStack(ctx, placement)
	if err != nil {
		return err
	}
	_, represented, err := relocatedStackSpec(stack.Config, placement)
	if err != nil {
		return err
	}
	if !represented {
		return ErrRelocatedSetupNotApplied
	}
	return nil
}

// CommitRelocatedPlacement implements jobs.RelocatedPlacementStore. It changes
// only what the move changed, so a change the owner saved meanwhile survives.
func (o *Orchestrator) CommitRelocatedPlacement(ctx context.Context, placement jobs.RelocatedPlacement) error {
	for attempt := 0; attempt < 3; attempt++ {
		stack, err := o.relocatedStack(ctx, placement)
		if err != nil {
			return err
		}
		spec, represented, err := relocatedStackSpec(stack.Config, placement)
		if err != nil {
			return err
		}
		config := cloneProvisionSpec(stack.Config)
		config["stack_spec_v2"] = spec
		command := controlplane.StackConfigCAS{TenantID: placement.TenantID, StackID: placement.StackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config}
		if represented {
			// The servers' own StackSpec is this setup: later changes compare
			// their baseline with it.
			raw, err := json.Marshal(spec)
			if err != nil {
				return err
			}
			digest, err := controlplane.CommittedStackSpecDigest(raw)
			if err != nil {
				return err
			}
			command.CommittedSpecCanonical = &controlplane.CommittedStackSpecCanonical{SourceSHA256: digest, SpecJSON: placement.Spec}
		}
		_, err = o.effectiveStackStore().CompareAndSwapStackConfig(ctx, command)
		if !errors.Is(err, controlplane.ErrConflict) {
			return err
		}
	}
	return controlplane.ErrConflict
}

// SettleRelocatedLink implements jobs.RelocatedPlacementStore. The move gave
// both servers a new plan with the same link; a renewal checks the row's plan
// and binding against theirs.
func (o *Orchestrator) SettleRelocatedLink(ctx context.Context, placement jobs.RelocatedPlacement) error {
	store := o.federationLinks()
	if store == nil || placement.PlanHash == "" || placement.LinkBindingHash == "" {
		return nil
	}
	return store.UpdateFederationLink(ctx, placement.TenantID, placement.StackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
		if current == nil || current.State == controlplane.FederationLinkRemoved {
			return nil, nil
		}
		next := *current
		next.PlanHash, next.BindingHash, next.UpdatedAt = placement.PlanHash, placement.LinkBindingHash, time.Now().UTC()
		return &next, nil
	})
}

func (o *Orchestrator) relocatedStack(ctx context.Context, placement jobs.RelocatedPlacement) (*controlplane.Stack, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	stack, err := store.GetStack(ctx, placement.TenantID, placement.StackID)
	if err != nil {
		return nil, err
	}
	if stack.TenantID != placement.TenantID || stack.OwnerSubjectID != placement.OwnerID {
		return nil, controlplane.ErrNotFound
	}
	return stack, nil
}

// relocatedStackSpec is the saved StackSpec with the moved applications in
// their new place. represented reports that the servers' StackSpec after the
// move is this one, defaults aside: nothing else differs.
func relocatedStackSpec(config map[string]any, placement jobs.RelocatedPlacement) (map[string]any, bool, error) {
	stored, err := json.Marshal(config["stack_spec_v2"])
	if err != nil {
		return nil, false, err
	}
	var moved, spec map[string]any
	if json.Unmarshal(placement.Spec, &moved) != nil || json.Unmarshal(stored, &spec) != nil || moved == nil || spec == nil {
		return nil, false, fmt.Errorf("%w: this homelab has no saved setup to move an application in", ErrStackKitLifecycleUnavailable)
	}
	patchRelocatedSpec(spec, moved, placement.Workloads)
	if relocatedSpecRepresents(spec, moved) {
		return spec, true, nil
	}
	// A saved setup may be written shorter than StackKits stores it; the
	// representation bound to it decides then.
	canonicals, err := controlplane.CommittedStackSpecCanonicals(config, stored)
	if err != nil {
		return nil, false, err
	}
	for _, raw := range canonicals {
		var canonical map[string]any
		if json.Unmarshal(raw, &canonical) != nil {
			continue
		}
		patchRelocatedSpec(canonical, moved, placement.Workloads)
		if relocatedSpecRepresents(canonical, moved) {
			return spec, true, nil
		}
	}
	return spec, false, nil
}

// patchRelocatedSpec writes into spec what a relocation changes of the moved
// workloads (StackKits MaterializeApplicationRelocation): placement, route and
// its access policy, enabled capabilities, data binding and bridge entries.
func patchRelocatedSpec(spec, moved map[string]any, selection []string) {
	object := func(parent map[string]any, key string) map[string]any {
		value, _ := parent[key].(map[string]any)
		return value
	}
	ensure := func(parent map[string]any, key string) map[string]any {
		if value, ok := parent[key].(map[string]any); ok {
			return value
		}
		value := map[string]any{}
		parent[key] = value
		return value
	}
	workloads := map[string]bool{}
	for _, workload := range selection {
		entry := object(object(spec, "workloads"), workload)
		target := object(object(moved, "workloads"), workload)
		if entry == nil || target == nil {
			continue // removed from the saved setup meanwhile
		}
		workloads[workload] = true
		entry["placement"] = target["placement"]
		if binding, ok := object(object(moved, "data"), "bindings")[workload]; ok {
			ensure(ensure(spec, "data"), "bindings")[workload] = binding
		}
	}
	if len(workloads) == 0 {
		return
	}
	for key, raw := range object(moved, "routes") {
		route, _ := raw.(map[string]any)
		service, _ := route["serviceRef"].(string)
		if !workloads[service] {
			continue
		}
		ensure(spec, "routes")[key] = route
		if ref, _ := route["accessPolicyRef"].(string); ref != "" {
			if policy, ok := object(moved, "access")[ref]; ok {
				ensure(spec, "access")[ref] = policy
			}
		}
	}
	if enabled, _ := object(moved, "capabilities")["enable"].([]any); len(enabled) != 0 {
		capabilities := ensure(spec, "capabilities")
		current, _ := capabilities["enable"].([]any)
		for _, capability := range enabled {
			if !slices.Contains(current, capability) {
				current = append(current, capability)
			}
		}
		capabilities["enable"] = current
	}
	if bridge := object(spec, "bridge"); bridge != nil {
		target := object(moved, "bridge")
		relocateBridgeEntries(bridge, target, "publications", workloads)
		if policy := object(bridge, "policy"); policy != nil {
			relocateBridgeEntries(policy, object(target, "policy"), "allowedFlows", workloads)
		}
	}
	if modules := object(spec, "modules"); modules != nil {
		for _, module := range []string{"stackkits-bridge-publication-runtime", "stackkits-bridge-origin-mtls-runtime"} {
			if _, kept := object(moved, "modules")[module]; !kept {
				delete(modules, module)
			}
		}
	}
}

// relocateBridgeEntries replaces the entries of the moved workloads in one
// bridge list and keeps every other entry.
func relocateBridgeEntries(parent, moved map[string]any, key string, workloads map[string]bool) {
	current, ok := parent[key].([]any)
	if !ok {
		return
	}
	target, _ := moved[key].([]any)
	belongs := func(entry any) bool {
		fields, _ := entry.(map[string]any)
		service, _ := fields["serviceRef"].(string)
		return workloads[service]
	}
	others := slices.DeleteFunc(slices.Clone(current), belongs)
	if len(others) == len(slices.DeleteFunc(slices.Clone(target), belongs)) {
		// The same list apart from this move: keep the order the servers have.
		position := 0
		next := make([]any, 0, len(target))
		for _, entry := range target {
			if belongs(entry) {
				next = append(next, entry)
				continue
			}
			next = append(next, others[position])
			position++
		}
		parent[key] = next
		return
	}
	for _, entry := range target {
		if belongs(entry) {
			others = append(others, entry)
		}
	}
	parent[key] = others
}

// relocatedSpecRepresents reports that spec and the servers' StackSpec name
// the same applications and that everything spec says is also in it.
func relocatedSpecRepresents(spec, moved map[string]any) bool {
	saved, _ := spec["workloads"].(map[string]any)
	running, _ := moved["workloads"].(map[string]any)
	if len(saved) != len(running) {
		return false
	}
	return relocatedSpecWithin("", spec, moved)
}

func relocatedSpecWithin(path string, value, moved any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case map[string]any:
		other, ok := moved.(map[string]any)
		if !ok {
			return len(typed) == 0 && moved == nil
		}
		for key, entry := range typed {
			child := strings.TrimPrefix(path+"."+key, ".")
			if child == "generation.target" {
				continue // where the server renders, not what it runs
			}
			if !relocatedSpecWithin(child, entry, other[key]) {
				return false
			}
		}
		return true
	case []any:
		other, _ := moved.([]any)
		if len(typed) != len(other) {
			return false
		}
		for index := range typed {
			if !relocatedSpecWithin(path, typed[index], other[index]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(value, moved)
}
