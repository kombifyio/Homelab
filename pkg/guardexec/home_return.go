package guardexec

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"syscall"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// An update of the home that fails its checks goes back: StackKits stops every
// application, puts the data from before the update back and starts the previous
// release. A repair or a change set that fails goes back too and keeps the data.
// When the power fails in between, the applications stay stopped. StackKits
// recorded that the way back had begun, so finishing it decides nothing and
// loses nothing: the home stood still meanwhile. The executor lets the CLI
// finish exactly that. It never starts a way back and never goes forward.

const (
	stackKitChangeRecords = ".stackkit/lifecycle-mutations/operations/"
	// maxReturnRecords ends the attempts of the Guard while the change's record
	// (at most 257 steps, a replay of the previous release takes eleven) still
	// has room for the owner's own.
	maxReturnRecords = 200
)

// homeChangeID names an update, a repair or a change set of the whole home.
var homeChangeID = regexp.MustCompile(`^upgrade-[0-9a-f]+-[0-9a-f]+$`)

// HomeReturn is what the CLI proved about a change that arrived back.
type HomeReturn struct {
	// Verified: the previous state runs and passed its checks.
	Verified bool `json:"verified,omitempty"`
	// DataRestored: the data from before the change was put back and compared.
	DataRestored bool `json:"data_restored,omitempty"`
}

// returnHome finishes the way back of a change the CLI had begun to return, and
// reads the server again. For one that has arrived already the CLI only repeats
// its result. Every other change stays as it is.
func (o *Observer) returnHome(ctx context.Context, workspace string, change StackKitChange) (BackupInterruption, error) {
	state := BackupInterruption{Workspace: workspace, Change: &change}
	if !homeChangeID.MatchString(change.OperationID) || !change.Returning && change.Status != "recovered" {
		return state, nil
	}
	if state.Failure = o.homeReturnBlocked(ctx, workspace, change); state.Failure != "" {
		return state, nil
	}
	run, err := o.stackKit.RunReadOnly(ctx, agentpkg.ReadOnlyRun{
		// The CLI bounds each of its steps itself, and copying the data of a
		// large home takes hours.
		Dir: workspace, Timeout: stackkitcommand.AdvancedChangeCommandTimeout, Continues: true,
		Args: homeArgs(workspace, "upgrade", "--recover", change.OperationID, "--json"),
	})
	if errors.Is(err, agentpkg.ErrStackKitRuntimeUnavailable) {
		state.Failure = ReleaseReturnNoRuntime
		return state, nil
	}
	after, readErr := workspaceChange(workspace)
	if readErr != nil {
		return state, readErr
	}
	if after != nil {
		state.Change = after
	}
	var answer struct {
		Data struct {
			Status   string `json:"status"`
			Rollback struct {
				Status       string `json:"status"`
				Verified     bool   `json:"verified"`
				DataRestored bool   `json:"dataRestored"`
			} `json:"rollback"`
		} `json:"data"`
	}
	_ = json.Unmarshal(run.Stdout, &answer)
	if err != nil || run.ExitCode != 0 || answer.Data.Status != "recovered" {
		state.Failure = releaseReturnUnfinished
		slog.Warn("home_not_returned", "operation_id", change.OperationID, "exit_code", run.ExitCode,
			"rollback", answer.Data.Rollback.Status, "message", lastLines(run.Stderr))
		return state, nil
	}
	state.Returned = &HomeReturn{Verified: answer.Data.Rollback.Verified, DataRestored: answer.Data.Rollback.DataRestored}
	return state, nil
}

// lastLines is the CLI's own reason, for the log of this server. Its very last
// line is only advice; the error stands before it.
func lastLines(stderr string) string {
	lines := strings.Split(strings.TrimSpace(secrets.Redact(stderr)), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], " | ")
}

// homeReturnBlocked names what keeps the CLI from finishing the way back now.
func (o *Observer) homeReturnBlocked(ctx context.Context, workspace string, change StackKitChange) string {
	if o.stackKit.InstalledReleaseVersion() == "" {
		return ReleaseReturnNoRuntime
	}
	home, err := os.OpenRoot(workspace)
	if err != nil {
		return homeReturnUnreadable
	}
	defer func() { _ = home.Close() }()
	release, err := lockStackKitCommands(home)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ReleaseReturnHeld
	}
	if err != nil {
		return homeReturnUnreadable
	}
	release()
	// Right after a power cut Docker may still start.
	if _, err := dockerRun(ctx, probeTimeout, "ps", "--quiet"); err != nil {
		return homeReturnNoDocker
	}
	if records, err := fs.ReadDir(home.FS(), stackKitChangeRecords+change.OperationID); change.Returning && (err != nil || len(records) > maxReturnRecords) {
		return HomeReturnTriedOften
	}
	return ""
}

// lockStackKitCommands keeps StackKits commands off the home without waiting.
// Every step of one holds one of these locks, also a child whose parent was
// killed.
func lockStackKitCommands(home *os.Root) (release func(), err error) {
	locks, err := fs.Glob(home.FS(), stackKitLockDir+"/*.lock")
	if err != nil {
		return nil, err
	}
	return lockRecords(home, locks...)
}

// refreshOperationsDigest lets the home name this Guard's operations executable
// after an update of the Guard, so that the backup timer can finish an
// interrupted upgrade without a command from Homelab. A home that a StackKits
// command works on, or a host that must not change, waits for the next look.
func (o *Observer) refreshOperationsDigest(workspace string) {
	if o.mayChange != nil && !o.mayChange() {
		return
	}
	err := o.stackKit.RefreshHomeOperationsDigest(workspace, func() (func(), error) {
		home, err := os.OpenRoot(workspace)
		if err != nil {
			return nil, err
		}
		defer func() { _ = home.Close() }()
		return lockStackKitCommands(home)
	})
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		slog.Warn("guard_operations_digest_not_refreshed", "error", err.Error())
	}
}
