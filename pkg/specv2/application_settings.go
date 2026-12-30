package specv2

import (
	"maps"
	"slices"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// proposeApplicationSettings writes the operator's Wizard decisions onto the
// newly authored applications: a use-case setting the pinned release installs
// and the selected application declares as an owner setting of the same ID.
// A release that only records the decision, or an application without that
// setting, never sees a value its StackSpec contract does not allow. Private AI
// and Smart Home have rules of their own.
func proposeApplicationSettings(intent WizardIntent, catalog stackkitrelease.UseCaseCatalog, authored *GoalAuthoring) {
	for goal, values := range intent.UseCaseSettings {
		useCase, found := catalog.FindUseCase(goal)
		if !found || goal == privateAIUseCase || goal == "smart-home" {
			continue
		}
		entry, _ := authored.Workloads[useCase.WorkloadRef].(map[string]any)
		index := slices.IndexFunc(useCase.Alternatives, func(alternative stackkitrelease.UseCaseAlternative) bool {
			return entry["alternative"] == alternative.ID
		})
		if index < 0 || useCase.Alternatives[index].Configuration == nil {
			continue
		}
		settings := map[string]any{}
		for _, setting := range useCase.Settings {
			value, set := values[setting.ID]
			if !set || setting.Realization != "install" || setting.WorkloadRef != "" {
				continue
			}
			for _, input := range useCase.Alternatives[index].Configuration.Settings {
				if input.Key == setting.ID && input.CheckValue(value) == nil {
					settings[setting.ID] = value
				}
			}
		}
		addWorkloadSettings(authored, useCase.WorkloadRef, settings)
	}
}

// addWorkloadSettings replaces one authored workload by a copy that also
// carries the settings; the author's own values stay.
func addWorkloadSettings(authored *GoalAuthoring, workload string, settings map[string]any) {
	entry, ok := authored.Workloads[workload].(map[string]any)
	if !ok || len(settings) == 0 {
		return
	}
	merged := map[string]any{}
	existing, _ := entry["settings"].(map[string]any)
	maps.Copy(merged, existing)
	maps.Copy(merged, settings)
	proposed := maps.Clone(entry)
	proposed["settings"] = merged
	authored.Workloads[workload] = proposed
}
