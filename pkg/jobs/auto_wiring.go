package jobs

// Auto-wiring projection of the applied-state record. The generic post-deploy
// plan (stackkitrelease.BuildAutoWiringPlan) is pure: it knows only the release
// catalog and the applied state it is given. This file is the one place that
// turns Homelab's verified applied-state workloads into that state, so the plan
// is emitted for every declared use case instead of staying unread.

import (
	"fmt"
	"sort"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

// AutoWiringPlanForAppliedWorkloads builds the post-deploy auto-wiring plan of
// one node from its verified applied workloads. relayReady is the caller's
// proof that the Guard relay serving the node is live; the plan never invents
// it. A workload the catalog cannot resolve is left out, and two primary
// alternatives of one use case fail closed instead of being guessed.
func AutoWiringPlanForAppliedWorkloads(catalog *stackkitrelease.UseCaseCatalog, serverID string, applyGeneration int64, workloads []controlplane.AppliedWorkload, relayReady bool) (stackkitrelease.AutoWiringPlan, error) {
	if catalog == nil {
		return stackkitrelease.AutoWiringPlan{}, fmt.Errorf("stackkitrelease: use-case catalog is required to project the auto-wiring plan")
	}
	primary := map[string]stackkitrelease.AppliedUseCaseState{}
	addOns := map[string][]string{}
	for _, workload := range workloads {
		if workload.State != "applied" || workload.Resolution != AppliedWorkloadResolved ||
			workload.UseCase == "" || workload.Alternative == "" || workload.WorkloadRef == "" {
			continue
		}
		useCase, ok := catalog.FindUseCase(workload.UseCase)
		if !ok {
			continue
		}
		if workload.WorkloadRef == useCase.WorkloadRef {
			state, seen := primary[workload.UseCase]
			if seen && state.Alternative != workload.Alternative {
				return stackkitrelease.AutoWiringPlan{}, fmt.Errorf("stackkitrelease: applied use-case %q names two alternatives", workload.UseCase)
			}
			if !seen {
				primary[workload.UseCase] = stackkitrelease.AppliedUseCaseState{
					Slug: workload.UseCase, Alternative: workload.Alternative,
					// The record exists only for a verified Apply, which
					// materializes every declared secret reference; a later
					// lifecycle change invalidates the record instead.
					CustodyBootstrapped: true,
					RelayReady:          relayReady,
					ApplyGeneration:     applyGeneration,
				}
			}
			continue
		}
		for _, addOn := range useCase.AddOns {
			if addOn.ID == workload.WorkloadRef {
				addOns[workload.UseCase] = append(addOns[workload.UseCase], addOn.ID)
				break
			}
		}
	}
	slugs := make([]string, 0, len(primary))
	for slug := range primary {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	states := make([]stackkitrelease.AppliedUseCaseState, 0, len(slugs))
	for _, slug := range slugs {
		state := primary[slug]
		state.EnabledAddOns = sortedUnique(addOns[slug])
		states = append(states, state)
	}
	return stackkitrelease.BuildAutoWiringPlan(catalog, serverID, states)
}

// sortedUnique returns the sorted distinct non-empty values.
func sortedUnique(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
