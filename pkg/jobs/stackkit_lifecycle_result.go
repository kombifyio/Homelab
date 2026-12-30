package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/stackkits/pkg/workloadremoval"
)

// normalizeStackKitLifecycleResult is the job result of one lifecycle command:
// the fields every operation reports, the receipts of its request, and what
// its own operation adds (addOperationResult).
func normalizeStackKitLifecycleResult(req StackKitLifecycleRequest, result *agentpb.StackKitResult) (map[string]interface{}, error) {
	if result == nil {
		return nil, fmt.Errorf("typed StackKits result is missing")
	}
	if req.Operation == StackKitLifecyclePaperworkMove {
		return normalizePaperworkMoveResult(req, result)
	}
	var commandResult map[string]interface{}
	if err := json.Unmarshal(result.CommandResultJson, &commandResult); err != nil {
		return nil, fmt.Errorf("decode StackKits command result: %w", err)
	}
	events, err := stackKitRolloutEvents(result)
	if err != nil {
		return nil, err
	}
	normalized := map[string]interface{}{
		schemaVersionField:      lifecycleResultSchema,
		kitDeploymentIDField:    req.StackID,
		stackKitInstanceIDField: req.StackKitInstanceID,
		operationField:          req.Operation,
		// The job history of a stack holds the result without the request, and
		// neither of these two proves what the home runs (ProvesHomeRuns).
		"dry_run":         req.DryRun,
		"offline":         req.Offline,
		agentIDField:      req.AgentID,
		successField:      result.Success,
		"exit_code":       result.ExitCode,
		resultStatusField: stackKitLifecycleCommandDataStatus(commandResult),
		"command_result":  commandResult,
		"events":          events,
		"stderr":          result.Stderr,
		releaseField: map[string]interface{}{
			versionField:            result.Release.GetVersion(),
			"platform_os":           result.Release.GetPlatformOs(),
			"platform_arch":         result.Release.GetPlatformArch(),
			archiveSHA256Field:      result.Release.GetArchiveSha256(),
			releaseIndexSHA256Field: result.Release.GetReleaseIndexSha256(),
		},
	}
	if setup := applicationSetupReport(commandResult, time.Now()); setup != nil {
		normalized[ApplicationSetupResultField] = setup
	}
	addLifecycleReceipts(normalized, req)
	if err := addOperationResult(normalized, req, commandResult, result); err != nil {
		return nil, err
	}
	return normalized, nil
}

func stackKitRolloutEvents(result *agentpb.StackKitResult) ([]interface{}, error) {
	events := make([]interface{}, 0, len(result.EventsJsonl))
	for _, raw := range result.EventsJsonl {
		var event map[string]interface{}
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, fmt.Errorf("decode StackKits rollout event: %w", err)
		}
		events = append(events, event)
	}
	return events, nil
}

// addLifecycleReceipts retains the admitted intent the job was reserved with.
func addLifecycleReceipts(normalized map[string]interface{}, req StackKitLifecycleRequest) {
	if receipt := StackKitServiceActionReceipt(req); receipt != nil {
		normalized["service_action_receipt"] = receipt
	}
	if receipt := RILStackKitOperationReceipt(req); receipt != nil {
		normalized[RILOperationReceiptKey] = receipt
	}
	if receipt := RestoreActivationRequestReceipt(req); receipt != nil {
		normalized[controlplane.RestoreActivationRequestResultKey] = receipt
	}
}

// addOperationResult adds what only this operation's command reports.
func addOperationResult(normalized map[string]interface{}, req StackKitLifecycleRequest, commandResult map[string]interface{}, result *agentpb.StackKitResult) error {
	switch req.Operation {
	case StackKitLifecycleApply, StackKitLifecycleVerify:
		if result.Success {
			normalized[appliedCommandResultField] = result.CommandId
		}
	case StackKitLifecycleUpgrade:
		if req.DryRun {
			return nil
		}
		if outcome := upgradeOutcome(commandResult, result.Success); outcome != nil {
			normalized[UpgradeOutcomeResultField] = outcome
		}
	case StackKitLifecycleApplicationUpdate:
		if outcome := applicationUpdateOutcome(req.ApplicationReleaseStep, commandResult, result.Success); outcome != nil {
			normalized[ApplicationUpdateResultField] = outcome
		}
	case StackKitLifecycleDriftDetect:
		return addDriftReport(normalized, result)
	case StackKitLifecycleServiceLogs:
		if !result.Success {
			// A refused collection has no page. Retain the service and server
			// receipt, never the nested failure document or runtime output.
			delete(normalized, "command_result")
			delete(normalized, "stderr")
			// The queue records the closed reason and its own retry decision.
			delete(normalized, "events")
			delete(normalized, resultStatusField)
			return nil
		}
		return addCommandOutputDocument(normalized, "service_logs", commandResult, "decode StackKits service log page")
	case StackKitLifecycleServicePilotLogSeed, StackKitLifecycleServicePilotLogClear:
		return addCommandOutputDocument(normalized, "pilot_log", commandResult, "decode StackKits pilot log result")
	case StackKitLifecycleRemove:
		if result.Success {
			return addRemovalEvidence(normalized, req, commandResult)
		}
	}
	return nil
}

func addDriftReport(normalized map[string]interface{}, result *agentpb.StackKitResult) error {
	if !result.Success {
		return nil
	}
	report, err := stackkitcommand.ParseDriftReport(&agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT}, result)
	if err != nil {
		return fmt.Errorf("admit StackKits drift report: %w", err)
	}
	normalized["drift_report"] = driftReportMap(report)
	return nil
}

// commandDataOutput is the trimmed text a command printed.
func commandDataOutput(commandResult map[string]interface{}) string {
	data, _ := commandResult["data"].(map[string]interface{})
	return strings.TrimSpace(stringFromInterface(data["output"]))
}

// addCommandOutputDocument adds the JSON document a command printed under
// field. A command that printed nothing adds nothing.
func addCommandOutputDocument(normalized map[string]interface{}, field string, commandResult map[string]interface{}, purpose string) error {
	output := commandDataOutput(commandResult)
	if output == "" {
		return nil
	}
	var document map[string]interface{}
	if err := json.Unmarshal([]byte(output), &document); err != nil {
		return fmt.Errorf("%s: %w", purpose, err)
	}
	normalized[field] = document
	return nil
}

func addRemovalEvidence(normalized map[string]interface{}, req StackKitLifecycleRequest, commandResult map[string]interface{}) error {
	raw := []byte(commandDataOutput(commandResult))
	evidence, err := workloadremoval.ParseEvidence(raw)
	if err != nil {
		return fmt.Errorf("validate StackKits workload-removal evidence: %w", err)
	}
	if evidence.Authority.WorkloadRef != req.WorkloadRef {
		return fmt.Errorf("StackKits workload-removal evidence does not match dispatched workload authority")
	}
	var persisted map[string]interface{}
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return fmt.Errorf("persist StackKits workload-removal evidence: %w", err)
	}
	normalized["removal_evidence"] = persisted
	return nil
}

func stackKitLifecycleCommandDataStatus(commandResult map[string]interface{}) string {
	data, ok := commandResult["data"].(map[string]interface{})
	if !ok {
		return ""
	}
	status, _ := data[resultStatusField].(string)
	return strings.ToLower(strings.TrimSpace(status))
}

// retainedStackKitBackupEvidence admits the status of a home that is backed up
// from its last signed Apply while its StackSpec waits for an owner decision.
func retainedStackKitBackupEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (map[string]interface{}, error) {
	status, err := stackkitcommand.ParseBackupStatusEvidence(command, result)
	if err != nil {
		return nil, fmt.Errorf("admit StackKits backup status evidence: %w", err)
	}
	return map[string]interface{}{
		"repository_ready": status.RepositoryReady, "snapshot": status.Snapshot, "staged_restore": status.StagedRestore,
		"warning_reason_code": status.WarningReason, "applied_plan_hash": status.AppliedPlanHash,
	}, nil
}

// stackKitBackupEvidence admits the snapshot or staged-restore identity of a
// successful backup operation, so the caller can name the snapshot a later
// staged restore reads. Other operations carry no backup evidence.
func stackKitBackupEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (map[string]interface{}, error) {
	if command == nil || result == nil || !result.Success {
		return nil, nil
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		evidence, err := stackkitcommand.ParseBackupRunEvidence(command, result)
		if err != nil {
			return nil, fmt.Errorf("admit StackKits backup run evidence: %w", err)
		}
		data := map[string]interface{}{
			"snapshot_anchor_id": evidence.SnapshotAnchorID, operationIDField: evidence.OperationID,
			ownerRefField: evidence.OwnerRef, resultPlanHashField: evidence.PlanHash,
		}
		if evidence.WarningReason != "" {
			data["warning_reason_code"] = evidence.WarningReason
		}
		return data, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		evidence, err := stackkitcommand.ParseBackupRestoreEvidence(command, result)
		if err != nil {
			return nil, fmt.Errorf("admit StackKits staged restore evidence: %w", err)
		}
		return map[string]interface{}{
			resultModeField: "staged", restoreResultIDField: evidence.RestoreResultID,
			"snapshot_anchor_id": evidence.SnapshotAnchorID, operationIDField: evidence.OperationID,
			ownerRefField: evidence.OwnerRef, resultPlanHashField: evidence.PlanHash,
			verifiedAtField: evidence.VerifiedAt.UTC().Format(time.RFC3339Nano),
		}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:
		if err := stackkitcommand.ParseBackupConfigurationEvidence(command, result); err != nil {
			return nil, fmt.Errorf("admit StackKits backup configuration evidence: %w", err)
		}
		return map[string]interface{}{resultStatusField: "configured"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		evidence, err := stackkitcommand.ParseRestoreActivationEvidence(command, result)
		if err != nil {
			return nil, err
		}
		data := map[string]interface{}{
			resultModeField: evidence.Status, restoreResultIDField: evidence.RestoreResultID,
			"activation_operation_id": evidence.OperationID, "safety_snapshot_id": evidence.SafetySnapshotID,
			ownerRefField: evidence.OwnerRef, resultPlanHashField: evidence.PlanHash,
			"managed_volume_set_hash": evidence.ManagedVolumeSetHash,
			verifiedAtField:           evidence.VerifiedAt.UTC().Format(time.RFC3339Nano),
		}
		if original := command.OriginalRecoveryRelease; original != nil {
			data["original_recovery_release"] = map[string]interface{}{
				versionField: original.Version, "platform_os": original.PlatformOs, "platform_arch": original.PlatformArch,
				archiveSHA256Field: original.ArchiveSha256, releaseIndexSHA256Field: original.ReleaseIndexSha256,
			}
		}
		return data, nil
	default:
		return nil, nil
	}
}

// admitAdvancedTrustImport accepts a host's trust-import evidence only when it
// pins the exact bundle dispatched, then records the local Owner the host
// bound it to. Capabilities for the deployment are scoped to that Owner.
func admitAdvancedTrustImport(
	ctx context.Context,
	issuer AdvancedIssuer,
	req StackKitLifecycleRequest,
	stackKitStackID string,
	command *agentpb.StackKitCommand,
	result *agentpb.StackKitResult,
) (map[string]interface{}, error) {
	evidence, err := stackkitcommand.ParseAdvancedTrustImportEvidence(command, result)
	if err != nil {
		return nil, err
	}
	if issuer == nil {
		return nil, advancedissuer.ErrUnavailable
	}
	if err := issuer.RecordTrustBinding(ctx, advancedissuer.TrustBinding{
		TenantID: req.TenantID, DeploymentID: req.StackID, StackID: stackKitStackID,
		OwnerRef: evidence.OwnerRef, BundleSHA256: evidence.BundleSHA256,
	}); err != nil {
		return nil, fmt.Errorf("record advanced trust binding: %w", err)
	}
	return map[string]interface{}{
		resultStatusField: "imported", ownerRefField: evidence.OwnerRef,
		"bundle_sha256": evidence.BundleSHA256, "stackkit_stack_id": stackKitStackID,
	}, nil
}
