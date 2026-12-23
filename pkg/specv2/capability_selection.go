package specv2

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// A shared capability can be bundled with several alternatives (e.g. the
// inference engine in either AI chat stack). The pinned CLI resolves the
// composition. Homelab only checks its result against the release catalog.
type capabilityBinding struct {
	goal, workload string
	modules        map[string]string // alternative -> release-owned module
}

func selectedCapabilityBindings(catalog stackkitrelease.UseCaseCatalog, goal string, values map[string]string, settings map[string]any) ([]capabilityBinding, error) {
	useCase, ok := catalog.FindUseCase(goal)
	if !ok {
		return nil, fmt.Errorf("specv2: release has no capability catalog for %q", goal)
	}
	for _, id := range slices.Sorted(maps.Keys(values)) {
		value := values[id]
		capability, ok := useCase.FindCapability(id)
		if !ok {
			return nil, fmt.Errorf("specv2: release has no capability %s.%s", goal, id)
		}
		if err := capability.AcceptsSelection(value); err != nil {
			return nil, fmt.Errorf("specv2: %s: %w", goal, err)
		}
	}
	backend, _ := settings["backend"].(string)
	backend = strings.TrimSpace(backend)
	_, installing := useCase.InstallingAlternative(backend)
	var bindings []capabilityBinding
	for _, capability := range useCase.Capabilities {
		value, explicit := values[capability.ID]
		if value == "off" || (!explicit && !capability.EnabledByDefault && !capability.Required) {
			continue
		}
		option := capability.Default
		if explicit && capability.Alternative != nil && value == capability.Alternative.ID {
			option = *capability.Alternative
		}
		if option.Realization != "install" || option.WorkloadRef == "" || option.AlternativeRef == "" {
			return nil, fmt.Errorf("specv2: release has no installable binding for %s.%s", goal, capability.ID)
		}
		// An archive or editor selection must not reset an explicitly chosen
		// backend. Composite alternatives are resolved by the pinned CLI.
		if capability.Required && option.WorkloadRef == goal && option.ID == option.AlternativeRef && len(option.AlternativeRefs) == 0 &&
			backend != "" && (installing || backend == useCase.DefaultAlternative) {
			if explicit && option.AlternativeRef != backend {
				return nil, fmt.Errorf("specv2: %s.backend=%s conflicts with %s.%s=%s", goal, backend, goal, capability.ID, value)
			}
			option.AlternativeRef = backend
		}
		alternatives := option.AlternativeRefs
		if len(alternatives) == 0 {
			alternatives = []string{option.AlternativeRef}
		}
		binding := capabilityBinding{goal: goal, workload: option.WorkloadRef, modules: map[string]string{}}
		for _, id := range alternatives {
			alternative, found := catalog.WorkloadBinding(option.WorkloadRef, id)
			if id == "" || !found {
				return nil, fmt.Errorf("specv2: release has no module for %s=%s", option.WorkloadRef, id)
			}
			binding.modules[id] = alternative.Modules[0].ID
		}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

// An installing toggle selects its workload's default tool. When both forms
// are present, require agreement and let the capability author it once.
func selectedAddOnCapability(useCase stackkitrelease.UseCase, values map[string]string, setting stackkitrelease.UseCaseSetting, set, enabled bool) (bool, error) {
	for _, capability := range useCase.Capabilities {
		choice, selected := values[capability.ID]
		if !selected || capability.Default.WorkloadRef != setting.WorkloadRef {
			continue
		}
		if set && (enabled != (choice != "off") || enabled && choice != capability.Default.ID) {
			return false, fmt.Errorf("specv2: %s.%s=%t conflicts with %s.%s=%s", useCase.ID, setting.ID, enabled, useCase.ID, capability.ID, choice)
		}
		return true, nil
	}
	return false, nil
}
