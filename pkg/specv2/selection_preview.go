package specv2

import (
	"maps"
	"slices"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// GoalSelectionPreview exposes only release-owned application IDs. It is
// the input to authoring, not a feasibility verdict or an installed state.
type GoalSelectionPreview struct {
	Release       string                 `json:"release"`
	CatalogSHA256 string                 `json:"catalog_sha256"`
	Goals         map[string]GoalPreview `json:"goals"`
}

type GoalPreview struct {
	Status       string   `json:"status"`
	Applications []string `json:"applications,omitempty"`
}

// PreviewGoalSelection follows the same selection and compatibility bindings
// as AuthorGoals, without a workspace, CLI, inventory or write. The final CLI
// composition and the actual server are separate evidence.
func PreviewGoalSelection(intent WizardIntent, catalog stackkitrelease.UseCaseCatalog, existingTarget bool) *GoalSelectionPreview {
	if len(intent.Goals) == 0 || catalog.Release.Tag == "" || catalog.RawSHA256 == "" {
		return nil
	}
	delivery, err := CatalogDeliveryForRelease(catalog.Release)
	if err != nil || !delivery.Known {
		return nil
	}
	result := &GoalSelectionPreview{Release: catalog.Release.Tag, CatalogSHA256: catalog.OfferedDigest(), Goals: map[string]GoalPreview{}}
	var offered []string
	for _, slug := range intent.Goals {
		if item, ok := catalog.FindUseCase(slug); ok && item.Layer != "platform" && item.DefaultAlternative != "" {
			offered = append(offered, slug)
		}
	}
	mapped, unmapped, workloads := selectGoalWorkloads(offered, delivery.Goals)
	for _, slug := range unmapped {
		result.Goals[slug] = GoalPreview{Status: "saved"}
	}
	// Authoring resolves the whole request before filtering out unmapped
	// goals. A dedicated service cannot silently discard another wish.
	for slug, settings := range intent.UseCaseSettings {
		if !slices.Contains(offered, slug) && catalog.ValidateUseCaseSettings(map[string]map[string]any{slug: settings}) != nil {
			return nil
		}
	}
	for _, slug := range offered {
		if _, saved := result.Goals[slug]; !saved {
			result.Goals[slug] = GoalPreview{Status: "pending"}
		}
		if err := catalog.ValidateUseCaseSettings(map[string]map[string]any{slug: intent.UseCaseSettings[slug]}); err != nil {
			result.Goals[slug] = GoalPreview{Status: "decision"}
		}
	}
	if _, offered := result.Goals["smart-home"]; offered && smartHomeOriginOpen(intent) {
		result.Goals["smart-home"] = GoalPreview{Status: "decision"}
	}
	selection, err := GoalSelectionFromIntent(intent, catalog)
	if err != nil {
		// Resolve the affected card, without copying potentially sensitive errors.
		for _, slug := range offered {
			single := intent
			single.Goals = []string{slug}
			one, invalid := GoalSelectionFromIntent(single, catalog)
			if invalid != nil || one.Dedicated != nil {
				result.Goals[slug] = GoalPreview{Status: "decision"}
			}
		}
		return result
	}
	// A target which already owns data requires migration and replacement
	// checks against its actual StackSpec. This preview has no such document.
	if existingTarget || len(mapped) == 0 {
		return result
	}
	author := CLIValidator{goalWorkloads: delivery.Goals, goalBindings: delivery.bindings}
	_, _, bindings, err := author.installChoices(NativeSpecAPIVersion, mapped, workloads, selection)
	if err != nil {
		return result
	}
	for _, slug := range mapped {
		if result.Goals[slug].Status == "decision" {
			continue
		}
		// A dedicated node or the later Smart Home projection can replace
		// the primary workload. Wait for those decisions instead of guessing.
		if selection.Dedicated != nil || (slug == "smart-home" && hasSmartHomeSelection(intent)) {
			continue
		}
		result.Goals[slug] = selection.previewGoal(catalog, slug, delivery.Goals[slug], bindings)
	}
	return result
}

func (selection GoalSelection) previewGoal(catalog stackkitrelease.UseCaseCatalog, goal, primary string, bindings map[string]workloadModuleBinding) GoalPreview {
	pending := GoalPreview{Status: "pending"}
	chosen := map[string]workloadModuleBinding{}
	if _, explicit := selection.Alternatives[goal]; explicit {
		chosen[primary] = bindings[primary]
	}
	for _, addon := range selection.AddOns {
		if addon.Goal == goal {
			chosen[addon.Workload] = bindings[addon.Workload]
		}
	}
	for _, capability := range selection.capabilityBindings {
		if capability.goal != goal {
			continue
		}
		// Composite alternatives are resolved by the pinned CLI only.
		if len(capability.modules) != 1 {
			return pending
		}
		for alternative, module := range capability.modules {
			selected := workloadModuleBinding{AlternativeRef: alternative, ModuleRef: module}
			if previous, exists := chosen[capability.workload]; exists && previous != selected {
				return pending
			}
			chosen[capability.workload] = selected
		}
	}
	// As in goalAuthoringFromDocument, a selected capability is allowed
	// to supply the primary app instead of an implicit manifest default.
	if _, selected := chosen[primary]; !selected {
		chosen[primary] = bindings[primary]
	}
	var apps []string
	for _, workload := range slices.Sorted(maps.Keys(chosen)) {
		binding := chosen[workload]
		declared, ok := catalog.WorkloadBinding(workload, binding.AlternativeRef)
		if !ok || binding.AlternativeRef == "" || declared.Modules[0].ID != binding.ModuleRef {
			return pending
		}
		if workload == primary {
			apps = append([]string{declared.ID}, apps...)
		} else {
			apps = append(apps, declared.ID)
		}
	}
	return GoalPreview{Status: "planned", Applications: apps}
}
