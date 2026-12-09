package stacks

import (
	"context"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/usecaseready"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// useCaseOnboarding records, for every use case this run adds to the kit
// deployment, the backend the candidate installs and the first steps to offer
// once it is ready: the owner's choice, otherwise the catalog preselection
// for that backend. A step that does not apply to the installed backend is
// dropped. A pin without first steps still records the use case, so the
// ready event fires with none. The record is best effort: without a readable
// catalog the run goes on and no event is announced for it.
func (h wizardRunHandlers) useCaseOnboarding(ctx context.Context, run *wizardRunState, stackID string, projection *specv2.Projection) map[string]usecaseready.Entry {
	if projection == nil || strings.TrimSpace(run.runID) == "" || strings.TrimSpace(stackID) == "" {
		return nil
	}
	goals := mergeWizardGoals(run.explicitIntent.Goals, run.activatedGoals)
	if len(goals) == 0 {
		return nil
	}
	catalog, err := jobs.UseCaseCatalogForStack(ctx, run.tenantID, stackID)
	if err != nil {
		logger.Default().Warn("use_case_onboarding_catalog_unavailable", "run_id", run.runID, "stack_id", stackID, "error", err)
		return nil
	}
	workloads, _ := projection.Spec["workloads"].(map[string]any)
	entries := map[string]usecaseready.Entry{}
	for _, goal := range goals {
		if slices.Contains(projection.UnmappedGoals, goal) {
			continue
		}
		useCase, ok := catalog.FindUseCase(goal)
		if !ok || useCase.WorkloadRef == "" {
			continue
		}
		workload, ok := workloads[useCase.WorkloadRef].(map[string]any)
		if !ok {
			continue
		}
		alternative, _ := workload["alternative"].(string)
		chosen, explicit := run.request.Intent.UseCaseFirstSteps[goal]
		if !explicit {
			chosen = useCase.DefaultFirstStepIDs(alternative)
		}
		steps := []usecaseready.FirstStep{}
		for _, step := range useCase.FirstStepsFor(alternative, chosen) {
			steps = append(steps, usecaseready.FirstStep{
				ID: step.ID, Kind: step.Kind, Agent: step.Agent, Optional: step.Optional, Completion: step.Completion,
			})
		}
		entries[goal] = usecaseready.Entry{
			RunID: run.runID, StackID: stackID, Title: useCase.Title, Alternative: alternative,
			FirstSteps: steps, Release: catalog.Release.Tag,
		}
	}
	return entries
}

// mergeWizardFirstSteps keeps the owner's first-step choice per use case. A
// new choice replaces the earlier list; an empty list is an explicit "none".
func mergeWizardFirstSteps(wizard map[string]any, steps map[string][]string) {
	if len(steps) == 0 {
		return
	}
	stored, _ := wizard[usecaseready.FirstStepsKey].(map[string]any)
	if stored == nil {
		stored = map[string]any{}
	}
	for slug, ids := range steps {
		stored[slug] = append([]string{}, ids...)
	}
	wizard[usecaseready.FirstStepsKey] = stored
}

// mergeUseCaseOnboarding stores the added use cases for the ready event.
func mergeUseCaseOnboarding(wizard map[string]any, entries map[string]usecaseready.Entry) {
	usecaseready.Record(wizard, entries)
}
