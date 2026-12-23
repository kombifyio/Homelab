package stackkitcommand

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// MinRestartExpectedPlanRelease is the first StackKits release whose
// `stackkit service restart` accepts `--expected-plan-hash` and refuses under
// its lifecycle lock when the applied plan differs from the approved plan.
const MinRestartExpectedPlanRelease = "v0.69.17"

// ServiceActionEvidence consumes the pinned CLI's existing service-control
// result. Its observation is taken by that controller after the action.
type ServiceActionEvidence struct {
	APIVersion    string `json:"apiVersion"`
	Action        string `json:"action"`
	ServiceKey    string `json:"serviceKey"`
	DesiredState  string `json:"desiredState"`
	ObservedState string `json:"observedState"`
	Revision      uint64 `json:"revision"`
	EvidenceRef   string `json:"evidenceRef"`
	ReasonCode    string `json:"reasonCode,omitempty"`
	Checks        []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"checks"`
}

// ParseServiceActionEvidence accepts the pinned CLI's receipt of one dispatched
// start, stop or restart. A restart needs the Guard's attestation too.
func ParseServiceActionEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (ServiceActionEvidence, error) {
	evidence, err := parseServiceActionEvidence(command, result)
	if err != nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART {
		return evidence, err
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return ServiceActionEvidence{}, err
	}
	return evidence, nil
}

// ParseOwnerRestartEvidence accepts the receipt of a restart the Owner approved
// on their own Homelab. The Guard attests a restart only for a Gateway proof,
// which such a command does not carry. The receipt still has to match its own
// evidence reference and the dispatched service, and the caller still compares
// the attested plan checks before and after the restart.
func ParseOwnerRestartEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (ServiceActionEvidence, error) {
	if command == nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART ||
		!command.OwnerApproved || command.RilExecutionProof != nil {
		return ServiceActionEvidence{}, fmt.Errorf("a restart approved by the Owner without a Gateway proof is required")
	}
	return parseServiceActionEvidence(command, result)
}

//nolint:gocyclo // One receipt, checked field by field.
func parseServiceActionEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (ServiceActionEvidence, error) {
	var evidence ServiceActionEvidence
	if err := ValidateCommand(command); err != nil {
		return evidence, err
	}
	if err := ValidateResult(result, command); err != nil {
		return evidence, err
	}
	action := ""
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START:
		action = "start"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP:
		action = "stop"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		action = "restart"
	default:
		return evidence, fmt.Errorf("service mutation command is required")
	}
	var envelope struct {
		Data struct {
			Output string `json:"output"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return evidence, err
	}
	if err := json.Unmarshal([]byte(envelope.Data.Output), &evidence); err != nil {
		return evidence, fmt.Errorf("decode StackKits service action evidence: %w", err)
	}
	if !result.Success || evidence.APIVersion != "stackkit.service-action-result/v1" || evidence.Action != action || evidence.ServiceKey != command.ServiceKey || evidence.ReasonCode != "" {
		return evidence, fmt.Errorf("StackKits service action evidence does not match the dispatched service")
	}
	// A restart preserves intent. Its first receipt can legitimately have
	// revision zero. Start and stop always have to advance the ledger.
	if action == "restart" {
		if err := validateRestartReceipt(envelope.Data.Output, evidence.EvidenceRef); err != nil {
			return evidence, err
		}
	} else if evidence.Revision == 0 {
		return evidence, fmt.Errorf("StackKits service intent revision is missing")
	}
	if !strings.HasPrefix(evidence.EvidenceRef, "stackkit-evidence://service-control/sha256:") || !sha256Pattern.MatchString(strings.TrimPrefix(evidence.EvidenceRef, "stackkit-evidence://service-control/sha256:")) {
		return evidence, fmt.Errorf("StackKits service action evidence reference is invalid")
	}
	wantState := "running"
	if action == "stop" {
		wantState = "stopped"
	}
	if evidence.DesiredState != wantState || evidence.ObservedState != wantState {
		return evidence, fmt.Errorf("StackKits service action did not observe the intended %s state", wantState)
	}
	checks := map[string]string{}
	for _, check := range evidence.Checks {
		if _, duplicate := checks[check.Name]; duplicate {
			return evidence, fmt.Errorf("StackKits service action checks are ambiguous")
		}
		checks[check.Name] = check.Status
	}
	for _, name := range []string{"owner_approval", "runtime_action", "runtime_observation"} {
		if checks[name] != "ok" {
			return evidence, fmt.Errorf("StackKits service action %s check is not successful", name)
		}
	}
	return evidence, nil
}

// StackKits hashes the compact service-action-result/v1 before adding the
// evidence reference. Keep this wire order and the full checks (including
// details) private to verification. Only ServiceActionEvidence is projected.
func validateRestartReceipt(output, ref string) error {
	var receipt struct {
		APIVersion    string          `json:"apiVersion"`
		Action        string          `json:"action"`
		ServiceKey    string          `json:"serviceKey"`
		DesiredState  string          `json:"desiredState"`
		ObservedState string          `json:"observedState"`
		Revision      *uint64         `json:"revision"`
		Checks        json.RawMessage `json:"checks"`
		Retryable     *bool           `json:"retryable"`
		OperationRef  string          `json:"operationRef,omitempty"`
	}
	if err := json.Unmarshal([]byte(output), &receipt); err != nil || receipt.Revision == nil || receipt.Retryable == nil || *receipt.Retryable {
		return fmt.Errorf("StackKits restart receipt is incomplete or retryable")
	}
	payload, err := json.Marshal(receipt)
	if err != nil || ref != fmt.Sprintf("stackkit-evidence://service-control/sha256:%x", sha256.Sum256(payload)) {
		return fmt.Errorf("StackKits restart receipt does not match its evidence reference")
	}
	return nil
}
