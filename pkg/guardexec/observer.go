package guardexec

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	hostSecuritySupportTTL = 5 * time.Minute
	// hostSecuritySupportFile keeps that answer between two requests: the
	// privileged executor is a new process for each.
	hostSecuritySupportFile = "host-security-support.json"
	// backupNotConfigured is the typed answer of a server with an applied home
	// and no backup repository.
	backupNotConfigured = "backup_not_configured"
	// A setup that did not help is tried again after an hour, then after twice
	// the time each, at most once a day.
	backupSetupRetry    = time.Hour
	backupSetupMaxRetry = 24 * time.Hour
	// Each read resolves the plan of the home, which takes a small server a
	// minute or more.
	backupReadTimeout = 3 * time.Minute
)

// Observer makes the Guard's fixed StackKits observations: the host security
// baseline and the backup repository. The privileged executor owns one
// for the split layout; a Guard that still runs as root uses one in process.
type Observer struct {
	stackKit *agentpkg.StackKitExecutor

	mu        sync.Mutex
	supported bool
	at        time.Time
	// supportFile is where the answer of one CLI binary stays; empty keeps it
	// in this process only.
	supportFile string

	setup backupSetup
	// setupFile keeps setup between two processes, because the executor is a new
	// one for every request. Empty keeps it in memory only.
	setupFile string

	look backupLook
	// lookFile keeps look the same way.
	lookFile string
	// watchFile keeps a repair of the network watcher that has not ended.
	watchFile string
	// mayChange is false while this host must not be changed: an update trial is
	// open, or a failed update left no fallback. Nil means no such state exists.
	mayChange func() bool
}

// backupSetup is the last try to set the backup of this server up: when it was,
// how long the next one waits after it and whether it left the server without an
// automatic backup.
type backupSetup struct {
	At     time.Time     `json:"at"`
	Wait   time.Duration `json:"wait"`
	Failed bool          `json:"failed"`
	// Binary is the digest of the CLI that tried. Another one tries at once.
	Binary string `json:"binary,omitempty"`
	// Repair is the backup without a program the Guard began to repair, until
	// the repaired one was read back from systemd.
	Repair backupRepair `json:"repair,omitzero"`
}

// NewObserver returns an observer over the pinned StackKits runtime.
func NewObserver(stackKit *agentpkg.StackKitExecutor) *Observer {
	return &Observer{stackKit: stackKit}
}

// Supported reports whether the pinned StackKits release ships
// `stackkit host security`, cached: the pinned release only changes through a
// runtime install.
func (o *Observer) Supported(ctx context.Context) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.at.IsZero() && time.Since(o.at) < hostSecuritySupportTTL {
		return o.supported
	}
	o.supported = o.measureSupport(ctx)
	o.at = time.Now()
	return o.supported
}

// hostSecuritySupport is the answer of the CLI binary with that digest.
type hostSecuritySupport struct {
	BinarySHA256 string `json:"binary_sha256"`
	Supported    bool   `json:"supported"`
}

func (o *Observer) measureSupport(ctx context.Context) bool {
	binary := o.stackKit.PinnedBinarySHA256()
	if o.supportFile != "" && binary != "" {
		var kept hostSecuritySupport
		if raw, err := readBounded(o.supportFile, 1<<10); err == nil && json.Unmarshal(raw, &kept) == nil && kept.BinarySHA256 == binary {
			return kept.Supported
		}
	}
	supported, known := o.stackKit.HostSecuritySupported(ctx)
	if known && o.supportFile != "" && binary != "" {
		if raw, err := json.Marshal(hostSecuritySupport{BinarySHA256: binary, Supported: supported}); err == nil {
			if err := writeFileAtomic(o.supportFile, raw, 0o600); err != nil {
				slog.Debug("guard_host_security_support_not_kept", "error", err.Error())
			}
		}
	}
	return supported
}

// HostSecurityVerify observes the host baseline. The argument vector is
// constant; the workspace (which decides the site expectations) is added only
// when it exists as a real directory. The freshness budget covers three
// observation cycles, so one missed cycle never turns a pass into unknown.
func (o *Observer) HostSecurityVerify(ctx context.Context) (Observation, error) {
	if !o.Supported(ctx) {
		if !o.stackKit.Available() {
			return Observation{Reason: ReasonRuntimeUnavailable}, nil
		}
		return Observation{Reason: ReasonCLIUnsupported}, nil
	}
	args := []string{"--no-log", "host", "security", "verify", "--mode", "advanced", "--json", "--no-record", "--freshness", "45m"}
	if workspace := agentpkg.HostSecurityWorkspace(); workspace != "" {
		args = append(args, "--chdir", workspace)
	}
	return o.observe(ctx, agentpkg.ReadOnlyRun{Args: args, Timeout: 2 * time.Minute})
}

// lookAtBackup observes the local backup repository. Every server backs itself
// up (D-2026-12-21-17), but only an Apply sets that up, and a home whose last
// Apply is older, or whose description the current release refuses, never gets
// it: it has no repository, or one with old snapshots that nothing runs for. Its
// observation runs the pinned CLI's `backup ensure` first and reports what holds
// afterwards; so it does when an update took the program of the backup away
// (backupProgram). The repository and its snapshots stay, and a schedule the
// owner stopped stays stopped. A readable repository is observed together with the
// backup drive; a release without `stackkit drive` leaves that part out. The
// second result says that the schedule was read and nothing about it is wrong.
func (o *Observer) lookAtBackup(ctx context.Context) (Observation, bool, error) {
	observation, scheduled, err := o.backupStatus(ctx)
	workspace := agentpkg.HostSecurityWorkspace()
	if err != nil || !observation.Supported || observation.ExitCode != 0 || workspace == "" {
		return observation, false, err
	}
	drive, err := o.observe(ctx, agentpkg.ReadOnlyRun{
		Dir: workspace, Args: homeArgs(workspace, "drive", "status", "--json"), Timeout: backupReadTimeout,
	})
	if err == nil && drive.ExitCode == 0 {
		observation.DriveStatus = drive.Stdout
	}
	return observation, scheduled, nil
}

func (o *Observer) backupStatus(ctx context.Context) (observation Observation, scheduled bool, err error) {
	if agentpkg.ObserveStackKitHome(ctx).State == nodehome.StateNone {
		// The folder of a removed home may stay, receipts included.
		return Observation{Reason: ReasonStackNotApplied}, false, nil
	}
	workspace := agentpkg.HostSecurityWorkspace()
	if workspace == "" {
		return Observation{Reason: ReasonWorkspaceUnavailable}, false, nil
	}
	o.refreshOperationsDigest(workspace)
	o.loadBackupSetup()
	run := func(timeout time.Duration, command ...string) (Observation, error) {
		args := append(homeArgs(workspace, "backup"), command...)
		return o.observe(ctx, agentpkg.ReadOnlyRun{Dir: workspace, Args: append(args, "--json"), Timeout: timeout})
	}
	var runFailed bool
	var signed stackkitcommand.SignedBackupSchedule
	missing := func(status Observation) bool {
		if status.ExitCode != 0 {
			reason := stackkitcommand.BackupStatusRefusal(status.Stdout)
			return reason == backupNotConfigured || reason == stackkitcommand.BackupConfigurationStale
		}
		schedule, err := run(backupReadTimeout, "schedule", "status")
		signed = stackkitcommand.ReadSignedBackupSchedule(schedule.Stdout)
		absent := err == nil && schedule.Supported && stackkitcommand.BackupScheduleMissing(status.Stdout, schedule.Stdout, time.Now())
		var open bool
		if open, runFailed = false, false; err == nil && schedule.ExitCode == 0 {
			open, runFailed = stackkitcommand.ScheduledBackup(status.Stdout, schedule.Stdout, time.Now())
		}
		// A backup without a result yet can still fail, so the next question looks.
		scheduled = err == nil && schedule.Supported && schedule.ExitCode == 0 && !absent && !open
		return absent
	}
	status, err := run(backupReadTimeout, "status")
	if err != nil || !status.Supported {
		return status, false, err
	}
	absent, program, repair := missing(status), programPresent, o.keptBackupRepair()
	if status.ExitCode == 0 {
		if signed.State == "disabled" && repair != (backupRepair{}) {
			// The owner stopped it meanwhile. There is nothing left to repair.
			o.recordBackupSetup(false)
			repair = backupRepair{}
		}
		var found backupRepair
		if program, found = o.backupProgram(ctx, workspace, status.Stdout, signed); program == programLost {
			repair = found
		}
	}
	updates, waits := false, false
	if absent || program != programPresent {
		var unread error
		if updates, unread = stackKitUpdateRuns(); unread != nil {
			// No update may be there at all, so this wait can last.
			slog.Warn("backup_setup_waits", "reason", "cannot tell whether an update runs", "error", unread.Error())
			waits = true
		}
	}
	if program == programWaits {
		slog.Warn("backup_program_gone_not_repaired")
		status.BackupSetupFailed = waits || repair != (backupRepair{})
		status.BackupRunFailed = runFailed
		return status, false, nil
	}
	if !absent && program == programPresent {
		if status.ExitCode == 0 {
			// A repair that was cut off after its last step is read back here.
			if repair == (backupRepair{}) || o.backupProgramRestored(ctx, workspace, signed.Program) {
				o.recordBackupSetup(false)
			} else {
				status.BackupSetupFailed = true
			}
		}
		status.BackupRunFailed = runFailed
		return status, scheduled && !status.BackupSetupFailed, nil
	}
	due := false
	if (o.mayChange == nil || o.mayChange()) && !updates && o.stackKit.BackupEnsureSupported(ctx) {
		var unkept error
		if due, unkept = o.backupSetupDue(repair); unkept != nil {
			slog.Warn("backup_setup_waits", "reason", "the repair cannot be recorded", "error", unkept.Error())
			waits = true
		}
	}
	if due {
		if program == programLost {
			slog.Info("backup_program_gone_repairing")
		}
		setup, setupErr := run(15*time.Minute, "ensure")
		failed := setupErr != nil || setup.ExitCode != 0
		if !failed {
			if status, err = run(backupReadTimeout, "status"); err != nil {
				// The setup itself worked; the next look judges the rest.
				o.mu.Lock()
				defer o.mu.Unlock()
				_ = o.keepBackupSetup(backupSetup{At: o.setup.At, Wait: o.setup.Wait, Binary: o.setup.Binary, Repair: o.setup.Repair})
				return status, false, err
			}
			failed = missing(status) || repair != (backupRepair{}) && !o.backupProgramRestored(ctx, workspace, signed.Program)
		}
		if began, _ := stackKitUpdateRuns(); failed && program == programLost && began {
			// An update that began meanwhile held the home. This try does
			// not hold the next one back.
			o.mu.Lock()
			defer o.mu.Unlock()
			_ = o.keepBackupSetup(backupSetup{Failed: true, Repair: repair})
			slog.Info("backup_program_repair_waits_for_update")
			status.BackupSetupFailed = true
			return status, false, nil
		}
		if retry := o.recordBackupSetup(failed); failed {
			slog.Warn("backup_setup_failed", "exit_code", setup.ExitCode, "retry_in", retry.String(),
				"detail", setup.Stderr[:min(len(setup.Stderr), 512)])
		} else {
			slog.Info("backup_setup_done")
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	// One failure can be another command that holds the home, a rollout for example.
	status.BackupSetupFailed = waits || o.setup.Failed && (o.setup.Wait > backupSetupRetry || o.setup.Repair != (backupRepair{}))
	status.BackupRunFailed = runFailed
	return status, scheduled, nil
}

// loadBackupSetup takes up what an earlier process kept.
func (o *Observer) loadBackupSetup() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.setupFile == "" {
		return
	}
	var kept backupSetup
	if raw, err := readBounded(o.setupFile, 4096); err == nil && json.Unmarshal(raw, &kept) == nil {
		o.setup = kept
	}
}

// keptBackupRepair is the repair that has not been read back yet, if any.
func (o *Observer) keptBackupRepair() backupRepair {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.setup.Repair
}

// keepBackupSetup stores a changed setup for the next process.
func (o *Observer) keepBackupSetup(setup backupSetup) error {
	if o.setup == setup {
		return nil
	}
	o.setup = setup
	if o.setupFile == "" {
		return errors.New("this Guard has no place for the record")
	}
	err := writeJSONAtomic(o.setupFile, setup, 0o600)
	if err != nil {
		slog.Warn("backup_setup_not_kept", "error", err.Error())
	}
	return err
}

// backupSetupDue bounds how often a setup that does not help is tried again with
// the same CLI. A last try in the future comes from a wrong clock and holds
// nothing up. It keeps the repair before the setup begins, so that the next look
// can finish one that was cut off, and starts no repair it could not keep.
func (o *Observer) backupSetupDue(repair backupRepair) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	binary, wait := o.stackKit.PinnedBinarySHA256(), o.setup.Wait
	if binary != o.setup.Binary {
		wait = 0
	}
	if since := time.Since(o.setup.At); since >= 0 && since < wait {
		return false, nil
	}
	before := o.setup
	err := o.keepBackupSetup(backupSetup{
		At: time.Now(), Wait: setupPause(wait), Failed: o.setup.Failed || repair != (backupRepair{}), Binary: binary, Repair: repair,
	})
	if err != nil && repair != (backupRepair{}) {
		o.setup = before
		return false, err
	}
	return true, nil
}

// setupPause is how long the try after the next one waits when this one waited
// for the given time.
func setupPause(wait time.Duration) time.Duration {
	return min(max(2*wait, backupSetupRetry), backupSetupMaxRetry)
}

// recordBackupSetup keeps the result of a setup until the next one, and returns
// how long that one waits. A server whose backup runs starts over.
func (o *Observer) recordBackupSetup(failed bool) time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	if failed {
		_ = o.keepBackupSetup(backupSetup{At: o.setup.At, Wait: o.setup.Wait, Failed: true, Binary: o.setup.Binary, Repair: o.setup.Repair})
	} else {
		_ = o.keepBackupSetup(backupSetup{})
	}
	return o.setup.Wait
}

// ConnectorStatus observes the kombify connector's service. The command belongs
// to the server, not to a home, so it names no workspace. A release without it
// is an observation gap; any other refusal stays a failed observation.
func (o *Observer) ConnectorStatus(ctx context.Context) (Observation, error) {
	observation, err := o.observe(ctx, agentpkg.ReadOnlyRun{Args: []string{"--no-log", "connector", "status", "--json"}, Timeout: time.Minute})
	if err == nil && observation.Supported && observation.ExitCode != 0 {
		if supported, known := o.stackKit.ConnectorSupported(ctx); known && !supported {
			return Observation{Reason: ReasonCLIUnsupported}, nil
		}
	}
	return observation, err
}

// HouseholdList observes the household identities of the node workspace. It
// reads the identity provider through the pinned CLI and changes nothing; the
// reconciliation of an interrupted household mutation is judged from it.
func (o *Observer) HouseholdList(ctx context.Context) (Observation, error) {
	workspace := agentpkg.HostSecurityWorkspace()
	if workspace == "" {
		return Observation{Reason: ReasonWorkspaceUnavailable}, nil
	}
	observation, err := o.observe(ctx, agentpkg.ReadOnlyRun{
		Dir:     workspace,
		Args:    homeArgs(workspace, "user", "list", "--json"),
		Timeout: time.Minute,
	})
	if observation.Supported {
		observation.Workspace = filepath.Clean(workspace)
	}
	return observation, err
}

// ResumeIdentityRuntime runs `stackkit break-glass resume` in the node
// workspace. It is the one invocation here that changes something: it unpauses
// the containers an interrupted recovery command noted, and does nothing
// without that note.
func (o *Observer) ResumeIdentityRuntime(ctx context.Context) (Observation, error) {
	workspace := agentpkg.HostSecurityWorkspace()
	if workspace == "" {
		return Observation{Reason: ReasonWorkspaceUnavailable}, nil
	}
	observation, err := o.observe(ctx, agentpkg.ReadOnlyRun{Dir: workspace, Args: agentpkg.RecoveryResumeArgs(workspace), Timeout: time.Minute})
	// The reconciler decides from the answer alone; the text stays here.
	observation.Stderr = ""
	if observation.Supported {
		observation.Workspace = filepath.Clean(workspace)
	}
	return observation, err
}

// homeArgs addresses one StackKits command to the home in workspace, by the
// StackSpec it was applied from.
func homeArgs(workspace string, command ...string) []string {
	return append([]string{"--no-log", "--chdir", workspace, "--spec", nodehome.AppliedSpecPath(workspace)}, command...)
}

func (o *Observer) observe(ctx context.Context, run agentpkg.ReadOnlyRun) (Observation, error) {
	result, err := o.stackKit.RunReadOnly(ctx, run)
	if errors.Is(err, agentpkg.ErrStackKitRuntimeUnavailable) {
		return Observation{Reason: ReasonRuntimeUnavailable}, nil
	}
	if err != nil {
		return Observation{}, err
	}
	return Observation{Supported: true, ExitCode: result.ExitCode, Stdout: result.Stdout, Stderr: result.Stderr, ReleaseVersion: result.ReleaseVersion}, nil
}
