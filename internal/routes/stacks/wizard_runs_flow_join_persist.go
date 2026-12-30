package stacks

import (
	"context"
	"encoding/json"
	"errors"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/specv2"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// captureWizardJoinServerBaseline snapshots the canonical runtime identities
// before the join can mutate stack config or mint pairing. A missing baseline
// must fail closed: otherwise a resumed UI could accept an already connected
// server as evidence for the new Node.
func (h wizardRunHandlers) captureWizardJoinServerBaseline(e *httpx.Event, run *wizardRunState, stackID string) ([]string, bool) {
	if h.crud.serverStore == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Canonical server inventory is unavailable", wizardRunDetails(
				"wizard_join_server_baseline_unavailable", true,
				"Server inventory unavailable",
				"Retry when the canonical server inventory is available; no Node was added.",
			))
		return nil, true
	}
	servers, err := h.crud.serverStore.ListServerRuntimesByTenant(e.Request.Context(), run.tenantID, stackID)
	if err != nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Failed to read the canonical server inventory", wizardRunDetails(
				"wizard_join_server_baseline_unavailable", true,
				"Server inventory unavailable",
				"Retry when the canonical server inventory is available; no Node was added.",
			))
		return nil, true
	}
	ids := make([]string, 0, len(servers))
	for _, server := range servers {
		if id := strings.TrimSpace(server.ID); id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, false
}

// resolveJoinProjection returns the join's projection. When an earlier failed
// attempt with this key already appended and persisted its node (recorded in
// the ledger), the stored spec is reused as-is (persisted == true) so the
// retry re-mints pairing for the SAME node instead of appending a phantom
// sibling; otherwise the node is projected and CLI-validated normally.
func (h wizardRunHandlers) resolveJoinProjection(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, base map[string]any) (*specv2.Projection, bool, bool) {
	if joinedNodeSaved(run, stack, base) {
		prior := run.priorFailed
		// Reusing the committed spec also reuses what that projection evaluated.
		// A newly loaded retry backlog must never expand the old scope.
		run.evaluatedGoals = nil
		if raw, ok := prior.Result["evaluated_goals"]; ok {
			run.evaluatedGoals = wizardStringValues(raw)
		}
		unmapped := run.priorUnmappedGoals
		if raw, ok := prior.Result["unmapped_goals"]; ok {
			unmapped = wizardStringValues(raw)
		}
		purpose, _ := prior.Result["unmapped_purpose"].(string)
		return &specv2.Projection{
			Spec: base, NodeID: prior.NodeID,
			UnmappedGoals: append([]string(nil), unmapped...), UnmappedPurpose: purpose,
		}, true, false
	}
	intent := run.request.Intent
	if metadata, ok := base["metadata"].(map[string]any); ok {
		if name, ok := metadata["name"].(string); ok && strings.TrimSpace(name) != "" {
			// Joining must never rename the deployment: pin the intent name
			// to the stored contract id before projecting.
			intent.Name = name
		}
	}
	projection, handled := h.projectAndValidate(e, base, intent, run, h.layoutAcceptanceHook(e, run, stack.ID))
	if !handled {
		run.captureGoalActivations(projection)
	}
	return projection, false, handled
}

// joinedNodeSaved reports that an earlier attempt with this key already added
// its node to the deployment's spec.
func joinedNodeSaved(run *wizardRunState, stack *controlplane.Stack, spec map[string]any) bool {
	prior := run.priorFailed
	return prior != nil && prior.StackID == stack.ID && prior.NodeID != "" && specHasNode(spec, prior.NodeID)
}

// specHasNode reports whether the spec's nodes list contains the id.
func specHasNode(spec map[string]any, nodeID string) bool {
	nodes, _ := spec["nodes"].([]any)
	for _, raw := range nodes {
		if node, ok := raw.(map[string]any); ok {
			if id, _ := node["id"].(string); id == nodeID {
				return true
			}
		}
	}
	return false
}

// persistWizardHomelabIntent applies only this run's decisions to the latest
// canonical intent under the existing store transaction. Explicit off and empty
// answers remain writes; unrelated fields are never reconstructed from a snapshot.
func (h wizardRunHandlers) persistWizardHomelabIntent(ctx context.Context, run *wizardRunState, stackID string, projection *specv2.Projection) error {
	store, ok := h.crud.homelabStore.(controlplane.AtomicHomelabIntentStore)
	if !ok {
		return errors.New("atomic homelab intent persistence is unavailable")
	}
	onboarding := h.useCaseOnboarding(ctx, run, stackID, projection)
	updated, err := store.MutateHomelabIntent(ctx, run.tenantID, run.homelab.ID, func(intentDoc map[string]any) error {
		var previousWizard map[string]any
		if run.recordIntentRollback {
			existing, decErr := jobs.DecodeWizardExtendIntentRollback(intentDoc[jobs.WizardExtendIntentRollbackKey])
			if decErr == nil && existing != nil && existing.RunID == run.runID && existing.StackID == stackID {
				previousWizard = existing.Previous
			} else if existingWizard, ok := intentDoc["wizard"].(map[string]any); ok && existingWizard != nil {
				previousWizard = cloneMapForMutation(existingWizard)
			}
		}
		wizard, _ := intentDoc["wizard"].(map[string]any)
		if wizard == nil {
			wizard = map[string]any{}
		}
		wizard, decisions, mergeErr := wizardDecisionLayers(wizard, run.explicitIntent)
		if mergeErr != nil {
			return mergeErr
		}
		wizard["goals"] = mergeWizardGoals(wizardStringValues(wizard["goals"]), run.request.Intent.Goals)
		// Deferred wishes never enter the projection or unmapped backlog.
		// A completed change-set receipt, not a saved projection, clears them.
		var expansions []specv2.ProfileExpansion
		if raw, err := json.Marshal(wizard["profile_expansions"]); err == nil {
			_ = json.Unmarshal(raw, &expansions)
		}
		// A new wish supersedes receipts for that wish, so an earlier success
		// cannot hide a later explicit choice.
		if len(decisions.ProfileExpansions) > 0 {
			attempts := profileAttempts(wizard[profileExpansionAttemptsKey])
			var keep []profileExpansionAttempt
			for _, attempt := range attempts {
				var goals []string
				for _, goal := range attempt.Goals {
					replaced := false
					for _, incoming := range decisions.ProfileExpansions {
						replaced = replaced || slices.Contains(incoming.DeferredGoals, goal)
					}
					if !replaced {
						goals = append(goals, goal)
					}
				}
				if len(goals) > 0 {
					attempt.Goals = goals
					keep = append(keep, attempt)
				}
			}
			if len(keep) == 0 {
				delete(wizard, profileExpansionAttemptsKey)
			} else {
				wizard[profileExpansionAttemptsKey] = keep
			}
		}
		for _, incoming := range decisions.ProfileExpansions {
			found := false
			for i := range expansions {
				if expansions[i].Profile == incoming.Profile {
					expansions[i].DeferredGoals = mergeWizardGoals(expansions[i].DeferredGoals, incoming.DeferredGoals)
					found = true
				}
			}
			if !found {
				expansions = append(expansions, incoming)
			}
		}
		if len(expansions) > 0 {
			wizard["profile_expansions"] = expansions
		}
		// Decisions ride beside the goals they belong to, merged per use case so a
		// later run that mentions one use case does not erase the others' choices.
		if len(decisions.UseCaseSettings) > 0 {
			stored, _ := wizard["use_case_settings"].(map[string]any)
			if stored == nil {
				stored = map[string]any{}
			}
			for slug, values := range decisions.UseCaseSettings {
				merged, _ := stored[slug].(map[string]any)
				if merged == nil {
					merged = map[string]any{}
				}
				for id, value := range values {
					merged[id] = value
				}
				stored[slug] = merged
			}
			wizard["use_case_settings"] = stored
		}
		if len(decisions.UseCaseCapabilities) > 0 {
			stored, _ := wizard["use_case_capabilities"].(map[string]any)
			if stored == nil {
				stored = map[string]any{}
			}
			for slug, values := range decisions.UseCaseCapabilities {
				merged, _ := stored[slug].(map[string]any)
				if merged == nil {
					merged = map[string]any{}
				}
				for id, value := range values {
					merged[id] = value
				}
				stored[slug] = merged
			}
			wizard["use_case_capabilities"] = stored
		}
		if len(decisions.UseCaseAccess) > 0 {
			stored, _ := wizard["use_case_access"].(map[string]any)
			if stored == nil {
				stored = map[string]any{}
			}
			for slug, decision := range decisions.UseCaseAccess {
				if decision.Mode == "inherit" {
					delete(stored, slug)
				} else {
					stored[slug] = decision
				}
			}
			wizard["use_case_access"] = stored
		}
		if len(decisions.WorkloadBootstrapLevels) > 0 {
			stored, _ := wizard["workload_bootstrap_levels"].(map[string]any)
			if stored == nil {
				stored = map[string]any{}
			}
			for slug, level := range decisions.WorkloadBootstrapLevels {
				stored[slug] = level
			}
			wizard["workload_bootstrap_levels"] = stored
		}
		mergeWizardSetupAnswers(wizard, decisions.UseCaseSetupAnswers)
		mergeWizardFirstSteps(wizard, decisions.UseCaseFirstSteps)
		mergeUseCaseOnboarding(wizard, onboarding)
		if decisions.Access.Mode != "" || decisions.Access.Publications != nil {
			wizard["access"] = decisions.Access
		}
		if decisions.Household.Profile != "" || decisions.Household.PlannedPeople != nil {
			wizard["household"] = decisions.Household
		}
		if decisions.DashboardSurface != "" {
			wizard["dashboard_surface"] = decisions.DashboardSurface
		}
		// Clear only backlog entries this projection actually reconsidered. A
		// concurrent expansion's new goal was not evaluated by this run.
		unmapped := projection.UnmappedGoals
		for _, goal := range wizardStringValues(wizard["unmapped_goals"]) {
			if !slices.Contains(run.evaluatedGoals, goal) {
				unmapped = append(unmapped, goal)
			}
		}
		unmapped = mergeWizardGoals(unmapped)
		if len(unmapped) > 0 {
			wizard["unmapped_goals"] = unmapped
		} else {
			delete(wizard, "unmapped_goals")
		}
		if projection.UnmappedPurpose != "" {
			wizard["unmapped_purpose"] = projection.UnmappedPurpose
		}
		wizard["last_run_id"] = run.runID
		wizard["last_run_kind"] = run.effectiveKind
		wizard["last_goal_projection_release"] = strings.TrimSpace(h.cfg.ReleaseVersion)
		// Re-evaluate the latest merged document while its row is locked. A
		// disjoint write cannot clear another run's unresolved recorded choice.
		canonical, err := wizardIntentFromDocument(wizard)
		if err != nil {
			return err
		}
		_, blocked, err := admitWizardDesiredCapabilities(canonical)
		if err != nil {
			return err
		}
		// Topology-dependent refusals cannot be reconstructed from intent alone.
		// Keep another run's refusals until this run actually reconsiders them.
		var priorBlocked []wizardBlockedCapability
		if raw, err := json.Marshal(wizard["blocked_capabilities"]); err == nil {
			_ = json.Unmarshal(raw, &priorBlocked)
		}
		for _, item := range append(priorBlocked, run.blockedCapabilities...) {
			decision, exists := canonical.UseCaseAccess[item.UseCase]
			current := slices.ContainsFunc(run.blockedCapabilities, func(b wizardBlockedCapability) bool { return b == item })
			if item.Capability != "use-case-access" || !exists || decision.Mode == "inherit" ||
				item.Selection != decision.Mode+"/"+decision.Audience ||
				(slices.Contains(run.evaluatedGoals, item.UseCase) && !current) ||
				slices.ContainsFunc(blocked, func(b wizardBlockedCapability) bool {
					return b.UseCase == item.UseCase && b.Capability == item.Capability
				}) {
				continue
			}
			blocked = append(blocked, item)
		}
		if len(blocked) > 0 {
			wizard["projection_status"] = "blocked"
			wizard["blocked_capabilities"] = blocked
		} else {
			wizard["projection_status"] = "projected"
			delete(wizard, "blocked_capabilities")
		}
		intentDoc["wizard"] = wizard
		if run.recordIntentRollback {
			encoded, encErr := jobs.EncodeWizardExtendIntentRollback(jobs.WizardExtendIntentRollback{
				RunID:      run.runID,
				StackID:    stackID,
				PostDigest: jobs.WizardExtendDocumentDigest(wizard),
				Previous:   previousWizard,
			})
			if encErr != nil {
				return encErr
			}
			intentDoc[jobs.WizardExtendIntentRollbackKey] = encoded
		}
		return nil
	})
	if err != nil {
		return err
	}
	run.homelab = updated
	h.enqueueWizardGoalActivationNotifications(ctx, run, stackID)
	return nil
}

// A projection failure precedes dispatch/pairing, so the existing same-key
// stack/node resume repairs intent without creating a second provider operation.
func (h wizardRunHandlers) failWizardIntentProjection(e *httpx.Event, run *wizardRunState, stackID string, projection *specv2.Projection, err error) error {
	logger.Default().Warn("wizard_homelab_intent_update_failed", "error", err, "homelab_id", run.homelab.ID)
	result := map[string]any{}
	addWizardProjectionFields(result, projection, h.cfg.ReleaseVersion)
	result["unmapped_goals"] = append([]string{}, projection.UnmappedGoals...)
	h.writeWizardRunLedger(e.Request.Context(), run, controlplane.WizardRun{StackID: stackID, NodeID: projection.NodeID}, "failed", "intent_projection_failed", result)
	if details := setupChangeDetails(err, true); details != nil {
		details["run_id"], details["stack_id"], details["node_id"] = run.runID, stackID, projection.NodeID
		details["intent_projection_status"] = "failed"
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The saved application choices conflict", details)
	}
	details := wizardRunDetails("wizard_intent_projection_failed", true, "Decisions not saved", "Retry with the same Idempotency-Key to save the decisions on the existing deployment and Node.")
	details["run_id"], details["stack_id"], details["node_id"] = run.runID, stackID, projection.NodeID
	details["intent_projection_status"] = "failed"
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to persist wizard decisions", details)
}
