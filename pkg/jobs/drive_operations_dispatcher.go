package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Guard drive command budgets. `drive use --erase` formats before it returns;
// the first backup copy itself runs in the background on the node.
const (
	DriveReadCommandTimeout   = time.Minute
	DriveChangeCommandTimeout = 10 * time.Minute
)

// ErrDriveOperationsUnavailable is returned while no typed command channel is
// configured; the routes then stay inert.
var ErrDriveOperationsUnavailable = errors.New("guard drive operations are unavailable")

// Stable failure codes of a drive command. The CLI reports text, so the text
// is classified here and never shown to the owner.
const (
	DriveFailureFull        = "drive_full"
	DriveFailureMissing     = "drive_missing"
	DriveFailureInUse       = "drive_in_use"
	DriveFailureNotEmpty    = "drive_not_empty"
	DriveFailureNoBackupYet = "no_backup_yet"
	DriveFailureCopyRunning = "copy_running"
	DriveFailureNotClosed   = "drive_not_closed"
	DriveFailureDriver      = "drive_driver_missing"
	DriveFailureChanged     = "erase_confirmation_required"
	DriveFailureOther       = "drive_operation_failed"
)

// DriveFailure is a drive command the node answered with a failure.
type DriveFailure struct{ Code, Message string }

func (f *DriveFailure) Error() string { return f.Code + ": " + f.Message }

// DriveFailureCode classifies the CLI's failure text.
func DriveFailureCode(message string) string {
	for _, known := range []struct{ text, code string }{
		{"too full", DriveFailureFull},
		{"no space left", DriveFailureFull},
		{"no local backup", DriveFailureNoBackupYet},
		{"no backup to copy", DriveFailureNoBackupYet},
		{"already running", DriveFailureCopyRunning},
		{"no attached drive matches", DriveFailureMissing},
		{"is not connected", DriveFailureMissing},
		{"still in use", DriveFailureInUse},
		{"already mounted", DriveFailureInUse},
		{"confirmed as empty", DriveFailureNotEmpty},
		{"already holds a filesystem", DriveFailureNotEmpty},
		{"holds data this server does not recognise", DriveFailureNotEmpty},
		{"changed since it was listed", DriveFailureChanged},
		{"was replaced while it was checked", DriveFailureChanged},
		{"was not closed properly", DriveFailureNotClosed},
		{"for it could not be installed", DriveFailureDriver},
		{"which the system of this server cannot read", DriveFailureDriver},
	} {
		if strings.Contains(strings.ToLower(message), known.text) {
			return known.code
		}
	}
	return DriveFailureOther
}

// DriveOperationsDispatcher sends the Guard drive operations to a node's agent
// through the typed StackKit command channel. The hub refuses an agent that
// does not advertise stackkit.drives.v1.
type DriveOperationsDispatcher struct {
	sender          StackKitCommandSender
	releaseResolver func() (*stackkitrelease.Release, error)
}

// NewDriveOperationsDispatcher returns nil without a sender, which keeps the
// drive routes unregistered.
func NewDriveOperationsDispatcher(sender StackKitCommandSender) *DriveOperationsDispatcher {
	if sender == nil {
		return nil
	}
	return &DriveOperationsDispatcher{sender: sender, releaseResolver: configuredTargetStackKitRelease}
}

// Run sends one drive command and returns the data document of its success. A
// failure the node reported is a *DriveFailure.
func (d *DriveOperationsDispatcher) Run(ctx context.Context, target HostOperationTarget, command *agentpb.StackKitCommand) (json.RawMessage, error) {
	if d == nil || d.sender == nil {
		return nil, ErrDriveOperationsUnavailable
	}
	release, err := d.releaseResolver()
	if err != nil {
		return nil, fmt.Errorf("resolve pinned StackKits release: %w", err)
	}
	if release == nil {
		return nil, errors.New("pinned published StackKits release is not configured")
	}
	command.CommandId, err = newHostOperationCommandID()
	if err != nil {
		return nil, err
	}
	timeout := DriveChangeCommandTimeout
	if !stackkitcommand.IsMutatingOperation(command.Operation) {
		timeout = DriveReadCommandTimeout
	}
	command.TimeoutSeconds = int32(timeout / time.Second)
	command.Release = grpcserver.StackKitReleasePinFor(*release)
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, err
	}
	result, err := sendStackKitCommandBoundedWithGraceForTenant(ctx, d.sender, target.TenantID, target.AgentID, command, hostOperationGrace)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("drive operation returned no result")
	}
	if !result.Success {
		return nil, driveFailure(result)
	}
	if err := stackkitcommand.ValidateResult(result, command); err != nil {
		return nil, err
	}
	return stackkitcommand.DriveResultData(result)
}

func driveFailure(result *agentpb.StackKitResult) *DriveFailure {
	var problem struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if data, err := stackkitcommand.DriveResultData(result); err == nil {
		_ = json.Unmarshal(data, &problem)
	}
	message := boundedHostOperationMessage(firstNonEmpty(problem.Message, problem.Error, result.Stderr))
	return &DriveFailure{Code: DriveFailureCode(message), Message: message}
}
