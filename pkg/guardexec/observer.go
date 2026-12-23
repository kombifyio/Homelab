package guardexec

import (
	"context"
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
	// backupNotConfigured is the typed answer of a server with an applied home
	// and no backup repository.
	backupNotConfigured = "backup_not_configured"
	// A setup that did not help is tried again after an hour, then after twice
	// the time each, at most once a day.
	backupSetupRetry    = time.Hour
	backupSetupMaxRetry = 24 * time.Hour
)

// Observer makes the Guard's fixed StackKits observations: the host security
// baseline and the backup repository. The privileged executor owns one
// for the split layout; a Guard that still runs as root uses one in process.
type Observer struct {
	stackKit *agentpkg.StackKitExecutor

	mu        sync.Mutex
	supported bool
	at        time.Time

	// backupSetupAt is the last setup, backupSetupWait how long the next one
	// waits after it and backupSetupFailed whether it left the server without an
	// automatic backup.
	backupSetupAt     time.Time
	backupSetupWait   time.Duration
	backupSetupFailed bool
	// mayChange is false while this host must not be changed: an update trial is
	// open, or a failed update left no fallback. Nil means no such state exists.
	mayChange func() bool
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
	o.supported = o.stackKit.HostSecuritySupported(ctx)
	o.at = time.Now()
	return o.supported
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

// BackupStatus observes the local backup repository. Every server backs itself
// up (D-2026-12-21-17), but only an Apply sets that up, and a home whose last
// Apply is older, or whose description the current release refuses, never gets
// it: it has no repository, or one with old snapshots that nothing runs for. Its
// observation runs the pinned CLI's `backup ensure` first and reports what holds
// afterwards. The repository and its snapshots stay, and a schedule the owner
// stopped stays stopped. A readable repository is observed together with the
// backup drive; a release without `stackkit drive` leaves that part out.
func (o *Observer) BackupStatus(ctx context.Context) (Observation, error) {
	observation, err := o.backupStatus(ctx)
	workspace := agentpkg.HostSecurityWorkspace()
	if err != nil || !observation.Supported || observation.ExitCode != 0 || workspace == "" {
		return observation, err
	}
	drive, err := o.observe(ctx, agentpkg.ReadOnlyRun{
		Dir: workspace, Args: []string{"--no-log", "--chdir", workspace, "drive", "status", "--json"}, Timeout: time.Minute,
	})
	if err == nil && drive.ExitCode == 0 {
		observation.DriveStatus = drive.Stdout
	}
	return observation, nil
}

func (o *Observer) backupStatus(ctx context.Context) (Observation, error) {
	if agentpkg.ObserveStackKitHome(ctx).State == nodehome.StateNone {
		// The folder of a removed home may stay, receipts included.
		return Observation{Reason: ReasonStackNotApplied}, nil
	}
	workspace := agentpkg.HostSecurityWorkspace()
	if workspace == "" {
		return Observation{Reason: ReasonWorkspaceUnavailable}, nil
	}
	run := func(timeout time.Duration, command ...string) (Observation, error) {
		args := append([]string{"--no-log", "--chdir", workspace, "--spec", "stack-spec.yaml", "backup"}, command...)
		return o.observe(ctx, agentpkg.ReadOnlyRun{Dir: workspace, Args: append(args, "--json"), Timeout: timeout})
	}
	missing := func(status Observation) bool {
		if status.ExitCode != 0 {
			reason := stackkitcommand.BackupStatusRefusal(status.Stdout)
			return reason == backupNotConfigured || reason == stackkitcommand.BackupConfigurationStale
		}
		schedule, err := run(time.Minute, "schedule", "status")
		return err == nil && schedule.Supported && stackkitcommand.BackupScheduleMissing(status.Stdout, schedule.Stdout, time.Now())
	}
	status, err := run(3*time.Minute, "status")
	if err != nil || !status.Supported {
		return status, err
	}
	if !missing(status) {
		if status.ExitCode == 0 {
			o.recordBackupSetup(false)
		}
		return status, nil
	}
	if (o.mayChange == nil || o.mayChange()) && o.stackKit.BackupEnsureSupported(ctx) && o.backupSetupDue() {
		setup, setupErr := run(15*time.Minute, "ensure")
		failed := setupErr != nil || setup.ExitCode != 0
		if !failed {
			if status, err = run(3*time.Minute, "status"); err != nil {
				return status, err
			}
			failed = missing(status)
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
	status.BackupSetupFailed = o.backupSetupFailed && o.backupSetupWait > backupSetupRetry
	return status, nil
}

// backupSetupDue bounds how often a setup that does not help is tried again.
func (o *Observer) backupSetupDue() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.backupSetupAt.IsZero() && time.Since(o.backupSetupAt) < o.backupSetupWait {
		return false
	}
	o.backupSetupAt, o.backupSetupWait = time.Now(), min(max(2*o.backupSetupWait, backupSetupRetry), backupSetupMaxRetry)
	return true
}

// recordBackupSetup keeps the result of a setup until the next one, and returns
// how long that one waits. A server whose backup runs starts over.
func (o *Observer) recordBackupSetup(failed bool) time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.backupSetupFailed = failed
	if !failed {
		o.backupSetupAt, o.backupSetupWait = time.Time{}, 0
	}
	return o.backupSetupWait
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
		Args:    []string{"--no-log", "--chdir", workspace, "--spec", "stack-spec.yaml", "user", "list", "--json"},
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
