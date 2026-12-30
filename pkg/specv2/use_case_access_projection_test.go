package specv2

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// These fields are the v0.57.11 native authoring/access contract exercised by
// StackKits' TestLocalApplicationAudienceReachesEveryGeneratedAdmission.
func applicationAccessSeed(goal string) map[string]any {
	seed := basementSeed()
	module, alternative := "stackkits-immich-runtime", "immich"
	if goal == "documents" {
		module, alternative = "stackkits-paperless-runtime", "paperless-ngx"
	}
	seed["workloads"] = map[string]any{goal: map[string]any{
		"alternative": alternative, "runtimeAdapterRef": "standalone-compose",
		"placement": map[string]any{"siteRefs": []any{"home"}},
	}}
	seed["routes"] = map[string]any{goal + "-https": map[string]any{
		"moduleRef": module, "serviceRef": goal, "protocol": "https", "exposure": "local",
		"host": goal + ".lab.home", "accessPolicyRef": goal + "-access",
	}}
	seed["access"] = map[string]any{goal + "-access": map[string]any{
		"exposure": "local-only", "authentication": "human", "privilege": "user",
	}}
	return seed
}

func TestProjectUseCaseAccessRefusesUnenforceableDecisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		goal     string
		decision UseCaseAccessIntent
		mutate   func(map[string]any)
	}{
		{"selected people", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "selected", PersonRefs: []string{"household-person"}}, nil},
		{"away from home", "photos", UseCaseAccessIntent{Mode: AccessModeRemotePrivate, Audience: "owner"}, nil},
		{"unsupported use case", "files", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "household"}, nil},
		{"missing route", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) { delete(s, "routes") }},
		{"different module", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			s["routes"].(map[string]any)["photos-https"].(map[string]any)["moduleRef"] = "another-runtime"
		}},
		{"cloud placement", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) { s["sites"].([]any)[0].(map[string]any)["kind"] = "cloud" }},
		{"different runtime", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			s["workloads"].(map[string]any)["photos"].(map[string]any)["runtimeAdapterRef"] = "komodo"
		}},
		{"runtime fallback", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			s["workloads"].(map[string]any)["photos"].(map[string]any)["runtimeAdapterFallbackRefs"] = []any{"komodo"}
		}},
		{"remote alias", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			route := deepCopyValue(s["routes"].(map[string]any)["photos-https"]).(map[string]any)
			route["exposure"] = "public"
			s["routes"].(map[string]any)["public-alias"] = route
		}},
		{"bridge publication", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			s["bridge"] = map[string]any{"publications": []any{map[string]any{"serviceRef": "photos", "sourceSiteRef": "home", "edgeSiteRef": "cloud"}}}
		}},
		{"app access away", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			s["access"].(map[string]any)["photos-access"].(map[string]any)["appAccessAway"] = true
		}},
		{"owner remote opt in", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "household"}, func(s map[string]any) {
			s["access"].(map[string]any)["photos-access"].(map[string]any)["ownerRemoteOptIn"] = true
		}},
		{"shared policy", "photos", UseCaseAccessIntent{Mode: AccessModeLocal, Audience: "owner"}, func(s map[string]any) {
			s["routes"].(map[string]any)["other"] = map[string]any{"serviceRef": "files", "accessPolicyRef": "photos-access"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := applicationAccessSeed(tc.goal)
			if tc.mutate != nil {
				tc.mutate(seed)
			}
			before := deepCopyValue(seed)
			intent := foundIntent("refused", tc.goal)
			intent.UseCaseAccess = map[string]UseCaseAccessIntent{tc.goal: tc.decision}
			p := NewReleaseProjector(releaseGoalAuthorFixture{})
			p.catalog = nil
			result, err := p.Project(context.Background(), seed, intent, "")
			var blocked *UseCaseAccessProjectionError
			if result != nil || !errors.As(err, &blocked) || len(blocked.Blocked) != 1 || blocked.Blocked[0].UseCase != tc.goal || blocked.Blocked[0].Capability != "use-case-access" || blocked.Blocked[0].Reason == "" {
				t.Fatalf("projection=%v refusal=%v", result, err)
			}
			if !reflect.DeepEqual(seed, before) {
				t.Fatal("refused decision mutated seed")
			}
		})
	}
}
