package guardexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardlayout"
)

// TerminalSwitchKey is the root-owned host switch in the executor environment
// file. "0" turns container terminal sessions off; anything else, or no line,
// leaves them on. A compromised control plane cannot change this file.
const TerminalSwitchKey = "HOMELAB_GUARD_EXECUTOR_TERMINAL"

// TerminalInstanceEnv carries the terminal unit's instance name (%i).
const TerminalInstanceEnv = "HOMELAB_GUARD_TERMINAL_INSTANCE"

// TerminalSwitchOn reads the switch from the environment file at path. A
// missing file means on; an unreadable one means off.
func TerminalSwitchOn(path string) bool {
	raw, err := os.ReadFile(path) // #nosec G304 -- the root-owned executor environment file.
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	on := true
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		key, value, found := strings.Cut(strings.TrimSpace(scanner.Text()), "=")
		if found && strings.TrimSpace(key) == TerminalSwitchKey {
			on = strings.Trim(strings.TrimSpace(value), `"'`) != "0"
		}
	}
	return on
}

// SetTerminalSwitch rewrites the environment file with the switch on (no line)
// or off (TerminalSwitchKey=0), keeping every other line.
func SetTerminalSwitch(path string, on bool) error {
	raw, err := os.ReadFile(path) // #nosec G304 -- the root-owned executor environment file.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		key, _, found := strings.Cut(strings.TrimSpace(line), "=")
		if line == "" || (found && strings.TrimSpace(key) == TerminalSwitchKey) {
			continue
		}
		kept = append(kept, line)
	}
	if !on {
		kept = append(kept, TerminalSwitchKey+"=0")
	}
	content := strings.Join(kept, "\n")
	if content != "" {
		content += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { // #nosec G301 -- /etc/homelab is root-owned and world-readable by design.
		return err
	}
	return writeFileAtomic(path, []byte(content), 0o600)
}

// SignalTerminalOff asks every running terminal instance to end with
// terminal_off. It signals an instance only through a pidfd opened before the
// instance's start ticks were checked, so a reused PID is never hit. It
// returns how many instances it signaled.
func SignalTerminalOff(recordDir string) int {
	return signalTerminalInstances(terminalRecords{dir: recordDir}, newHostProcs())
}

func signalTerminalInstances(records terminalRecords, procs terminalProcs) int {
	signaled := 0
	for _, rec := range records.all() {
		handle, err := procs.Open(rec.ExecutorPID)
		if err != nil {
			continue
		}
		if stat, err := procs.Stat(rec.ExecutorPID); err == nil && rec.ExecutorStartTicks != 0 && stat.StartTicks == rec.ExecutorStartTicks {
			if handle.Signal(TerminalOffSignal) == nil {
				signaled++
			}
		}
		_ = handle.Close()
	}
	return signaled
}

// RunTerminalReap is the terminal unit's ExecStopPost hook. It reads only its
// own instance's record, ends the exec it names and removes the record. With
// no record (every orderly end) it returns at once, before any engine client
// exists.
func RunTerminalReap(ctx context.Context, instance, recordDir string, log *slog.Logger) error {
	records := terminalRecords{dir: recordDir}
	if _, err := records.read(instance); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	engine, err := newMobyTerminalEngine(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close() }()
	return reapTerminalInstance(ctx, instance, records, engine, newHostProcs(), log)
}

func reapTerminalInstance(ctx context.Context, instance string, records terminalRecords, engine terminalEngine, procs terminalProcs, log *slog.Logger) error {
	rec, err := records.read(instance)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if rec.PID == 0 && rec.ExecID != "" {
		// The instance died between creating the exec and verifying its
		// leader. The engine names the PID; verify it like a fresh leader.
		callCtx, cancel := context.WithTimeout(ctx, terminalEngineCallTimeout)
		rec, err = completeRecordFromEngine(callCtx, rec, engine, procs)
		cancel()
		if err != nil {
			log.Error("guard_terminal_reap_incomplete", "instance", instance, "session_id", rec.SessionID, "error", err.Error())
			return nil
		}
	}
	complete := rec.PID == 0 || killTerminalSession(procs, rec, nil)
	if rec.ExecID != "" {
		// An engine that cannot be asked proves nothing: the record stays.
		callCtx, cancel := context.WithTimeout(ctx, terminalEngineCallTimeout)
		state, err := engine.ExecInspect(callCtx, rec.ExecID)
		cancel()
		if err != nil || state.Running {
			complete = false
		}
	}
	if !complete {
		log.Error("guard_terminal_reap_incomplete", "instance", instance, "session_id", rec.SessionID)
		return nil
	}
	records.remove(instance)
	log.Info("guard_terminal_session_reaped", "instance", instance, "session_id", rec.SessionID)
	return nil
}

func completeRecordFromEngine(ctx context.Context, rec terminalRecord, engine terminalEngine, procs terminalProcs) (terminalRecord, error) {
	state, err := engine.ExecInspect(ctx, rec.ExecID)
	if err != nil {
		return rec, err
	}
	if state.PID <= 0 {
		return rec, nil
	}
	_, initPID, err := engine.Facts(ctx, rec.ContainerID)
	if err != nil {
		return rec, err
	}
	initCgroup, err := procs.Cgroup(initPID)
	if err != nil {
		return rec, err
	}
	handle, err := procs.Open(state.PID)
	if err != nil {
		return rec, err
	}
	defer func() { _ = handle.Close() }()
	stat, err := procs.Stat(state.PID)
	if err != nil {
		return rec, err
	}
	cgroup, err := procs.Cgroup(state.PID)
	if err != nil || stat.Session != state.PID || !sameContainerCgroup(cgroup, initCgroup, rec.ContainerID) {
		return rec, fmt.Errorf("the exec's PID %d is not the container's session leader", state.PID)
	}
	rec.PID, rec.StartTicks, rec.Cgroup = state.PID, stat.StartTicks, cgroup
	return rec, nil
}

// ServeTerminalConnection runs the terminal executor for one connection, the
// one the terminal socket unit passes as stdin.
func ServeTerminalConnection(ctx context.Context, conn net.Conn, opts Options, instance string, terminalOff <-chan os.Signal) error {
	opts.defaults()
	if !ValidTerminalInstance(instance) {
		return fmt.Errorf("the terminal executor needs %s set to its unit instance", TerminalInstanceEnv)
	}
	updater, err := NewUpdaterFromOptions(opts)
	if err != nil {
		return err
	}
	engine, err := newMobyTerminalEngine(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close() }()
	allow := peerPolicy(opts.GuardUser)
	envFile := guardlayout.ExecutorEnvFile
	server := &TerminalServer{
		Admission: TerminalAdmission{
			Pins: func() ([]guardbinding.PinnedKey, error) {
				return guardbinding.ReadPins(filepath.Join(opts.StateDir, guardbinding.PinFile))
			},
			GuardIdentity: func() (guardbinding.GuardIdentity, error) { return guardbinding.ReadGuardIdentity(opts.StateDir) },
			Replay:        &FileReplay{Dir: filepath.Join(opts.StateDir, "admitted")},
			DenyMutations: updater.DenyMutations,
			SwitchOn:      func() bool { return TerminalSwitchOn(envFile) },
		},
		Engine: engine, Procs: newHostProcs(), Records: terminalRecords{dir: TerminalRecordDir}, Instance: instance,
		SwitchOn:   func() bool { return TerminalSwitchOn(envFile) },
		Workspaces: TerminalWorkspaces, DockerGroupID: dockerGroupID(),
		PeerAllowed: func(c net.Conn) bool {
			uid, err := PeerUID(c)
			return err == nil && allow(uid)
		},
		TerminalOff: terminalOff, Log: opts.Log,
	}
	return server.Serve(ctx, conn)
}
