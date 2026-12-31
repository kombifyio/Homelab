package guardexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardlayout"
	"github.com/kombifyio/homelab/pkg/guardrelease"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	maxProbeOutput   = 4 << 20
	maxManifestProbe = 1 << 20
	probeTimeout     = 15 * time.Second
	// An optional measurement must not consume the heartbeat's full budget.
	supportTimeout = 2 * time.Second
	// maxRuntimeBundle bounds a StackKits runtime bundle the daemon hands over.
	maxRuntimeBundle int64 = 4 << 30
)

// dockerProbes are the complete set of container probes. The executor builds the
// argv; a caller selects only the kind.
var dockerProbes = map[string][]string{
	DockerProbeVersion:    {"version", "--format", "{{.Server.Version}}"},
	DockerProbeContainers: {"ps", "--all", "--no-trunc", "--format", "{{json .}}"},
	DockerProbeStats:      {"stats", "--no-stream", "--no-trunc", "--format", "{{json .}}"},
}

// HostConfig wires the privileged backend.
type HostConfig struct {
	StackKit *agentpkg.StackKitExecutor
	Updater  *Updater
	// StateDir is the root-only executor state directory.
	StateDir string
	// HandoffDir is the daemon-writable directory the executor reads from.
	HandoffDir string
	// ManifestPaths are the only files probe.file may read.
	ManifestPaths []string
	// GuardUser is the daemon's system user, for the terminal unit text.
	GuardUser string
	// CommandDir receives a link to each host command the runtime tree
	// carries (kombify-connect); empty links nothing.
	CommandDir string
	// Layout overrides the terminal unit paths and systemd runner (tests).
	Layout *guardlayout.Options
	// TerminalEngine overrides the engine check of the terminal observation
	// (tests); nil asks the local engine.
	TerminalEngine func(context.Context) bool
}

// Host is the privileged Backend: it applies the allowlisted operations with
// root's authority, using the same typed StackKits executor the Guard used to run
// in-process.
type Host struct {
	cfg      HostConfig
	observer *Observer
}

// NewHost returns the privileged backend.
func NewHost(cfg HostConfig) (*Host, error) {
	if cfg.StackKit == nil || cfg.Updater == nil || cfg.StateDir == "" || cfg.HandoffDir == "" {
		return nil, errors.New("the privileged backend needs a StackKits executor, an updater and its directories")
	}
	host := &Host{cfg: cfg}
	host.cfg.StackKit = cfg.StackKit.WithRuntimeAdmission(host.admitInstalledCandidate, host.admitAutomaticUpdate).WithCommandLinks(cfg.CommandDir).WithOperationsPath(cfg.Updater.cfg.OperationsPath)
	host.observer = NewObserver(host.cfg.StackKit)
	host.observer.supportFile = filepath.Join(cfg.StateDir, hostSecuritySupportFile)
	host.observer.setupFile = filepath.Join(cfg.StateDir, "backup-setup.json")
	host.observer.lookFile = filepath.Join(cfg.StateDir, "backup-look.json")
	host.observer.watchFile = filepath.Join(cfg.StateDir, "network-watch-repair.json")
	host.observer.mayChange = func() bool {
		_, trialOpen := host.cfg.Updater.openTrial()
		return !trialOpen && !host.DenyMutations()
	}
	return host, nil
}

// Execute runs one typed command. The observer reports the started process group.
func (h *Host) Execute(ctx context.Context, command *agentpb.StackKitCommand, observe func(ProcessRef), sink func(*agentpb.LogEntry)) *agentpb.StackKitResult {
	ctx = agentpkg.WithProcessObserver(ctx, func(ref agentpkg.ProcessRef) {
		if observe != nil {
			observe(ProcessRef{PID: ref.PID, PGID: ref.PGID, StartTicks: ref.StartTicks})
		}
	})
	ctx = withAuthenticatedSplitGuardContext(ctx, command.Operation)
	if stackkitcommand.IsMutatingCommand(command) {
		h.keepSSHDFolder()
	}
	result := h.cfg.StackKit.ExecuteStreaming(ctx, command, sink)
	if ctx.Value(controlPlaneCommand{}) != nil {
		if folder := agentpkg.ProvenPersonalHome(command, result); folder != "" {
			h.servePersonalHome(ctx, folder)
		}
	}
	return result
}

// keepSSHDFolder creates the folder sshd needs before it reads its own
// settings. Ubuntu creates it with the first SSH connection only, and StackKits
// up to v0.72.63 fails every Apply and update of a home that had none since its
// start. It starts nothing.
func (h *Host) keepSSHDFolder() {
	if _, err := os.Stat("/usr/sbin/sshd"); err != nil {
		return
	}
	if err := os.MkdirAll("/run/sshd", 0o755); err != nil { // #nosec G301 -- sshd's own folder, the mode Ubuntu gives it.
		slog.Warn("sshd_folder_missing", "error", err)
	}
}

func withAuthenticatedSplitGuardContext(ctx context.Context, operation agentpb.StackKitOperation) context.Context {
	if ctx.Value(controlPlaneCommand{}) == nil {
		return ctx
	}
	switch {
	case stackkitcommand.IsApplicationConnectorOperation(operation):
		return agentpkg.WithConnectorExecutor(ctx)
	case operation == agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL:
		return agentpkg.WithAgentLinkExecutor(ctx)
	case operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:
		return agentpkg.WithRuntimePrepareExecutor(ctx)
	default:
		return ctx
	}
}

// controlPlaneCommand marks a command whose control-plane signature the server
// verified against a pinned key. Only such a command says that the home joined
// kombify; the daemon's own observations change nothing on the host. A RIL
// command is not marked: it runs while the applied profile is in use.
type controlPlaneCommand struct{}

// servePersonalHome lets the governed service actions reach a home in a
// person's own folder: the applied profile StackKits records only for a
// root-owned folder, and the key refresh that has to read that folder. The home
// itself is fine either way; without them those actions stay refused.
func (h *Host) servePersonalHome(ctx context.Context, folder string) {
	err := nodeproof.PublishPersonalHome(ctx, folder)
	// A candidate that may still be rolled back, or a Guard whose update failed
	// without a fallback, writes no unit; the next proof of the home does.
	if _, trialOpen := h.cfg.Updater.openTrial(); err == nil && !trialOpen && !h.DenyMutations() {
		err = guardlayout.ConvergeRILKeysUnit(ctx, h.terminalLayout())
	}
	if err != nil {
		slog.Warn("personal_home_profile_pending", "error", err.Error())
	}
}

// HostSecurityVerify observes the host baseline through the pinned StackKits CLI.
func (h *Host) HostSecurityVerify(ctx context.Context) (Observation, error) {
	return h.observer.HostSecurityVerify(ctx)
}

// BackupStatus observes the local backup repository through the pinned CLI.
func (h *Host) BackupStatus(ctx context.Context, params BackupStatusParams) (Observation, error) {
	return h.observer.BackupStatus(ctx, params)
}

// ConnectorStatus observes the kombify connector through the pinned CLI.
func (h *Host) ConnectorStatus(ctx context.Context) (Observation, error) {
	return h.observer.ConnectorStatus(ctx)
}

// HouseholdList observes the household identities through the pinned CLI.
func (h *Host) HouseholdList(ctx context.Context) (Observation, error) {
	return h.observer.HouseholdList(ctx)
}

// ResumeIdentityRuntime cleans up after an interrupted recovery command.
func (h *Host) ResumeIdentityRuntime(ctx context.Context) (Observation, error) {
	return h.observer.ResumeIdentityRuntime(ctx)
}

// InterruptedBackups reads which backups keep applications stopped.
func (h *Host) InterruptedBackups(ctx context.Context, operationID string) (BackupInterruption, error) {
	return h.observer.InterruptedBackups(ctx, operationID)
}

// ResumeBackup finishes one interrupted backup.
func (h *Host) ResumeBackup(ctx context.Context, operationID string) (BackupInterruption, error) {
	return h.observer.ResumeBackup(ctx, operationID)
}

// InstalledUpdateSupport reports the Guard version admitted by the release verifier.
func (h *Host) InstalledUpdateSupport(ctx context.Context) (*stackkitcommand.InstalledUpdateSupport, error) {
	ctx, cancel := context.WithTimeout(ctx, supportTimeout)
	defer cancel()
	p, err := h.cfg.StackKit.InstalledUpdateSupport(ctx)
	if err != nil {
		return nil, err
	}
	p.GuardVersion = h.cfg.Updater.cfg.CurrentVersion
	return p, nil
}

// Capabilities reports what this executor may do on the host and what the
// installed StackKits release allows, by their names on the socket. This
// measurement alone decides; the daemon only passes it on (relayed).
func (h *Host) Capabilities(ctx context.Context) []string {
	// Reserve time for returning the usual capabilities even when the
	// optional tree measurement exhausts the probe budget on a slow disk.
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	capabilities := h.cfg.StackKit.HostMaintenanceCapabilities()
	for _, capability := range observedCapabilities {
		if capability.available(h.observer, ctx) {
			capabilities = append(capabilities, capability.name)
		}
	}
	for _, capability := range h.cfg.StackKit.ReleaseCapabilities(ctx) {
		capabilities = append(capabilities, capability.SocketName())
	}
	if powerEnabled() {
		capabilities = append(capabilities, PowerCapability)
	}
	return capabilities
}

// RuntimeDescribe reports the installed StackKits runtime, migrating its
// pre-rename public pin in place once if the installed artifact is valid.
func (h *Host) RuntimeDescribe(context.Context) (RuntimeDescription, error) {
	description := RuntimeDescription{Available: h.cfg.StackKit.Available()}
	if !description.Available {
		return description, nil
	}
	var markerErr error
	description.InstalledDigest, markerErr = h.cfg.StackKit.InstalledRuntimeBundleDigest()
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return description, markerErr
	}
	if evidence, err := h.cfg.StackKit.ConfirmInstalledRuntime(); err == nil {
		description.Valid = true
		description.Version, description.ArchiveSHA256 = evidence.Version, evidence.SHA256
		description.IndexSHA256, description.PlatformOS, description.PlatformArch = evidence.IndexSHA256, evidence.OS, evidence.Arch
	}
	if h.cfg.StackKit.RuntimePresent() && (!description.Valid || description.InstalledDigest == "") {
		description.Damaged = h.cfg.StackKit.DamagedRuntimeRelease()
	}
	return description, nil
}

// RuntimePreflight checks only configured root-owned policy and runtime paths.
// RuntimeDescribe may migrate the installed public pin. Preflight never runs
// a downloaded candidate or bypasses the install boundary.
func (h *Host) RuntimePreflight(ctx context.Context, params RuntimeInstallParams) (RuntimeAdmission, error) {
	manifest, err := h.runtimeManifest(params)
	if err != nil {
		return RuntimeAdmission{}, err
	}
	if manifest == nil {
		return RuntimeAdmission{}, nil
	}
	identity, _ := manifest.StackKits.ForArch(h.cfg.Updater.cfg.GOARCH)
	raw, _ := json.Marshal(struct {
		Version string
		Runtime *guardrelease.StackKitsRuntime
	}{manifest.Version, manifest.StackKits})
	result := RuntimeAdmission{Signed: true, Version: manifest.StackKits.Version, IdentitySHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), Runtime: identity}
	if err := ctx.Err(); err != nil {
		return RuntimeAdmission{}, err
	}
	if description, err := h.RuntimeDescribe(ctx); err != nil {
		return RuntimeAdmission{}, err
	} else if description.Valid {
		result.InstalledCurrent = stackKitsInstalledCheck(manifest.StackKits.Version, identity, h.cfg.StackKit.RuntimeRoot())(h.cfg.StackKit.RuntimeRoot()) == nil
	}
	return result, nil
}

// RuntimeInstall copies the handed-over bundle into a file only root can reach,
// checks its digest against the one the caller named, and installs it. The
// daemon cannot change the bytes after the digest check.
func (h *Host) RuntimeInstall(ctx context.Context, params RuntimeInstallParams) (RuntimeEvidence, error) {
	if len(params.SHA256) != sha256.Size*2 {
		return RuntimeEvidence{}, deny(CodeInvalidRequest, "a sha256 is required")
	}
	if err := os.MkdirAll(h.cfg.StateDir, 0o700); err != nil {
		return RuntimeEvidence{}, err
	}
	agentpkg.RemoveAbandonedRuntimeFiles(h.cfg.StateDir, "runtime-install-*")
	workDir, err := os.MkdirTemp(h.cfg.StateDir, "runtime-install-*")
	if err != nil {
		return RuntimeEvidence{}, err
	}
	defer agentpkg.HoldRuntimeFiles(workDir)()
	defer func() { _ = os.RemoveAll(workDir) }()
	private := filepath.Join(workDir, "bundle.tar.gz")
	digest, _, err := copyHandoff(h.cfg.HandoffDir, params.BundleFile, private, maxRuntimeBundle)
	if err != nil {
		return RuntimeEvidence{}, err
	}
	if digest != strings.ToLower(params.SHA256) {
		return RuntimeEvidence{}, deny(CodeBindingMismatch, "the bundle does not match the digest the daemon named")
	}
	check, err := h.runtimeCheck(params)
	if err != nil {
		return RuntimeEvidence{}, err
	}
	result, err := h.cfg.StackKit.InstallRuntimeBundleCheckedContext(ctx, private, digest, check)
	if err != nil {
		return RuntimeEvidence{}, err
	}
	return RuntimeEvidence{Version: result.Version, SHA256: result.SHA256}, nil
}

// runtimeCheck authenticates the executables of a StackKits runtime bundle
// before anything from it is activated. The bundle comes from the unprivileged
// daemon and its `stackkit` and `stackkit-server` will run as root, so their
// digests must be the ones a verified, signed release manifest names. A host
// explicitly configured for unsigned local builds skips the check.
func (h *Host) runtimeManifest(params RuntimeInstallParams) (*guardrelease.Manifest, error) {
	if params.ManifestFile == "" && params.ManifestBundleFile == "" {
		if h.cfg.Updater.AllowsUnsigned() {
			return nil, nil
		}
		return nil, deny(guardrelease.CodeEvidenceMissing, "the StackKits runtime has no signed release evidence and this host admits only signed releases")
	}
	manifest, err := h.cfg.Updater.AuthenticateManifest(params.ManifestFile, params.ManifestBundleFile)
	if err != nil {
		return nil, err
	}
	want := manifest.StackKits
	if want == nil {
		return nil, deny(guardrelease.CodeEvidenceMissing, "the signed release names no StackKits runtime")
	}
	identity, ok := want.ForArch(h.cfg.Updater.cfg.GOARCH)
	if !ok {
		return nil, deny(guardrelease.CodeNotInManifest, "the signed release names no StackKits runtime for %s", h.cfg.Updater.cfg.GOARCH)
	}
	if identity.BundleSHA256 == "" {
		return nil, deny(guardrelease.CodeEvidenceMissing, "the signed release names no digest for the whole StackKits runtime bundle")
	}
	h.cfg.Updater.floorMu.Lock()
	floor, floorErr := h.cfg.Updater.loadFloor()
	var policy *guardrelease.Denial
	if floorErr == nil {
		policy = h.cfg.Updater.platformDenial(manifest, floor)
	}
	h.cfg.Updater.floorMu.Unlock()
	if floorErr != nil {
		return nil, floorErr
	}
	if policy != nil {
		return nil, asDenial(policy)
	}
	if want.Candidate == nil {
		if params.CandidateIntent != nil || params.CandidateAdmission != nil {
			return nil, deny(CodeBindingMismatch, "public runtime cannot carry internal candidate admission")
		}
		return manifest, nil
	}
	if params.CandidateIntent == nil || params.CandidateAdmission == nil {
		return nil, deny(CodeBindingMismatch, "internal candidate runtime needs signed worker install admission")
	}
	pins, err := guardbinding.ReadPins(filepath.Join(h.cfg.StateDir, guardbinding.PinFile))
	if err != nil {
		return nil, err
	}
	if d := candidateInstallBinding(params, pins, time.Now().UTC()); d != nil {
		return nil, d
	}
	expected, err := manifest.CandidateIntent(h.cfg.Updater.cfg.GOARCH, params.SHA256)
	if err != nil || *params.CandidateIntent != expected {
		return nil, deny(CodeBindingMismatch, "candidate intent differs from authenticated runtime")
	}
	return manifest, nil
}

func (h *Host) runtimeCheck(params RuntimeInstallParams) (func(string) error, error) {
	manifest, err := h.runtimeManifest(params)
	if err != nil || manifest == nil {
		return nil, err
	}
	identity, _ := manifest.StackKits.ForArch(h.cfg.Updater.cfg.GOARCH)
	check := stackKitsStageCheck(manifest.StackKits.Version, identity, h.cfg.StackKit.RuntimeRoot())
	if manifest.StackKits.Candidate == nil {
		return check, nil
	}
	return func(stage string) error {
		if err := check(stage); err != nil {
			return err
		}
		return h.rememberCandidate(params, manifest, stage)
	}, nil
}

// stackKitsStageCheck approves an extracted StackKits runtime only when the
// whole tree is the one the signed release names, not only the executables: root
// reads and runs more than the two binaries (the Advanced operations catalog
// defines the argv passed to the signed `stackkit`), so every file is covered by
// the signed tree digest. The pin must also point into the root-owned runtime
// root.
func stackKitsStageCheck(version string, want guardrelease.StackKitsArchRuntime, runtimeRoot string) func(stageDir string) error {
	return stackKitsTreeCheck(version, want, runtimeRoot, guardrelease.TreeDigest)
}

func stackKitsInstalledCheck(version string, want guardrelease.StackKitsArchRuntime, runtimeRoot string) func(stageDir string) error {
	return stackKitsTreeCheck(version, want, runtimeRoot, guardrelease.InstalledTreeDigest)
}

func stackKitsTreeCheck(version string, want guardrelease.StackKitsArchRuntime, runtimeRoot string, treeDigest func(string) (string, error)) func(stageDir string) error {
	return func(stage string) error {
		tree, err := treeDigest(stage)
		if err != nil || tree != want.BundleSHA256 {
			return deny(CodeBindingMismatch, "the StackKits runtime bundle is not the tree the signed release names")
		}
		for name, expected := range map[string]string{"bin/stackkit": want.BinarySHA256, "bin/stackkit-server": want.ServerSHA256} {
			digest, err := fileDigest(filepath.Join(stage, filepath.FromSlash(name)))
			if err != nil || digest != expected {
				return deny(CodeBindingMismatch, "%s in the StackKits runtime is not the executable the signed release names", name)
			}
		}
		pin, err := stackkitrelease.LoadPin(filepath.Join(stage, "stackkits-release-pin.json"))
		if err != nil || pin.Version != version || pin.ArchiveSHA256 != want.ArchiveSHA256 || pin.BinarySHA256 != want.BinarySHA256 {
			return deny(CodeBindingMismatch, "the StackKits runtime pin is not the release the signed manifest names")
		}
		// The pin must point into the runtime root that only root can write, never
		// to a path the daemon could replace between verification and execution.
		if runtimeRoot == "" || filepath.Clean(pin.BinaryPath) != filepath.Join(runtimeRoot, "bin", "stackkit") {
			return deny(CodeBindingMismatch, "the StackKits runtime pin points outside the runtime root")
		}
		return nil
	}
}

// admitAutomaticUpdate runs under the executor's shared runtime lock. Use
// only root's signed evidence, even on hosts that permit unsigned installs.
// Measure first so the final signature and policy checks use the latest
// committed evidence and never block a revocation on a slow disk.
// A heartbeat only announces the result: it asks every half minute, and reading
// some hundred megabytes each time kept a small home server busy for good and
// never fit the time of a slow one.
func (h *Host) admitAutomaticUpdate(ctx context.Context, release stackkitrelease.Release, announce bool) error {
	root := h.cfg.StackKit.RuntimeRoot()
	pin := release.Receipt()
	if !filepath.IsAbs(root) || release.BinaryPath() != filepath.Join(root, "bin", "stackkit") ||
		pin.SchemaVersion != stackkitrelease.PinSchemaVersion || pin.Candidate != nil ||
		filepath.Clean(release.ReceiptPath()) != filepath.Join(root, "stackkits-release-pin.json") {
		return deny(CodeBindingMismatch, "automatic application updates require the installed public StackKits pin")
	}
	measure := guardrelease.MeasureInstalledTree
	if announce {
		measure = h.measureRememberedTree
	}
	tree, err := measure(ctx, root)
	if err != nil {
		return deny(CodeBindingMismatch, "cannot verify the installed StackKits runtime tree")
	}
	u := h.cfg.Updater
	u.floorMu.Lock()
	defer u.floorMu.Unlock()
	unlock, err := u.lockReleaseState(false)
	if err != nil {
		return err
	}
	defer unlock()
	raw, err := readBounded(u.path(manifestFile), maxManifestFile)
	if err != nil {
		return deny(guardrelease.CodeEvidenceMissing, "the installed release manifest is unavailable")
	}
	bundle, err := readBounded(u.path(manifestBundle), maxBundleFile)
	if err != nil {
		return deny(guardrelease.CodeEvidenceMissing, "the installed release signature is unavailable")
	}
	manifest, floor, err := u.acceptManifest(raw, bundle)
	if err != nil {
		return err
	}
	if policy := u.platformDenial(manifest, floor); policy != nil {
		return asDenial(policy)
	}
	if order, ok := guardrelease.CompareVersions(u.cfg.CurrentVersion, manifest.Version); !ok || order != 0 {
		return deny(CodeBindingMismatch, "the signed release does not match the running Guard version")
	}
	runtime := manifest.StackKits
	if runtime == nil || runtime.Candidate != nil || runtime.Version != pin.Version ||
		pin.Platform.OS != u.cfg.GOOS || pin.Platform.Arch != u.cfg.GOARCH {
		return deny(CodeBindingMismatch, "the signed release does not name this installed public StackKits runtime")
	}
	identity, ok := runtime.ForArch(u.cfg.GOARCH)
	if !ok || identity.BundleSHA256 == "" || identity.ArchiveSHA256 != pin.ArchiveSHA256 {
		return deny(CodeBindingMismatch, "the signed release does not identify this StackKits bundle")
	}
	if tree.BinarySHA256 == "" || tree.ServerSHA256 == "" ||
		tree.BundleSHA256 != identity.BundleSHA256 || tree.BinarySHA256 != identity.BinarySHA256 ||
		tree.ServerSHA256 != identity.ServerSHA256 {
		return deny(CodeBindingMismatch, "the installed StackKits tree or executables differ from the signed release")
	}
	return ctx.Err()
}

const (
	treeMemoryFile = "installed-runtime-tree.json"
	maxTreeMemory  = 16 << 20
)

// measureRememberedTree keeps the memory of the tree in the root-only state
// directory. Without it, or when it cannot be written, the next pass reads all
// files again.
func (h *Host) measureRememberedTree(ctx context.Context, root string) (guardrelease.RuntimeTree, error) {
	path := filepath.Join(h.cfg.StateDir, treeMemoryFile)
	var memory guardrelease.TreeMemory
	if raw, err := readBounded(path, maxTreeMemory); err == nil && json.Unmarshal(raw, &memory) != nil {
		memory = guardrelease.TreeMemory{}
	}
	tree, remember, err := guardrelease.MeasureRememberedTree(ctx, root, memory)
	if remember != nil {
		if raw, encodeErr := json.Marshal(remember); encodeErr == nil {
			if writeErr := writeFileAtomic(path, raw, 0o600); writeErr != nil {
				slog.Debug("guard_tree_memory_not_kept", "error", writeErr.Error())
			}
		}
	}
	return tree, err
}

// ProbeDocker runs one fixed, read-only container probe. The terminal kind
// reads the engine API instead of running the docker CLI.
func (h *Host) ProbeDocker(ctx context.Context, kind string) ([]byte, error) {
	if kind == DockerProbeRuntime {
		// Read from the service manager, dpkg and files; the engine is not contacted.
		return json.Marshal(containerruntime.Local().Observe(ctx))
	}
	if kind == DockerProbeTerminal {
		return h.probeTerminal(ctx)
	}
	if kind == DockerProbeStarts {
		return ContainerStarts(ctx)
	}
	args, ok := dockerProbes[kind]
	if !ok {
		return nil, deny(CodeNotAllowed, "unknown container probe %q", kind)
	}
	path, err := exec.LookPath("docker")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, deny(CodeNotFound, "docker executable is absent")
		}
		return nil, fmt.Errorf("docker is unavailable: %w", err)
	}
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, path, args...) // #nosec G204 -- the argv is a constant of this package selected by a closed kind.
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "HOME=/root"}
	var stdout bytes.Buffer
	writer := &limitedWriter{buffer: &stdout, limit: maxProbeOutput}
	command.Stdout = writer
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("docker probe failed: %w", err)
	}
	return limitedProbeOutput(writer)
}

// ContainerStarts reads one line per container: its full ID, its restart count
// and the time it last started. Docker counts only the restarts its restart
// policy made; a start or restart somebody asked for sets the count back to
// zero. A container that is gone before it is inspected costs only itself.
func ContainerStarts(ctx context.Context) ([]byte, error) {
	listed, err := dockerRun(ctx, probeTimeout, "ps", "--all", "--no-trunc", "--quiet")
	ids := strings.Fields(listed)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	output, err := dockerRun(ctx, probeTimeout, append([]string{"inspect", "--type", "container",
		"--format", "{{.Id}} {{.RestartCount}} {{.State.StartedAt}}"}, ids...)...)
	if output != "" {
		return []byte(output), nil
	}
	return nil, err
}

func limitedProbeOutput(writer *limitedWriter) ([]byte, error) {
	if writer.truncated {
		return nil, deny(CodeProbeTruncated, "docker probe output exceeded its bound")
	}
	return writer.buffer.Bytes(), nil
}

// ProbeFile reads one allowlisted host manifest: a regular file, not a symlink,
// of bounded size. Anything else is refused, so the daemon cannot use the
// executor to read arbitrary root-only files.
func (h *Host) ProbeFile(ctx context.Context, path string) ([]byte, error) {
	clean := filepath.Clean(path)
	allowed := false
	for _, candidate := range h.cfg.ManifestPaths {
		if filepath.Clean(candidate) == clean {
			allowed = true
			break
		}
	}
	// Beside the fixed list, only the manifest of the home this executor finds
	// itself.
	if !allowed && strings.HasSuffix(clean, "/"+nodehome.AccessManifest) {
		content, installed, err := agentpkg.ReadInstalledHomeManifest(ctx, clean, maxManifestProbe)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, deny(CodeNotFound, "the home has no manifest")
		case err != nil:
			return nil, deny(CodeNotAllowed, "the manifest of the home cannot be read safely")
		case installed:
			return content, nil
		}
	}
	if !allowed {
		return nil, deny(CodeNotAllowed, "%s is not a readable host manifest", path)
	}
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return nil, deny(CodeNotFound, "%s does not exist", path)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxManifestProbe {
		return nil, deny(CodeNotAllowed, "%s is not a bounded regular file", path)
	}
	file, err := os.Open(clean) // #nosec G304 -- the path is on the allowlist and was checked not to be a symlink.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, deny(CodeNotAllowed, "%s changed while it was opened", path)
	}
	return io.ReadAll(io.LimitReader(file, maxManifestProbe+1))
}

// UpdatePreflight applies Stage's manifest decisions (signature, freshness,
// floor, platform entry, version policy, downgrade guard, failed-trial
// cooldown) before the daemon downloads the artifact.
func (h *Host) UpdatePreflight(_ context.Context, params UpdatePreflightParams) error {
	return h.cfg.Updater.refuseBeforeDownload(StageParams{ManifestFile: params.ManifestFile, ManifestBundleFile: params.ManifestBundleFile}, params.SHA256)
}

// UpdateStage verifies and stages a signed release.
func (h *Host) UpdateStage(ctx context.Context, params StageParams) (StageResult, error) {
	return h.cfg.Updater.Stage(ctx, params)
}

// UpdateCommit switches to the staged release and starts its trial.
func (h *Host) UpdateCommit(ctx context.Context, params CommitParams) (CommitResult, error) {
	return h.cfg.Updater.Commit(ctx, params)
}

// Status reports the executor's state.
func (h *Host) Status(_ context.Context, syncOperations bool) Status {
	if syncOperations {
		_ = h.cfg.Updater.SyncOperations()
	}
	return h.cfg.Updater.Describe()
}

// DenyMutations reports the recovery flag.
func (h *Host) DenyMutations() bool { return h.cfg.Updater.DenyMutations() }

type limitedWriter struct {
	buffer    *bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buffer.Len() {
		w.truncated = true
	}
	if room := w.limit - w.buffer.Len(); room > 0 {
		if len(p) > room {
			w.buffer.Write(p[:room])
		} else {
			w.buffer.Write(p)
		}
	}
	return len(p), nil
}

// FileReplay records admitted command identities as files in a root-only
// directory, so a replay is refused even after the executor and the daemon
// restart. Old records are pruned; a command authority never outlives them.
type FileReplay struct {
	Dir string
	// Retention is how long a record is kept; zero selects fourteen days.
	Retention time.Duration
	Now       func() time.Time
}

// Claim records the command ID and reports whether it was new.
func (r *FileReplay) Claim(commandID string) (bool, error) {
	if strings.TrimSpace(commandID) == "" {
		return false, errors.New("a command ID is required")
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return false, err
	}
	sum := sha256.Sum256([]byte(commandID))
	path := filepath.Join(r.Dir, hex.EncodeToString(sum[:]))
	claimed, err := claimReplayFile(path)
	if err != nil || !claimed {
		return false, err
	}
	r.prune()
	return true, nil
}

func (r *FileReplay) prune() {
	retention := r.Retention
	if retention <= 0 {
		retention = 14 * 24 * time.Hour
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	entries, err := os.ReadDir(r.Dir)
	if err != nil || len(entries) < 256 {
		return
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > retention {
			_ = os.Remove(filepath.Join(r.Dir, entry.Name()))
		}
	}
}
