package guardexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// An application update stops the application, keeps a copy of its data and
// starts the new version. StackKits records each step in the home folder. An
// update that dies in between (the power fails, the server restarts, systemd
// kills it) leaves the application stopped, and Docker keeps a stopped container
// stopped across a reboot. The executor finds such an update in that record and
// lets the StackKits CLI take it back the way a failed update takes itself back.

const (
	releaseRecordDir = ".stackkit/applications/releases"
	applyReceiptDir  = ".stackkit/evidence/apply/receipts"
	// releaseReturnTimeout is above the CLI's own bound of 30 minutes.
	releaseReturnTimeout = 35 * time.Minute
)

// Reasons why an application release was not taken back yet. Nothing was
// started, so it is tried again.
const (
	ReleaseReturnHeld       = "stackkit_command_runs"
	ReleaseReturnWaits      = "stackkit_change_unfinished"
	ReleaseReturnNoRuntime  = "stackkit_runtime_unavailable"
	releaseReturnOldRelease = "stackkits_release_too_old"
	releaseReturnStillOff   = "application_still_stopped"
	releaseReturnUnread     = "application_state_unreadable"
	releaseReturnUnfinished = "return_did_not_finish"
	homeReturnNoDocker      = "containers_unreadable"
	homeReturnUnreadable    = "home_unreadable"
	// HomeReturnTriedOften ends the attempts: the change's record keeps its last
	// room for the owner.
	HomeReturnTriedOften = "return_tried_too_often"
)

// ReleaseReturnRepeats reports whether a return ended before it started anything.
func ReleaseReturnRepeats(failure string) bool {
	return failure == ReleaseReturnHeld || failure == ReleaseReturnWaits || failure == ReleaseReturnNoRuntime
}

// HomeReturnWaits reports whether the way back of a home could not start yet,
// because Docker, the installed StackKits or the home's folder did not answer.
func HomeReturnWaits(failure string) bool {
	return failure == ReleaseReturnNoRuntime || failure == homeReturnNoDocker || failure == homeReturnUnreadable
}

// ApplicationRelease is one application release operation of the home that
// StackKits has not closed.
type ApplicationRelease struct {
	OperationID string `json:"operation_id"`
	UseCase     string `json:"use_case"`
	State       string `json:"state"`
	// PriorRelease is the version the operation returns to.
	PriorRelease string    `json:"prior_release"`
	UpdatedAt    time.Time `json:"updated_at"`
	// Stopped is true while the application is off and has not run since the
	// operation's last step, so it is the operation that stopped it. Before the
	// data was copied, one stopped database is enough.
	Stopped bool `json:"stopped,omitempty"`
}

type releaseRecord struct {
	OperationID    string `json:"operationId"`
	State          string `json:"state"`
	UseCase        string `json:"useCaseRef"`
	ComposeProject string `json:"composeProject"`
	EntryComponent string `json:"entryComponent"`
	PriorRelease   string `json:"priorRelease"`
	// LiveDataChanging: a new database replaces the live one, so the way back
	// restores data also from a checkpoint.
	LiveDataChanging bool      `json:"liveDataChanging"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// openReleases reads the open release operations of the home, oldest first. One
// unreadable record hides no other; the CLI checks the signature of the one it
// takes back.
func openReleases(ctx context.Context, home *os.Root) ([]ApplicationRelease, error) {
	entries, err := fs.ReadDir(home.FS(), releaseRecordDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the home's application releases: %w", err)
	}
	var releases []ApplicationRelease
	for _, entry := range entries {
		id, isRecord := strings.CutSuffix(entry.Name(), ".json")
		if !isRecord || !stackkitcommand.ValidApplicationReleaseOperationID(id) {
			continue
		}
		var record releaseRecord
		if _, unread := readBackupRecord(home, releaseRecordDir+"/"+entry.Name(), &record); unread != nil || record.OperationID != id ||
			!stackkitcommand.ValidApplicationUseCase(record.UseCase) || record.ComposeProject == "" || record.EntryComponent == "" {
			continue
		}
		switch record.State {
		case "checkpoint-started", "checkpointed", "rollback-started", "rolled-back":
		default:
			continue
		}
		release := ApplicationRelease{OperationID: id, UseCase: record.UseCase, State: record.State, PriorRelease: record.PriorRelease, UpdatedAt: record.UpdatedAt}
		if release.Stopped, err = stoppedByRelease(ctx, home, record); err != nil {
			return nil, err
		}
		releases = append(releases, release)
	}
	slices.SortStableFunc(releases, func(a, b ApplicationRelease) int { return a.UpdatedAt.Compare(b.UpdatedAt) })
	return releases, nil
}

// stoppedByRelease reports whether the application is off and has not run since
// the operation's last step. An update stays open for days until the owner
// accepts it. Taking it back then would discard what was written since, so an
// application that ran, and one that somebody stopped later, is left alone.
func stoppedByRelease(ctx context.Context, home *os.Root, record releaseRecord) (bool, error) {
	if record.State == "checkpoint-started" && !record.LiveDataChanging {
		return anyServiceStopped(ctx, record.ComposeProject)
	}
	listed, err := dockerRun(ctx, probeTimeout, "ps", "--all", "--no-trunc", "--quiet",
		"--filter", "label=com.docker.compose.project="+record.ComposeProject, "--filter", "label=com.docker.compose.service="+record.EntryComponent)
	ids := strings.Fields(listed)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	states, err := dockerRun(ctx, probeTimeout, append([]string{"inspect", "--type", "container", "--format", "{{.State.Running}} {{.State.StartedAt}}"}, ids...)...)
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(states) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return false, errors.New("docker probe failed: unexpected container state")
		}
		started, err := time.Parse(time.RFC3339Nano, fields[1])
		if err != nil {
			return false, fmt.Errorf("docker probe failed: %w", err)
		}
		if fields[0] != "false" || started.After(record.UpdatedAt) {
			return false, nil
		}
		// Never started: the update died before it could, or a later Apply
		// replaced the container of an application that had run.
		if started.Year() <= 1 && record.State == "checkpointed" {
			if applied, err := appliedSince(home, record.UpdatedAt); err != nil || applied {
				return false, err
			}
		}
	}
	return true, nil
}

// anyServiceStopped decides while the copy is not complete, when the way back
// only starts containers. The database stops before the application, so a cut in
// between leaves the application running without it.
func anyServiceStopped(ctx context.Context, project string) (bool, error) {
	listed, err := dockerRun(ctx, probeTimeout, "ps", "--all", "--no-trunc", "--quiet",
		"--filter", "label=com.docker.compose.project="+project, "--filter", "status=exited", "--filter", "status=created")
	ids := strings.Fields(listed)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	kinds, err := dockerRun(ctx, probeTimeout, append([]string{"inspect", "--type", "container", "--format",
		`{{index .Config.Labels "io.stackkit.lifecycle"}}|{{.HostConfig.RestartPolicy.Name}}`}, ids...)...)
	if err != nil {
		return false, err
	}
	for kind := range strings.Lines(kinds) {
		// A one-shot has ended because its work is done.
		if kind = strings.TrimSpace(kind); !strings.HasPrefix(kind, "one-shot|") && kind != "|no" && kind != "|" {
			return true, nil
		}
	}
	return false, nil
}

// appliedSince reports whether an Apply of the home completed after at.
func appliedSince(home *os.Root, at time.Time) (bool, error) {
	entries, err := fs.ReadDir(home.FS(), applyReceiptDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return false, err
		}
		if info.ModTime().After(at) {
			return true, nil
		}
	}
	return false, nil
}

// returnRelease lets the CLI take one interrupted application update back, and
// reads the server again. The CLI holds the release records for as long as it
// works on one, so it refuses to start beside another process.
func (o *Observer) returnRelease(ctx context.Context, workspace, operationID string) (BackupInterruption, error) {
	before, err := o.InterruptedBackups(ctx, "")
	if err != nil {
		return before, err
	}
	if before.ReleasesUnread != "" {
		return before, errors.New(before.ReleasesUnread)
	}
	index := slices.IndexFunc(before.Releases, func(release ApplicationRelease) bool {
		return release.OperationID == operationID && release.Stopped
	})
	if index < 0 {
		return before, nil
	}
	if before.Failure = o.releaseReturnBlocked(workspace, before); before.Failure != "" {
		return before, nil
	}
	run, err := o.stackKit.RunReadOnly(ctx, agentpkg.ReadOnlyRun{
		Dir: workspace, Timeout: releaseReturnTimeout, Undoes: true, Continues: true,
		Args: homeArgs(workspace, "use-cases", "upgrade", before.Releases[index].UseCase, "--rollback", operationID, "--apply", "--owner-approve", "--json"),
	})
	if errors.Is(err, agentpkg.ErrStackKitRuntimeUnavailable) {
		before.Failure = ReleaseReturnNoRuntime
		return before, nil
	}
	failure := ""
	switch {
	case err != nil:
		failure = releaseReturnUnfinished
	case run.ExitCode != 0:
		failure = releaseReturnFailure(run.Stdout)
	}
	after, err := o.InterruptedBackups(context.WithoutCancel(ctx), "")
	still := slices.ContainsFunc(after.Releases, func(release ApplicationRelease) bool {
		return release.OperationID == operationID && release.Stopped
	})
	switch {
	case failure != "":
	case err != nil || after.ReleasesUnread != "":
		failure = releaseReturnUnread
	case still:
		failure = releaseReturnStillOff
	}
	if failure != "" {
		slog.Warn("application_release_not_returned", "operation_id", operationID, "reason", failure, "message", releaseReturnMessage(run.Stdout))
	}
	after.Workspace, after.Failure = workspace, failure
	return after, nil
}

// releaseReturnBlocked names what keeps the CLI from taking a release back now.
func (o *Observer) releaseReturnBlocked(workspace string, state BackupInterruption) string {
	switch version := o.stackKit.InstalledReleaseVersion(); {
	case version == "":
		return ReleaseReturnNoRuntime
	case !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinApplicationUpdateRelease):
		return releaseReturnOldRelease
	}
	if state.Change != nil && state.Change.Status == StackKitChangeActive {
		return ReleaseReturnWaits
	}
	home, err := os.OpenRoot(workspace)
	if err != nil {
		return ReleaseReturnHeld
	}
	defer func() { _ = home.Close() }()
	// Every step of a StackKits command holds one of these locks, also a child
	// whose parent was killed.
	locks, err := fs.Glob(home.FS(), stackKitLockDir+"/*.lock")
	if err != nil {
		return ReleaseReturnHeld
	}
	release, err := lockRecords(home, locks...)
	if err != nil {
		return ReleaseReturnHeld
	}
	release()
	return ""
}

// releaseReturnMessage is the CLI's own sentence, for the log of this server.
func releaseReturnMessage(stdout []byte) string {
	var result struct {
		Data struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	_ = json.Unmarshal(stdout, &result)
	return result.Data.Message
}

// releaseReturnFailure reads the CLI's stable reason. Its free text stays here.
func releaseReturnFailure(stdout []byte) string {
	var result struct {
		Data struct {
			ReasonCode string `json:"reason_code"`
		} `json:"data"`
	}
	if json.Unmarshal(stdout, &result) == nil && backupOperationID.MatchString(result.Data.ReasonCode) {
		if result.Data.ReasonCode == "release_operation_open" {
			return ReleaseReturnHeld // Another process took the records first.
		}
		return result.Data.ReasonCode
	}
	return releaseReturnUnfinished
}
