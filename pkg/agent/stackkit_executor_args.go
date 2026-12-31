package agent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func stackKitOperationArgs(command *agentpb.StackKitCommand) ([]string, error) {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
		return stackKitInitArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADDRESS_BIND:
		return stackKitAddressBindArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE:
		return []string{"validate"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE:
		return stackKitGenerateArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION:
		return []string{"kit", "prepare-source-generation", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN:
		args := []string{"plan", "--json"}
		if command.SourceGenerationInspection {
			args = append(args, "--source-generation")
		}
		return args, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY:
		return stackKitApplyArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		return stackKitVerifyArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return stackKitUpgradeArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT:
		return []string{"drift", "detect", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_RECONCILE:
		// A Homelab-managed deployment reconciles only in Advanced Mode.
		return nil, fmt.Errorf("StackKit DRIFT_RECONCILE is not dispatched for a managed deployment; use ADVANCED_DRIFT_RECONCILE")
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		return stackKitServiceMutationArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS:
		return stackKitServiceLogsArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED:
		return stackKitServicePilotLogSeedArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR:
		return stackKitServicePilotLogClearArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE:
		return stackKitRemoveArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		args, err := stackKitBackupRunArgs(command)
		if err != nil {
			return nil, err
		}
		hashArgs, err := stackKitRILPrimitiveHashArgs(command)
		if err != nil {
			return nil, err
		}
		return append(args, hashArgs...), nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		hashArgs, err := stackKitRILPrimitiveHashArgs(command)
		if err != nil {
			return nil, err
		}
		return append([]string{"backup", "status", "--json"}, hashArgs...), nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:
		return []string{"backup", "configure", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:
		return stackkitcommand.DriveArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW:
		return stackkitcommand.HomeAddressArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:
		return stackkitcommand.HomeReachArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		return stackKitBackupRestoreArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:
		return stackkitcommand.BackupRestoreAbandonArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		return stackKitRestoreActivationArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT:
		return stackKitBackupTargetRecipientArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_REBIND:
		return stackKitBackupTargetImportArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE:
		// The command always answers as stackkit.command-result/v1 and has no
		// --json flag; with one it ends with "unknown flag" before it reads the copy.
		return []string{"backup", "target", "restore", "--owner-approve"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		return stackkitcommand.WalletItemDeliveryArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_CHECK,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_DRAIN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_UNDRAIN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_SEND,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_RECEIVE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_STATUS, agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_ABORT:
		return stackkitcommand.WorkloadRelocationArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND:
		if !command.OwnerApproved {
			return nil, fmt.Errorf("StackKit network rebind requires Owner approval")
		}
		return []string{"network", "rebind", "--yes", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS:
		return []string{"network", "status", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS:
		return []string{"user", "owner", "status", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE:
		return []string{"user", "owner", "activate", "--owner-approve", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE:
		return stackKitOwnerRecoveryArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST:
		return []string{"user", "list", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT:
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			return nil, err
		}
		args := []string{"user", "project", command.HouseholdUsername,
			"--projection-key", command.HouseholdProjectionKey, "--revision", strconv.FormatUint(command.HouseholdProjectionRevision, 10),
			"--action", command.HouseholdProjectionAction, "--owner-approve", "--json"}
		if command.HouseholdProjectionAction == "add" {
			if command.HouseholdApproveExpiredReissue {
				args = append(args, "--approve-expired-reissue")
			}
			if command.HouseholdPasskeyReset != "" {
				args = append(args, "--reset-passkey", command.HouseholdPasskeyReset)
			}
			args = append(args, "--email", command.HouseholdEmail, "--display-name", command.HouseholdDisplayName)
			switch {
			case !command.HouseholdAppsSet:
				args = append(args, "--all")
			case len(command.HouseholdApps) == 0:
				args = append(args, "--none")
			default:
				for _, app := range command.HouseholdApps {
					args = append(args, "--app", app)
				}
			}
		}
		return args, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:
		return stackKitAdvancedTrustImportArgs(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE:
		// Without --app the pinned CLI opens every app: an invitation always
		// names its apps (platform-jsnuml.1).
		if !command.OwnerApproved {
			return nil, fmt.Errorf("StackKit household invite requires Owner approval")
		}
		if !command.HouseholdAppsSet || len(command.HouseholdApps) == 0 {
			return nil, fmt.Errorf("StackKit household invite needs at least one named app")
		}
		args := []string{"user", "add", command.HouseholdUsername, "--email", command.HouseholdEmail}
		if command.HouseholdDisplayName != "" {
			args = append(args, "--display-name", command.HouseholdDisplayName)
		}
		for _, app := range command.HouseholdApps {
			args = append(args, "--app", app)
		}
		if command.HouseholdApproveExpiredReissue {
			args = append(args, "--approve-expired-reissue")
		}
		return append(args, "--owner-approve", "--json"), nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS:
		if !command.OwnerApproved || strings.TrimSpace(command.HouseholdUsername) == "" {
			return nil, fmt.Errorf("StackKit household app update requires Owner approval and a username")
		}
		args := []string{"user", "apps", command.HouseholdUsername}
		switch {
		case !command.HouseholdAppsSet:
			args = append(args, "--all")
		case len(command.HouseholdApps) == 0:
			args = append(args, "--none")
		default:
			for _, app := range command.HouseholdApps {
				args = append(args, "--app", app)
			}
		}
		return append(args, "--owner-approve", "--json"), nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE:
		if !command.OwnerApproved || strings.TrimSpace(command.HouseholdUsername) == "" {
			return nil, fmt.Errorf("StackKit household removal requires Owner approval and a username")
		}
		return []string{"user", "remove", command.HouseholdUsername, "--owner-approve", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL:
		request := command.AgentLinkRequest
		if !command.OwnerApproved || len(request) == 0 || len(request) > stackkitcommand.MaxAgentLinkRequestBytes {
			return nil, fmt.Errorf("StackKit agent link install requires Owner approval and a bounded request")
		}
		args := []string{
			"identity", "agent-link", "install",
			"--file", stackKitAgentLinkRequestPath,
			"--expect-sha256", stackkitcommand.AgentLinkRequestDigest(request),
		}
		if attempt := stackkitcommand.AgentLinkRequestAttempt(request); attempt != 0 {
			args = append(args, "--attempt", strconv.FormatInt(attempt, 10), "--wait", "0s")
		} else {
			args = append(args, "--wait", stackkitcommand.AgentLinkOwnerWait)
		}
		return append(args, "--owner-approve", "--json"), nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_REMOVE:
		if !command.OwnerApproved {
			return nil, fmt.Errorf("StackKit agent link removal requires Owner approval")
		}
		args := []string{"identity", "agent-link", "remove"}
		if attempt := stackkitcommand.AgentLinkRequestAttempt(command.AgentLinkRequest); attempt != 0 {
			args = append(args, "--attempt", strconv.FormatInt(attempt, 10))
		}
		return append(args, "--owner-approve", "--json"), nil
	default:
		return nil, fmt.Errorf("unsupported StackKit operation %s", command.Operation.String())
	}
}

// stackKitAdvancedTrustImportArgs pins the exact bundle bytes Core sent; the
// argv carries no issuer or capability semantics of its own.
func stackKitAdvancedTrustImportArgs(command *agentpb.StackKitCommand) ([]string, error) {
	bundle := command.AdvancedTrustBundle
	if !command.OwnerApproved || len(bundle) == 0 || len(bundle) > stackkitcommand.MaxAdvancedTrustBundleBytes {
		return nil, fmt.Errorf("StackKit advanced trust import requires Owner approval and a bounded trust bundle")
	}
	digest := sha256.Sum256(bundle)
	return []string{
		"advanced", "trust", "import",
		"--bundle", stackKitAdvancedTrustBundlePath,
		"--expect-sha256", "sha256:" + hex.EncodeToString(digest[:]),
		"--owner-approve", "--json",
	}, nil
}

// publishStackKitStateFile publishes exact bytes at a path directly below the
// workspace's .stackkit, through a private temporary file and an atomic rename.
// Every step stays below the opened workspace, so an account that can change
// the folder cannot turn this write elsewhere by swapping in a link.
func publishStackKitStateFile(workDir, relative string, content []byte) error {
	if err := requireStackKitStateDir(workDir); err != nil {
		return err
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll(".stackkit", 0o750); err != nil {
		return fmt.Errorf("create the state directory: %w", err)
	}
	target := filepath.FromSlash(relative)
	temporary := filepath.Join(filepath.Dir(target), "."+rand.Text()+".tmp")
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(temporary, target)
	}
	if err != nil {
		_ = root.Remove(temporary)
	}
	return err
}
