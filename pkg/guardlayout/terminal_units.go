package guardlayout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The terminal executor: the same executable as the privileged executor on
// its own socket, serving only container terminal sessions, at most two at a
// time. Its template carries a non-failing ExecStopPost reaper.
const (
	TerminalSocketUnit     = "homelab-guard-terminal.socket"
	TerminalUnit           = "homelab-guard-terminal@.service"
	TerminalSocketPath     = "/run/homelab-guard-terminal.sock"
	TerminalInstancePrefix = "homelab-guard-terminal@"
)

// Convergence states of the terminal units.
const (
	TerminalUnitsCurrent = "current"
	TerminalUnitsStale   = "stale"
	TerminalUnitsFailed  = "failed"
)

// TerminalSocketText renders the terminal socket only the daemon's group can
// reach. MaxConnections is the host's session cap.
func TerminalSocketText(p UnitParams) string {
	return strings.TrimLeft(fmt.Sprintf(`
[Unit]
Description=kombify Guard terminal executor socket
Documentation=https://docs.kombify.io

[Socket]
ListenStream=%[1]s
SocketMode=0660
SocketUser=root
SocketGroup=%[2]s
Accept=yes
MaxConnections=2
DirectoryMode=0755

[Install]
WantedBy=sockets.target
`, TerminalSocketPath, p.GuardUser), "\n")
}

// TerminalUnitText renders one terminal session's executor instance. It has
// the privileged executor's privilege set with NoNewPrivileges=yes: neither
// terminal-serve nor terminal-reap starts a program (the session's shell is
// started by the container runtime, not by this unit). The reaper runs after every
// instance, whatever ended it; its "-" prefix keeps a reaper failure from
// failing the unit, and it silences its own standard input and output, which
// StandardInput/Output=socket would otherwise point at the daemon's
// connection. No RuntimeDirectory: systemd would delete it whenever one
// instance stops.
func TerminalUnitText(p UnitParams) string {
	return strings.TrimLeft(fmt.Sprintf(`
[Unit]
Description=kombify Guard terminal executor (%%i)
Documentation=https://docs.kombify.io
# Restarting or stopping the Guard ends every terminal session.
PartOf=homelab-agent.service

[Service]
User=root
StandardInput=socket
StandardOutput=socket
StandardError=journal
EnvironmentFile=-%[2]s
Environment=HOMELAB_GUARD_TERMINAL_INSTANCE=%%i
ExecStart=%[1]s guard-executor terminal-serve
ExecStopPost=-%[1]s guard-executor terminal-reap
KillMode=control-group
TimeoutStopSec=10

NoNewPrivileges=yes
PrivateTmp=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectClock=yes
ProtectControlGroups=yes
LockPersonality=yes
RestrictRealtime=yes
SystemCallArchitectures=native
InaccessiblePaths=/var/lib/homelab/guard -%[3]s
`, p.BinaryPath, ExecutorEnvFile, EnrollmentFile), "\n")
}

// TerminalUnitsState reports whether both terminal unit files are exactly the
// running executable's text and the socket is enabled and active.
func TerminalUnitsState(ctx context.Context, opts Options) string {
	opts.defaults()
	if !terminalUnitFilesCurrent(opts) || !terminalSocketRunning(ctx, opts) {
		return TerminalUnitsStale
	}
	return TerminalUnitsCurrent
}

func terminalUnitTexts(opts Options) map[string]string {
	params := UnitParams{BinaryPath: opts.BinaryPath, GuardUser: opts.GuardUser}
	return map[string]string{TerminalSocketUnit: TerminalSocketText(params), TerminalUnit: TerminalUnitText(params)}
}

func terminalUnitFilesCurrent(opts Options) bool {
	for name, text := range terminalUnitTexts(opts) {
		raw, err := os.ReadFile(filepath.Join(opts.path(systemdDir), name)) // #nosec G304 -- fixed systemd unit paths.
		if err != nil || string(raw) != text {
			return false
		}
	}
	return true
}

func terminalSocketRunning(ctx context.Context, opts Options) bool {
	return opts.Runner.Run(ctx, "systemctl", "is-enabled", "--quiet", TerminalSocketUnit) == nil &&
		opts.Runner.Run(ctx, "systemctl", "is-active", "--quiet", TerminalSocketUnit) == nil
}

// ConvergeTerminalUnits writes the terminal units from the running
// executable's constants where they differ, reloads systemd after a change,
// and enables and starts the terminal socket whenever it is not both enabled
// and active, so a failed enable is retried even when the files already
// match. It writes nothing else. The caller decides whether this host may
// converge at all (no open update trial, not in recovery, split layout).
func ConvergeTerminalUnits(ctx context.Context, opts Options) (string, error) {
	opts.defaults()
	changed := false
	for name, text := range terminalUnitTexts(opts) {
		path := filepath.Join(opts.path(systemdDir), name)
		if raw, err := os.ReadFile(path); err == nil && string(raw) == text { // #nosec G304 -- fixed systemd unit paths.
			continue
		}
		if err := writeFile(path, text, 0o644, true); err != nil {
			return TerminalUnitsFailed, fmt.Errorf("write %s: %w", name, err)
		}
		changed = true
	}
	if changed {
		if err := opts.Runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
			return TerminalUnitsFailed, err
		}
	}
	if !terminalSocketRunning(ctx, opts) {
		if err := opts.Runner.Run(ctx, "systemctl", "enable", "--now", TerminalSocketUnit); err != nil {
			return TerminalUnitsFailed, fmt.Errorf("enable %s: %w", TerminalSocketUnit, err)
		}
		if !terminalSocketRunning(ctx, opts) {
			return TerminalUnitsFailed, fmt.Errorf("%s is not active after enabling it", TerminalSocketUnit)
		}
	}
	return TerminalUnitsCurrent, nil
}

// SplitDaemonUnit reports whether the installed Guard daemon unit is the
// privilege-split unit (it runs as the Guard's own user, not root).
func SplitDaemonUnit(opts Options) bool {
	opts.defaults()
	raw, err := os.ReadFile(filepath.Join(opts.path(systemdDir), AgentUnit)) // #nosec G304 -- a fixed systemd unit path.
	if err != nil {
		return false
	}
	text := string(raw)
	return !IsLegacyUnit(text) && unitUser(text) == opts.GuardUser
}

// TerminalUnitsGate is what the executor knows about the host before it may
// converge the terminal units.
type TerminalUnitsGate struct {
	TrialOpen     bool
	DenyMutations bool
	GuardOnly     bool
}

// Refusals of the gate.
const (
	TerminalUnitsRefusedTrial    = "update_trial_open"
	TerminalUnitsRefusedRecovery = "recovery_needed"
	TerminalUnitsRefusedGuard    = "guard_only"
	TerminalUnitsRefusedLayout   = "layout_not_split"
)

// ConvergeTerminalUnitsIfAllowed converges only when no update trial is open
// (a candidate that is later rolled back never writes units), the host is not
// in recovery, it is not a Guard-only substrate, and the daemon runs the
// privilege-split unit. A refusal writes nothing and returns its reason.
func ConvergeTerminalUnitsIfAllowed(ctx context.Context, opts Options, gate TerminalUnitsGate) (state, refusal string, err error) {
	switch {
	case gate.TrialOpen:
		return "", TerminalUnitsRefusedTrial, nil
	case gate.DenyMutations:
		return "", TerminalUnitsRefusedRecovery, nil
	case gate.GuardOnly:
		return "", TerminalUnitsRefusedGuard, nil
	case !SplitDaemonUnit(opts):
		return "", TerminalUnitsRefusedLayout, nil
	}
	state, err = ConvergeTerminalUnits(ctx, opts)
	return state, "", err
}
