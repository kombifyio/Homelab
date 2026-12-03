package specv2

import (
	"fmt"
	"slices"
	"sort"
)

// Bootstrap levels a creation intent may set per workload (ADR-0055 §2-§3).
// They mirror StackKits #BootstrapLevelV2; "inherit" is the absence of an
// entry, never a stored value.
const (
	BootstrapLevelClean    = "clean"
	BootstrapLevelIdentity = "identity"
	BootstrapLevelTailored = "tailored"

	installModeBare = "bare"
)

var workloadBootstrapLevels = []string{BootstrapLevelClean, BootstrapLevelIdentity, BootstrapLevelTailored}

// validateWorkloadBootstrapLevels keeps an override with the goal it belongs
// to and its value inside the closed level set.
func validateWorkloadBootstrapLevels(levels map[string]string, goals []string) error {
	for goal, level := range levels {
		if !slices.Contains(goals, goal) {
			return fmt.Errorf("specv2: workload_bootstrap_levels.%s needs %q among the goals", goal, goal)
		}
		if !slices.Contains(workloadBootstrapLevels, level) {
			return fmt.Errorf("specv2: workload_bootstrap_levels.%s must be %q, %q or %q", goal, BootstrapLevelClean, BootstrapLevelIdentity, BootstrapLevelTailored)
		}
	}
	return nil
}

// projectWorkloadBootstrapLevels writes each override onto the workload the
// release installs for its goal. A goal the release does not map installs
// nothing and is reported as unmapped instead. A bare install clamps every
// override to clean, as the StackKits resolver does.
func projectWorkloadBootstrapLevels(spec map[string]any, intent WizardIntent, authored GoalAuthoring) error {
	if len(intent.WorkloadBootstrapLevels) == 0 {
		return nil
	}
	workloads, _ := spec["workloads"].(map[string]any)
	install, _ := spec["install"].(map[string]any)
	mode, _ := install["mode"].(string)
	goals := make([]string, 0, len(intent.WorkloadBootstrapLevels))
	for goal := range intent.WorkloadBootstrapLevels {
		goals = append(goals, goal)
	}
	sort.Strings(goals)
	for _, goal := range goals {
		if slices.Contains(authored.UnmappedGoals, goal) {
			continue
		}
		workloadID := authored.GoalWorkloads[goal]
		entry, ok := workloads[workloadID].(map[string]any)
		if workloadID == "" || !ok {
			return fmt.Errorf("specv2: workload_bootstrap_levels.%s has no installed workload to apply to", goal)
		}
		level := intent.WorkloadBootstrapLevels[goal]
		if mode == installModeBare {
			level = BootstrapLevelClean
		}
		entry["bootstrapLevel"] = level
	}
	return nil
}
