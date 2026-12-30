package stackkitcommand

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"regexp"
	"slices"
	"strings"
)

// validateAdvancedTrustImportCommand bounds the public bundle transport. The
// pinned StackKits CLI alone decides whether the bundle is canonical.
func validateAdvancedTrustImportCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit advanced trust import requires Owner approval")
	}
	if len(command.AdvancedTrustBundle) == 0 || len(command.AdvancedTrustBundle) > MaxAdvancedTrustBundleBytes {
		return fmt.Errorf("StackKit advanced trust import requires a trust bundle within %d bytes", MaxAdvancedTrustBundleBytes)
	}
	return nil
}

// AdvancedTrustImportEvidence is the host's record of an imported bundle.
type AdvancedTrustImportEvidence struct {
	OwnerRef     string
	BundleSHA256 string
}

// ParseAdvancedTrustImportEvidence accepts a successful import only when the
// host pinned the exact bundle bytes this command carried.
func ParseAdvancedTrustImportEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (AdvancedTrustImportEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT {
		return AdvancedTrustImportEvidence{}, fmt.Errorf("successful StackKit advanced trust import evidence is required")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			SchemaVersion string `json:"schemaVersion"`
			BundleSHA256  string `json:"bundleSHA256"`
			OwnerRef      string `json:"ownerRef"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return AdvancedTrustImportEvidence{}, fmt.Errorf("decode StackKit advanced trust import evidence: %w", err)
	}
	digest := sha256.Sum256(command.AdvancedTrustBundle)
	evidence := AdvancedTrustImportEvidence{
		OwnerRef:     strings.TrimSpace(envelope.Data.OwnerRef),
		BundleSHA256: strings.TrimSpace(envelope.Data.BundleSHA256),
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != commandResultStatusSuccess ||
		envelope.Data.SchemaVersion != "stackkit.local-advanced-trust/v1" || evidence.OwnerRef == "" ||
		evidence.BundleSHA256 != "sha256:"+hex.EncodeToString(digest[:]) {
		return AdvancedTrustImportEvidence{}, fmt.Errorf("StackKit advanced trust import evidence does not pin the dispatched bundle")
	}
	return evidence, nil
}

func validateHouseholdProjectionCommand(command *agentpb.StackKitCommand) error {
	if !sha256Pattern.MatchString(command.HouseholdProjectionKey) || command.HouseholdProjectionRevision == 0 {
		return fmt.Errorf("StackKit household projection requires the owner/person digest and a positive generation")
	}
	switch command.HouseholdProjectionAction {
	case "add":
		return validateHouseholdInviteCommand(command)
	case "remove":
		return validateHouseholdRemoveCommand(command)
	default:
		return fmt.Errorf("StackKit household projection action must be add or remove")
	}
}

func validateHouseholdInviteCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit household invite requires Owner approval")
	}
	command.HouseholdUsername = strings.TrimSpace(command.HouseholdUsername)
	command.HouseholdEmail = strings.TrimSpace(command.HouseholdEmail)
	command.HouseholdDisplayName = strings.TrimSpace(command.HouseholdDisplayName)
	if !householdUserPattern.MatchString(command.HouseholdUsername) {
		return fmt.Errorf("StackKit household username is invalid")
	}
	if len(command.HouseholdEmail) > 254 || !strings.Contains(command.HouseholdEmail, "@") || strings.ContainsAny(command.HouseholdEmail, "\r\n") {
		return fmt.Errorf("StackKit household email is invalid")
	}
	if len(command.HouseholdDisplayName) > 128 || strings.ContainsAny(command.HouseholdDisplayName, "\r\n") {
		return fmt.Errorf("StackKit household display name is invalid")
	}
	return validateHouseholdApps(command)
}

// HouseholdGrantableApps are the node app ids an owner may grant a household
// member (StackKits per-app household access groups). Vault, admin tiers and
// the kombify account link are never grantable.
var HouseholdGrantableApps = []string{
	"ai", "automation", "dev", "documents", "files", "game", "mail",
	"marketplace", "media", "network", "photos", "remote", "smart-home",
}

func validateHouseholdApps(command *agentpb.StackKitCommand) error {
	if !command.HouseholdAppsSet && len(command.HouseholdApps) != 0 {
		return fmt.Errorf("StackKit household apps need household_apps_set")
	}
	seen := map[string]bool{}
	for _, app := range command.HouseholdApps {
		if !slices.Contains(HouseholdGrantableApps, app) || seen[app] {
			return fmt.Errorf("StackKit household app %q is not grantable or repeated", app)
		}
		seen[app] = true
	}
	return nil
}

// validateHouseholdUpdateAppsCommand admits one Owner approved username and the
// app list (empty = none; unset = all apps).
func validateHouseholdUpdateAppsCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit household app update requires Owner approval")
	}
	command.HouseholdUsername = strings.TrimSpace(command.HouseholdUsername)
	if !householdUserPattern.MatchString(command.HouseholdUsername) {
		return fmt.Errorf("StackKit household username is invalid")
	}
	if strings.TrimSpace(command.HouseholdEmail) != "" || strings.TrimSpace(command.HouseholdDisplayName) != "" {
		return fmt.Errorf("StackKit household app update carries only the username and apps")
	}
	return validateHouseholdApps(command)
}

// validateHouseholdRemoveCommand admits only the closed removal: one Owner
// approved username. StackKits refuses owner and admin identities itself.
func validateHouseholdRemoveCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit household removal requires Owner approval")
	}
	command.HouseholdUsername = strings.TrimSpace(command.HouseholdUsername)
	if !householdUserPattern.MatchString(command.HouseholdUsername) {
		return fmt.Errorf("StackKit household username is invalid")
	}
	if strings.TrimSpace(command.HouseholdEmail) != "" || strings.TrimSpace(command.HouseholdDisplayName) != "" {
		return fmt.Errorf("StackKit household removal carries only the username")
	}
	if command.HouseholdAppsSet || len(command.HouseholdApps) != 0 {
		return fmt.Errorf("StackKit household removal carries no apps")
	}
	return nil
}

func validateBackupReadOrRunCommand(command *agentpb.StackKitCommand) error {
	instanceID := strings.TrimSpace(command.StackkitInstanceId)
	planHash := strings.TrimSpace(command.ExpectedPlanHash)
	if instanceID == "" && planHash != "" {
		return fmt.Errorf("StackKit backup expected_plan_hash requires stackkit_instance_id")
	}
	if planHash != "" && !specHashPattern.MatchString(planHash) {
		return fmt.Errorf("StackKit backup expected_plan_hash is invalid")
	}
	return nil
}

func validateBackupRestoreCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit backup restore requires Owner approval")
	}
	if strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit backup restore requires stackkit_instance_id")
	}
	if planHash := strings.TrimSpace(command.ExpectedPlanHash); planHash != "" && !specHashPattern.MatchString(planHash) {
		return fmt.Errorf("StackKit backup restore expected_plan_hash is invalid")
	}
	if !specHashPattern.MatchString(strings.TrimSpace(command.SnapshotAnchorId)) {
		return fmt.Errorf("StackKit backup restore requires a snapshot_anchor_id")
	}
	return nil
}

func IsRestoreActivationOperation(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE || operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER
}

var restoreActivationIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,127}$`)

func ValidRestoreActivationID(id string) bool { return restoreActivationIDPattern.MatchString(id) }

func validateRestoreActivationCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved || command.StackkitInstanceId == "" ||
		!specHashPattern.MatchString(command.ExpectedPlanHash) || !specHashPattern.MatchString(command.RestoreResultId) ||
		!restoreActivationIDPattern.MatchString(command.ActivationOperationId) ||
		command.DryRun || command.Offline || command.SnapshotAnchorId != "" {
		return fmt.Errorf("restore activation requires approved workspace, exact result/plan/original operation")
	}
	switch command.Stackkit {
	case "basement-kit":
		if !ReleaseAtLeast(command.Release.Version, MinRestoreActivationRelease) {
			return fmt.Errorf("basement-kit restore activation requires supporting release %s or newer", MinRestoreActivationRelease)
		}
	case "cloud-kit":
		if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE ||
			command.LocalSiteRef != "cloud" || command.LocalNodeRef != "cloud-main" ||
			!ReleaseAtLeast(command.Release.Version, MinCloudRestoreActivationRelease) {
			return fmt.Errorf("cloud-kit restore activation is restricted to BACKUP_RESTORE_ACTIVATE on cloud/cloud-main at %s or newer", MinCloudRestoreActivationRelease)
		}
	default:
		return fmt.Errorf("restore activation requires basement-kit or scoped cloud-kit (got %q)", command.Stackkit)
	}
	return validateLocalExecutionPlacement(command, "restore activation")
}
