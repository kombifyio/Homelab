package specv2

import (
	"slices"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// Exercise the release catalog -> wizard -> CLI argument and import boundary.
// Do not use a historical release fixture to claim this role is already live.
func TestDedicatedMailAuthoring(t *testing.T) {
	const module = "stackkits-stalwart-runtime"
	catalog := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{{
		ID: "mail", WorkloadRef: "mail", DefaultAlternative: "roundcube",
		Capabilities: []stackkitrelease.UseCaseCapability{{ID: "node-role", Required: true,
			Default:     stackkitrelease.UseCaseCapabilityOption{ID: "roundcube", Realization: "install", WorkloadRef: "mail", AlternativeRef: "roundcube"},
			Alternative: &stackkitrelease.UseCaseCapabilityOption{ID: "stalwart", Realization: "install", WorkloadRef: "mail-server", AlternativeRef: "stalwart"}}},
		AddOns: []stackkitrelease.UseCaseAddOn{{ID: "mail-server", ExclusiveNode: true, DefaultAlternative: "stalwart", Alternatives: []stackkitrelease.UseCaseAlternative{{ID: "stalwart", Modules: []stackkitrelease.UseCaseModule{{ID: module}}}}}},
	}}}
	intent := WizardIntent{Goals: []string{"mail"}}
	client, err := GoalSelectionFromIntent(intent, catalog)
	if err != nil || client.Dedicated != nil {
		t.Fatalf("default mail selection: %+v, %v", client, err)
	}
	intent.UseCaseCapabilities = map[string]map[string]string{"mail": {"node-role": "stalwart"}}
	selection, err := GoalSelectionFromIntent(intent, catalog)
	if err != nil {
		t.Fatal(err)
	}
	v := CLIValidator{goalWorkloads: map[string]string{"mail": "mail"}}
	goals, _, workloads := selectGoalWorkloads(selection.Goals, v.goalWorkloads)
	useCases, args, bindings, err := v.installChoices(NativeSpecAPIVersion, goals, workloads, selection)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(useCases, []string{"mail"}) || !slices.Equal(args, []string{"--use-case-capability", "mail.node-role=stalwart"}) || len(workloads) != 1 || !workloads["mail-server"] || bindings["mail-server"].ModuleRef != module {
		t.Fatalf("wrong dedicated authoring: %v %v %v %v", useCases, args, workloads, bindings)
	}
	projector := &ReleaseProjector{author: &v, catalog: func() (stackkitrelease.UseCaseCatalog, error) { return catalog, nil }}
	for _, mode := range []string{KitAssignmentJoin, KitAssignmentExtend} {
		intent.KitAssignment.Mode = mode
		seed := map[string]any{"kit": map[string]any{"slug": KitSlugCloud}}
		err := applyJoinOrFoundGoals(t.Context(), projector, seed, intent, &Projection{NodeID: "worker-1"})
		if err == nil || !strings.Contains(err.Error(), "separate Cloud Kit") {
			t.Fatalf("admitted Stalwart on %s or returned misleading error: %v", mode, err)
		}
	}
	installed := map[string]any{
		"mail-server": map[string]any{"placement": map[string]any{"nodeRefs": []any{"cloud-main"}}},
		"cloud-core":  map[string]any{},
	}
	spec := map[string]any{"workloads": installed}
	if err := requireExclusivePlacement(spec, catalog); err != nil {
		t.Fatal(err)
	}
	for _, nodes := range [][]any{nil, {"cloud-main"}, {"other", "cloud-main"}, {"other"}} {
		installed["mail"] = map[string]any{"placement": map[string]any{"nodeRefs": nodes}}
		err := requireExclusivePlacement(spec, catalog)
		if (err == nil) != slices.Equal(nodes, []any{"other"}) {
			t.Fatalf("Roundcube placement %v on a Stalwart Kit: %v", nodes, err)
		}
	}
	intent.Goals = append(intent.Goals, "game")
	if _, err := GoalSelectionFromIntent(intent, catalog); err == nil {
		t.Fatal("dedicated server shared with game")
	}
}
