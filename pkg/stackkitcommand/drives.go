package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Guard drive operations run the pinned StackKits CLI (`stackkit drive`) in the
// node's own workspace. The caller names at most one drive, one purpose and the
// erase flag, all of closed or strictly validated form; the workspace is chosen
// by the node, never by the caller.
const (
	// DrivesCapability marks an agent that runs as root and whose pinned
	// StackKits release ships `stackkit drive`.
	DrivesCapability = "stackkit.drives.v1"

	DrivePurposeBackup = "backup"
	DrivePurposeMedia  = "media"

	DrivesSchema      = "stackkit.drives/v1"
	DriveStatusSchema = "stackkit.drive-backup-status/v1"
	DriveMediaSchema  = "stackkit.drive-media/v1"

	// DriveMediaRoot is where StackKits mounts a drive kept for media.
	DriveMediaRoot = "/srv/kombify/drives"
)

// The two ID forms `stackkit drive` accepts: a filesystem UUID, or the device
// path of a blank disk. Neither can start with a dash.
var (
	driveUUIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{3,63}$`)
	driveDevicePattern = regexp.MustCompile(`^/dev/[A-Za-z0-9][A-Za-z0-9/_-]{0,127}$`)
)

// MediaWorkloads are the workloads whose library is storage.mediaRoot, with the
// application StackKits installs when the owner named none.
var MediaWorkloads = []struct{ Workload, Application string }{
	{"media", "jellyfin"},
	{"media-music", "navidrome"},
	{"media-audiobooks", "audiobookshelf"},
}

var driveMediaFolderPattern = regexp.MustCompile(`^` + DriveMediaRoot + `/[A-Za-z0-9][A-Za-z0-9-]{3,63}$`)

// ValidDriveMediaFolder reports the folder of a media drive as StackKits mounts it.
func ValidDriveMediaFolder(folder string) bool {
	return driveMediaFolderPattern.MatchString(folder)
}

// ValidDriveID reports a filesystem UUID or a /dev device path.
func ValidDriveID(id string) bool {
	return driveUUIDPattern.MatchString(id) || driveDevicePattern.MatchString(id)
}

// IsDriveOperation reports the Guard drive operations.
func IsDriveOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:
		return true
	default:
		return false
	}
}

// DriveArgs renders the fixed argv of one validated drive command.
func DriveArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if err := validateDriveCommand(command); err != nil {
		return nil, err
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST:
		return []string{"drive", "list", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS:
		return []string{"drive", "status", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC:
		return []string{"drive", "sync", "--background", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE:
		args := []string{"drive", "use", command.DriveId, "--for", command.DrivePurpose}
		if command.DriveErase {
			args = append(args, "--erase")
		}
		args = append(args, "--owner-approve")
		if command.DrivePurpose == DrivePurposeBackup {
			args = append(args, "--background")
		}
		return append(args, "--json"), nil
	default:
		args := []string{"drive", "stop"}
		if command.DriveId != "" {
			args = append(args, command.DriveId)
		}
		return append(args, "--for", command.DrivePurpose, "--owner-approve", "--json"), nil
	}
}

func validateDriveCommand(command *agentpb.StackKitCommand) error {
	if len(command.CandidateSpecJson) != 0 || len(command.InventoryJson) != 0 || len(command.AdvancedCapability) != 0 ||
		strings.TrimSpace(command.SpecPath) != "" || strings.TrimSpace(command.StackkitInstanceId) != "" ||
		strings.TrimSpace(command.ServiceKey) != "" || strings.TrimSpace(command.ExpectedPlanHash) != "" ||
		strings.TrimSpace(command.WorkingDirectory) != "" || command.RilExecutionProof != nil || command.DryRun {
		return fmt.Errorf("StackKit drive operations take no stack inputs")
	}
	noDrive := command.DriveId == "" && command.DrivePurpose == "" && !command.DriveErase
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST, agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS:
		if command.OwnerApproved || !noDrive {
			return fmt.Errorf("StackKit drive reads take no drive and no approval")
		}
		return nil
	}
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit drive changes require Owner approval")
	}
	if command.DriveId != "" && !ValidDriveID(command.DriveId) {
		return fmt.Errorf("StackKit drive_id must be a filesystem UUID or a /dev path")
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC:
		if !noDrive {
			return fmt.Errorf("StackKit drive sync takes no drive")
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE:
		if command.DriveId == "" || (command.DrivePurpose != DrivePurposeBackup && command.DrivePurpose != DrivePurposeMedia) {
			return fmt.Errorf("StackKit drive use requires a drive and the purpose backup or media")
		}
		if command.DriveErase && !driveDevicePattern.MatchString(command.DriveId) {
			return fmt.Errorf("StackKit drive erase is only for an empty drive named by its /dev path")
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:
		// The backup drive is the recorded one; a media drive must be named.
		backup := command.DrivePurpose == DrivePurposeBackup && command.DriveId == ""
		media := command.DrivePurpose == DrivePurposeMedia && command.DriveId != ""
		if command.DriveErase || (!backup && !media) {
			return fmt.Errorf("StackKit drive stop requires the purpose backup, or media with its drive")
		}
	default:
		return fmt.Errorf("unsupported StackKit drive operation")
	}
	return nil
}

func driveCommandName(operation agentpb.StackKitOperation) string {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST:
		return "stackkit drive list"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS:
		return "stackkit drive status"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE:
		return "stackkit drive use"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC:
		return "stackkit drive sync"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:
		return "stackkit drive stop"
	default:
		return ""
	}
}

// Drive is one attached drive as `stackkit drive list` reports it.
type Drive struct {
	ID                    string `json:"id"`
	State                 string `json:"state"`
	Reason                string `json:"reason,omitempty"`
	Name                  string `json:"name"`
	SizeBytes             int64  `json:"sizeBytes"`
	UUID                  string `json:"uuid,omitempty"`
	Removable             bool   `json:"removable"`
	MountPoint            string `json:"mountPoint,omitempty"`
	ParentDisk            string `json:"parentDisk,omitempty"`
	Kind                  string `json:"kind,omitempty"`
	FreeBytes             *int64 `json:"freeBytes,omitempty"`
	ObservedAt            string `json:"observedAt,omitempty"`
	PhysicallyIndependent *bool  `json:"physicallyIndependent,omitempty"`
	ReadOnly              *bool  `json:"readOnly,omitempty"`
}

// DriveList is the data document of `stackkit drive list`.
type DriveList struct {
	APIVersion    string  `json:"apiVersion"`
	Drives        []Drive `json:"drives"`
	BackupDriveID string  `json:"backupDriveId,omitempty"`
	// MediaDrives lists every drive kept for media, also when it is unplugged.
	// Older releases do not report it.
	MediaDrives []MediaDrive `json:"mediaDrives,omitempty"`
}

// MediaDrive is one drive kept for media.
type MediaDrive struct {
	DriveID   string `json:"driveId"`
	MediaRoot string `json:"mediaRoot"`
	Connected bool   `json:"connected"`
}

// PhotoCopy is how safe the photos of one application are.
type PhotoCopy struct {
	State       string `json:"state"`
	Component   string `json:"component,omitempty"`
	App         string `json:"app,omitempty"`
	Place       string `json:"place,omitempty"`
	CompletedAt string `json:"completedAt,omitempty"`
	LastError   string `json:"lastError,omitempty"`
}

// DriveStatus is the data document of `stackkit drive status`.
type DriveStatus struct {
	APIVersion string `json:"apiVersion"`
	State      string `json:"state"`
	Connected  bool   `json:"connected"`
	// Running is true while a copy is being written.
	Running bool        `json:"running,omitempty"`
	Photos  []PhotoCopy `json:"photos,omitempty"`
	Drive   *struct {
		UUID     string `json:"uuid"`
		Name     string `json:"name"`
		LastCopy *struct {
			CompletedAt string `json:"completedAt"`
			FreeBytes   int64  `json:"freeBytes"`
			Recoverable bool   `json:"recoverable"`
		} `json:"lastCopy,omitempty"`
		LastAttemptAt string `json:"lastAttemptAt,omitempty"`
		LastError     string `json:"lastError,omitempty"`
	} `json:"drive,omitempty"`
}

// DriveResultData returns the data document of a drive command result.
func DriveResultData(result *agentpb.StackKitResult) (json.RawMessage, error) {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if result == nil {
		return nil, fmt.Errorf("StackKit drive result is missing")
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return nil, fmt.Errorf("decode StackKit drive result: %w", err)
	}
	return envelope.Data, nil
}

// validateDriveResult requires the data document of a success to match its
// operation.
func validateDriveResult(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	raw, err := DriveResultData(result)
	if err != nil {
		return err
	}
	var document struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return fmt.Errorf("decode StackKit drive document: %w", err)
	}
	want := DriveStatusSchema
	switch {
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST,
		command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:
		want = DrivesSchema
	case command.DrivePurpose == DrivePurposeMedia:
		want = DriveMediaSchema
	}
	if document.APIVersion != want {
		return fmt.Errorf("StackKit drive result is not a %s document", want)
	}
	return nil
}
