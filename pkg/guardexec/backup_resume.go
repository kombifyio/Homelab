package guardexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A StackKits backup stops the applications that write to the backed up data,
// takes the snapshot and starts them again. It records in the home folder which
// containers it stops before it stops the first one. A backup that dies in
// between (the Guard restarts, the power fails) leaves them stopped, and Docker
// keeps a stopped container stopped across a reboot. The executor finds such a
// backup in that record and lets the StackKits CLI finish it under its own
// operation ID: the CLI ends what is left of the old copy, takes the snapshot
// anew if none was completed, and starts the applications.
//
// An update takes such a snapshot of its own before it changes anything. One that
// dies in it has changed nothing, and no command ever continues its snapshot. The
// executor starts these applications itself.

const (
	backupJournalDir    = ".stackkit/backups/operations"
	backupOffsiteWindow = ".stackkit/runtime/offsite-copy-window.json"
	stackKitLockDir     = ".stackkits-control/output-locks"
	stackKitChange      = ".stackkit/lifecycle-mutations/active.json"
	maxBackupJournal    = 8 << 20
	// backupStopWindow bounds the stops that follow the "prepared" record; the
	// "stopped" record comes after the last one.
	backupStopWindow = 15 * time.Minute
	// scheduledBackupPrefix names the runs of the home's own timer. They stay
	// local: only a run on demand copies off site.
	scheduledBackupPrefix = "scheduled-"
	// updateBackupPrefix names the snapshot of one attempt to update.
	updateBackupPrefix = "backup-upgrade-"
	writerStartTimeout = 5 * time.Minute
)

// States of one backup operation as the server itself shows them.
const (
	// BackupOperationCompleted has a signed snapshot anchor and holds nothing.
	BackupOperationCompleted = "completed"
	// BackupOperationHeld still keeps applications stopped.
	BackupOperationHeld = "held"
	// BackupOperationOpen ended without a snapshot and holds nothing.
	BackupOperationOpen = "open"
	// BackupOperationAbsent never reached the home's record.
	BackupOperationAbsent = "absent"
)

var backupOperationID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// BackupOperationParams names one backup operation; empty asks for none.
type BackupOperationParams struct {
	OperationID string `json:"operation_id,omitempty"`
}

// BackupInterruption is what the server shows about its backups.
type BackupInterruption struct {
	// Workspace is the home folder that was read; empty without a home.
	Workspace string `json:"workspace,omitempty"`
	// Held names the backups that keep applications stopped, oldest first.
	Held []string `json:"held,omitempty"`
	// Operation is the state of the backup the caller asked for.
	Operation string `json:"operation,omitempty"`
	// Failure is the stable reason of a resume that did not finish.
	Failure string `json:"failure,omitempty"`
	// Change is the last change of the whole home StackKits recorded; nil
	// without one.
	Change *StackKitChange `json:"change,omitempty"`
	// Returned is what StackKits proved about a change ResumeBackup finished
	// returning; nil otherwise.
	Returned *HomeReturn `json:"returned,omitempty"`
	// Releases are the application release operations that are not closed,
	// oldest first; ReleasesUnread says why they could not be read.
	Releases       []ApplicationRelease `json:"releases,omitempty"`
	ReleasesUnread string               `json:"releases_unread,omitempty"`
}

// StackKitChange is a StackKits lifecycle change: an update or a repair that
// renders and applies the home again. While it is active, StackKits refuses every
// other change until this one is recovered.
type StackKitChange struct {
	OperationID string `json:"operation_id,omitempty"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	// Target is the release the change leads to, Prior the one it began on.
	// A repair and a change set keep the release.
	Target    string    `json:"target,omitempty"`
	Prior     string    `json:"prior,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Returning is true while the change is on its way back to the state before
	// it and did not arrive (returnHome). A rollback the owner ordered carries an
	// ID of its own and names the same phases from its first step on: that is the
	// order itself and no way back.
	Returning bool `json:"returning,omitempty"`
}

// StackKitChangeActive is the status of a change that is not finished.
const StackKitChangeActive = "active"

type backupWriter struct {
	ID         string `json:"id"`
	WasRunning bool   `json:"wasRunning"`
	StopOrder  int    `json:"stopOrder"`
}

type backupWriters struct {
	Phase          string         `json:"phase"`
	ControlVersion int            `json:"controlVersion"`
	TransferHoldID string         `json:"transferHoldId"`
	Containers     []backupWriter `json:"containers"`
	// written is when StackKits recorded this phase.
	written time.Time
}

type backupJournal struct {
	State string `json:"state"`
	Input struct {
		OperationID     string   `json:"operationId"`
		ProtectRecovery bool     `json:"protectRecovery"`
		Workloads       []string `json:"workloads"`
	} `json:"input"`
	Quiescence *backupWriters  `json:"quiescence"`
	Anchor     json.RawMessage `json:"anchor"`
	written    time.Time
}

func (j backupJournal) completed() bool {
	return j.State == "completed" && len(j.Anchor) > 0 && string(j.Anchor) != "null"
}

// stopsForItself reports whether starting its applications again is this
// record's own effect: a backup, or an update that died in its snapshot. An
// application move holds its containers stopped on purpose, and no StackKits
// version continues a record of control version 2.
func (j backupJournal) stopsForItself() bool {
	return j.State == "pending" && j.Quiescence != nil && j.Quiescence.TransferHoldID == "" && len(j.Input.Workloads) == 0 &&
		j.Quiescence.ControlVersion != 2 &&
		backupOperationID.MatchString(j.Input.OperationID) && (j.ofUpdate() || !j.Input.ProtectRecovery)
}

// ofUpdate reports whether this is the snapshot an update took of the home
// before its first change.
func (j backupJournal) ofUpdate() bool {
	return j.Input.ProtectRecovery && strings.HasPrefix(j.Input.OperationID, updateBackupPrefix)
}

// onDemand reports whether this is a finished backup somebody asked for.
func (j backupJournal) onDemand() bool {
	return j.completed() && !j.Input.ProtectRecovery && len(j.Input.Workloads) == 0 &&
		backupOperationID.MatchString(j.Input.OperationID) && !strings.HasPrefix(j.Input.OperationID, scheduledBackupPrefix)
}

// holds reports whether a container this record stopped is still stopped. The
// containers decide, not the record: a repair may have started them since, and a
// person may have stopped one again later for a reason of their own.
func (w *backupWriters) holds(stopped map[string]time.Time) bool {
	if w == nil || w.Phase == "" || w.Phase == "restored" {
		return false
	}
	return slices.ContainsFunc(w.Containers, func(container backupWriter) bool { return w.keeps(container, stopped) })
}

func (w *backupWriters) keeps(container backupWriter, stopped map[string]time.Time) bool {
	// Docker and the file system read the clock differently.
	until := w.written.Add(time.Minute)
	if w.Phase == "prepared" {
		until = w.written.Add(backupStopWindow)
	}
	since, isStopped := stopped[container.ID]
	return container.WasRunning && isStopped && !since.After(until)
}

// backupRecords is one reading of the home's backup operations beside the
// containers of the host.
type backupRecords struct {
	home     *os.Root
	journals []backupJournal
	// held keeps applications stopped, oldest first.
	held       []backupJournal
	stopped    map[string]time.Time
	unreadable error
}

func readBackupRecords(ctx context.Context, workspace string) (records backupRecords, err error) {
	home, err := os.OpenRoot(workspace)
	if err != nil {
		return records, fmt.Errorf("open the home folder: %w", err)
	}
	records.home = home
	defer func() {
		if err != nil {
			_ = home.Close()
		}
	}()
	if records.journals, records.unreadable, err = readBackupJournals(home); err != nil {
		return records, err
	}
	var offsite struct {
		Journal backupWriters `json:"journal"`
	}
	if offsite.Journal.written, err = readBackupRecord(home, backupOffsiteWindow, &offsite); err != nil && !errors.Is(err, os.ErrNotExist) {
		return records, err
	}
	if len(offsite.Journal.Containers) > 0 || slices.ContainsFunc(records.journals, backupJournal.stopsForItself) {
		if records.stopped, err = stoppedContainers(ctx); err != nil {
			return records, err
		}
	}
	// The off-site half of a backup on demand stops the applications a second
	// time, after the local snapshot is complete, and records an ID of its own.
	// It belongs to the newest such backup. Continuing that one starts the
	// applications and copies again; its local snapshot stays as it is.
	copying := -1
	if offsite.Journal.holds(records.stopped) {
		for index, journal := range records.journals {
			if journal.onDemand() {
				copying = index
			}
		}
		if copying < 0 {
			return records, errors.New("the off-site copy that keeps applications stopped has no backup in the home's record")
		}
	}
	for index, journal := range records.journals {
		if index == copying || journal.stopsForItself() && journal.Quiescence.holds(records.stopped) {
			records.held = append(records.held, journal)
		}
	}
	return records, nil
}

// InterruptedBackups reads which backups of this home keep applications stopped
// and how the asked one ended. It changes nothing.
func (o *Observer) InterruptedBackups(ctx context.Context, operationID string) (BackupInterruption, error) {
	result := BackupInterruption{Workspace: agentpkg.HostSecurityWorkspace()}
	if result.Workspace == "" {
		return result, nil
	}
	if operationID == "" {
		// Nothing else can be finished before a home that is on its way back has
		// arrived, so no other record may hide it.
		if change, err := workspaceChange(result.Workspace); err == nil && change != nil && change.Returning {
			result.Change = change
			return result, nil
		}
	}
	records, err := readBackupRecords(ctx, result.Workspace)
	if err != nil {
		return result, err
	}
	defer records.home.Close()
	for _, journal := range records.held {
		result.Held = append(result.Held, journal.Input.OperationID)
	}
	if result.Change, err = readStackKitChange(records.home); err != nil {
		return result, err
	}
	if result.Releases, err = openReleases(ctx, records.home); err != nil {
		result.ReleasesUnread = err.Error()
	}
	if operationID == "" {
		return result, nil
	}
	result.Operation = BackupOperationAbsent
	for _, journal := range records.journals {
		switch {
		case journal.Input.OperationID != operationID:
		case slices.Contains(result.Held, operationID):
			result.Operation = BackupOperationHeld
		case journal.completed():
			result.Operation = BackupOperationCompleted
		default:
			result.Operation = BackupOperationOpen
		}
	}
	if result.Operation == BackupOperationAbsent && records.unreadable != nil {
		return result, records.unreadable
	}
	return result, nil
}

// ResumeBackup finishes one interrupted backup with the installed StackKits CLI
// and reads the server again. It runs nothing for a backup that holds nothing.
// Only the CLI knows that the interrupted copy has ended, and a copy that ran
// while the applications wrote must not count; so the executor starts containers
// itself only after an update, whose snapshot nothing continues. An interrupted
// application release is taken back the same way (returnRelease), and a change of
// the home that was cut off on its way back arrives (returnHome).
func (o *Observer) ResumeBackup(ctx context.Context, operationID string) (BackupInterruption, error) {
	workspace := agentpkg.HostSecurityWorkspace()
	if workspace == "" {
		return BackupInterruption{}, nil
	}
	if stackkitcommand.ValidApplicationReleaseOperationID(operationID) {
		return o.returnRelease(ctx, workspace, operationID)
	}
	if change, err := workspaceChange(workspace); err == nil && change != nil && change.OperationID == operationID {
		return o.returnHome(ctx, workspace, *change)
	}
	records, err := readBackupRecords(ctx, workspace)
	if err != nil {
		return BackupInterruption{Workspace: workspace}, err
	}
	defer records.home.Close()
	index := slices.IndexFunc(records.held, func(journal backupJournal) bool { return journal.Input.OperationID == operationID })
	if index < 0 {
		return o.InterruptedBackups(ctx, operationID)
	}
	// One at a time on this server, whoever asks.
	release, err := lockRecords(records.home, backupJournalDir)
	if err != nil {
		return BackupInterruption{Workspace: workspace}, deny(CodeUnavailable, "an interrupted backup is already being finished: %v", err)
	}
	defer release()
	failure := ""
	if records.held[index].ofUpdate() {
		failure = records.startWriters(ctx, records.held[index].Quiescence)
	} else {
		failure = o.continueBackup(ctx, workspace, operationID)
	}
	after, err := o.InterruptedBackups(context.WithoutCancel(ctx), operationID)
	after.Failure = failure
	return after, err
}

func (o *Observer) continueBackup(ctx context.Context, workspace, operationID string) (failure string) {
	args := homeArgs(workspace, "backup", "run", "--json")
	if strings.HasPrefix(operationID, scheduledBackupPrefix) {
		args = append(args, "--scheduled")
	} else {
		args = append(args, "--operation-id", operationID)
	}
	run, err := o.stackKit.RunReadOnly(ctx, agentpkg.ReadOnlyRun{Dir: workspace, Args: args, Timeout: stackkitcommand.MaxCommandTimeout, Continues: true})
	switch {
	case err != nil:
		return "resume_did_not_run"
	case run.ExitCode != 0:
		return resumeFailure(run.Stdout)
	}
	return ""
}

// startWriters starts the containers an update stopped for its snapshot, the
// last one stopped first. A StackKits command that runs holds its locks and
// comes first: it may be that very update, started by a person on the server.
// While another change of the home is unfinished, its data may be half written.
func (r backupRecords) startWriters(ctx context.Context, writers *backupWriters) (failure string) {
	locks, err := fs.Glob(r.home.FS(), stackKitLockDir+"/*.lock")
	if err != nil {
		return "stackkit_locks_unreadable"
	}
	release, err := lockRecords(r.home, locks...)
	if err != nil {
		return "stackkit_command_runs"
	}
	defer release()
	if change, err := readStackKitChange(r.home); err != nil || change != nil && change.Status == StackKitChangeActive {
		return "stackkit_change_unfinished"
	}
	stopped, err := stoppedContainers(ctx)
	if err != nil {
		return "containers_unreadable"
	}
	containers := slices.DeleteFunc(slices.Clone(writers.Containers), func(container backupWriter) bool { return !writers.keeps(container, stopped) })
	if len(containers) == 0 {
		return ""
	}
	slices.SortStableFunc(containers, func(a, b backupWriter) int { return b.StopOrder - a.StopOrder })
	// Killing the update does not end its copy inside the backup container.
	if writers.Phase != "prepared" {
		copying, err := dockerRun(ctx, probeTimeout, "ps", "--no-trunc", "--quiet", "--filter", "label=com.docker.compose.service=kopia-agent")
		if err == nil && copying != "" {
			_, err = dockerRun(ctx, writerStartTimeout, append([]string{"restart"}, strings.Fields(copying)...)...)
		}
		if err != nil {
			return "backup_copy_did_not_end"
		}
	}
	args := []string{"start"}
	for _, container := range containers {
		args = append(args, container.ID)
	}
	if _, err := dockerRun(ctx, writerStartTimeout, args...); err != nil {
		return "applications_did_not_start"
	}
	return ""
}

func workspaceChange(workspace string) (*StackKitChange, error) {
	home, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, fmt.Errorf("open the home folder: %w", err)
	}
	defer func() { _ = home.Close() }()
	return readStackKitChange(home)
}

func readStackKitChange(home *os.Root) (*StackKitChange, error) {
	var record struct {
		OperationID string `json:"operationId"`
		Kind        string `json:"kind"`
		Status      string `json:"status"`
		Phase       string `json:"phase"`
		Target      struct {
			Version string `json:"version"`
		} `json:"target"`
		Prior struct {
			Version string `json:"version"`
		} `json:"prior"`
		UpdatedAt time.Time `json:"updatedAt"`
	}
	if _, err := readBackupRecord(home, stackKitChange, &record); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &StackKitChange{
		OperationID: record.OperationID, Kind: record.Kind, Status: record.Status,
		Target: record.Target.Version, Prior: record.Prior.Version, UpdatedAt: record.UpdatedAt,
		Returning: record.Kind == "upgrade" && record.Status == StackKitChangeActive &&
			strings.HasPrefix(record.Phase, "rollback-") && homeChangeID.MatchString(record.OperationID),
	}, nil
}

// lockRecords takes the locks of the named files or folders without waiting.
func lockRecords(home *os.Root, names ...string) (release func(), err error) {
	var locked []*os.File
	release = func() {
		for _, file := range locked {
			_ = file.Close()
		}
	}
	for _, name := range names {
		file, err := home.Open(name)
		if err == nil {
			locked = append(locked, file)
			err = tryLock(file)
		}
		if err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

// resumeFailure reads the CLI's stable reason. Its free text stays here.
func resumeFailure(stdout []byte) string {
	var result struct {
		Data struct {
			ReasonCode string `json:"reasonCode"`
		} `json:"data"`
	}
	if json.Unmarshal(stdout, &result) == nil && backupOperationID.MatchString(result.Data.ReasonCode) {
		return result.Data.ReasonCode
	}
	return "resume_failed"
}

// readBackupJournals reads the home's backup operations, oldest first. One
// unreadable record hides no other: it comes back as unreadable.
func readBackupJournals(home *os.Root) (journals []backupJournal, unreadable, err error) {
	entries, err := fs.ReadDir(home.FS(), backupJournalDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read the home's backup record: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var journal backupJournal
		if journal.written, err = readBackupRecord(home, backupJournalDir+"/"+entry.Name(), &journal); err != nil {
			unreadable = err
			continue
		}
		if journal.Quiescence != nil {
			journal.Quiescence.written = journal.written
		}
		journals = append(journals, journal)
	}
	slices.SortStableFunc(journals, func(a, b backupJournal) int { return a.written.Compare(b.written) })
	return journals, unreadable, nil
}

func readBackupRecord(home *os.Root, name string, into any) (written time.Time, err error) {
	info, err := home.Lstat(name)
	if err != nil {
		return time.Time{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBackupJournal {
		return time.Time{}, errors.New("the home's backup record is not a regular file of bounded size")
	}
	data, err := home.ReadFile(name)
	if err != nil {
		return time.Time{}, err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return time.Time{}, fmt.Errorf("the home's backup record is unreadable: %w", err)
	}
	return info.ModTime(), nil
}

// stoppedContainers lists the containers of this host that exist and do not
// run, with the time each one stopped.
func stoppedContainers(ctx context.Context) (map[string]time.Time, error) {
	listed, err := dockerRun(ctx, probeTimeout, "ps", "--all", "--no-trunc", "--quiet", "--filter", "status=exited", "--filter", "status=created", "--filter", "status=dead")
	if err != nil {
		return nil, err
	}
	stopped := map[string]time.Time{}
	ids := strings.Fields(listed)
	if len(ids) == 0 {
		return stopped, nil
	}
	states, err := dockerRun(ctx, probeTimeout, append([]string{"inspect", "--type", "container", "--format", "{{.Id}} {{.State.Running}} {{.State.FinishedAt}}"}, ids...)...)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(states) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[1] != "false" {
			continue
		}
		since, err := time.Parse(time.RFC3339Nano, fields[2])
		if err != nil {
			return nil, fmt.Errorf("docker probe failed: %w", err)
		}
		stopped[fields[0]] = since
	}
	return stopped, nil
}

// dockerRun returns what docker printed, also when it failed: inspecting several
// containers fails as a whole when one is gone, but still prints the others.
func dockerRun(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	path, err := exec.LookPath("docker")
	if err != nil {
		return "", fmt.Errorf("docker is unavailable: %w", err)
	}
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, path, args...) // #nosec G204 -- constant arguments and container IDs that Docker itself listed.
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "HOME=/root"}
	var stdout bytes.Buffer
	writer := &limitedWriter{buffer: &stdout, limit: maxProbeOutput}
	command.Stdout, command.Stderr = writer, io.Discard
	if err := command.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s failed: %w", args[0], err)
	}
	output, err := limitedProbeOutput(writer)
	return string(output), err
}
