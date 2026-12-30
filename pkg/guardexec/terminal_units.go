package guardexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/kombifyio/homelab/pkg/guardlayout"
)

// OpTerminalUnitsConverge writes the terminal executor's socket and unit from
// the running executable's constants and enables the socket. It takes no
// parameters. The daemon sends it when the capability answer reports the
// units stale, and after a failure with a back-off (design 8.2).
const OpTerminalUnitsConverge = "guard.terminal-units.converge"

// TerminalContainerCapability is the executor's marker that a container
// terminal session can open on this host: the terminal units are current,
// the host switch is on, the engine is supported and the layout is split. It
// is internal to the Guard: the daemon advertises guard.terminal.v2 instead
// and never passes this string on.
const TerminalContainerCapability = "guardexec.terminal.container.v1"

// Host switch and engine states in TerminalObservation.
const (
	TerminalSwitchStateOn  = "on"
	TerminalSwitchStateOff = "off"
	// TerminalEngineSupported is a reachable, rootful engine. Anything else
	// (rootless, Podman, no engine reachable) refuses at open with
	// engine_unsupported (design 4.3 step 12).
	TerminalEngineSupported   = "supported"
	TerminalEngineUnsupported = "unsupported"
)

// TerminalObservation is what the capability answer reports about the
// terminal on this host (design 8.2 and 9.3): the units, the root-owned host
// switch, the engine and whether the daemon runs the split unit.
type TerminalObservation struct {
	Units  string `json:"units"`
	Switch string `json:"switch"`
	Engine string `json:"engine"`
	Split  bool   `json:"split"`
	// Recovery, TrialOpen and GuardOnly are the states in which the executor
	// refuses every session and every convergence.
	Recovery  bool `json:"recovery,omitempty"`
	TrialOpen bool `json:"trial,omitempty"`
	GuardOnly bool `json:"guard_only,omitempty"`
}

// Available reports what TerminalContainerCapability stands for: a session
// can open now.
func (o TerminalObservation) Available() bool {
	return o.Units == guardlayout.TerminalUnitsCurrent && o.Switch == TerminalSwitchStateOn &&
		o.Engine == TerminalEngineSupported && o.Split && !o.Recovery && !o.TrialOpen && !o.GuardOnly
}

// TerminalObserver is the privileged side of the terminal observation.
type TerminalObserver interface {
	TerminalObservation(ctx context.Context) TerminalObservation
}

// terminalUnitsFailedFile is the root-only record of the last failed
// convergence. It holds the failure's time; a successful convergence removes
// it.
const terminalUnitsFailedFile = "terminal-units-failed"

// TerminalUnitsResult is the convergence outcome: current, stale or failed.
type TerminalUnitsResult struct {
	State string `json:"state"`
}

// TerminalUnitsBackend is the privileged side of terminal unit convergence.
type TerminalUnitsBackend interface {
	ConvergeTerminalUnits(ctx context.Context) (TerminalUnitsResult, error)
}

func (h *Host) terminalLayout() guardlayout.Options {
	if h.cfg.Layout != nil {
		return *h.cfg.Layout
	}
	return guardlayout.Options{BinaryPath: h.cfg.Updater.cfg.AgentPath, GuardUser: h.cfg.GuardUser}
}

// ConvergeTerminalUnits converges the terminal units when the gate allows
// it (guardlayout.ConvergeTerminalUnitsIfAllowed). A refusal writes nothing;
// the next request tries again.
func (h *Host) ConvergeTerminalUnits(ctx context.Context) (TerminalUnitsResult, error) {
	u := h.cfg.Updater
	_, trialOpen := u.openTrial()
	state, refusal, err := guardlayout.ConvergeTerminalUnitsIfAllowed(ctx, h.terminalLayout(), guardlayout.TerminalUnitsGate{
		TrialOpen: trialOpen, DenyMutations: u.DenyMutations(), GuardOnly: u.cfg.GuardOnly,
	})
	switch {
	case refusal == guardlayout.TerminalUnitsRefusedRecovery:
		return TerminalUnitsResult{}, deny(CodeRecoveryNeeded, "a failed update left no admissible fallback; recover kombify Guard on this host")
	case refusal != "":
		return TerminalUnitsResult{}, deny(CodeNotAllowed, "terminal units do not converge now: %s", refusal)
	case err != nil:
		h.recordTerminalUnitsFailure(true)
		return TerminalUnitsResult{State: state}, deny(CodeFailed, "%v", err)
	}
	h.recordTerminalUnitsFailure(false)
	return TerminalUnitsResult{State: state}, nil
}

func (h *Host) terminalUnitsFailedPath() string {
	return filepath.Join(h.cfg.StateDir, terminalUnitsFailedFile)
}

// recordTerminalUnitsFailure keeps or clears the failed state between
// convergences. A record that cannot be written leaves the units stale,
// which the daemon retries without back-off.
func (h *Host) recordTerminalUnitsFailure(failed bool) {
	if h.cfg.StateDir == "" {
		return
	}
	if !failed {
		_ = os.Remove(h.terminalUnitsFailedPath())
		return
	}
	_ = os.WriteFile(h.terminalUnitsFailedPath(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600) // #nosec G306 -- root-only state directory.
}

// TerminalObservation reads the terminal's state on this host for the
// capability answer. Each part is read fresh; the daemon caches the answer
// for at most a minute.
func (h *Host) TerminalObservation(ctx context.Context) TerminalObservation {
	layout := h.terminalLayout()
	u := h.cfg.Updater
	_, trialOpen := u.openTrial()
	observation := TerminalObservation{
		Units: guardlayout.TerminalUnitsState(ctx, layout), Switch: TerminalSwitchStateOff,
		Engine: TerminalEngineUnsupported, Split: guardlayout.SplitDaemonUnit(layout),
		Recovery: u.DenyMutations(), TrialOpen: trialOpen, GuardOnly: u.cfg.GuardOnly,
	}
	// A recorded failure counts only while the units are not current: units
	// an operator restored (guard layout apply) report current at once.
	if h.cfg.StateDir != "" && observation.Units != guardlayout.TerminalUnitsCurrent {
		if _, err := os.Stat(h.terminalUnitsFailedPath()); !errors.Is(err, os.ErrNotExist) {
			observation.Units = guardlayout.TerminalUnitsFailed
		}
	}
	if TerminalSwitchOn(filepath.Join(layout.Root, guardlayout.ExecutorEnvFile)) {
		observation.Switch = TerminalSwitchStateOn
	}
	if h.terminalEngineSupported(ctx) {
		observation.Engine = TerminalEngineSupported
	}
	return observation
}

// terminalEngineSupported is step 12 of the open: the engine answers on the
// local socket and is not rootless.
func (h *Host) terminalEngineSupported(ctx context.Context) bool {
	if h.cfg.TerminalEngine != nil {
		return h.cfg.TerminalEngine(ctx)
	}
	engine, err := newMobyTerminalEngine(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = engine.Close() }()
	ctx, cancel := context.WithTimeout(ctx, terminalEngineCallTimeout)
	defer cancel()
	rootless, err := engine.Rootless(ctx)
	return err == nil && !rootless
}
