package guardlayout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// socketRunner is systemd as far as terminal unit convergence sees it: the
// terminal socket is enabled and active only after an enable succeeded.
type socketRunner struct {
	calls      []string
	enabled    bool
	failEnable int // number of enable attempts that fail
}

func (r *socketRunner) Run(_ context.Context, name string, args ...string) error {
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	switch {
	case strings.HasPrefix(call, "systemctl is-enabled"), strings.HasPrefix(call, "systemctl is-active"):
		if !r.enabled {
			return errors.New("inactive")
		}
	case strings.HasPrefix(call, "systemctl enable --now"):
		if r.failEnable > 0 {
			r.failEnable--
			return errors.New("transient failure")
		}
		r.enabled = true
	}
	return nil
}

func (r *socketRunner) count(prefix string) int {
	n := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func terminalOpts(t *testing.T, runner Runner, split bool) Options {
	t.Helper()
	root := t.TempDir()
	unit := "[Service]\nUser=kombify-guard\nExecStart=/usr/local/bin/homelab agent\n"
	if !split {
		unit = "[Service]\nUser=root\nExecStart=/usr/local/bin/homelab agent\n"
	}
	if err := os.MkdirAll(filepath.Join(root, systemdDir), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, systemdDir, AgentUnit), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	return Options{Root: root, Runner: runner, BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard"}
}

// H03 to H08: units converge only through the gate, are written only where
// they differ, reload systemd only after a change, and keep retrying the
// socket enable until the socket is enabled and active.
func TestTerminalUnitsConvergence(t *testing.T) {
	ctx := context.Background()

	for name, gate := range map[string]TerminalUnitsGate{
		"H05 update trial open": {TrialOpen: true},
		"H06 recovery needed":   {DenyMutations: true},
		"H06 Guard-only host":   {GuardOnly: true},
	} {
		runner := &socketRunner{}
		opts := terminalOpts(t, runner, true)
		if _, refusal, err := ConvergeTerminalUnitsIfAllowed(ctx, opts, gate); refusal == "" || err != nil {
			t.Errorf("%s: refusal %q, err %v", name, refusal, err)
		}
		if _, err := os.Stat(filepath.Join(opts.Root, systemdDir, TerminalUnit)); !errors.Is(err, os.ErrNotExist) || len(runner.calls) != 0 {
			t.Errorf("%s: a refused convergence wrote or ran something (%v)", name, runner.calls)
		}
	}
	runner := &socketRunner{}
	legacy := terminalOpts(t, runner, false)
	if _, refusal, _ := ConvergeTerminalUnitsIfAllowed(ctx, legacy, TerminalUnitsGate{}); refusal != TerminalUnitsRefusedLayout {
		t.Errorf("legacy root layout: refusal %q", refusal)
	}

	// H08: a host on the previous release converges in one request.
	runner = &socketRunner{}
	opts := terminalOpts(t, runner, true)
	if TerminalUnitsState(ctx, opts) != TerminalUnitsStale {
		t.Fatal("a host without the units is stale")
	}
	state, refusal, err := ConvergeTerminalUnitsIfAllowed(ctx, opts, TerminalUnitsGate{})
	if state != TerminalUnitsCurrent || refusal != "" || err != nil {
		t.Fatalf("converge: %q %q %v", state, refusal, err)
	}
	for name, want := range map[string]string{TerminalSocketUnit: TerminalSocketText(UnitParams{GuardUser: "kombify-guard"}),
		TerminalUnit: TerminalUnitText(UnitParams{BinaryPath: "/usr/local/bin/homelab"})} {
		raw, err := os.ReadFile(filepath.Join(opts.Root, systemdDir, name)) // #nosec G304 -- a test temp tree.
		if err != nil || string(raw) != want {
			t.Fatalf("%s written as %q, %v", name, raw, err)
		}
	}
	if runner.count("systemctl daemon-reload") != 1 || runner.count("systemctl enable --now "+TerminalSocketUnit) != 1 {
		t.Fatalf("calls %v", runner.calls)
	}

	// H03: already current: no write, no reload, no enable.
	runner.calls = nil
	if state, _, err := ConvergeTerminalUnitsIfAllowed(ctx, opts, TerminalUnitsGate{}); state != TerminalUnitsCurrent || err != nil {
		t.Fatalf("second converge: %q %v", state, err)
	}
	if runner.count("systemctl daemon-reload") != 0 || runner.count("systemctl enable") != 0 {
		t.Fatalf("a current host was touched: %v", runner.calls)
	}

	// H07 and H04: files current but the socket not running; a transient
	// enable failure reports failed, and the next request enables again.
	runner.enabled, runner.failEnable, runner.calls = false, 1, nil
	if TerminalUnitsState(ctx, opts) != TerminalUnitsStale {
		t.Fatal("files current but socket inactive must be stale")
	}
	if state, _, err := ConvergeTerminalUnitsIfAllowed(ctx, opts, TerminalUnitsGate{}); state != TerminalUnitsFailed || err == nil {
		t.Fatalf("failed enable: %q %v", state, err)
	}
	if state, _, err := ConvergeTerminalUnitsIfAllowed(ctx, opts, TerminalUnitsGate{}); state != TerminalUnitsCurrent || err != nil {
		t.Fatalf("retry: %q %v", state, err)
	}
	if runner.count("systemctl daemon-reload") != 0 {
		t.Fatalf("unchanged files must not reload systemd: %v", runner.calls)
	}

	// A unit edited on the host is rewritten.
	if err := os.WriteFile(filepath.Join(opts.Root, systemdDir, TerminalUnit), []byte("[Service]\nExecStart=/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	if state, _, err := ConvergeTerminalUnitsIfAllowed(ctx, opts, TerminalUnitsGate{}); state != TerminalUnitsCurrent || err != nil || runner.count("systemctl daemon-reload") != 1 {
		t.Fatalf("rewrite: %q %v %v", state, err, runner.calls)
	}
}

// The unit text carries what the design requires of the terminal executor.
func TestTerminalUnitText(t *testing.T) {
	socket := TerminalSocketText(UnitParams{GuardUser: "kombify-guard"})
	for _, want := range []string{"ListenStream=" + TerminalSocketPath, "SocketGroup=kombify-guard", "SocketMode=0660",
		"Accept=yes", "MaxConnections=2", "DirectoryMode=0755", "[Install]\nWantedBy=sockets.target"} {
		if !strings.Contains(socket, want) {
			t.Errorf("socket unit lacks %q", want)
		}
	}
	unit := TerminalUnitText(UnitParams{BinaryPath: "/usr/local/bin/homelab"})
	for _, want := range []string{"PartOf=homelab-agent.service", "StandardInput=socket", "StandardOutput=socket",
		"Environment=HOMELAB_GUARD_TERMINAL_INSTANCE=%i", "ExecStart=/usr/local/bin/homelab guard-executor terminal-serve",
		"ExecStopPost=-/usr/local/bin/homelab guard-executor terminal-reap", "KillMode=control-group", "TimeoutStopSec=10",
		"NoNewPrivileges=yes",
		"InaccessiblePaths=/var/lib/homelab/guard -" + EnrollmentFile} {
		if !strings.Contains(unit, want) {
			t.Errorf("terminal unit lacks %q", want)
		}
	}
	if strings.Contains(unit, "RuntimeDirectory") {
		t.Error("the terminal unit must not use RuntimeDirectory: systemd deletes it when one instance stops")
	}
}

// I01: terminal instances are Guard plumbing, never host services; bare
// templates and look-alikes are not instances.
func TestTerminalInstancesAreExecutorInstances(t *testing.T) {
	for unit, want := range map[string]bool{
		"homelab-guard-executor@3-41-0.service":  true,
		"homelab-guard-terminal@7-512-0.service": true,
		"Homelab-Guard-Terminal@1-2-3.service":   true,
		"homelab-guard-terminal@.service":        false,
		"homelab-guard-terminal.socket":          false,
		"homelab-guard-terminalx@1.service":      false,
		"nginx.service":                          false,
	} {
		if got := IsExecutorInstance(unit); got != want {
			t.Errorf("IsExecutorInstance(%q) = %v, want %v", unit, got, want)
		}
	}
}

// unitRunner is systemd with per-unit enablement.
type unitRunner struct {
	calls   []string
	enabled map[string]bool
}

func (r *unitRunner) Run(_ context.Context, name string, args ...string) error {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if name != "systemctl" || len(args) == 0 {
		return nil
	}
	unit := args[len(args)-1]
	switch args[0] {
	case "is-enabled", "is-active":
		if !r.enabled[unit] {
			return errors.New("inactive")
		}
	case "enable":
		if len(args) > 1 && args[1] == "--now" {
			r.enabled[unit] = true
		}
	}
	return nil
}

// Fresh installs (design 8.2): `guard layout apply` writes and enables the
// terminal units on a host without a Guard unit and on a split re-apply. A
// migration from the legacy root layout writes none: the split daemon's
// convergence does, so a migration that rolls back leaves none behind.
func TestApplyInstallsTerminalUnits(t *testing.T) {
	for name, tc := range map[string]struct {
		agentUnit string
		installs  bool
	}{
		"fresh install":    {"", true},
		"split re-apply":   {"[Service]\nUser=kombify-guard\nExecStart=/usr/local/bin/homelab agent\n", true},
		"legacy root unit": {"[Service]\nUser=root\nExecStart=/usr/local/bin/homelab agent\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			root, runner := t.TempDir(), &unitRunner{enabled: map[string]bool{}}
			for _, dir := range []string{"/run/systemd/system", systemdDir} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
					t.Fatal(err)
				}
			}
			if tc.agentUnit != "" {
				if err := os.WriteFile(filepath.Join(root, systemdDir, AgentUnit), []byte(tc.agentUnit), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			uid, gid := os.Getuid(), os.Getgid()
			_, _ = Apply(context.Background(), Options{
				Root: root, Runner: runner, BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard",
				Lookup:       func(string) (int, int, error) { return uid, gid, nil },
				Chown:        func(string, int, int) error { return nil },
				ChownBeneath: func(*os.Root, string, int, int) error { return nil },
			})
			_, socketErr := os.Stat(filepath.Join(root, systemdDir, TerminalSocketUnit))
			_, unitErr := os.Stat(filepath.Join(root, systemdDir, TerminalUnit))
			enabled := runner.enabled[TerminalSocketUnit]
			if got := socketErr == nil && unitErr == nil && enabled; got != tc.installs {
				t.Fatalf("terminal units installed %v (socket %v, unit %v, enabled %v), want %v; calls %v", got, socketErr, unitErr, enabled, tc.installs, runner.calls)
			}
			if !tc.installs && (socketErr == nil || unitErr == nil || enabled) {
				t.Fatalf("a legacy migration wrote terminal units or enabled the socket: %v", runner.calls)
			}
			if tc.installs && TerminalUnitsState(context.Background(), Options{Root: root, Runner: runner, BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard"}) != TerminalUnitsCurrent {
				t.Fatal("the installed units are not the convergence constants")
			}
		})
	}
}
