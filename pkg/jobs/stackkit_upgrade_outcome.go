package jobs

import (
	"encoding/json"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// UpgradeOutcomeResultField is the job result field that states, in one
// object, what an owner-approved StackKits upgrade (the service `update`
// action) did on the node: applied and verified, or automatically returned to
// the release it ran before because the target failed its live verification.
const UpgradeOutcomeResultField = "update_outcome"

const upgradeTransactionAPIVersion = "stackkit.upgrade-transaction/v1"

// upgradeOutcome projects the node's `stackkit.upgrade-transaction/v1` result
// (the CLI's upgrade transaction, carried in the command result) into the
// compact outcome the job reports. It returns nil when the command result
// holds no upgrade transaction; it never infers an outcome from stderr. A
// committed transaction counts as updated only when the command itself
// succeeded: the CLI can commit the release and still fail afterwards (for
// example while it records application evidence), and Homelab then records
// the target as failed.
func upgradeOutcome(commandResult map[string]interface{}, commandSucceeded bool) map[string]interface{} {
	transaction := findUpgradeTransaction(commandResult, 0)
	if transaction == nil {
		return nil
	}
	target, _ := transaction["target"].(map[string]interface{})
	rollback, _ := transaction["rollback"].(map[string]interface{})
	status := strings.TrimSpace(stringFromInterface(transaction["status"]))
	outcome := map[string]interface{}{
		"status":            status,
		"operation_id":      stringFromInterface(transaction["operationId"]),
		"target_release":    stringFromInterface(target["releaseVersion"]),
		"target_verified":   target["verified"] == true,
		"restore_point":     stringFromInterface(rollback["recoverySnapshotId"]),
		"rollback_status":   stringFromInterface(rollback["status"]),
		"rollback_verified": rollback["verified"] == true,
		"home":              upgradeHomeState(transaction, commandSucceeded),
	}
	if prior := stringFromInterface(rollback["priorReleaseVersion"]); prior != "" {
		outcome["previous_release"] = prior
	}
	if phase := stringFromInterface(transaction["failedPhase"]); phase != "" {
		outcome["failed_phase"] = phase
	}
	switch {
	case status == "succeeded" && commandSucceeded:
		outcome["result"] = "updated"
	case status == "succeeded":
		outcome["result"] = "failed"
		outcome["failed_phase"] = "after-commit"
	case status == "rolled-back", status == "recovered" && rollback["verified"] == true:
		outcome["result"] = "returned_to_previous_release"
	default:
		if strings.HasPrefix(stringFromInterface(rollback["status"]), "rollback-failed") {
			outcome["result"] = "rollback_failed"
		} else {
			outcome["result"] = "failed"
		}
	}
	return outcome
}

// upgradeHomeState is what the node's own document proves about the home after
// a StackKits update; empty when it proves nothing. "returned" needs the
// verified replay of the previous release, "returned_with_data" also the
// read-back of its data (rollback.dataRestored, which older releases never
// report). A release that stopped after its Apply without either is
// "unfinished": part of the new release may run.
func upgradeHomeState(transaction map[string]interface{}, commandSucceeded bool) string {
	target, _ := transaction["target"].(map[string]interface{})
	rollback, _ := transaction["rollback"].(map[string]interface{})
	status := strings.TrimSpace(stringFromInterface(transaction["status"]))
	rollbackStatus := strings.TrimSpace(stringFromInterface(rollback["status"]))
	switch {
	case status == "succeeded" && commandSucceeded:
		return controlplane.StackKitsHomeUpdated
	case (status == "rolled-back" || status == "recovered") && rollback["verified"] == true:
		if rollback["dataRestored"] == true {
			return controlplane.StackKitsHomeReturnedWithData
		}
		return controlplane.StackKitsHomeReturned
	case rollbackStatus == "released-before-target",
		status == "failed" && target["generateInvoked"] != true &&
			(rollbackStatus == "not-started" || rollbackStatus == "not-required,dataStaged"):
		return controlplane.StackKitsHomeUnchanged
	case status == "failed" || status == "succeeded":
		return controlplane.StackKitsHomeUnfinished
	}
	return ""
}

// upgradeRefusalHomeState is the state after an update that ended without a
// transaction document: a refusal before the node changed anything, one that
// ran out of time, or nothing known.
func upgradeRefusalHomeState(reason string) string {
	switch reason {
	case StackKitReasonServiceStopped, StackKitReasonTargetCLINotInstalled, StackKitReasonUpdatesOnHold,
		StackKitReasonStaleOperationsDigest,
		StackKitReasonUpgradeServiceStopped, StackKitReasonUpgradeSourceTooOld, StackKitReasonUpgradeKitUnsupported:
		return controlplane.StackKitsHomeUnchanged
	case StackKitReasonUpgradeUnfinished:
		return controlplane.StackKitsHomeUnfinished
	}
	return ""
}

// UpgradeHomeState reads what a finished StackKits update proved about the
// home from its job: the node's own document, else the typed refusal.
func UpgradeHomeState(job JobSnapshot) string {
	if outcome, ok := job.Result[UpgradeOutcomeResultField].(map[string]interface{}); ok {
		return stringFromInterface(outcome["home"])
	}
	for _, reason := range []string{
		StackKitReasonServiceStopped, StackKitReasonTargetCLINotInstalled, StackKitReasonUpdatesOnHold,
		StackKitReasonStaleOperationsDigest,
		StackKitReasonUpgradeServiceStopped, StackKitReasonUpgradeSourceTooOld, StackKitReasonUpgradeKitUnsupported,
		StackKitReasonUpgradeUnfinished,
	} {
		if strings.Contains(job.Error, "("+reason+")") {
			return upgradeRefusalHomeState(reason)
		}
	}
	return ""
}

// findUpgradeTransaction finds the upgrade transaction object in the bounded
// command result: the CLI's typed JSON (its result in `data`), or the Guard
// envelope that carries the CLI's JSON stdout as the `data.output` string.
func findUpgradeTransaction(value interface{}, depth int) map[string]interface{} {
	if depth > 4 {
		return nil
	}
	switch typed := value.(type) {
	case map[string]interface{}:
		if stringFromInterface(typed["apiVersion"]) == upgradeTransactionAPIVersion {
			return typed
		}
		for _, key := range []string{"data", "result", "transaction"} {
			if found := findUpgradeTransaction(typed[key], depth+1); found != nil {
				return found
			}
		}
		if output := strings.TrimSpace(stringFromInterface(typed["output"])); strings.HasPrefix(output, "{") && len(output) <= 1<<20 {
			var parsed map[string]interface{}
			if json.Unmarshal([]byte(output), &parsed) == nil {
				return findUpgradeTransaction(parsed, depth+1)
			}
		}
	}
	return nil
}
