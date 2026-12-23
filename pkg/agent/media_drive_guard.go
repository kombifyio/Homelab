package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const hostFstabPath = "/etc/fstab"

// The host's own mounts, which are what Docker binds; this service can have a
// view of its own.
var mountTablePaths = []string{"/proc/1/mountinfo", "/proc/self/mountinfo"}

// requireMediaDriveConnected refuses to change media applications while the
// drive they read from is not mounted. The empty folder the drive leaves behind
// would otherwise be bound into them as if it were the library. Nothing else
// waits for the drive: not another application's update, not a homelab without
// media applications, and not a server the drive does not belong to.
func requireMediaDriveConnected(command *agentpb.StackKitCommand, workDir, specPath string) error {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE:
		if !isMediaWorkload(command.UseCase) {
			return nil
		}
	default:
		return nil
	}
	document := command.CandidateSpecJson
	if len(document) == 0 {
		raw, err := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(specPath))) // #nosec G304 -- confined workspace and cleaned relative spec path.
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the setup before applying it: %w", err)
		}
		document = raw
	}
	var spec struct {
		Storage struct {
			MediaRoot string `yaml:"mediaRoot"`
		} `yaml:"storage"`
		Workloads map[string]any `yaml:"workloads"`
	}
	// A document that cannot be read is the pinned CLI's to refuse.
	if err := yaml.Unmarshal(document, &spec); err != nil || !stackkitcommand.ValidDriveMediaFolder(spec.Storage.MediaRoot) {
		return nil
	}
	selected := false
	for workload := range spec.Workloads {
		selected = selected || isMediaWorkload(workload)
	}
	if !selected {
		return nil
	}
	// StackKits keeps every media drive of this server in fstab.
	drives, err := os.ReadFile(hostFstabPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("check the media drive: %w", err)
	}
	if !namesFolder(string(drives), 1, spec.Storage.MediaRoot) {
		return nil
	}
	var mounts []byte
	for _, table := range mountTablePaths {
		if mounts, err = os.ReadFile(table); err == nil { // #nosec G304 -- fixed kernel files.
			break
		}
	}
	if err != nil {
		return fmt.Errorf("check the media drive: %w", err)
	}
	if !namesFolder(string(mounts), 4, spec.Storage.MediaRoot) {
		return fmt.Errorf("the drive with your films, music and audiobooks is not connected; plug it in and try again")
	}
	return nil
}

func isMediaWorkload(workload string) bool {
	for _, media := range stackkitcommand.MediaWorkloads {
		if media.Workload == workload {
			return true
		}
	}
	return false
}

// namesFolder reports whether a line of the table has the folder in this field.
func namesFolder(table string, field int, folder string) bool {
	for _, line := range strings.Split(table, "\n") {
		if fields := strings.Fields(line); len(fields) > field && fields[field] == folder {
			return true
		}
	}
	return false
}
