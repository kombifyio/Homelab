package guardlayout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Default locations of a Guard host.
const (
	DefaultBinaryPath     = "/usr/local/bin/homelab"
	DefaultOperationsPath = "/usr/local/libexec/homelab-stackkit-operations"
	DefaultSocketPath     = "/run/homelab-guard-executor.sock"
	DefaultUser           = "kombify-guard"
	systemdDir            = "/etc/systemd/system"
	enrollmentFile        = EnrollmentFile
	layoutTrialFile       = "layout-trial.json"
)

// Runner runs a host command.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) error {
	path, err := exec.LookPath(name)
	if err != nil {
		return err
	}
	output, err := exec.CommandContext(ctx, path, args...).CombinedOutput() // #nosec G204 -- fixed binaries and arguments built in this package.
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

// Result reports what Apply did.
type Result struct {
	// Migrated is true when an existing root Guard was switched to the layout.
	Migrated bool
	// Switched is true when the daemon unit now describes the split layout.
	Switched bool
	TrialID  string
}

// unitUser is the User= of a systemd unit, "" when it names none.
func unitUser(unit string) string {
	user := ""
	for _, line := range strings.Split(unit, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "User="); ok {
			user = strings.TrimSpace(value)
		}
	}
	return user
}

// IsLegacyUnit reports whether a daemon unit still runs the Guard as root.
func IsLegacyUnit(unit string) bool {
	user := unitUser(unit)
	return user == "" || user == "root"
}

// Apply creates the protected layout and, only after the privileged executor is
// proven reachable, switches the daemon unit to it. Enrollment, identity and the
// journal are kept and re-owned, never recreated. An existing root unit is kept
// as a .legacy copy so the old layout can be restored.
func Apply(ctx context.Context, opts Options) (Result, error) {
	opts.defaults()
	var result Result
	if _, err := os.Stat(opts.path("/run/systemd/system")); err != nil {
		return result, errors.New("the privilege-split layout needs systemd")
	}
	if existing, err := os.ReadFile(filepath.Join(opts.path(systemdDir), AgentUnit)); err == nil { // #nosec G304 -- a fixed systemd unit path.
		// Only the root unit this installer wrote, or an earlier split unit, is
		// replaced. Any other unit (for example the gRPC packaging unit) belongs
		// to someone else.
		if user := unitUser(string(existing)); !IsLegacyUnit(string(existing)) && user != opts.GuardUser {
			return result, fmt.Errorf("%s runs as %q and is not a kombify Guard HTTPS unit this command may replace", AgentUnit, user)
		}
	}
	params := UnitParams{
		BinaryPath: opts.BinaryPath, OperationsPath: opts.OperationsPath, GuardUser: opts.GuardUser,
		SocketPath: opts.SocketPath, NotifyReady: opts.NotifyReady, PowerEnabled: opts.PowerEnabled,
		PowerServices: opts.PowerServices, PowerStorageUnits: opts.PowerStorageUnits,
	}
	if err := ensureUser(ctx, &opts); err != nil {
		return result, err
	}
	uid, gid, err := opts.Lookup(opts.GuardUser)
	if err != nil {
		return result, fmt.Errorf("resolve %s: %w", opts.GuardUser, err)
	}
	if err := prepareExecutorDirectories(&opts); err != nil {
		return result, err
	}
	if err := writeExecutorEnv(ctx, &opts, ExecutorEnvText(params)); err != nil {
		return result, err
	}
	for name, text := range map[string]string{ExecutorSocketUnit: ExecutorSocketText(params), ExecutorUnit: ExecutorUnitText(params), RILKeysUnit: RILKeysUnitText(params), RILKeysTimer: RILKeysTimerText()} {
		if err := writeFile(filepath.Join(opts.path(systemdDir), name), text, 0o644, true); err != nil {
			return result, err
		}
	}
	if err := opts.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return result, err
	}
	if err := opts.Runner.Run(ctx, "systemctl", "enable", "--now", ExecutorSocketUnit); err != nil {
		return result, fmt.Errorf("start the executor socket: %w", err)
	}
	if err := opts.Runner.Run(ctx, "systemctl", "enable", "--now", RILKeysTimer); err != nil {
		opts.Log.Warn("ril_key_refresh_pending", "error", err.Error())
	}
	if opts.VerifyExecutor != nil {
		if err := opts.VerifyExecutor(ctx, opts.SocketPath); err != nil {
			// The old layout stays in charge: nothing the daemon runs under was touched.
			return result, fmt.Errorf("the privileged executor does not answer, keeping the current layout: %w", err)
		}
	}

	agentUnit := filepath.Join(opts.path(systemdDir), AgentUnit)
	unlock, err := lockLayoutState(&opts)
	if err != nil {
		return result, err
	}
	defer unlock()
	existing, readErr := os.ReadFile(agentUnit) // #nosec G304 -- a fixed systemd unit path.
	legacy := readErr == nil && IsLegacyUnit(string(existing))
	if _, err := readLayoutTrial(&opts); err == nil {
		return result, errors.New("a prepared layout trial must be reconciled before another migration")
	} else if !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if !legacy {
		installTerminalUnits(ctx, &opts)
	}
	if readErr == nil && !legacy {
		// A verified split installation already has custody under the daemon.
		// Reapplying executor prerequisites must not start another transfer.
		if err := adoptRootWrittenEnrollment(&opts, uid, gid); err != nil {
			return result, err
		}
		if err := writeFile(agentUnit, AgentUnitText(params), 0o644, true); err != nil {
			return result, err
		}
		if err := opts.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
			return result, errors.Join(err, restoreSplitUnit(ctx, &opts, string(existing)))
		}
		if err := opts.Runner.Run(ctx, "systemctl", "enable", AgentUnit); err != nil {
			return result, errors.Join(err, restoreSplitUnit(ctx, &opts, string(existing)))
		}
		if opts.Activate {
			if err := opts.Runner.Run(ctx, "systemctl", "restart", AgentUnit); err != nil {
				return result, errors.Join(err, restoreSplitUnit(ctx, &opts, string(existing)))
			}
		}
		result.Switched = true
		return result, nil
	}
	trialID := fmt.Sprintf("%d", opts.Now().UnixNano())
	trial, err := captureLayoutTrial(&opts, trialID, uid, gid, params, legacy)
	if err != nil {
		return result, err
	}
	if err := reserveLayoutTrial(&opts, trial); err != nil {
		return result, err
	}
	if legacy {
		result.Migrated = true
		if err := writeFile(agentUnit+LegacyUnitSuffix, string(existing), 0o644, true); err != nil {
			return result, errors.Join(err, discardPreparedTrial(&opts, trial.ID))
		}
	}
	// The root caller must publish the existing non-secret handoff marker
	// before starting its supervisor. Create a missing projection directory
	// only after verification; do not re-own an existing daemon directory.
	if err := os.MkdirAll(opts.path(HandoffDir), 0o700); err != nil {
		rollbackErr := rollbackLayoutLocked(ctx, &opts)
		if rollbackErr == nil {
			rollbackErr = finishLayoutTrialLocked(&opts, trialID)
		}
		return result, errors.Join(err, rollbackErr)
	}
	unlock() // The independent supervisor must acquire this same lifecycle lock.
	switch {
	case legacy && opts.Trial != nil:
		result.TrialID = trialID
		if err := opts.Trial(ctx, result.TrialID); err != nil {
			rollbackErr := rollbackLayout(ctx, &opts)
			if rollbackErr == nil {
				rollbackErr = FinishLayoutTrial(opts, trialID)
			}
			return result, errors.Join(fmt.Errorf("start the layout trial: %w", err), rollbackErr)
		}
		if current, err := os.ReadFile(agentUnit); err == nil {
			result.Switched = !IsLegacyUnit(string(current))
		}
	default:
		// install.sh invokes Apply outside the daemon's service group. A live
		// root daemon always supplies Trial and transfers in its supervisor.
		if err := startLayoutTrial(ctx, &opts, trialID, opts.Activate); err != nil {
			if phase, readErr := LayoutTrialPhase(opts, trialID); readErr == nil && phase == "rolled_back" {
				return result, errors.Join(err, FinishLayoutTrial(opts, trialID))
			}
			return result, err
		}
		result.Switched = true
		if err := CommitLayoutTrial(opts, trialID); err != nil {
			return result, err
		}
		if err := FinishLayoutTrial(opts, trialID); err != nil {
			return result, err
		}
	}
	return result, nil
}

func restoreSplitUnit(ctx context.Context, opts *Options, text string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := writeFile(filepath.Join(opts.path(systemdDir), AgentUnit), text, 0o644, true); err != nil {
		return err
	}
	if err := opts.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if opts.Activate {
		return opts.Runner.Run(ctx, "systemctl", "restart", AgentUnit)
	}
	return nil
}

// RestoreLegacy puts the pre-split daemon unit back and restarts it. The
// supervisor calls it when the new daemon never reported ready.
func RestoreLegacy(ctx context.Context, opts Options) error {
	opts.defaults()
	return restoreLegacy(ctx, &opts)
}

func restoreLegacy(ctx context.Context, opts *Options) error {
	return rollbackLayout(ctx, opts)
}
