package stacks

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/specv2"
)

var errMailSetupChanged = errors.New("review the saved mail role")
var errFilesSetupChanged = errors.New("review the saved document editor")

// wizardDecisionLayers resolves duplicate spellings on copies. A required
// module's default without a backend can come from the guide, as can an
// add-on toggle without a tool. Neither should replace a saved app. A real
// picker choice always carries backend, even for the recommended app.
// Preserve contradictions within the same request for the projector.
// Call before admission and again on the latest row under the store lock.
func wizardDecisionLayers(wizard map[string]any, incoming specv2.WizardIntent) (map[string]any, specv2.WizardIntent, error) {
	if len(incoming.UseCaseSettings)+len(incoming.UseCaseCapabilities) == 0 {
		return wizard, incoming, nil
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return nil, incoming, err
	}
	previous := maps.Clone(wizard)
	for _, goal := range incoming.Goals {
		settings, capabilities := incoming.UseCaseSettings[goal], incoming.UseCaseCapabilities[goal]
		if len(settings)+len(capabilities) == 0 {
			continue
		}
		useCase, ok := catalog.FindUseCase(goal)
		if !ok {
			continue
		}
		backend, _ := settings["backend"].(string)
		backend = strings.TrimSpace(backend)
		if goal == "mail" {
			if err := reconcileMailRole(previous, incoming, useCase, backend); err != nil {
				return nil, incoming, err
			}
		}
		for _, module := range useCase.Capabilities {
			if module.Required {
				reconcileAppPicker(previous, &incoming, useCase, module, backend)
				continue
			}
			if module.Default.WorkloadRef == "" || module.Default.Realization != "install" {
				continue
			}
			for _, setting := range useCase.Settings {
				if setting.Kind == "toggle" && setting.Realization == "install" && setting.WorkloadRef == module.Default.WorkloadRef {
					reconcileAppToggle(previous, &incoming, goal, module, setting.ID)
				}
			}
		}
		if goal == "files" && editorConflict(previous, incoming.UseCaseSettings[goal], incoming.UseCaseCapabilities[goal], backend) {
			return nil, incoming, errFilesSetupChanged
		}
	}
	return previous, incoming, nil
}

func reconcileAppPicker(previous map[string]any, incoming *specv2.WizardIntent, useCase stackkitrelease.UseCase, module stackkitrelease.UseCaseCapability, backend string) {
	goal := useCase.ID
	if !directAppOption(module.Default, goal) {
		return
	}
	if executableApp(useCase, backend) {
		forgetPreviousApp(previous, goal, module)
		return
	}
	value, set := incoming.UseCaseCapabilities[goal][module.ID]
	if _, specified := incoming.UseCaseSettings[goal]["backend"]; specified || !set || !directAppValue(module, goal, value) {
		return
	}
	saved, _ := previousDecision(previous, "use_case_settings", goal, "backend").(string)
	if value != module.Default.ID {
		if executableApp(useCase, saved) {
			dropPreviousDecision(previous, "use_case_settings", goal, "backend")
			dropPreviousDecision(previous, "use_case_setup_answers", goal, "backend")
		}
		return
	}
	choice, _ := previousDecision(previous, "use_case_capabilities", goal, module.ID).(string)
	if executableApp(useCase, saved) || directAppValue(module, goal, choice) {
		incoming.UseCaseCapabilities = withoutDecision(incoming.UseCaseCapabilities, goal, module.ID)
		forgetImpliedAnswer(incoming, goal, "tool-"+module.ID, value)
		forgetImpliedAnswer(incoming, goal, "backend", value)
	}
}

func reconcileAppToggle(previous map[string]any, incoming *specv2.WizardIntent, goal string, module stackkitrelease.UseCaseCapability, toggle string) {
	tool := "tool-" + module.ID
	if value, set := incoming.UseCaseCapabilities[goal][module.ID]; set {
		dropPreviousDecision(previous, "use_case_settings", goal, toggle)
		forgetPreviousExtra(previous, goal, toggle)
		if value == "off" {
			dropPreviousDecision(previous, "use_case_setup_answers", goal, tool)
		}
		return
	}
	enabled, explicit := incoming.UseCaseSettings[goal][toggle].(bool)
	if !explicit {
		return
	}
	saved, _ := previousDecision(previous, "use_case_capabilities", goal, module.ID).(string)
	selectedTool := saved == module.Default.ID || (module.Alternative != nil &&
		module.Alternative.Realization == "install" && saved == module.Alternative.ID)
	if enabled && selectedTool {
		// Only the saved module identifies the tool. A true toggle next
		// to Papra or OpenCode would instead require the default.
		incoming.UseCaseSettings = withoutDecision(incoming.UseCaseSettings, goal, toggle)
		forgetImpliedAnswer(incoming, goal, tool, module.Default.ID)
		forgetPreviousExtra(previous, goal, toggle)
		forgetImpliedExtra(incoming, goal, toggle)
	} else if saved == "off" || selectedTool {
		dropPreviousDecision(previous, "use_case_capabilities", goal, module.ID)
		dropPreviousDecision(previous, "use_case_setup_answers", goal, tool)
	}
}

// An extras list can contain independent choices. Discard only the alias
// of the retained tool and keep an explicit empty list as a withdrawal.
func forgetImpliedExtra(incoming *specv2.WizardIntent, goal, toggle string) {
	answers := incoming.UseCaseSetupAnswers
	extras := answers[goal]["extras"]
	if !slices.Contains(extras, toggle) {
		return
	}
	answers = maps.Clone(answers)
	answers[goal] = maps.Clone(answers[goal])
	answers[goal]["extras"] = slices.DeleteFunc(slices.Clone(extras), func(id string) bool { return id == toggle })
	incoming.UseCaseSetupAnswers = answers
}

// The reservation and its request hash keep the original maps. Clone only
// the two containers on the path to the decision being removed.
func withoutDecision[T any](layer map[string]map[string]T, goal, id string) map[string]map[string]T {
	result := maps.Clone(layer)
	values := maps.Clone(layer[goal])
	delete(values, id)
	if len(values) == 0 {
		delete(result, goal)
	} else {
		result[goal] = values
	}
	return result
}

func forgetImpliedAnswer(incoming *specv2.WizardIntent, goal, id, fallback string) {
	if answers := incoming.UseCaseSetupAnswers[goal][id]; len(answers) == 1 && answers[0] == fallback {
		incoming.UseCaseSetupAnswers = withoutDecision(incoming.UseCaseSetupAnswers, goal, id)
	}
}

func executableApp(useCase stackkitrelease.UseCase, id string) bool {
	_, installing := useCase.InstallingAlternative(id)
	return id != "" && (installing || id == useCase.DefaultAlternative)
}

func directAppValue(module stackkitrelease.UseCaseCapability, goal, id string) bool {
	return module.Default.ID == id || module.Alternative != nil &&
		module.Alternative.ID == id && directAppOption(*module.Alternative, goal)
}

func directAppOption(option stackkitrelease.UseCaseCapabilityOption, goal string) bool {
	return option.Realization == "install" && option.WorkloadRef == goal &&
		option.ID == option.AlternativeRef && len(option.AlternativeRefs) == 0
}

func forgetPreviousApp(wizard map[string]any, goal string, module stackkitrelease.UseCaseCapability) {
	direct := []string{module.Default.ID}
	if alt := module.Alternative; alt != nil && directAppOption(*alt, goal) {
		direct = append(direct, alt.ID)
	}
	previous, _ := previousDecision(wizard, "use_case_capabilities", goal, module.ID).(string)
	if slices.Contains(direct, previous) {
		dropPreviousDecision(wizard, "use_case_capabilities", goal, module.ID)
	}
	key := "tool-" + module.ID
	if values := wizardStringValues(previousDecision(wizard, "use_case_setup_answers", goal, key)); len(values) == 1 && slices.Contains(direct, values[0]) {
		dropPreviousDecision(wizard, "use_case_setup_answers", goal, key)
	}
}

// A dedicated role and an application are separate choices. An explicit
// empty answer accompanying the new decision is the owner's withdrawal of
// the previous one. An omitted answer or an unrelated preference never is.
func reconcileMailRole(wizard map[string]any, incoming specv2.WizardIntent, useCase stackkitrelease.UseCase, backend string) error {
	const goal, role, tool = "mail", "node-role", "tool-node-role"
	module, ok := useCase.FindCapability(role)
	if !ok || module.Alternative == nil || module.Alternative.ID != "stalwart" || module.Alternative.Realization != "install" {
		return nil
	}
	server := module.Alternative.ID
	selected := incoming.UseCaseCapabilities[goal][role]
	withdrawn := func(key string) bool {
		answer := incoming.UseCaseSetupAnswers[goal][key]
		return answer != nil && len(answer) == 0
	}
	if selected == server {
		if executableApp(useCase, backend) {
			return errMailSetupChanged
		}
		saved, _ := previousDecision(wizard, "use_case_settings", goal, "backend").(string)
		if backend == "" && executableApp(useCase, saved) {
			if !withdrawn("backend") {
				return errMailSetupChanged
			}
			dropPreviousDecision(wizard, "use_case_settings", goal, "backend")
		}
	}
	if previousDecision(wizard, "use_case_capabilities", goal, role) == server &&
		(executableApp(useCase, backend) || selected == module.Default.ID) {
		if !withdrawn(tool) || (selected != "" && selected != module.Default.ID) {
			return errMailSetupChanged
		}
		dropPreviousDecision(wizard, "use_case_capabilities", goal, role)
	}
	return nil
}

// Euro-Office must not inherit a non-Nextcloud app (or vice versa) from a
// different edit. Let the projector report contradictions within the input.
func editorConflict(wizard map[string]any, settings map[string]any, modules map[string]string, app string) bool {
	const goal = "files"
	if app == "" {
		app = modules["storage"]
	}
	editor, hasModule := modules["office"]
	enabled, hasToggle := settings["office-editing"].(bool)
	if !hasToggle && !hasModule {
		if app == "" || app == "nextcloud" {
			return false
		}
		stored := previousDecision(wizard, "use_case_capabilities", goal, "office")
		return stored == "euro-office" || stored == nil &&
			previousDecision(wizard, "use_case_settings", goal, "office-editing") == true
	}
	if app != "" || !(editor == "euro-office" || enabled) {
		return false
	}
	saved, _ := previousDecision(wizard, "use_case_settings", goal, "backend").(string)
	if saved == "" {
		saved, _ = previousDecision(wizard, "use_case_capabilities", goal, "storage").(string)
	}
	return saved != "" && saved != "nextcloud"
}

// A previous extras answer can contain several unrelated toggles. Drop
// only the alias of this module without changing order or the source slice.
func forgetPreviousExtra(wizard map[string]any, goal, toggle string) {
	const section = "use_case_setup_answers"
	var remaining any
	switch values := previousDecision(wizard, section, goal, "extras").(type) {
	case []any:
		if !slices.Contains(values, any(toggle)) {
			return
		}
		remaining = slices.DeleteFunc(slices.Clone(values), func(value any) bool { return value == toggle })
	case []string:
		if !slices.Contains(values, toggle) {
			return
		}
		remaining = slices.DeleteFunc(slices.Clone(values), func(value string) bool { return value == toggle })
	default:
		return
	}
	editPreviousDecision(wizard, section, goal, "extras", remaining)
}

func previousDecision(wizard map[string]any, section, goal, key string) any {
	goals, _ := wizard[section].(map[string]any)
	entries, _ := goals[goal].(map[string]any)
	return entries[key]
}

// Only copy paths we change. In particular loadStoredWizardGoals must not
// mutate the home snapshot used later for an extension rollback.
func dropPreviousDecision(wizard map[string]any, section, goal, key string) {
	editPreviousDecision(wizard, section, goal, key, nil)
}

func editPreviousDecision(wizard map[string]any, section, goal, key string, value any) {
	goals, _ := wizard[section].(map[string]any)
	entries, _ := goals[goal].(map[string]any)
	if _, exists := entries[key]; !exists {
		return
	}
	goals, entries = maps.Clone(goals), maps.Clone(entries)
	if value == nil {
		delete(entries, key)
	} else {
		entries[key] = value
	}
	if len(entries) == 0 {
		delete(goals, goal)
	} else {
		goals[goal] = entries
	}
	if len(goals) == 0 {
		delete(wizard, section)
	} else {
		wizard[section] = goals
	}
}
