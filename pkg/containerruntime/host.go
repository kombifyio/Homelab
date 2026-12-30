package containerruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	engineUnit   = "docker.service"
	socketUnit   = "docker.socket"
	probeTimeout = 5 * time.Second
	// ReceiptPath holds the receipt of the last preparation on the server. It
	// is world-readable and names only packages and apt files.
	ReceiptPath = "/var/lib/kombify/container-runtime-receipt.json"
	// PreparationLock is held while a preparation runs.
	PreparationLock = "/run/homelab-host-preparation.lock"
)

// ErrEngineStopped says that the engine does not clearly run while its socket
// may wait: it is stopped, starts, stops or could not be described. A question
// could start it, so nothing was asked. It is no proof that no container runs.
var ErrEngineStopped = errors.New("the container engine is not running and was not contacted, because a question could start it")

// Host is the place the runtime is measured on. Root is empty on a real server.
type Host struct {
	Root string
	// Show runs `systemctl show` with these arguments.
	Show func(ctx context.Context, args ...string) ([]byte, error)
	// Audit runs `dpkg --audit`, which only reads and prints what is unfinished.
	Audit func(ctx context.Context) ([]byte, error)
	// Look finds an executable.
	Look func(name string) (string, error)
	// Preparing reports a running preparation; nil for the preparation itself.
	Preparing func() bool
}

// Local is this server.
func Local() Host {
	read := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		command := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed executables and constant arguments.
		command.Env = []string{"LC_ALL=C", "PATH=" + os.Getenv("PATH")}
		return command.Output()
	}
	return Host{Look: exec.LookPath, Preparing: Preparing,
		Show: func(ctx context.Context, args ...string) ([]byte, error) {
			return read(ctx, "systemctl", append([]string{"show"}, args...)...)
		},
		Audit: func(ctx context.Context) ([]byte, error) { return read(ctx, "dpkg", "--audit") },
	}
}

type unitState struct{ load, active, file string }

func (h Host) path(name string) string { return filepath.Join(h.Root, name) }

func (h Host) exists(name string) bool {
	_, err := os.Stat(h.path(name))
	return err == nil
}

func (h Host) unit(ctx context.Context, name string) (unitState, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	raw, err := h.Show(ctx, name, "--property=LoadState,ActiveState,UnitFileState")
	if err != nil {
		return unitState{}, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			values[key] = value
		}
	}
	state := unitState{values["LoadState"], values["ActiveState"], values["UnitFileState"]}
	if state.load == "" || state.active == "" {
		return unitState{}, errors.New("the service manager did not describe " + name)
	}
	return state, nil
}

// systemd reports a service manager that could start a stopped engine.
func (h Host) systemd() bool { return h.exists("/run/systemd/system") }

func (u unitState) running() bool { return u.active == "active" || u.active == "reloading" }

// EngineMayBeAsked returns ErrEngineStopped while a question to the engine
// would start it. Every Guard call of the docker CLI or API passes it first.
func (h Host) EngineMayBeAsked(ctx context.Context) error {
	if !h.systemd() {
		return nil
	}
	socket, err := h.unit(ctx, socketUnit)
	if err != nil {
		return errors.Join(ErrEngineStopped, err)
	}
	if socket.active == "inactive" || socket.active == "failed" {
		return nil // Nothing waits for a question.
	}
	engine, err := h.unit(ctx, engineUnit)
	if err != nil {
		return errors.Join(ErrEngineStopped, err)
	}
	if engine.running() {
		return nil
	}
	return ErrEngineStopped
}

// EngineMayBeAsked asks this server.
func EngineMayBeAsked(ctx context.Context) error { return Local().EngineMayBeAsked(ctx) }

var composePlugins = []string{
	"/usr/libexec/docker/cli-plugins", "/usr/lib/docker/cli-plugins", "/usr/local/lib/docker/cli-plugins",
	"/usr/local/libexec/docker/cli-plugins", "/root/.docker/cli-plugins",
}

// Observe measures the runtime from the service manager, dpkg and files alone.
// It never contacts the engine and changes nothing.
func (h Host) Observe(ctx context.Context) Observation {
	out := Observation{Schema: Schema, OtherWorkloads: h.otherWorkloads()}
	for _, folder := range composePlugins {
		if info, err := os.Stat(h.path(folder + "/docker-compose")); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			out.Compose = true
		}
	}
	running := h.Preparing != nil && h.Preparing()
	if running {
		out.State, out.Reason = StateUnknown, ReasonPreparationUnfinished
	} else {
		out.State, out.Reason = h.engine(ctx, &out)
		// Finishing the packages helps neither a blocked engine nor a system
		// that is not prepared at all.
		if out.State != StateUnknown || (out.Reason != ReasonEngineMasked && h.Preparable()) {
			if unfinished, err := h.packagesUnfinished(ctx); err != nil {
				out.State, out.Reason = StateUnknown, ReasonProbeFailed
			} else if unfinished {
				out.State, out.Reason = StateUnknown, ReasonPackagesUnfinished
			}
		}
	}
	if receipt := h.receipt(); receipt.Valid() {
		if receipt.Outcome == OutcomeStarted && !running {
			receipt.Outcome = OutcomeInterrupted
		}
		out.LastPreparation = receipt
	}
	return out.Seal()
}

func (h Host) engine(ctx context.Context, out *Observation) (state, reason string) {
	_, lookErr := h.Look("docker")
	client := lookErr == nil
	if !h.systemd() {
		return StateUnknown, ReasonEngineUnsupported
	}
	engine, err := h.unit(ctx, engineUnit)
	if err != nil {
		return StateUnknown, ReasonProbeFailed
	}
	socket, err := h.unit(ctx, socketUnit)
	if err != nil {
		return StateUnknown, ReasonProbeFailed
	}
	if engine.load == "masked" || socket.load == "masked" {
		return StateUnknown, ReasonEngineMasked
	}
	if engine.load == "not-found" {
		// A client without the engine's own service is another engine (Podman's
		// stand-in, Snap, rootless) or half an installation: not ours to change.
		if client || socket.load != "not-found" || h.otherEngine() || !h.Preparable() {
			return StateUnknown, ReasonEngineUnsupported
		}
		return StateAbsent, ""
	}
	if engine.load != "loaded" {
		return StateUnknown, ReasonProbeFailed
	}
	if !client {
		return StateUnknown, ReasonEngineUnsupported
	}
	if engine.active == "activating" || engine.active == "deactivating" {
		return StateUnknown, ReasonProbeFailed
	}
	out.EngineActive = engine.running()
	out.EngineEnabled = engine.file == "enabled"
	out.SocketActive = socket.active == "active"
	switch {
	case out.EngineActive && out.Compose:
		return StateReady, ""
	case !h.Preparable():
		// Every other state asks for changes, which this system does not get.
		return StateUnknown, ReasonEngineUnsupported
	case !out.EngineActive:
		return StateStopped, ""
	}
	return StateComposeMissing, ""
}

// packagesUnfinished asks dpkg itself: a trigger that still has to run is not
// always in its status file. A system without dpkg has nothing to finish.
func (h Host) packagesUnfinished(ctx context.Context) (bool, error) {
	if _, err := h.Look("dpkg"); err != nil {
		return false, nil
	}
	updates, err := os.ReadDir(h.path("/var/lib/dpkg/updates"))
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if len(updates) > 0 {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	report, err := h.Audit(ctx)
	if strings.TrimSpace(string(report)) != "" {
		return true, nil
	}
	return false, err
}

// Preparable says that the fixed preparation knows this system; the measured
// state and the offered capability both follow it. A hypervisor's own host runs
// its guests, never a container engine.
func (h Host) Preparable() bool {
	_, err := h.Look("apt-get")
	return err == nil && !h.exists("/etc/pve")
}

func (h Host) otherEngine() bool {
	if h.exists("/snap/bin/docker") || h.exists("/var/lib/docker") {
		return true
	}
	rootless, _ := filepath.Glob(h.path("/run/user/*/docker.sock"))
	return len(rootless) > 0
}

func (h Host) otherWorkloads() OtherWorkloads {
	return OtherWorkloads{
		VirtualMachines: h.virtualMachines(),
		Podman:          h.podman(),
		LXC:             h.anyEntry("/var/lib/lxc", "/var/lib/lxd/containers", "/var/lib/incus/containers", "/var/snap/lxd/common/lxd/containers"),
		NetworkBridge:   h.networkBridge(),
	}
}

func (h Host) podman() string {
	if _, err := h.Look("podman"); err == nil {
		return SignPresent
	}
	return h.anyEntry("/var/lib/containers/storage")
}

// anyEntry is present when one of the folders holds something, absent when none
// exists or all are empty, and unknown when one cannot be read.
func (h Host) anyEntry(folders ...string) string {
	sign := SignAbsent
	for _, folder := range folders {
		entries, err := os.ReadDir(h.path(folder))
		if err != nil && !os.IsNotExist(err) {
			sign = SignUnknown
		}
		if len(entries) > 0 {
			return SignPresent
		}
	}
	return sign
}

var virtualMachineProcess = regexp.MustCompile(`^(qemu-|kvm$|VBoxHeadless|VirtualBoxVM|vmware-vmx|firecracker|cloud-hyperviso)`)

func (h Host) virtualMachines() string {
	defined, err := filepath.Glob(h.path("/etc/libvirt/qemu/*.xml"))
	if err == nil && len(defined) > 0 {
		return SignPresent
	}
	processes, err := os.ReadDir(h.path("/proc"))
	if err != nil {
		return SignUnknown
	}
	for _, process := range processes {
		name, err := os.ReadFile(h.path(filepath.Join("/proc", process.Name(), "comm")))
		if err == nil && virtualMachineProcess.Match(name) {
			return SignPresent
		}
	}
	return h.anyEntry("/etc/pve/qemu-server")
}

var engineBridge = regexp.MustCompile(`^(docker0|br-[0-9a-f]{12})$`)

func (h Host) networkBridge() string {
	devices, err := os.ReadDir(h.path("/sys/class/net"))
	if err != nil {
		return SignUnknown
	}
	for _, device := range devices {
		if !engineBridge.MatchString(device.Name()) && h.exists(filepath.Join("/sys/class/net", device.Name(), "bridge")) {
			return SignPresent
		}
	}
	return SignAbsent
}

func (h Host) receipt() *Receipt {
	raw, err := os.ReadFile(h.path(ReceiptPath))
	if err != nil || len(raw) > 1<<20 {
		return nil
	}
	var receipt Receipt
	if json.Unmarshal(raw, &receipt) != nil {
		return nil
	}
	return &receipt
}
