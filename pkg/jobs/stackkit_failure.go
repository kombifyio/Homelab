package jobs

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitReasonACMERateLimited is the StackKits outcome class for a public
// certificate the ACME certificate authority refused under its rate limit.
// A new server for the same address requests the same certificate, so neither
// a retry nor a replacement can succeed before the authority's retry-after.
const StackKitReasonACMERateLimited = "acme_rate_limited"

// StackKitReasonUpgradeKitUnsupported is the StackKits refusal of a fresh
// upgrade for a kit whose CUE upgrade policy declares support "unsupported".
// StackKits refuses before it resolves a release or changes the node.
const StackKitReasonUpgradeKitUnsupported = "upgrade_kit_unsupported"

// StackKitReasonServiceStopped is a refusal to start an owner-stopped service.
// The node checks signed intent before dispatching the mutating operation.
const StackKitReasonServiceStopped = "service_stopped_by_owner"

const (
	stackKitReasonPlanAdmissionFailed       = "stackkit_plan_admission_failed"
	stackKitReasonRuntimeConvergencePending = "stackkit_runtime_convergence_pending"
)

// These stable codes also describe older CLIs that enforced exact compiler
// releases. D-2026-12-10-02: current CLIs accept compatible plan schemas across
// releases and reserve actionable errors for unsupported compiler/contracts.
const (
	StackKitReasonStoredPlanRegenerateRequired = "stored_plan_regenerate_required"
	StackKitReasonStoredPlanUpgradeRequired    = "stored_plan_upgrade_required"
	StackKitReasonStoredPlanInvalid            = "stored_plan_invalid"
)

const stackKitReasonPrivilegedRouteOwnerDecision = stackkitcommand.PrivilegedRouteOwnerDecision

// storedPlanNeedsRollout reports a saved Plan the node's CLI refuses. A new
// rollout compiles it with the node's release and works for every StackKit;
// the in-place `upgrade` works only where the kit's upgrade policy allows it
// and never for a Plan older than the node's release.
func storedPlanNeedsRollout(reasonCode string) bool {
	return reasonCode == StackKitReasonStoredPlanRegenerateRequired ||
		reasonCode == StackKitReasonStoredPlanUpgradeRequired || reasonCode == StackKitReasonStoredPlanInvalid
}

// StackKitRefusedBeforeChange reports a typed StackKits refusal that the CLI
// returns before it changes the node: an upgrade the kit's policy does not
// support, a signed owner stop, or a saved Plan it does not accept. Such a
// failed job leaves the deployment as it was.
func StackKitRefusedBeforeChange(reasonCode string) bool {
	return reasonCode == StackKitReasonUpgradeKitUnsupported || reasonCode == StackKitReasonServiceStopped || storedPlanNeedsRollout(reasonCode)
}

// storedPlanRolloutHint is the operator text for storedPlanNeedsRollout.
func storedPlanRolloutHint(reasonCode string) string {
	if reasonCode == StackKitReasonStoredPlanRegenerateRequired {
		return "the node's StackKits release is newer than the release that compiled the saved plan; roll the stack out again (deploy) so the node's release compiles and applies the plan; an approved StackKits update cannot proceed before that"
	}
	return "the node's StackKits release did not compile the saved plan; roll the stack out again (deploy) so it compiles the plan, or approve the node's StackKits update where the StackKit supports an in-place upgrade"
}

// StackKitLifecycleFailedError carries a public reason for a lifecycle command
// or its plan admission, without passing through raw command output.
type StackKitLifecycleFailedError struct {
	Operation     string
	Failure       typedStackKitFailure
	PlanAdmission bool
}

func (e *StackKitLifecycleFailedError) Error() string {
	if e.Failure.ReasonCode == StackKitReasonServiceStopped {
		return fmt.Sprintf("StackKits deferred %s to keep an owner-stopped service off (%s)", e.Operation, e.Failure.ReasonCode)
	}
	if e.Failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision && len(e.Failure.AccessPolicyRefs) > 0 {
		return fmt.Sprintf("StackKits %s stopped: %s (%s)", e.Operation, e.Failure.ReasonCode, strings.Join(e.Failure.AccessPolicyRefs, ", "))
	}
	if e.Failure.ReasonCode == StackKitReasonUpgradeKitUnsupported {
		return "StackKits refused the upgrade: the StackKit's upgrade policy does not support an in-place upgrade (" +
			StackKitReasonUpgradeKitUnsupported + ")"
	}
	if storedPlanNeedsRollout(e.Failure.ReasonCode) {
		return fmt.Sprintf("StackKits %s stopped: %s (%s)", e.Operation, storedPlanRolloutHint(e.Failure.ReasonCode), e.Failure.ReasonCode)
	}
	if e.PlanAdmission {
		return fmt.Sprintf("StackKits %s stopped at plan admission: %s", e.Operation, e.Failure.ReasonCode)
	}
	return fmt.Sprintf("StackKits %s stopped: %s", e.Operation, e.Failure.ReasonCode)
}

// typedStackKitFailure is the closed recovery fact a pinned StackKits command
// reported in its actionable-error envelope. It never carries message text.
type typedStackKitFailure struct {
	ReasonCode       string
	Retryable        bool
	RetryAfter       time.Time
	AccessPolicyRefs []string
}

var stackKitReasonCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)
var stackKitAccessPolicyRefPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type stackKitFailureEnvelope struct {
	SchemaVersion string `json:"schemaVersion"`
	Command       string `json:"command"`
	Status        string `json:"status"`
	Data          struct {
		SchemaVersion    string   `json:"schemaVersion"`
		Code             string   `json:"code"`
		ReasonCode       string   `json:"reasonCode"`
		Retryable        *bool    `json:"retryable"`
		RetryAfter       string   `json:"retryAfter"`
		AccessPolicyRefs []string `json:"accessPolicyRefs"`
		Output           string   `json:"output"`
	} `json:"data"`
}

// Guard names service operations with wire identifiers, so their native CLI
// denial is one level down in data.output. Only unwrap the matching command.
// Never search arbitrary stdout, stderr or a nested transaction for a refusal.
func (e stackKitFailureEnvelope) serviceDenial() (stackKitFailureEnvelope, bool) {
	var expected string
	switch e.Command {
	case "service_restart":
		expected = "stackkit service restart"
	case "service_pilot_log_clear":
		expected = "stackkit service pilot-log-clear"
	default:
		return stackKitFailureEnvelope{}, false
	}
	var inner stackKitFailureEnvelope
	if e.SchemaVersion != stackkitcommand.CommandResultVersion || e.Status != "failed" ||
		e.Data.SchemaVersion != "" || len(e.Data.Output) > 1<<20 ||
		json.Unmarshal([]byte(e.Data.Output), &inner) != nil || inner.Command != expected || inner.Status != "denied" {
		return stackKitFailureEnvelope{}, false
	}
	return inner, true
}

// typedStackKitFailureFromResult reads the actionable detail of a command
// that Guard and the transport have already matched to the pending operation.
func typedStackKitFailureFromResult(result *agentpb.StackKitResult) typedStackKitFailure {
	if result == nil || result.Success || len(result.CommandResultJson) == 0 {
		return typedStackKitFailure{}
	}
	var envelope stackKitFailureEnvelope
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return typedStackKitFailure{}
	}
	if inner, ok := envelope.serviceDenial(); ok {
		envelope = inner
	}
	if envelope.Data.SchemaVersion != "stackkit.actionable-error/v1" ||
		!stackKitReasonCodePattern.MatchString(envelope.Data.ReasonCode) {
		return typedStackKitFailure{}
	}
	if envelope.Status == "denied" {
		if envelope.SchemaVersion != stackkitcommand.CommandResultVersion || result.ExitCode == 0 ||
			envelope.Command == "" || envelope.Data.Retryable == nil {
			return typedStackKitFailure{}
		}
	} else if envelope.Status != "failed" {
		return typedStackKitFailure{}
	}
	failure := typedStackKitFailure{ReasonCode: envelope.Data.ReasonCode, Retryable: envelope.Data.Retryable != nil && *envelope.Data.Retryable}
	if failure.ReasonCode == StackKitReasonServiceStopped {
		// This reason preserves the previous deployment and target. Require
		// an explicit pre-change denial from a command that enforces the stop.
		if envelope.Status != "denied" || envelope.Data.Code != "stackkit_command_failed" ||
			failure.Retryable || envelope.Data.RetryAfter != "" || envelope.Data.Output != "" {
			return typedStackKitFailure{}
		}
		switch envelope.Command {
		case "stackkit upgrade", "stackkit apply", "stackkit service restart", "stackkit service pilot-log-clear":
		default:
			return typedStackKitFailure{}
		}
	}
	if failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision {
		failure.Retryable = false
		for _, ref := range envelope.Data.AccessPolicyRefs[:min(8, len(envelope.Data.AccessPolicyRefs))] {
			if stackKitAccessPolicyRefPattern.MatchString(ref) {
				failure.AccessPolicyRefs = append(failure.AccessPolicyRefs, ref)
			}
		}
	}
	if raw := strings.TrimSpace(envelope.Data.RetryAfter); raw != "" && failure.Retryable {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			failure.RetryAfter = parsed.UTC()
		}
	}
	return failure
}

// JobResultRetryAfter returns the authority-named retry time a failed job
// recorded in its outcome envelope or typed StackKits rollout failure, if any.
func JobResultRetryAfter(result map[string]interface{}) (time.Time, bool) {
	if retryAfter, found := retryAfterValue(result["retry_after"]); found {
		return retryAfter, true
	}
	rollout, _ := result["typed_stackkit_rollout"].(map[string]interface{})
	return retryAfterValue(rollout["retry_after"])
}

func retryAfterValue(candidate interface{}) (time.Time, bool) {
	raw := ""
	switch value := candidate.(type) {
	case string:
		raw = value
	case time.Time:
		return value.UTC(), !value.IsZero()
	case *time.Time:
		if value == nil || value.IsZero() {
			return time.Time{}, false
		}
		return value.UTC(), true
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil || parsed.IsZero() {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}
