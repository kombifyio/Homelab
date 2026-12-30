package layoutadvice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

func normalizeSelection(selection Selection) Selection {
	selection.Flow = strings.TrimSpace(selection.Flow)
	selection.StackID = strings.TrimSpace(selection.StackID)
	seen := map[string]bool{}
	goals := make([]string, 0, len(selection.Goals))
	for _, goal := range selection.Goals {
		goal = strings.ToLower(strings.TrimSpace(goal))
		if goal != "" && !seen[goal] {
			seen[goal] = true
			goals = append(goals, goal)
		}
	}
	sort.Strings(goals)
	selection.Goals = goals
	var pins map[string]string
	for goal, server := range selection.Pins {
		goal, server = strings.ToLower(strings.TrimSpace(goal)), strings.TrimSpace(server)
		if goal == "" || server == "" {
			continue
		}
		if pins == nil {
			pins = map[string]string{}
		}
		pins[goal] = server
	}
	selection.Pins = pins
	return selection
}

func scopeKey(stackID string) string { return "stack:" + strings.TrimSpace(stackID) }

func (s *Service) ownedSpec(ctx context.Context, scope Scope, stackID string) (*controlplane.Stack, map[string]any, error) {
	if strings.TrimSpace(stackID) == "" {
		return nil, nil, ErrStackNotFound
	}
	stack, err := s.Stacks.GetStack(ctx, scope.TenantID, stackID)
	if err != nil || stack == nil || stack.OwnerSubjectID != scope.OwnerID || stack.DeletedAt != nil {
		return nil, nil, ErrStackNotFound
	}
	spec, _ := stack.Config[stackSpecV2Key].(map[string]any)
	if spec == nil || specv2.RequireCanonicalV2(spec) != nil {
		return nil, nil, ErrNoSpec
	}
	return stack, spec, nil
}

// project runs the same release projection a wizard run performs.
func (s *Service) project(ctx context.Context, stack *controlplane.Stack, spec map[string]any, selection Selection) (*specv2.Projection, error) {
	return s.projectWithSites(ctx, stack, spec, selection, nil, nil)
}

// projectWithSites projects with the Cloud sites of a layout and a consent
// assumed only to verify that layout; neither is ever stored.
func (s *Service) projectWithSites(ctx context.Context, stack *controlplane.Stack, spec map[string]any, selection Selection, sites map[string]string, consent []string) (*specv2.Projection, error) {
	metadata, _ := spec["metadata"].(map[string]any)
	name, _ := metadata["name"].(string)
	intent := specv2.WizardIntent{
		Schema: specv2.WizardIntentSchema, RunKind: specv2.RunKindExpansion, Name: firstNonEmpty(name, stack.Name),
		Goals: selection.Goals, UseCaseSettings: selection.Settings, UseCaseCapabilities: selection.Capabilities,
		KitAssignment: specv2.KitAssignment{Mode: specv2.KitAssignmentExtend, KitDeploymentID: stack.ID},
	}
	if selection.Flow == FlowAddServer {
		intent.KitAssignment.Mode = specv2.KitAssignmentJoin
		if planned := selection.PlannedNode; planned != nil {
			intent.Server = specv2.ServerIntent{Roles: planned.Roles, Transport: planned.Transport}
		}
	}
	if len(intent.UseCaseSettings) == 0 {
		intent.UseCaseSettings = nil
	}
	if len(intent.UseCaseCapabilities) == 0 {
		intent.UseCaseCapabilities = nil
	}
	if len(sites) > 0 {
		intent.WorkloadSites, intent.CloudDataConsent = sites, consent
	}
	return s.Projector.Project(ctx, spec, intent, stack.HomelabID)
}

// evaluate plans over a fresh snapshot of the homelab, starting from the
// deployment the owner asked from, and verifies the chosen target's proposal.
func (s *Service) evaluate(ctx context.Context, scope Scope, origin *controlplane.Stack, originSpec map[string]any, selection Selection, project projectionFor) (computed, error) {
	catalog, err := s.Catalog()
	if err != nil {
		return computed{}, fmt.Errorf("layoutadvice: read the pinned use-case catalog: %w", err)
	}
	hl, err := s.loadHomelab(ctx, scope, origin, originSpec, selection.Flow == FlowAddUseCase)
	if err != nil {
		return computed{}, err
	}
	chosen, err := s.plan(ctx, scope, hl, selection, catalog, project)
	if err != nil {
		return computed{}, err
	}
	computation := chosen.computation
	out := computed{computation: computation, target: chosen.target, assignments: map[string]string{}}
	out.view = buildView(scopeKey(origin.ID), selection, computation, catalog.Release.Tag)
	out.view.Target = chosen.target
	if selection.Flow == FlowAddUseCase {
		out.view.Servers = serverChoices(hl)
	}
	if chosen.deployment != nil {
		for i := range out.view.Nodes {
			out.view.Nodes[i].StackID, out.view.Nodes[i].StackName = chosen.deployment.stack.ID, chosen.deployment.stack.Name
		}
	}
	out.view.Notes = append(homelabNotes(hl, chosen), out.view.Notes...)
	if computation.Result.Outcome != layout.OutcomeFeasible || len(computation.Result.Options) == 0 {
		out.view.Verification = Verification{Status: VerificationSkipped}
		return out, nil
	}
	if chosen.target.Action == TargetJoin {
		// The joining node is checked by the run that adds it.
		out.view.Verification = Verification{Status: VerificationSkipped, Reasons: []layout.Reason{{
			Code: reasonJoinNotChecked, Params: map[string]string{"server": chosen.target.ServerName, "deployment": chosen.target.StackName},
			Text: chosen.target.ServerName + " is checked against its hardware when it joins " + chosen.target.StackName + ".",
		}}}
		return out, nil
	}
	if chosen.deployment == nil {
		// A new deployment is checked by the run that founds it.
		out.view.Verification = Verification{Status: VerificationSkipped, Reasons: []layout.Reason{{
			Code: reasonFoundNotChecked, Params: map[string]string{"server": chosen.target.ServerName},
			Text: "A new deployment on " + chosen.target.ServerName + " is checked against its hardware when you set it up there.",
		}}}
		return out, nil
	}
	projection := chosen.projection
	option := computation.Result.Options[0]
	for _, assignment := range option.Assignments {
		for _, workload := range assignmentWorkloads(assignment.Workload, assignment.Workloads) {
			out.assignments[workload] = assignment.SpecNodeRef
		}
	}
	out.material = materialDigest(computation.Problem, option)
	out.view.MaterialDigest = out.material
	if len(out.assignments) == 0 {
		out.view.Verification = Verification{Status: VerificationSkipped}
		return out, nil
	}
	sites, err := specv2.LayoutWorkloadSites(projection.Spec, out.assignments)
	if err != nil {
		return computed{}, fmt.Errorf("%w: %v", ErrSelectionMismatch, err)
	}
	marked := sites
	if !scope.CloudPlacement {
		marked = nil // a dormant Cloud placement is never offered for consent
	}
	markSites(out.view.Assignments, specv2.NodeSiteKinds(projection.Spec), marked, projection.DataBindingRefs)
	if len(sites) > 0 {
		// A Modern Cloud placement is verified as the run authors it: with
		// its sites and, for every workload that keeps data, the consent the
		// person gives at confirm. The consent assumed here stays here.
		if !scope.CloudPlacement {
			out.view.Verification = cloudPlacementUnverified(reasonCloudPlacementUnavailable,
				"Apps on your cloud server are not available yet, so this distribution was not checked.")
			return out, nil
		}
		reprojected, projectErr := s.projectWithSites(ctx, chosen.deployment.stack, chosen.deployment.spec, selection, sites, assumedCloudConsent(sites, projection.DataBindingRefs))
		if errors.Is(projectErr, specv2.ErrCloudPlacementReleaseRequired) {
			out.view.Verification = cloudPlacementUnverified(reasonCloudPlacementRelease,
				"This Homelab's StackKits release cannot place apps on your cloud server yet, so this distribution was not checked.")
			return out, nil
		}
		if projectErr != nil {
			out.view.Verification = cloudPlacementUnverified(reasonCloudPlacementFailed,
				"The distribution with apps on your cloud server could not be checked: "+projectErr.Error())
			return out, nil
		}
		projection = reprojected
	}
	proposal, err := proposalSpec(projection.Spec, out.assignments)
	if err != nil {
		// The projection does not carry what the plan places: the run and
		// the recommendation describe different selections.
		return computed{}, fmt.Errorf("%w: %v", ErrSelectionMismatch, err)
	}
	out.proposal = proposal
	out.view.Verification = withNodeNames(s.verify(ctx, proposal, inventoryDocument(computation.Snapshot), option.Digest), computation.Snapshot)
	return out, nil
}

// addedWorkloads are the workloads a projection adds to the stored spec.
func addedWorkloads(stored, projected map[string]any) map[string]bool {
	before, _ := stored["workloads"].(map[string]any)
	after, _ := projected["workloads"].(map[string]any)
	out := map[string]bool{}
	for id := range after {
		if _, existed := before[id]; !existed {
			out[id] = true
		}
	}
	return out
}

// materialDigest is what acceptance compares after re-planning: which
// workload goes to which node under which catalog and policy and the owner's
// own server choices, never the observation details of the snapshot. The
// choices count, so a chosen layout is never matched to a record of the same
// layout the owner rejected without them.
func materialDigest(problem layout.Problem, option layout.Option) string {
	type demand struct {
		Workload    string           `json:"workload"`
		Modules     []string         `json:"modules"`
		Reservation layout.Resources `json:"reservation"`
		Band        string           `json:"band"`
	}
	material := struct {
		Layout  string       `json:"layout"`
		Catalog string       `json:"catalog"`
		Policy  string       `json:"policy"`
		Demands []demand     `json:"demands"`
		Chosen  []layout.Pin `json:"chosen,omitempty"`
	}{Layout: layout.LayoutDigest(option), Catalog: problem.CatalogRelease, Policy: problem.PolicyProfile}
	for _, d := range problem.Demands {
		material.Demands = append(material.Demands, demand{Workload: d.Workload, Modules: d.Modules, Reservation: d.Reservation, Band: d.Band})
	}
	for _, pin := range problem.Pins { // sealed problems keep pins sorted
		if pin.Reason == layout.PinOwnerChoice {
			material.Chosen = append(material.Chosen, pin)
		}
	}
	raw, _ := json.Marshal(material)
	return digest(string(raw))
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func buildView(scope string, selection Selection, computation unifier.LayoutComputation, release string) View {
	result := computation.Result
	view := View{
		APIVersion: actions.RecommendationAPIVersion, State: "preview", Scope: scope, StackID: selection.StackID, Flow: selection.Flow,
		Outcome: result.Outcome, SnapshotDigest: computation.Snapshot.Digest, CatalogRelease: release, Planner: result.Planner,
		Notes: result.Notes, Conflicts: result.Conflicts, Nodes: []NodeView{}, Assignments: []AssignmentView{},
	}
	names := map[string]string{}
	for _, node := range computation.Snapshot.Nodes {
		names[node.ID] = node.Name
	}
	loads := map[string]layout.NodeLoad{}
	if len(result.Options) > 0 {
		view.ProposalDigest = result.Options[0].Digest
		for _, load := range result.Options[0].Loads {
			loads[load.NodeID] = load
		}
		for _, assignment := range result.Options[0].Assignments {
			title := assignment.Workload
			for _, demand := range computation.Problem.Demands {
				if demand.Workload == assignment.Workload && demand.Title != "" {
					title = demand.Title
				}
			}
			view.Assignments = append(view.Assignments, AssignmentView{
				Workload: assignment.Workload, Workloads: assignment.Workloads, Title: title, Goal: assignment.Goal, NodeID: assignment.NodeID, NodeName: names[assignment.NodeID],
				SpecNodeRef: assignment.SpecNodeRef, Band: assignment.Band, Provenance: assignment.Provenance, Reasons: assignment.Reasons,
			})
		}
	}
	for _, node := range computation.Snapshot.Nodes {
		load := loads[node.ID]
		workloads := load.Workloads
		if workloads == nil {
			workloads = []string{}
		}
		view.Nodes = append(view.Nodes, NodeView{
			ID: node.ID, SpecNodeRef: node.SpecNodeRef, Name: node.Name, Primary: node.Primary, Planned: node.State == layout.NodePlanned,
			State: node.State, Availability: node.Availability, Capacity: node.Capacity, Reserved: load.Reserved, Workloads: workloads,
		})
	}
	for _, component := range computation.Snapshot.Components {
		view.Existing = append(view.Existing, ExistingView{Workload: component.Workload, NodeID: component.NodeID})
	}
	return view
}
