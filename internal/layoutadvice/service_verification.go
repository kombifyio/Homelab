package layoutadvice

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"sort"

	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// withNodeNames states Homelab's own verification notes with the owner's
// server names; StackKits names nodes by their spec node ref, and its reasons
// keep that ref beside their English text. The cached value stays as is.
func withNodeNames(verification Verification, snapshot layout.Snapshot) Verification {
	names := map[string]string{}
	for _, node := range snapshot.Nodes {
		if node.SpecNodeRef != "" && node.Name != "" {
			names[node.SpecNodeRef] = node.Name
		}
	}
	if len(verification.Reasons) == 0 || len(names) == 0 {
		return verification
	}
	reasons := make([]layout.Reason, 0, len(verification.Reasons))
	for _, reason := range verification.Reasons {
		if name := names[reason.Params["node"]]; name != "" && reason.Code == reasonDataBudgetUnset {
			reason.Params = maps.Clone(reason.Params)
			reason.Params["node"] = name
			reason.Text = dataBudgetUnsetText(name)
		}
		reasons = append(reasons, reason)
	}
	verification.Reasons = reasons
	return verification
}

// reasonDataBudgetUnset notes a verified distribution whose application data
// has no declared budget, so free disk space was not checked for it.
const reasonDataBudgetUnset = "data_budget_unset"

func dataBudgetUnsetText(node string) string {
	return "How much space your data needs on " + node + " isn't set yet, so free disk space was not checked for it."
}

// Reasons a layout with a Modern Cloud placement was not verified.
const (
	reasonCloudPlacementUnavailable = "modern_cloud_placement_unavailable"
	reasonCloudPlacementRelease     = "modern_cloud_placement_release_required"
	reasonCloudPlacementFailed      = "cloud_placement_projection_failed"
)

func cloudPlacementUnverified(code, text string) Verification {
	return Verification{Status: VerificationUnavailable, Reasons: []layout.Reason{{Code: code, Text: text}}}
}

// assumedCloudConsent is every Cloud-placed workload that keeps data.
func assumedCloudConsent(sites map[string]string, dataRefs map[string][]string) []string {
	var consent []string
	for workload := range sites {
		if len(dataRefs[workload]) > 0 {
			consent = append(consent, workload)
		}
	}
	sort.Strings(consent)
	return consent
}

// markSites states each assignment's site kind and whether it is a Cloud
// placement that keeps data.
func markSites(assignments []AssignmentView, nodeKinds, sites map[string]string, dataRefs map[string][]string) {
	for i := range assignments {
		assignment := &assignments[i]
		assignment.SiteKind = nodeKinds[assignment.SpecNodeRef]
		for _, workload := range assignmentWorkloads(assignment.Workload, assignment.Workloads) {
			if _, cloud := sites[workload]; cloud && len(dataRefs[workload]) > 0 {
				assignment.CloudData = true
			}
		}
	}
}

// ViewAssignments maps each workload a shown recommendation places to its
// StackSpec node.
func ViewAssignments(view View) map[string]string {
	return assignmentsFromView(view)
}

// CloudDataWorkloads are the placed units of a shown recommendation whose
// Cloud placement keeps data: the IDs a run may name in cloud_data_consent.
func CloudDataWorkloads(view View) map[string]bool {
	out := map[string]bool{}
	for _, assignment := range view.Assignments {
		if assignment.CloudData {
			out[assignment.Workload] = true
		}
	}
	return out
}

func proposalSpec(projected map[string]any, assignments map[string]string) (map[string]any, error) {
	raw, err := json.Marshal(projected)
	if err != nil {
		return nil, err
	}
	var proposal map[string]any
	if err := json.Unmarshal(raw, &proposal); err != nil {
		return nil, err
	}
	if err := specv2.ApplyLayoutNodeRefs(proposal, assignments); err != nil {
		return nil, err
	}
	return proposal, nil
}

func (s *Service) verify(ctx context.Context, proposal map[string]any, inventory specv2.InventoryDocument, proposalDigest string) Verification {
	if s.Checker == nil {
		return Verification{Status: VerificationUnavailable, Reasons: []layout.Reason{{Code: "feasibility_unavailable", Text: "The pinned StackKits CLI is not available here, so the distribution was not checked against your hardware."}}}
	}
	raw, _ := json.Marshal(inventory)
	key := proposalDigest + "\x00" + digest(string(raw))
	s.cacheMu.Lock()
	if cached, ok := s.cache[key]; ok && s.now().Sub(cached.at) < verificationCacheTTL {
		s.cacheMu.Unlock()
		return cached.verification
	}
	s.cacheMu.Unlock()
	report, err := s.Checker.Feasibility(ctx, proposal, inventory)
	var verification Verification
	switch {
	case errors.Is(err, specv2.ErrFeasibilityUnsupported):
		return Verification{Status: VerificationUnavailable, Reasons: []layout.Reason{{Code: "feasibility_unsupported", Text: "The pinned StackKits release cannot check a distribution against your hardware yet."}}}
	case err != nil:
		return Verification{Status: VerificationUnavailable, Reasons: []layout.Reason{{Code: "feasibility_failed", Text: "The check against your hardware could not run: " + err.Error()}}}
	default:
		verification = verificationFromReport(report)
	}
	s.cacheMu.Lock()
	if s.cache == nil {
		s.cache = map[string]cachedVerification{}
	}
	if len(s.cache) > 256 {
		s.cache = map[string]cachedVerification{}
	}
	s.cache[key] = cachedVerification{verification: verification, at: s.now()}
	s.cacheMu.Unlock()
	return verification
}

func verificationFromReport(report specv2.FeasibilityReport) Verification {
	verification := Verification{Outcome: report.Outcome, CLIVersion: report.CLIVersion, SpecDigest: report.SpecDigest, InventoryDigest: report.InventoryDigest}
	switch report.Outcome {
	case "feasible":
		verification.Status = VerificationVerified
	case "infeasible":
		verification.Status = VerificationInfeasible
	default:
		verification.Status = VerificationUnknown
	}
	for _, workload := range report.Workloads {
		if workload.Verdict == "feasible" {
			continue
		}
		for _, reason := range workload.Reasons {
			verification.Reasons = append(verification.Reasons, layout.Reason{
				Code:   "stackkits:" + reason.Code,
				Params: map[string]string{"workload": workload.Workload, "node": reason.NodeRef, "axis": reason.Axis},
				Text:   firstNonEmpty(reason.Message, reason.Code),
			})
		}
	}
	for _, failure := range report.Errors {
		verification.Reasons = append(verification.Reasons, layout.Reason{Code: "stackkits:" + failure.Code, Params: map[string]string{"path": failure.Path}, Text: firstNonEmpty(failure.Message, failure.Code)})
	}
	if verification.Status == VerificationVerified {
		noted := map[string]bool{}
		for _, advisory := range report.Advisories {
			if advisory.Code == "DATA_CAPACITY_INTENT_MISSING" && advisory.NodeRef != "" && !noted[advisory.NodeRef] {
				noted[advisory.NodeRef] = true
				verification.Reasons = append(verification.Reasons, layout.Reason{Code: reasonDataBudgetUnset, Params: map[string]string{"node": advisory.NodeRef}, Text: dataBudgetUnsetText(advisory.NodeRef)})
			}
		}
	}
	return verification
}
