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
// alternatives of one use case fail closed instead of being guessed. Every
// applied add-on application (Paperless-ngx beside Nextcloud, n8n without a
// main application) is named in AddOnEntries as well.
func AutoWiringPlanForAppliedWorkloads(catalog *stackkitrelease.UseCaseCatalog, serverID string, applyGeneration int64, workloads []controlplane.AppliedWorkload, relayReady bool) (stackkitrelease.AutoWiringPlan, error) {
	if catalog == nil {
		return stackkitrelease.AutoWiringPlan{}, fmt.Errorf("stackkitrelease: use-case catalog is required to project the auto-wiring plan")
	}
	if applyGeneration < 0 {
		return stackkitrelease.AutoWiringPlan{}, fmt.Errorf("stackkitrelease: negative apply generation %d", applyGeneration)
	}
	applied := func(workload controlplane.AppliedWorkload) stackkitrelease.AppliedUseCaseState {
		return stackkitrelease.AppliedUseCaseState{
			Slug: workload.UseCase, Alternative: workload.Alternative,
			// The record exists only for a verified Apply, which
			// materializes every declared secret reference; a later
			// lifecycle change invalidates the record instead.
			CustodyBootstrapped: true,
			RelayReady:          relayReady,
			ApplyGeneration:     applyGeneration,
		}
	}
	primary := map[string]stackkitrelease.AppliedUseCaseState{}
	addOns := map[string][]string{}
	addOnApps := map[string]stackkitrelease.AppliedUseCaseState{}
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
				primary[workload.UseCase] = applied(workload)
			}
			continue
		}
		for _, addOn := range useCase.AddOns {
			if addOn.ID == workload.WorkloadRef {
				addOns[workload.UseCase] = append(addOns[workload.UseCase], addOn.ID)
				app := applied(workload)
				app.AddOn = true
				addOnApps[workload.UseCase+"/"+workload.Alternative] = app
				break
			}
		}
	}
	slugs := make([]string, 0, len(primary))
	for slug := range primary {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	states := make([]stackkitrelease.AppliedUseCaseState, 0, len(slugs)+len(addOnApps))
	for _, slug := range slugs {
		state := primary[slug]
		state.EnabledAddOns = sortedUnique(addOns[slug])
		states = append(states, state)
	}
	for _, app := range addOnApps {
		states = append(states, app)
	}
	plan, err := stackkitrelease.BuildAutoWiringPlan(catalog, serverID, states)
	if err != nil {
		return plan, err
	}
	// Platform modules can be applied without resolving to a use case. Their
	// module refs come from the verified Apply receipt, not the use-case catalog.
	modules := map[string]bool{"uptime-kuma": false, "sites-export": false}
	for _, workload := range workloads {
		if workload.State != "applied" {
			continue
		}
		for _, ref := range workload.ModuleRefs {
			if _, supported := modules[ref]; supported {
				modules[ref] = true
			}
		}
	}
	for _, module := range []string{"sites-export", "uptime-kuma"} {
		if !modules[module] {
			continue
		}
		slug := "platform-" + module
		if _, exists := primary[slug]; exists {
			return stackkitrelease.AutoWiringPlan{}, fmt.Errorf("stackkitrelease: platform module %q collides with applied use-case %q", module, slug)
		}
		entry := stackkitrelease.AutoWiringEntry{
			Slug: slug, Alternative: module, Components: []string{module},
			SupplyDockLeaseDimension: "homelab.usecase." + slug + "." + module,
			RelayActivationDefault:   relayReady, Ready: relayReady,
			ReasonKey: stackkitrelease.AutoWiringReasonNotApplied,
		}
		if relayReady {
			entry.ReasonKey = stackkitrelease.AutoWiringReasonReady
			plan.ReadyCount++
		} else {
			plan.PendingCount++
		}
		plan.Entries = append(plan.Entries, entry)
	}
	if applyGeneration > plan.ApplyGeneration {
		plan.ApplyGeneration = applyGeneration
	}
	sort.Slice(plan.Entries, func(i, j int) bool { return plan.Entries[i].Slug < plan.Entries[j].Slug })
	return plan, nil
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
