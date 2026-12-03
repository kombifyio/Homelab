package specv2

import (
	"context"
	"testing"
)

type bootstrapLevelAuthor struct{}

func (bootstrapLevelAuthor) AuthorGoals(_ context.Context, _, _, _, _ string, selection GoalSelection) (GoalAuthoring, error) {
	authored := GoalAuthoring{Workloads: map[string]any{}, GoalWorkloads: map[string]string{}}
	for _, goal := range selection.Goals {
		if goal == "game" {
			authored.UnmappedGoals = append(authored.UnmappedGoals, goal)
			continue
		}
		authored.Workloads[goal] = map[string]any{"alternative": goal}
		authored.GoalWorkloads[goal] = goal
	}
	return authored, nil
}

// An override travels with its goal, stays inside the closed level set and
// lands on exactly the workload the release installs for that goal; a goal
// without an override inherits the stack level, and bare clamps to clean.
func TestProjectWorkloadBootstrapLevelOverrides(t *testing.T) {
	intent := foundIntent("levels", "photos", "media", "game")
	intent.WorkloadBootstrapLevels = map[string]string{" Photos ": " CLEAN ", "game": "identity"}
	intent, _ = NormalizeCreationIntent(intent)
	projector := NewReleaseProjector(bootstrapLevelAuthor{})

	result, err := projector.Project(context.Background(), basementSeed(), intent, "")
	if err != nil {
		t.Fatal(err)
	}
	workloads := result.Spec["workloads"].(map[string]any)
	if got := workloads["photos"].(map[string]any)["bootstrapLevel"]; got != BootstrapLevelClean {
		t.Fatalf("photos bootstrapLevel = %v, want clean", got)
	}
	if _, set := workloads["media"].(map[string]any)["bootstrapLevel"]; set {
		t.Fatal("a goal without an override must inherit install.bootstrapLevel")
	}
	if _, installed := workloads["game"]; installed {
		t.Fatal("an unmapped goal installed a workload")
	}

	bare := basementSeed()
	bare["install"] = map[string]any{"mode": "bare", "bootstrapLevel": "clean"}
	intent.WorkloadBootstrapLevels = map[string]string{"media": BootstrapLevelTailored}
	result, err = projector.Project(context.Background(), bare, intent, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Spec["workloads"].(map[string]any)["media"].(map[string]any)["bootstrapLevel"]; got != BootstrapLevelClean {
		t.Fatalf("bare media bootstrapLevel = %v, want the clean clamp", got)
	}

	for _, bad := range []map[string]string{
		{"media": "inherit"},
		{"media": "bootstrapped"},
		{"vault": BootstrapLevelClean},
	} {
		invalid := foundIntent("levels", "photos", "media")
		invalid.WorkloadBootstrapLevels = bad
		if err := invalid.Validate(); err == nil {
			t.Fatalf("override %v was admitted", bad)
		}
	}
}
