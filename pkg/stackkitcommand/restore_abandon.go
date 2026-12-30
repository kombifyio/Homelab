package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// BackupRestoreAbandonCapability marks an agent that maps
// BACKUP_RESTORE_ABANDON onto the pinned StackKits CLI.
const BackupRestoreAbandonCapability = "stackkit.backup-restore-abandon.v1"

const restoreAbandonmentVersion = "stackkit.local-backup-restore-abandonment/v1"

// drillRestoreSuffix is what `stackkit advanced restore-drill run` adds to its
// operation id, the command id of the dispatch, to name its own restore
// operation. Homelab names the command that copies a backup for a server restore
// the same way. A staged restore a person starts has the command id itself, or a
// name of the person's own. A drill that runs again under the same id, or a copy
// that is sent again to a busy server, gets "-restore-2" and so on.
const drillRestoreSuffix = "-restore"

// MaxDrillRestoreAttempts bounds how many operations of one drill are looked at.
const MaxDrillRestoreAttempts = 20

var drillRestoreOperationPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,99}-restore(-[1-9][0-9]{0,2})?$`)

// DrillRestoreOperationID is the restore operation of the drill Homelab
// dispatched with this command id.
func DrillRestoreOperationID(drillCommandID string) string {
	return drillCommandID + drillRestoreSuffix
}

// DrillRestoreAttempt is the name StackKits gives the restore operation when the
// same drill runs for the attempt-th time.
func DrillRestoreAttempt(operationID string, attempt int) string {
	if attempt < 2 {
		return operationID
	}
	return operationID + "-" + strconv.Itoa(attempt)
}

// NamesDrillRestoreAttempt reports an operation name that says which run it is.
func NamesDrillRestoreAttempt(operationID string) bool {
	match := drillRestoreOperationPattern.FindStringSubmatch(operationID)
	return match != nil && match[1] != ""
}

// RestoreAbandonRefusal says why the server closed nothing. absent: it has no
// such operation. finished: the restore of that operation is complete. Neither
// blocks a backup. Every other refusal can still leave an open operation behind.
func RestoreAbandonRefusal(result *agentpb.StackKitResult) (absent, finished bool) {
	if result == nil || result.Success {
		return false, false
	}
	said := result.Stderr + "\n" + string(result.CommandResultJson)
	return strings.Contains(said, "restore operation does not exist"), strings.Contains(said, "completed restore operation cannot be abandoned")
}

// IsBackupRestoreAbandon reports the operation that closes an unfinished restore.
func IsBackupRestoreAbandon(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON
}

func validateBackupRestoreAbandonCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit backup restore abandon requires Owner approval")
	}
	if strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit backup restore abandon requires stackkit_instance_id")
	}
	if command.DryRun || command.Offline || command.SnapshotAnchorId != "" || !drillRestoreOperationPattern.MatchString(command.RestoreOperationId) {
		return fmt.Errorf("StackKit backup restore abandon takes exactly the restore operation of one restore test")
	}
	return nil
}

// BackupRestoreAbandonArgs is the fixed argv of the operation.
func BackupRestoreAbandonArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if command == nil {
		return nil, fmt.Errorf("StackKit backup restore abandon requires a command")
	}
	if err := validateBackupRestoreAbandonCommand(command); err != nil {
		return nil, err
	}
	return []string{"backup", "restore", "abandon", command.RestoreOperationId, "--owner-approve", "--json"}, nil
}

// ParseBackupRestoreAbandonment admits the node's record that exactly the named
// restore operation is closed.
func ParseBackupRestoreAbandonment(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if command == nil || result == nil || !result.Success || !IsBackupRestoreAbandon(command.Operation) || result.CommandId != command.CommandId {
		return fmt.Errorf("bound successful StackKit restore abandonment result is required")
	}
	var envelope struct {
		Data struct {
			APIVersion  string `json:"apiVersion"`
			OperationID string `json:"operationId"`
		} `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil || envelope.Data.APIVersion != restoreAbandonmentVersion ||
		envelope.Data.OperationID != command.RestoreOperationId {
		return fmt.Errorf("StackKit restore abandonment names another operation")
	}
	return nil
}
