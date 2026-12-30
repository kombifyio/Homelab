package jobs

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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

// StackKitReasonRestartPlanChanged is a refusal to restart a service because
// the applied plan on the server changed after the restart was approved.
const StackKitReasonRestartPlanChanged = "restart_plan_changed"

// StackKitReasonTargetCLINotInstalled ends an approved upgrade whose node did
// not report the target CLI in time. The upgrade never started.
const StackKitReasonTargetCLINotInstalled = "stackkits_target_cli_not_installed"

// StackKitReasonUpgradeServiceStopped refuses an upgrade of a home with a
// service its owner stopped, before the node's CLI is replaced: StackKits never
// upgrades over an owner stop, and the target CLI cannot start the service on
// the old plan.
const StackKitReasonUpgradeServiceStopped = "stackkits_upgrade_service_stopped"

// UpgradeServiceStoppedError names the services the owner starts first.
type UpgradeServiceStoppedError struct{ Services []string }

func (e *UpgradeServiceStoppedError) Error() string {
	return "the StackKits update did not start because a service is stopped; nothing was changed; start it first: " + strings.Join(e.Services, ", ")
}

// StackKitReasonUpgradeSourceTooOld refuses an upgrade of a home whose release
// the target cannot read. Its CLI was not replaced.
const StackKitReasonUpgradeSourceTooOld = "stackkits_upgrade_source_too_old"

// StackKitReasonUpdatesOnHold ends an upgrade that was queued before
// controlplane.StackKitsUpdatesOnHold took effect. The node was not contacted.
const StackKitReasonUpdatesOnHold = "stackkits_updates_on_hold"

// StackKitReasonStaleOperationsDigest marks Guard's pre-change refusal of an
// upgrade on an older StackKits CLI whose saved Inventory operations digest no
// longer matches the updated Guard executable.
const StackKitReasonStaleOperationsDigest = "stale_operations_digest"

// StackKitReasonUpgradeUnfinished ends an approved upgrade that ran longer than
// one node command may. What was downloaded stays on the node, and the next
// approved upgrade continues the interrupted one.
const StackKitReasonUpgradeUnfinished = "stackkits_upgrade_unfinished"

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
// support, a signed owner stop, or a saved Plan it does not accept, or an
// upgrade Homelab never sent because the node lacks the target CLI. Such a
// failed job leaves the deployment as it was.
func StackKitRefusedBeforeChange(reasonCode string) bool {
	return slices.Contains(refusedBeforeChange, reasonCode)
}

var refusedBeforeChange = []string{
	StackKitReasonUpgradeKitUnsupported, StackKitReasonServiceStopped,
	StackKitReasonRestartPlanChanged, stackKitReasonRuntimeConvergencePending,
	StackKitReasonTargetCLINotInstalled, StackKitReasonUpdatesOnHold,
	StackKitReasonStaleOperationsDigest, StackKitReasonChangeNotUndoable, StackKitReasonServerNotRestored,
	StackKitReasonUpgradeSourceTooOld, StackKitReasonUpgradeServiceStopped,
	StackKitReasonStoredPlanRegenerateRequired, StackKitReasonStoredPlanUpgradeRequired, StackKitReasonStoredPlanInvalid,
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
	if e.Failure.ReasonCode == StackKitReasonRestartPlanChanged {
		return fmt.Sprintf("StackKits refused %s because the applied plan changed after approval (%s)", e.Operation, e.Failure.ReasonCode)
	}
	if e.Failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision && len(e.Failure.AccessPolicyRefs) > 0 {
		return fmt.Sprintf("StackKits %s stopped: %s (%s)", e.Operation, e.Failure.ReasonCode, strings.Join(e.Failure.AccessPolicyRefs, ", "))
	}
	if e.Failure.ReasonCode == StackKitReasonUpgradeKitUnsupported {
		return "StackKits refused the upgrade: the StackKit's upgrade policy does not support an in-place upgrade (" +
			StackKitReasonUpgradeKitUnsupported + ")"
	}
	if e.Failure.ReasonCode == stackKitReasonRuntimeConvergencePending {
		return fmt.Sprintf("StackKits %s did not start because the server is still getting ready; nothing was changed; try again in a few minutes (%s)", e.Operation, e.Failure.ReasonCode)
	}
	if e.Failure.ReasonCode == StackKitReasonUpgradeSourceTooOld {
		return ErrUpgradeSourceTooOld.Error() + " (" + StackKitReasonUpgradeSourceTooOld + ")"
	}
	if e.Failure.ReasonCode == StackKitReasonUpdatesOnHold {
		return ErrStackKitsUpdatesOnHold.Error() + " (" + StackKitReasonUpdatesOnHold + ")"
	}
	if e.Failure.ReasonCode == StackKitReasonStaleOperationsDigest {
		return "the server's StackKits command is too old for this update because the Homelab Guard was updated since the last one; nothing was changed (" +
			StackKitReasonStaleOperationsDigest + ")"
	}
	if e.Failure.ReasonCode == StackKitReasonUpgradeServiceStopped {
		return e.Failure.Message + " (" + StackKitReasonUpgradeServiceStopped + ")"
	}
	if e.Failure.ReasonCode == StackKitReasonChangeNotUndoable {
		return "the last change of the server was not undone, because that no longer applies (" + e.Failure.Message + "); nothing was changed"
	}
	if e.Failure.ReasonCode == StackKitReasonServerNotRestored {
		return serverNotRestoredText(e.Failure.Message)
	}
	if e.Failure.ReasonCode == StackKitReasonUpgradeUnfinished {
		return "the StackKits update is not finished yet; start it again and it continues (" + StackKitReasonUpgradeUnfinished + ")"
	}
	if e.Failure.ReasonCode == StackKitReasonTargetCLINotInstalled {
		return "the StackKits update did not start: the server did not finish downloading the new StackKits command; nothing was changed, and the update can be started again (" +
			StackKitReasonTargetCLINotInstalled + ")"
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
	// Message is the envelope's own redacted message; a Modern link refusal
	// can carry its closed code only there.
	Message string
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
		TimedOut         bool     `json:"timedOut"`
		Error            string   `json:"error"`
		Message          string   `json:"message"`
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

// Guard wraps the exact service logs CLI result in its transport envelope.
// A service can print anything. A log line, an error message or another
// command must never admit a release of the node's stored description.
func (e stackKitFailureEnvelope) failedLogCommand(exit int32) bool {
	return exit != 0 && e.SchemaVersion == stackkitcommand.CommandResultVersion && e.Status == "failed" &&
		e.Command == StackKitLifecycleServiceLogs && e.Data.SchemaVersion == "" && e.Data.Code == "" &&
		e.Data.ReasonCode == "" && e.Data.Retryable == nil && len(e.Data.Output) <= 64<<10
}

// A Guard failure can precede CLI execution. Distinguish an absent or
// unreadable report from a valid failure whose code we don't recognize.
// Only report known categories. Neither stdout nor stderr is safe to copy.
func (e stackKitFailureEnvelope) serviceLogFailure(result *agentpb.StackKitResult) typedStackKitFailure {
	if !e.failedLogCommand(result.ExitCode) {
		return typedStackKitFailure{ReasonCode: "service_logs_invalid_result"}
	}
	if e.Data.TimedOut {
		return typedStackKitFailure{ReasonCode: "service_logs_timeout"}
	}
	if e.Data.Output == "" {
		return typedStackKitFailure{ReasonCode: "service_logs_no_result"}
	}
	var native stackKitFailureEnvelope
	if json.Unmarshal([]byte(e.Data.Output), &native) != nil ||
		native.SchemaVersion != stackkitcommand.CommandResultVersion || native.Command != "stackkit service logs" ||
		(native.Status != "failed" && native.Status != "denied") ||
		native.Data.SchemaVersion != "stackkit.actionable-error/v1" || native.Data.Code != "stackkit_command_failed" ||
		native.Data.Retryable == nil || native.Data.Output != "" || native.Data.Error != "" {
		return typedStackKitFailure{ReasonCode: "service_logs_invalid_result"}
	}
	return native.logReason()
}

func (native stackKitFailureEnvelope) logReason() typedStackKitFailure {
	reason := native.Data.ReasonCode
	if reason == "invalid_stackspec" || reason == stackkitcommand.PrivilegedRouteOwnerDecision {
		if native.Status != "failed" || *native.Data.Retryable || native.Data.RetryAfter != "" {
			return typedStackKitFailure{ReasonCode: "service_logs_invalid_result"}
		}
		return typedStackKitFailure{ReasonCode: reason}
	}
	switch reason {
	case "invalid_log_limit", "invalid_log_cursor", "unknown_service", "unknown_action", "workload_manager_conflict",
		"desired_state_plan_changed", "desired_state_contract_changed", "workspace_missing", "logs_failed", "logs_denied",
		"service_retained_apply_unusable", "service_apply_unfinished", "service_runtime_unavailable", "service_logs_not_supported",
		"invalid_inventory", "migration_required", "migration_blocked", "authority_load", "resolve_failed", "resolved_plan_invalid", "resolved_plan_unavailable",
		"generation_authorization_failed", "apply_authorization_failed", "request_too_large", "unsupported_media_type",
		"resolve_busy", "operational_surface_unavailable", "authorization_time_mismatch", "origin_tls_rejected",
		"invalid_plan", "invalid_contract", "non_canonical", "hash_mismatch", "binding_mismatch", "invalid_path", "path_escape",
		"duplicate_artifact", "artifact_missing", "artifact_changed", "incompatible_component", "execution_readiness_blocked",
		"renderer_not_implemented", "executor_not_implemented", "executor_failed", "verifier_not_implemented", "apply_evidence_set_mismatch",
		"duplicate_apply_evidence", "apply_evidence_freshness", "apply_evidence_untrusted", "io",
		"docker_missing", "docker_bridge_failed", "docker_socket_denied", "docker_daemon_failed", "oom_killed",
		"disk_full", "clock_skew", "host_resource_shortage", "health_timeout", "registry_rate_limited", "registry_unreachable":
		return typedStackKitFailure{ReasonCode: reason}
	}
	return typedStackKitFailure{ReasonCode: "service_logs_command_failed"}
}

// typedStackKitFailureFromResult reads the actionable detail of a command
// that Guard and the transport have already matched to the pending operation.
func typedStackKitFailureFromResult(result *agentpb.StackKitResult) typedStackKitFailure {
	if stackKitRuntimeConvergencePending(result) {
		return typedStackKitFailure{ReasonCode: stackKitReasonRuntimeConvergencePending, Retryable: true}
	}
	if result == nil || result.Success || len(result.CommandResultJson) == 0 {
		return typedStackKitFailure{}
	}
	var envelope stackKitFailureEnvelope
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return typedStackKitFailure{}
	}
	if envelope.Command == StackKitLifecycleServiceLogs {
		return envelope.serviceLogFailure(result)
	}
	if envelope.Command == "stackkit service logs" {
		// Native documents are only evidence inside the Guard response.
		return typedStackKitFailure{}
	}
	if envelope.SchemaVersion == stackkitcommand.CommandResultVersion &&
		envelope.Command == stackkitcommand.ResultCommandName(agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE) &&
		envelope.Status == "failed" &&
		envelope.Data.SchemaVersion == "" &&
		envelope.Data.Output == "" &&
		strings.HasPrefix(envelope.Data.Error, stackkitcommand.StaleOperationsDigestRefusalPrefix) {
		return typedStackKitFailure{ReasonCode: StackKitReasonStaleOperationsDigest, Retryable: false}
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
	failure := typedStackKitFailure{ReasonCode: envelope.Data.ReasonCode, Retryable: envelope.Data.Retryable != nil && *envelope.Data.Retryable,
		Message: boundedFailureMessage(envelope.Data.Message)}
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
	if failure.ReasonCode == StackKitReasonRestartPlanChanged {
		if envelope.Status != "denied" || envelope.Data.Code != "stackkit_command_failed" ||
			failure.Retryable || envelope.Data.RetryAfter != "" || envelope.Data.Output != "" ||
			envelope.Command != "stackkit service restart" {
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

// boundedFailureMessage keeps at most 4 KiB of an envelope message.
func boundedFailureMessage(message string) string {
	const limit = 4 << 10
	if len(message) > limit {
		return message[:limit]
	}
	return message
}
