package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardlayout"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
)

// errEnrollmentNotHosted: this server belongs to a Homelab without a kombify
// account, or to one on the person's own address.
var errEnrollmentNotHosted = errors.New("this server is not paired with the hosted control plane")

// errHostAuthorityDenied: the hosted control plane rejected this host's RIL
// identity bootstrap with HTTP 403 (for example, an unleased VM).
var errHostAuthorityDenied = errors.New("RIL host authority denied")

const (
	defaultRILBootstrapStateDir = "/var/lib/homelab-guard-executor"
	rilBootstrapBackoffFile     = "ril-host-bootstrap-backoff.json"
	rilBootstrapBaseBackoff     = time.Minute
	rilBootstrapMaxBackoff      = 6 * time.Hour
)

type rilBootstrapBackoffState struct {
	ConsecutiveDenials int       `json:"consecutive_denials"`
	LastDeniedAt       time.Time `json:"last_denied_at"`
	NextAttemptAfter   time.Time `json:"next_attempt_after"`
}

func rilBootstrapBackoffDuration(consecutiveDenials int) time.Duration {
	if consecutiveDenials <= 1 {
		return rilBootstrapBaseBackoff
	}
	delay := rilBootstrapBaseBackoff
	for i := 1; i < consecutiveDenials; i++ {
		if delay >= rilBootstrapMaxBackoff/2 {
			return rilBootstrapMaxBackoff
		}
		delay *= 2
	}
	if delay > rilBootstrapMaxBackoff {
		return rilBootstrapMaxBackoff
	}
	return delay
}

func (s rilBootstrapBackoffState) active(now time.Time) (bool, time.Duration) {
	if s.ConsecutiveDenials <= 0 || s.NextAttemptAfter.IsZero() {
		return false, 0
	}
	remaining := s.NextAttemptAfter.Sub(now)
	maxAllowed := rilBootstrapBackoffDuration(s.ConsecutiveDenials) + time.Minute
	if remaining <= 0 || remaining > maxAllowed {
		return false, 0
	}
	return true, remaining
}

func loadRILBootstrapBackoff(stateDir string) (rilBootstrapBackoffState, bool, error) {
	if stateDir == "" {
		stateDir = defaultRILBootstrapStateDir
	}
	if _, err := os.Lstat(filepath.Join(stateDir, rilBootstrapBackoffFile)); errors.Is(err, os.ErrNotExist) {
		return rilBootstrapBackoffState{}, false, nil
	} else if err != nil {
		return rilBootstrapBackoffState{}, false, err
	}
	root, err := privatefs.Open(stateDir)
	if err != nil {
		return rilBootstrapBackoffState{}, false, err
	}
	defer root.Close()
	raw, err := privatefs.ReadFile(root, rilBootstrapBackoffFile)
	if errors.Is(err, os.ErrNotExist) {
		return rilBootstrapBackoffState{}, false, nil
	}
	if err != nil {
		return rilBootstrapBackoffState{}, false, err
	}
	var state rilBootstrapBackoffState
	if err := json.Unmarshal(raw, &state); err != nil {
		return rilBootstrapBackoffState{}, false, nil
	}
	return state, true, nil
}

func saveRILBootstrapBackoff(stateDir string, state rilBootstrapBackoffState) error {
	if stateDir == "" {
		stateDir = defaultRILBootstrapStateDir
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	root, err := privatefs.Open(stateDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return privatefs.Replace(root, rilBootstrapBackoffFile, encoded, 0o600)
}

func clearRILBootstrapBackoff(stateDir string) error {
	if stateDir == "" {
		stateDir = defaultRILBootstrapStateDir
	}
	if _, err := os.Lstat(filepath.Join(stateDir, rilBootstrapBackoffFile)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	root, err := privatefs.Open(stateDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(rilBootstrapBackoffFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// bootstrapHostedRILWithBackoff runs hosted RIL host-identity bootstrap with
// persistent exponential backoff on HTTP 403 denials so unleased hosts do not
// hammer Gateway on every 20s timer tick while still recovering automatically
// if a lease is later re-established.
//
// Returns readyToRefresh=true only when bootstrap succeeded; non-hosted and
// authority-denied states stay fail-closed (readyToRefresh=false, err=nil).
func bootstrapHostedRILWithBackoff(
	ctx context.Context,
	stateDir string,
	now time.Time,
	log *slog.Logger,
	bootstrap func(context.Context) error,
	disableTimer func(context.Context) error,
) (bool, error) {
	now = now.UTC()
	state, hasState, err := loadRILBootstrapBackoff(stateDir)
	if err != nil {
		return false, err
	}
	if hasState {
		if active, remaining := state.active(now); active {
			log.Debug("ril_keys_bootstrap_backoff_active",
				"consecutive_denials", state.ConsecutiveDenials,
				"next_attempt_after", state.NextAttemptAfter.UTC().Format(time.RFC3339),
				"retry_in_seconds", int64(remaining.Seconds()),
			)
			return false, nil
		}
	}
	err = bootstrap(ctx)
	if err == nil {
		if clearErr := clearRILBootstrapBackoff(stateDir); clearErr != nil {
			log.Warn("ril_keys_bootstrap_backoff_clear_failed", "error", clearErr.Error())
		}
		return true, nil
	}
	if errors.Is(err, errEnrollmentNotHosted) {
		_ = clearRILBootstrapBackoff(stateDir)
		// Nothing to refresh here, so nothing starts this program every few
		// seconds either. A pairing with the hosted control plane starts the
		// timer again.
		log.Info("ril_keys_refresh_not_applicable", "reason", err.Error())
		if disableTimer != nil {
			if disableErr := disableTimer(ctx); disableErr != nil {
				log.Warn("ril_keys_timer_still_running", "error", disableErr.Error())
			}
		}
		return false, nil
	}
	if errors.Is(err, errHostAuthorityDenied) {
		nextConsecutive := state.ConsecutiveDenials + 1
		if !hasState || nextConsecutive < 1 {
			nextConsecutive = 1
		}
		delay := rilBootstrapBackoffDuration(nextConsecutive)
		nextState := rilBootstrapBackoffState{
			ConsecutiveDenials: nextConsecutive,
			LastDeniedAt:       now,
			NextAttemptAfter:   now.Add(delay),
		}
		if saveErr := saveRILBootstrapBackoff(stateDir, nextState); saveErr != nil {
			log.Warn("ril_keys_bootstrap_backoff_save_failed", "error", saveErr.Error())
			return false, saveErr
		}
		log.Warn("ril_keys_bootstrap_authority_denied",
			"consecutive_denials", nextState.ConsecutiveDenials,
			"backoff_seconds", int64(delay.Seconds()),
			"next_attempt_after", nextState.NextAttemptAfter.UTC().Format(time.RFC3339),
			"reason", err.Error(),
		)
		return false, nil
	}
	return false, err
}

// setRILKeysTimer enables or disables the key refresh timer of an installed
// Guard, now and for the next boot. Before the Guard is laid out there is none.
func setRILKeysTimer(ctx context.Context, action string) error {
	if _, err := os.Stat("/etc/systemd/system/" + guardlayout.RILKeysTimer); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return exec.CommandContext(ctx, "systemctl", action, "--now", guardlayout.RILKeysTimer).Run() // #nosec G204 -- fixed action and unit name.
}

// isGuardExecutorMode reports whether the binary was invoked as
// `homelab guard-executor`: the privileged half of kombify Guard.
func isGuardExecutorMode(args []string) bool { return len(args) > 1 && args[1] == "guard-executor" }

// runGuardExecutor runs one of the privileged executor's subcommands:
//
//	serve    handle one connection from the socket unit (stdin is the socket)
//	terminal-serve  handle one container terminal session from the terminal
//	         socket unit (stdin is the socket)
//	terminal-reap  the terminal unit's ExecStopPost hook: end the exec a killed
//	         instance left
//	trial    supervise the first run of an updated Guard (--resume: take over a
//	         trial whose supervisor is gone)
//	trial-recover  the Guard service's recovery hook while an update trial is open
//	layout-trial  supervise the first run of the split layout
//	recover  clear the recovery flag after an operator restored a verified Guard
//	status   print the executor's status as JSON
//	admission-check  --manifest F --bundle F: print, as JSON, whether this host would
//	         admit the release a signed manifest describes (root, read-only)
//	migrate-stackkit-pin  forward-migrate a valid pre-rename public StackKits pin in place
func runGuardExecutor(ctx context.Context, args []string) error {
	if runtime.GOOS != "linux" {
		return errors.New("the privileged executor is only available on Linux")
	}
	if len(args) == 0 {
		return errors.New("usage: homelab guard-executor serve|terminal-serve|terminal-reap|trial|trial-recover|recover|status|admission-check|migrate-stackkit-pin")
	}
	flags := flag.NewFlagSet("homelab guard-executor "+args[0], flag.ContinueOnError)
	opts := guardexec.Options{Version: version}
	flags.StringVar(&opts.StateDir, "state-dir", envDefault("HOMELAB_GUARD_EXECUTOR_STATE_DIR", ""), "root-only executor state directory")
	flags.StringVar(&opts.HandoffDir, "handoff-dir", envDefault("HOMELAB_GUARD_HANDOFF_DIR", ""), "directory shared with the unprivileged daemon")
	flags.StringVar(&opts.AgentPath, "agent-path", envDefault("HOMELAB_AGENT_EXECUTABLE_PATH", ""), "installed Guard executable")
	flags.StringVar(&opts.OperationsPath, "operations-path", envDefault("HOMELAB_OPERATIONS_EXECUTABLE_PATH", ""), "installed StackKits operations executable")
	flags.BoolVar(&opts.GuardOnly, "guard-only", false, "trial: this host updates only the Guard executable (a Proxmox substrate Guard)")
	flags.StringVar(&opts.GuardUser, "guard-user", envDefault("HOMELAB_GUARD_USER", ""), "the daemon's system user")
	trialID := flags.String("id", "", "update trial ID")
	resume := flags.Bool("resume", false, "trial: take over a trial whose supervisor is gone, without restarting the Guard")
	manifestPath := flags.String("manifest", "", "admission-check: signed release manifest (release-manifest.json)")
	bundlePath := flags.String("bundle", "", "admission-check: its Sigstore bundle (release-manifest.sigstore.json)")
	stackKitPin := flags.String("stackkit-pin", envDefault("HOMELAB_STACKKIT_RELEASE_PIN", ""), "StackKits release pin path")
	socket := flags.String("socket", envDefault("HOMELAB_GUARD_EXECUTOR_SOCKET", guardexec.DefaultSocket), "executor socket for status")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	opts.Log = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})).With("service", "homelab-guard-executor", "version", version)
	switch args[0] {
	case "ril-keys-refresh":
		// A host that never applied the hosted profile has nothing to refresh:
		// it dials nothing and the unit ends clean. Every other admission
		// failure still fails the unit.
		if err := nodeproof.RequireHostedProfile(); errors.Is(err, nodeproof.ErrHostedProfileNotApplied) {
			opts.Log.Info("ril_keys_refresh_not_applicable", "reason", "no hosted profile is applied on this host")
			return nil
		} else if err != nil {
			return err
		}
		if _, err := os.Stat("/etc/homelab/ril-hosted-enrollment"); errors.Is(err, os.ErrNotExist) {
			ready, err := bootstrapHostedRILWithBackoff(
				ctx,
				opts.StateDir,
				time.Now(),
				opts.Log,
				bootstrapExistingHostedRIL,
				func(ctx context.Context) error { return setRILKeysTimer(ctx, "disable") },
			)
			if err != nil {
				return err
			}
			if !ready {
				return nil
			}
		} else if err != nil {
			return err
		}
		return nodeproof.RefreshPurposeKeys(ctx, "/etc/homelab")
	case "serve":
		conn, err := guardexec.ConnFromStdin()
		if err != nil {
			return err
		}
		return guardexec.ServeConnection(ctx, conn, opts)
	case "terminal-serve":
		conn, err := guardexec.ConnFromStdin()
		if err != nil {
			return err
		}
		// SIGTERM is a stop of the unit (the daemon stopped or restarted);
		// SIGUSR1 is `homelab guard terminal off`.
		stopCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
		defer stop()
		terminalOff := make(chan os.Signal, 1)
		signal.Notify(terminalOff, guardexec.TerminalOffSignal)
		defer signal.Stop(terminalOff)
		return guardexec.ServeTerminalConnection(stopCtx, conn, opts, os.Getenv(guardexec.TerminalInstanceEnv), terminalOff)
	case "terminal-reap":
		if err := guardexec.QuietStdio(); err != nil {
			return err
		}
		return guardexec.RunTerminalReap(ctx, os.Getenv(guardexec.TerminalInstanceEnv), guardexec.TerminalRecordDir, opts.Log)
	case "trial":
		if *trialID == "" {
			return errors.New("--id is required")
		}
		return guardexec.RunTrial(ctx, opts, *trialID, *resume)
	case "trial-recover":
		return guardexec.RecoverTrial(ctx, opts)
	case "layout-trial":
		if *trialID == "" {
			return errors.New("--id is required")
		}
		return guardexec.RunLayoutTrial(ctx, opts, layoutTrialOptions(opts), *trialID, describeLayoutBudget(opts))
	case "recover":
		return guardexec.Recover(opts)
	case "admission-check":
		decision, err := guardexec.CheckManifestAdmission(opts, *manifestPath, *bundlePath)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(decision)
	case "status":
		var status guardexec.Status
		if err := (&guardexec.Client{Socket: *socket}).CallInto(ctx, guardexec.OpStatus, nil, &status); err != nil {
			return fmt.Errorf("the privileged executor is not reachable: %w", err)
		}
		return json.NewEncoder(os.Stdout).Encode(status)
	case "migrate-stackkit-pin":
		migrateCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return agentpkg.NewStackKitExecutorFromConfig(*stackKitPin, envDefault("HOMELAB_STACKKIT_RELEASE_CACHE", "")).MigrateInstalledPublicPin(migrateCtx)
	default:
		return fmt.Errorf("unknown guard-executor command %q", args[0])
	}
}
