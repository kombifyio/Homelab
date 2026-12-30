package specv2

import (
	"context"
	"sort"
)

type releaseGoalAuthorFixture struct{}

func (releaseGoalAuthorFixture) AuthorGoals(_ context.Context, _, _, _, _ string, selection GoalSelection) (GoalAuthoring, error) {
	goals := selection.Goals
	entries := map[string]any{
		"files": map[string]any{
			"alternative": "cloudreve", "runtimeAdapterRef": "standalone-compose",
			"placement": map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{}, "requiresRoles": []any{}},
		},
		"photos": map[string]any{
			"alternative": "immich", "runtimeAdapterRef": "standalone-compose",
			"placement":  map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{}, "requiresRoles": []any{}},
			"secretRefs": map[string]any{"database-password": "secret://workloads/photos/database-password"},
		},
		"vault": map[string]any{
			"alternative": "vaultwarden", "runtimeAdapterRef": "standalone-compose",
			"placement":  map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{}, "requiresRoles": []any{}},
			"secretRefs": map[string]any{"admin-token": "secret://workloads/vault/admin-token"},
		},
	}
	authored := map[string]any{}
	var unmapped []string
	for _, goal := range goals {
		if entry, ok := entries[goal]; ok {
			authored[goal] = entry
		} else {
			unmapped = append(unmapped, goal)
		}
	}
	sort.Strings(unmapped)
	useCases := make([]string, 0, len(authored))
	for id := range authored {
		useCases = append(useCases, id)
	}
	sort.Strings(useCases)
	return GoalAuthoring{UseCases: useCases, Workloads: authored, UnmappedGoals: unmapped}, nil
}

func basementSeed() map[string]any {
	return map[string]any{
		"apiVersion": "stackkit/v2alpha2",
		"kind":       "StackSpec",
		"kit":        map[string]any{"slug": "basement-kit"},
		"metadata":   map[string]any{"name": "seed-name"},
		"network":    map[string]any{"domain": map[string]any{"base": "home"}},
		"source":     map[string]any{"kind": "native-v2"},
		"sites": []any{
			map[string]any{"id": "home", "kind": "home", "failureDomain": "home-primary"},
		},
		"nodes": []any{
			map[string]any{
				"id": "main", "siteRef": "home", "enabled": true,
				"roles":         []any{"controller", "worker"},
				"failureDomain": "node-main",
				"hardware":      map[string]any{"arch": "amd64", "profile": "standard"},
			},
		},
	}
}

func foundIntent(name string, goals ...string) WizardIntent {
	return WizardIntent{
		Schema:        WizardIntentSchema,
		RunKind:       RunKindFirstRun,
		Name:          name,
		Goals:         goals,
		Access:        AccessIntent{Mode: AccessModeRemotePrivate},
		InstallZone:   "sh-homelab.kombify.me",
		KitAssignment: KitAssignment{Mode: KitAssignmentFound, KitSlug: "basement-kit"},
	}
}
