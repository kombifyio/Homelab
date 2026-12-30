package layoutadvice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// RunAcceptance is the outcome of accepting inside a wizard run.
type RunAcceptance struct {
	// Assignments maps each planned workload to its StackSpec node.
	Assignments map[string]string
	Record      *actions.Recommendation
	// Replacement is set when revalidation found a material change; the run
	// must stop and show it.
	Replacement *View
}

// AcceptForRun revalidates the shown recommendation against a fresh snapshot
// of the whole homelab and the run's own projected proposal, then accepts it.
// The run must carry out the recommendation's target: stackID is the
// deployment the run extends or joins. When the fresh plan chose another
// target, the replacement says so and nothing is accepted. The run writes the
// returned assignments into its spec only when Replacement is nil.
func (s *Service) AcceptForRun(ctx context.Context, scope Scope, acceptance specv2.LayoutRecommendationAcceptance, stackID, flow string, projection *specv2.Projection, correlationID string) (RunAcceptance, error) {
	if s == nil || s.Records == nil || s.Stacks == nil || s.Servers == nil || s.Workers == nil || s.Catalog == nil {
		return RunAcceptance{}, ErrUnavailable
	}
	record, err := s.Records.GetRecommendation(ctx, scope.TenantID, scope.OwnerID, acceptance.ID, s.now())
	if err != nil {
		return RunAcceptance{}, err
	}
	var payload recordPayload
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		return RunAcceptance{}, fmt.Errorf("layoutadvice: read recommendation: %w", err)
	}
	if !carriesOut(payload.View.Target, stackID) || payload.Selection.Flow != flow || projection == nil {
		return RunAcceptance{}, ErrSelectionMismatch
	}
	if acceptedByRun(*record, correlationID) {
		// A same-key retry of the run that accepted it: its workloads may
		// already be saved, so re-planning would find nothing to place. It
		// carries out exactly what it accepted.
		assignments := assignmentsFromView(payload.View)
		if sitesErr := specv2.RequireLayoutSites(projection.Spec, assignments); sitesErr != nil {
			return RunAcceptance{}, sitesErr
		}
		return RunAcceptance{Assignments: assignments, Record: record}, nil
	}
	_, spec, err := s.ownedSpec(ctx, scope, stackID)
	if err != nil {
		return RunAcceptance{}, err
	}
	origin, originSpec, err := s.ownedSpec(ctx, scope, payload.Selection.StackID)
	if err != nil {
		return RunAcceptance{}, err
	}
	known := map[string]*specv2.Projection{stackID: projection}
	fresh, err := s.evaluate(ctx, scope, origin, originSpec, payload.Selection, s.projections(ctx, payload.Selection, known))
	if errors.Is(err, ErrPinServer) || errors.Is(err, ErrPinInvalid) {
		// The chosen server left the homelab or its deployment since: the
		// shown advice cannot be revalidated, and a new preview says why.
		return RunAcceptance{}, fmt.Errorf("%w: %v", ErrUnverifiable, err)
	}
	if err != nil {
		return RunAcceptance{}, err
	}
	if fresh.view.Outcome != layout.OutcomeFeasible || fresh.view.Verification.Status != VerificationVerified {
		// Never accept advice that the current homelab no longer verifies.
		return RunAcceptance{}, ErrUnverifiable
	}
	// A fresh plan for another target is a material change: the record is
	// replaced below and this run carries out nothing.
	moved := !carriesOut(fresh.target, stackID)
	if moved && fresh.material == record.MaterialDigest {
		// Accepting would bind the record to a run that does not carry it out.
		return RunAcceptance{}, fmt.Errorf("%w: the recommendation now goes elsewhere", ErrSelectionMismatch)
	}
	if !moved {
		// Every workload the run adds must be one the plan placed; anything
		// else was never planned or verified.
		for workload := range addedWorkloads(spec, projection.Spec) {
			if _, planned := fresh.assignments[workload]; !planned {
				return RunAcceptance{}, fmt.Errorf("%w: %s was not part of the recommendation", ErrSelectionMismatch, workload)
			}
		}
		if fresh.material == record.MaterialDigest {
			// What authoring wrote must put each workload on the site of its
			// node before anything is accepted; a refusal accepts nothing.
			if sitesErr := specv2.RequireLayoutSites(projection.Spec, fresh.assignments); sitesErr != nil {
				return RunAcceptance{}, sitesErr
			}
		}
	}
	freshProposal := s.proposal(scope, payload.Selection, fresh)
	outcome, err := s.Records.Accept(ctx, actions.AcceptRecommendation{
		TenantID: scope.TenantID, OwnerSubjectID: scope.OwnerID, ID: record.ID,
		ProposalDigest: acceptance.ProposalDigest, Fresh: freshProposal, CorrelationID: correlationID, Now: s.now(),
	})
	if err != nil {
		return RunAcceptance{}, err
	}
	if outcome.Replacement != nil {
		view := viewFromRecord(*outcome.Replacement, fresh.view)
		return RunAcceptance{Replacement: &view}, nil
	}
	if moved && !outcome.Replayed {
		return RunAcceptance{}, fmt.Errorf("%w: the recommendation now goes elsewhere", ErrSelectionMismatch)
	}
	assignments := fresh.assignments
	if outcome.Replayed {
		assignments = assignmentsFromView(payload.View)
		if sitesErr := specv2.RequireLayoutSites(projection.Spec, assignments); sitesErr != nil {
			return RunAcceptance{}, sitesErr
		}
	}
	return RunAcceptance{Assignments: assignments, Record: outcome.Accepted}, nil
}

// Get returns one record as a view.
func (s *Service) Get(ctx context.Context, scope Scope, id string) (View, error) {
	if s == nil || s.Records == nil {
		return View{}, ErrUnavailable
	}
	record, err := s.Records.GetRecommendation(ctx, scope.TenantID, scope.OwnerID, id, s.now())
	if err != nil {
		return View{}, err
	}
	return storedView(s.settle(ctx, scope, *record))
}

// settle projects a terminal state of the carrying job onto an executing
// record, so the lifecycle reaches done or failed without a second writer.
func (s *Service) settle(ctx context.Context, scope Scope, record actions.Recommendation) actions.Recommendation {
	if record.State != actions.RecommendationExecuting || record.ExecutionID == "" || s.Jobs == nil {
		return record
	}
	job, err := s.Jobs.GetJob(ctx, scope.TenantID, record.ExecutionID)
	if err != nil || job == nil {
		return record
	}
	state := strings.ToLower(strings.TrimSpace(job.State))
	if grouped, groupState := s.wizardExtendGroupState(ctx, scope, job); grouped {
		state = groupState
	}
	if state != "completed" && state != "failed" && state != "cancelled" && state != "canceled" {
		return record
	}
	finished, err := s.Records.Finish(ctx, scope.TenantID, scope.OwnerID, record.ID, state == "completed", "job_"+state, s.now())
	if err != nil || finished == nil {
		return record
	}
	return *finished
}

// List returns the owner's records for one deployment scope.
func (s *Service) List(ctx context.Context, scope Scope, stackID string) ([]View, error) {
	if s == nil || s.Records == nil {
		return nil, ErrUnavailable
	}
	records, err := s.Records.ListRecommendations(ctx, scope.TenantID, scope.OwnerID, scopeKey(stackID), s.now())
	if err != nil {
		return nil, err
	}
	views := make([]View, 0, len(records))
	for _, record := range records {
		view, err := storedView(s.settle(ctx, scope, record))
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

// MarkExecuting links an accepted record to the job that carries it out.
func (s *Service) MarkExecuting(ctx context.Context, scope Scope, id, jobID string) error {
	if s == nil || s.Records == nil || strings.TrimSpace(jobID) == "" {
		return nil
	}
	_, err := s.Records.MarkExecuting(ctx, scope.TenantID, scope.OwnerID, id, jobID, s.now())
	if errors.Is(err, actions.ErrRecommendationState) {
		return nil // an idempotent run replay already linked it
	}
	return err
}

func storedView(record actions.Recommendation) (View, error) {
	var payload recordPayload
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		return View{}, fmt.Errorf("layoutadvice: read recommendation: %w", err)
	}
	return viewFromRecord(record, payload.View), nil
}

func viewFromRecord(record actions.Recommendation, view View) View {
	expires := record.ExpiresAt
	view.ID, view.State, view.ProposalDigest, view.MaterialDigest = record.ID, record.State, record.ProposalDigest, record.MaterialDigest
	view.ExpiresAt, view.SupersededBy = &expires, record.SupersededBy
	return view
}

func assignmentsFromView(view View) map[string]string {
	out := map[string]string{}
	for _, assignment := range view.Assignments {
		for _, workload := range assignmentWorkloads(assignment.Workload, assignment.Workloads) {
			out[workload] = assignment.SpecNodeRef
		}
	}
	return out
}

// assignmentWorkloads are the StackSpec workloads one placed unit covers.
func assignmentWorkloads(unit string, workloads []string) []string {
	if len(workloads) == 0 {
		return []string{unit}
	}
	return workloads
}

// proposal records the advice under the scope it was asked in and on the
// deployment that carries it out.
func (s *Service) proposal(scope Scope, selection Selection, result computed) actions.ProposeRecommendation {
	payload, _ := json.Marshal(recordPayload{Selection: selection, View: result.view})
	proposalDigest := ""
	if len(result.computation.Result.Options) > 0 {
		proposalDigest = result.computation.Result.Options[0].Digest
	}
	return actions.ProposeRecommendation{
		TenantID: scope.TenantID, OwnerSubjectID: scope.OwnerID, Scope: scopeKey(selection.StackID), StackID: result.target.StackID,
		Title:          "Recommended distribution",
		ProposalDigest: proposalDigest, SnapshotDigest: result.computation.Snapshot.Digest, MaterialDigest: result.material,
		Payload: payload, Now: s.now(),
		Verified: result.view.Outcome == layout.OutcomeFeasible && result.view.Verification.Status == VerificationVerified,
	}
}

// carriesOut reports whether a run on stackID carries out the target.
func carriesOut(target Target, stackID string) bool {
	return target.Action == TargetExtend && target.StackID != "" && target.StackID == strings.TrimSpace(stackID)
}

// acceptedByRun reports whether the record was accepted by this exact run.
func acceptedByRun(record actions.Recommendation, correlationID string) bool {
	switch record.State {
	case actions.RecommendationAccepted, actions.RecommendationExecuting, actions.RecommendationDone:
	default:
		return false
	}
	return record.Acceptance != nil && strings.TrimSpace(correlationID) != "" &&
		record.Acceptance.AuditCorrelation == strings.TrimSpace(correlationID)
}
