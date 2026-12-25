package specv2

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// GoalSelection is what the pinned release is asked to author: the selected
// goals plus the installing choices the release catalog declares for them.
// Existing platforms are context only; their recorded workloads stay in the seed.
type GoalSelection struct {
	PlatformServices map[string]string
	Goals            []string
	// Dedicated replaces the goal's usual workload on a separate node.
	Dedicated *WorkloadChoice
	// Alternatives maps a goal to the non-default alternative it installs
	// (StackSpec workloads.<id>.alternative).
	Alternatives map[string]WorkloadChoice
	// AddOns are separate application workloads selected by installing
	// settings through their workloadRef.
	AddOns []WorkloadChoice
	// Capabilities maps a goal to its capability selections (option id or
	// "off"), passed to the release init as --use-case-capability.
	Capabilities map[string]map[string]string
	// Only application and module bindings admitted by the selected release
	// capabilities may leave the CLI's scratch workspace.
	capabilityBindings []capabilityBinding
	// ExistingPlatforms supplies installed same-node platform alternatives as
	// authoring context. Their workloads are never replaced or projected back.
	ExistingPlatforms []WorkloadChoice
	// WorkloadSites places a workload on a Cloud site of the accepted layout
	// (`--workload-site`); CloudDataConsent names the workloads whose data the
	// person consents to keep there (`--cloud-data`). StackKits writes the
	// site, the data binding and its cloud-copy policy; Homelab writes none.
	WorkloadSites    map[string]string
	CloudDataConsent []string
	// PrivateRemoteAccess authors the routes for a home with its own tunnel.
	PrivateRemoteAccess bool
}

// WorkloadChoice is one release-declared workload binding. Goal is the use
// case the choice belongs to; Workload is set for add-ons.
type WorkloadChoice struct {
	Goal        string
	Workload    string
	Alternative string
	Module      string
}

func (selection GoalSelection) hasInstallChoices() bool {
	return len(selection.PlatformServices) > 0 || len(selection.Alternatives) > 0 || len(selection.AddOns) > 0 || len(selection.Capabilities) > 0
}

// installedPlatformContext transports catalog-declared platform installations
// on the destination node to StackKits. StackKits alone chooses a compatible
// adapter for the new application; no adapter is inferred from a product name.
func installedPlatformContext(spec map[string]any, catalog stackkitrelease.UseCaseCatalog, nodeID string) []WorkloadChoice {
	workloads, _ := spec["workloads"].(map[string]any)
	control, _ := spec["controlPlane"].(map[string]any)
	members, _ := control["members"].([]any)
	var context []WorkloadChoice
	for _, useCase := range catalog.UseCases {
		entry, exists := workloads[useCase.ID].(map[string]any)
		if !exists || entry["enabled"] == false {
			continue
		}
		placement, _ := entry["placement"].(map[string]any)
		nodes, _ := placement["nodeRefs"].([]any)
		if len(nodes) == 0 {
			nodes = members
		}
		if !slices.Contains(nodes, any(nodeID)) {
			continue
		}
		for _, alternative := range useCase.Alternatives {
			if entry["alternative"] == alternative.ID && alternative.ProvidesRuntimeAdapterRef != "" {
				context = append(context, WorkloadChoice{Goal: useCase.ID, Workload: useCase.ID, Alternative: alternative.ID})
			}
		}
	}
	sort.Slice(context, func(i, j int) bool { return context[i].Workload < context[j].Workload })
	return context
}

// GoalSelectionFromIntent shares the release-authoring choices with planning
// consumers. Both use the same installing settings and workload bindings.
func GoalSelectionFromIntent(intent WizardIntent, catalog stackkitrelease.UseCaseCatalog) (GoalSelection, error) {
	return goalSelectionFromIntent(intent, catalog)
}

// capabilityArgs renders the capability selections of shipped goals as
// `--use-case-capability <goal>.<capability>=<value>` in sorted order.
func (selection GoalSelection) capabilityArgs(mappedGoals []string) []string {
	var args []string
	goals := append([]string(nil), mappedGoals...)
	sort.Strings(goals)
	for _, goal := range goals {
		values := selection.Capabilities[goal]
		ids := make([]string, 0, len(values))
		for id := range values {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			args = append(args, "--use-case-capability", goal+"."+id+"="+values[id])
		}
	}
	return args
}

// goalSelectionFromIntent turns the operator's use-case settings into release
// installing choices. The handler already validated every value against the
// same catalog; this only decides which of them the release installs.
func goalSelectionFromIntent(intent WizardIntent, catalog stackkitrelease.UseCaseCatalog) (GoalSelection, error) {
	selection := GoalSelection{Goals: intent.Goals, PlatformServices: intent.PlatformServices,
		WorkloadSites: intent.WorkloadSites, CloudDataConsent: intent.CloudDataConsent}
	if err := selection.bindPlatformServices(intent, catalog); err != nil {
		return GoalSelection{}, err
	}
	// The wizard can retain settings for a deselected goal. Only selected
	// goals may bind workloads or constrain the release-authored document.
	slugs := slices.Compact(slices.Sorted(slices.Values(intent.Goals)))
	for _, slug := range slugs {
		values, selected := intent.UseCaseCapabilities[slug]
		if !selected {
			continue
		}
		bindings, err := selectedCapabilityBindings(catalog, slug, values, intent.UseCaseSettings[slug])
		if err != nil {
			return GoalSelection{}, err
		}
		selection.capabilityBindings = append(selection.capabilityBindings, bindings...)
		if len(values) != 0 {
			if selection.Capabilities == nil {
				selection.Capabilities = map[string]map[string]string{}
			}
			selection.Capabilities[slug] = maps.Clone(values)
		}
	}
	seen := map[string]bool{}
	for _, slug := range slugs {
		values, selected := intent.UseCaseSettings[slug]
		if !selected {
			continue
		}
		useCase, ok := catalog.FindUseCase(slug)
		if !ok {
			continue
		}
		if backend, ok := values["backend"].(string); ok {
			if alternative, installs := useCase.InstallingAlternative(strings.TrimSpace(backend)); installs {
				if selection.Alternatives == nil {
					selection.Alternatives = map[string]WorkloadChoice{}
				}
				selection.Alternatives[slug] = WorkloadChoice{Goal: slug, Alternative: alternative.ID, Module: alternative.Modules[0].ID}
			}
		}
		for _, setting := range useCase.Settings {
			if setting.Kind != "toggle" || setting.Realization != "install" || strings.TrimSpace(setting.WorkloadRef) == "" {
				continue
			}
			value, set := values[setting.ID]
			if !set {
				value = setting.Default
			}
			enabled, _ := value.(bool)
			handled, err := selectedAddOnCapability(useCase, intent.UseCaseCapabilities[slug], setting, set, enabled)
			if err != nil {
				return GoalSelection{}, err
			}
			if handled || !enabled || seen[setting.WorkloadRef] {
				continue
			}
			binding, ok := catalog.DefaultWorkloadBinding(setting.WorkloadRef)
			if !ok {
				return GoalSelection{}, fmt.Errorf("specv2: release catalog declares no installable workload %q for %s setting %q", setting.WorkloadRef, slug, setting.ID)
			}
			seen[setting.WorkloadRef] = true
			selection.AddOns = append(selection.AddOns, WorkloadChoice{
				Goal: slug, Workload: setting.WorkloadRef, Alternative: binding.ID, Module: binding.Modules[0].ID,
			})
		}
	}
	for _, goal := range intent.Goals {
		useCase, _ := catalog.FindUseCase(goal)
		for _, capability := range useCase.Capabilities {
			value := selection.Capabilities[goal][capability.ID]
			option := capability.Alternative
			if option == nil || value != option.ID || option.Realization != "install" {
				continue
			}
			for _, addOn := range useCase.AddOns {
				if !addOn.ExclusiveNode || option.WorkloadRef != addOn.ID {
					continue
				}
				if len(intent.Goals) != 1 || selection.Dedicated != nil || len(selection.Alternatives)+len(selection.AddOns) != 0 {
					return GoalSelection{}, fmt.Errorf("specv2: %s requires its own node. Create a separate Cloud Kit and select only %s", option.Name, goal)
				}
				binding, ok := catalog.DefaultWorkloadBinding(addOn.ID)
				if !ok || binding.ID != option.AlternativeRef {
					return GoalSelection{}, fmt.Errorf("specv2: release has no matching dedicated binding for %s", addOn.ID)
				}
				selection.Dedicated = &WorkloadChoice{Goal: goal, Workload: addOn.ID, Alternative: binding.ID, Module: binding.Modules[0].ID}
			}
		}
	}
	return selection, nil
}

// requireNoAlternativeReplacement keeps a creation run from silently swapping
// the alternative of a workload the deployment already operates. Released
// use cases name their primary workload after themselves.
func requireNoAlternativeReplacement(seed map[string]any, selection GoalSelection) error {
	owned, _ := seed["workloads"].(map[string]any)
	for _, binding := range selection.capabilityBindings {
		if raw, exists := owned[binding.workload]; exists {
			entry, _ := raw.(map[string]any)
			alternative, _ := entry["alternative"].(string)
			if binding.modules[alternative] == "" || entry["enabled"] == false {
				return fmt.Errorf("specv2: existing %s workload requires explicit migration or activation for %s", binding.workload, binding.goal)
			}
		}
	}
	for goal, choice := range selection.Alternatives {
		entry, exists := owned[goal].(map[string]any)
		if exists && entry["alternative"] != choice.Alternative {
			return fmt.Errorf("specv2: existing %s workload requires an explicit migration to %s, not replacement during creation", goal, choice.Alternative)
		}
	}
	return nil
}

// Schema validation alone does not resolve node placement. Check the merged
// proposal in both directions, including adding an app to a dedicated Kit.
// Unpinned Cloud applications may land on any worker in the Kit.
func requireExclusivePlacement(spec map[string]any, catalog stackkitrelease.UseCaseCatalog) error {
	workloads, _ := spec["workloads"].(map[string]any)
	var applications, exclusive []string
	for _, goal := range catalog.UseCases {
		if goal.Layer == "platform" {
			continue
		}
		applications = append(applications, goal.WorkloadRef)
		for _, addOn := range goal.AddOns {
			applications = append(applications, addOn.ID)
			if addOn.ExclusiveNode {
				exclusive = append(exclusive, addOn.ID)
			}
		}
	}
	nodes := func(id string) ([]any, bool) {
		entry, ok := workloads[id].(map[string]any)
		placement, _ := entry["placement"].(map[string]any)
		refs, _ := placement["nodeRefs"].([]any)
		return refs, ok && entry["enabled"] != false
	}
	for _, id := range exclusive {
		refs, enabled := nodes(id)
		if !enabled {
			continue
		}
		for _, app := range applications {
			other, active := nodes(app)
			if active && app != id && (len(refs) != 1 || len(other) == 0 || slices.Contains(other, refs[0])) {
				return fmt.Errorf("specv2: %s requires a dedicated node. Place %s on a separate node", id, app)
			}
		}
	}
	return nil
}
