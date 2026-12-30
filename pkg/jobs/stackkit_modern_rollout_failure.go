package jobs

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// How modernNodeFailure reads a failed command.
type modernFailureMode int

const (
	// modernFailureCapability maps only a missing Guard capability.
	modernFailureCapability modernFailureMode = iota
	// modernFailureRecognized also maps a refusal the link classifier
	// recognizes (Apply on either node).
	modernFailureRecognized
	// modernFailureLinkStep maps every failure of a link step, an unknown one
	// to link_step_failed.
	modernFailureLinkStep
)

// modernLinkError is a Modern rollout failure in its preflight, link phase or
// Apply that the deploy job result reports as modern_link. A retry is always a
// new rollout job with new command ids.
type modernLinkError struct {
	Phase     string
	Step      string
	NodeRef   string
	ServerID  string
	Servers   []string
	Reason    string
	Retryable bool
	Err       error
}

func (e *modernLinkError) Error() string { return e.Err.Error() }
func (e *modernLinkError) Unwrap() error { return e.Err }

// resultMap is the modern_link object of the deploy job result.
func (e *modernLinkError) resultMap() map[string]interface{} {
	result := map[string]interface{}{"phase": e.Phase, "reason": e.Reason, "retryable": e.Retryable}
	if e.Step != "" {
		result["step"] = e.Step
	}
	if e.NodeRef != "" {
		result["node_ref"] = e.NodeRef
	}
	if len(e.Servers) != 0 {
		result["servers"] = append([]string(nil), e.Servers...)
	} else if e.ServerID != "" {
		result["server_id"] = e.ServerID
	}
	return result
}

// modernNodeFailure classifies a failed command on one Modern node: a
// missing Guard capability is guard_update_required for that node on every
// transport; per mode, a refusal the link classifier recognizes or any
// failure of a link step gets its closed reason. Other failures stay as they
// are.
func modernNodeFailure(err error, phase, step string, node modernNode, mode modernFailureMode) error {
	if err == nil {
		return nil
	}
	var linkErr *modernLinkError
	if errors.As(err, &linkErr) {
		return err
	}
	failure := &modernLinkError{Phase: phase, Step: step, NodeRef: node.NodeRef, ServerID: node.ServerID, Err: err}
	var missing *agentcontrol.MissingCapabilityError
	if errors.As(err, &missing) {
		failure.Reason = stackkitcommand.LinkReasonGuardUpdateRequired
		return failure
	}
	if mode == modernFailureCapability {
		return err
	}
	reason, class := stackkitcommand.ClassifyLinkRefusal(step, modernFailureText(err))
	if reason == stackkitcommand.LinkReasonStepFailed && mode != modernFailureLinkStep {
		return err
	}
	failure.Reason, failure.Retryable = reason, class.Retryable()
	return failure
}

// modernFailureText is the text the link classifier reads: the closed reason
// code and message of the command's failure envelope, then the error with the
// command's stderr. A code that exists only in the envelope is not lost.
func modernFailureText(err error) string {
	var operation *typedStackKitOperationError
	if !errors.As(err, &operation) || (operation.Failure.ReasonCode == "" && operation.Failure.Message == "") {
		return err.Error()
	}
	return operation.Failure.ReasonCode + ": \n" + operation.Failure.Message + "\n" + err.Error()
}

// memberAlreadyJoinedPattern is the pinned CLI's whole refusal of `fleet join`
// on a host that already joined this stack at another plan or binding (StackKits
// cmd/stackkit/commands/fleet_member.go currentFleetMember), at the start of a
// line or after ": ". The refusal comes before join changes anything and
// carries no closed code.
var memberAlreadyJoinedPattern = regexp.MustCompile(`(?m)(?:^|: )this workspace already joined as member [^\s/]+/[^\s/]+/\S+ at plan \S+; a changed plan or binding needs a new member lifecycle operation`)

// modernMemberAlreadyJoined reports a member-join refusal because the Cloud
// host joined in an earlier attempt. Only a failure the CLI returned counts.
func modernMemberAlreadyJoined(err error) bool {
	var operation *typedStackKitOperationError
	return errors.As(err, &operation) && operation.ExitCode != 0 && memberAlreadyJoinedPattern.MatchString(modernFailureText(operation))
}

// typedStackKitApplyBlockers lists the codes of the Apply readiness blockers a
// plan reported.
func typedStackKitApplyBlockers(result *agentpb.StackKitResult) []string {
	var envelope struct {
		Data struct {
			Output string `json:"output"`
		} `json:"data"`
	}
	if result == nil || json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return nil
	}
	var inspection struct {
		Readiness struct {
			Apply struct {
				Blockers []struct {
					Code string `json:"code"`
				} `json:"blockers"`
			} `json:"apply"`
		} `json:"readiness"`
	}
	if json.Unmarshal([]byte(envelope.Data.Output), &inspection) != nil {
		return nil
	}
	codes := make([]string, 0, len(inspection.Readiness.Apply.Blockers))
	for _, blocker := range inspection.Readiness.Apply.Blockers {
		codes = append(codes, blocker.Code)
	}
	return codes
}

func modernApplyBlockedError(blockers []string) error {
	return errors.New("the Modern plan is not apply-ready: " + strings.Join(blockers, ", "))
}
