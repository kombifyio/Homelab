package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/secrets"
)

const (
	// MaxReadOnlyOutputBytes bounds what one read-only observation may return.
	MaxReadOnlyOutputBytes = 4 << 20
	// hostSecurityHelpTimeout bounds the capability probe.
	hostSecurityHelpTimeout = 15 * time.Second
)

// ErrStackKitRuntimeUnavailable means no pinned StackKits runtime is installed
// or its pin no longer resolves; the Guard reports it as an observation gap,
// never as a finding about the host.
var ErrStackKitRuntimeUnavailable = errors.New("the pinned StackKits runtime is not available")

// ReadOnlyRun is one fixed, read-only StackKits CLI invocation. The caller
// builds Args from constants; nothing in it comes from a request.
type ReadOnlyRun struct {
	// Dir is the working directory; empty selects the system temp directory.
	Dir     string
	Args    []string
	Timeout time.Duration
	// Undoes marks the one run that brings an application back: a stopping
	// Guard waits for it as for an application update.
	Undoes bool
	// Continues marks a run that finishes work on the home in Dir, which may
	// have been interrupted by an update of this Guard.
	Continues bool
}

// ReadOnlyResult is the bounded, redacted outcome of a ReadOnlyRun.
type ReadOnlyResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   string
	// ReleaseVersion is the pinned StackKits release that answered.
	ReleaseVersion string
}

// RunReadOnly executes the admitted, pinned StackKits CLI with a fixed argument
// vector and the same child environment as a typed command. It exists for the
// Guard's own observations (host security verify, backup status), which are not
// typed commands: they carry no stack input and never mutate.
func (executor *StackKitExecutor) RunReadOnly(ctx context.Context, run ReadOnlyRun) (ReadOnlyResult, error) {
	if executor == nil || !executor.Available() {
		return ReadOnlyResult{}, ErrStackKitRuntimeUnavailable
	}
	executor.mu.RLock()
	muReadLocked := true
	defer func() {
		if muReadLocked {
			executor.mu.RUnlock()
		}
	}()
	timeout := run.Timeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	if run.Undoes {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM)
		defer stop()
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	unlock, err := executor.lockRuntime(runCtx, false)
	if err != nil {
		return ReadOnlyResult{}, err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if errors.Is(err, stackkitrelease.ErrPreRenamePublicPin) {
		unlock()
		unlock = nil
		muReadLocked = false
		executor.mu.RUnlock()
		if _, migErr := executor.resolveInstalledRelease(runCtx); migErr != nil {
			return ReadOnlyResult{}, fmt.Errorf("%w: %v", ErrStackKitRuntimeUnavailable, migErr)
		}
		executor.mu.RLock()
		muReadLocked = true
		unlock, err = executor.lockRuntime(runCtx, false)
		if err != nil {
			return ReadOnlyResult{}, err
		}
		release, err = executor.releaseCache().ResolvePin(executor.pinPath)
	}
	if err != nil {
		return ReadOnlyResult{}, fmt.Errorf("%w: %v", ErrStackKitRuntimeUnavailable, err)
	}
	dir := strings.TrimSpace(run.Dir)
	if dir == "" {
		dir = os.TempDir()
	}
	if run.Continues && stackKitReadsCurrentOperationsDigest(release.Receipt().Version) {
		if err := executor.refreshOperationsExecutableDigest(dir); err != nil {
			return ReadOnlyResult{}, err
		}
	}
	run.Dir = dir
	return runInstalledReadOnly(runCtx, release, run, timeout)
}

// runInstalledReadOnly runs the release. Its caller holds the runtime.
func runInstalledReadOnly(ctx context.Context, release stackkitrelease.Release, run ReadOnlyRun, timeout time.Duration) (ReadOnlyResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout := newBoundedStackKitBuffer(MaxReadOnlyOutputBytes)
	stderr := newBoundedStackKitBuffer(64 << 10)
	process := newStackKitProcess(runCtx, release.BinaryPath(), run.Args...)
	if run.Undoes {
		configureTerminatingStackKitProcess(process, applicationUpdateRollbackGrace)
	}
	process.Dir = run.Dir
	process.Env = stackKitChildEnvironment(os.Environ())
	// An observation never wakes a stopped engine, whatever the release asks. A
	// run that finishes approved work on the home may need the engine.
	if !run.Continues && !run.Undoes {
		if err := containerruntime.KeepEngineAsleep(runCtx, process); err != nil {
			return ReadOnlyResult{}, err
		}
	}
	process.Stdout = stdout
	process.Stderr = io.Writer(stderr)
	result := ReadOnlyResult{ReleaseVersion: release.Receipt().Version}
	runErr := process.Run()
	if runCtx.Err() != nil {
		return result, fmt.Errorf("StackKits observation timed out after %s: %w", timeout, runCtx.Err())
	}
	result.ExitCode = exitCode(runErr)
	if runErr != nil && result.ExitCode == 1 && process.ProcessState == nil {
		return result, fmt.Errorf("StackKits observation did not start: %w", runErr)
	}
	result.Stdout = []byte(secrets.Redact(stdout.String()))
	result.Stderr = secrets.Redact(stderr.String())
	return result, nil
}

var (
	driveUseHelpLine  = regexp.MustCompile(`(?m)^\s+use\s`)
	driveSyncHelpLine = regexp.MustCompile(`(?m)^\s+sync\s`)
)

// drivesSupported reports whether the pinned release ships `stackkit drive`,
// decided by the CLI's own command list, never by a version guess. Capabilities
// are restated with every control poll, so one answer per release is kept; a
// probe that could not run is not an answer.
func (executor *StackKitExecutor) drivesSupported(release string) bool {
	return executor.releaseHelpShows(&executor.driveSupport, release, []string{"drive", "--help"}, driveUseHelpLine, driveSyncHelpLine)
}

var agentLinkAttemptHelpLine = regexp.MustCompile(`(?m)^\s+--attempt\s`)

// agentLinkAttemptsSupported reports whether the pinned release answers a
// numbered agent link attempt, decided and kept like drivesSupported.
func (executor *StackKitExecutor) agentLinkAttemptsSupported(release string) bool {
	return executor.releaseHelpShows(&executor.agentLinkAttempts, release, []string{"identity", "agent-link", "install", "--help"}, agentLinkAttemptHelpLine)
}

func (executor *StackKitExecutor) releaseHelpShows(answers *sync.Map, release string, args []string, lines ...*regexp.Regexp) bool {
	if known, ok := answers.Load(release); ok {
		return known.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
	defer cancel()
	result, err := executor.RunReadOnly(ctx, ReadOnlyRun{Args: args, Timeout: hostSecurityHelpTimeout})
	if err != nil {
		return false
	}
	supported := result.ExitCode == 0
	for _, line := range lines {
		supported = supported && line.Match(result.Stdout)
	}
	answers.Store(release, supported)
	return supported
}

var hostSecurityHelpLine = regexp.MustCompile(`(?m)^\s+security\s`)

// HostSecuritySupported reports whether the pinned StackKits release ships
// `stackkit host security`. Older releases do not, which the Guard reports as
// an unsupported observation rather than a failure: it is decided by what the
// CLI's own command list says, never by a version guess. known is false when
// the CLI did not answer.
func (executor *StackKitExecutor) HostSecuritySupported(ctx context.Context) (supported, known bool) {
	result, err := executor.RunReadOnly(ctx, ReadOnlyRun{Args: []string{"host", "--help"}, Timeout: hostSecurityHelpTimeout})
	if err != nil || result.ExitCode != 0 {
		return false, false
	}
	return hostSecurityHelpLine.Match(result.Stdout), true
}

// PinnedBinarySHA256 is the digest of the installed StackKits CLI as its pin
// names it, or "" without a readable pin. Every run of the CLI checks it.
func (executor *StackKitExecutor) PinnedBinarySHA256() string {
	if executor == nil || !executor.Available() {
		return ""
	}
	pin, err := stackkitrelease.LoadPin(executor.pinPath)
	if err != nil {
		return ""
	}
	return pin.BinarySHA256
}

// InstalledCommand is the path of the installed StackKits CLI for a unit that
// root runs: the release the pin names, with its bytes checked, at a path that
// only root can change and that no link leads elsewhere.
func (executor *StackKitExecutor) InstalledCommand(ctx context.Context) (string, error) {
	release, err := executor.resolveInstalledRelease(ctx)
	if err != nil {
		return "", err
	}
	return rootOnlyCommand(release)
}

// RootOnlyChanges reports a file or folder that belongs to root and that no group
// and nobody else can change.
func RootOnlyChanges(info os.FileInfo) bool {
	uid, _, ok := fileOwner(info)
	return ok && uid == 0 && info.Mode()&0o022 == 0
}

func rootOnlyCommand(release stackkitrelease.Release) (string, error) {
	command := release.BinaryPath()
	if !filepath.IsAbs(command) || filepath.Clean(command) != command {
		return "", errors.New("the installed StackKits command has no plain path")
	}
	for step := command; ; step = filepath.Dir(step) {
		info, err := os.Lstat(step)
		if err != nil {
			return "", err
		}
		if step == command && (!info.Mode().IsRegular() || info.Mode()&0o111 == 0) || step != command && !info.IsDir() {
			return "", fmt.Errorf("%s is not a plain file or folder", step)
		}
		if !RootOnlyChanges(info) {
			return "", fmt.Errorf("not root alone can change %s", step)
		}
		if filepath.Dir(step) == step {
			return command, nil
		}
	}
}

// HoldNetworkRebind is InstalledCommand for the network watcher. It asks that
// command whether it has the one the watcher runs, and keeps the installed
// release as it is until the caller calls release.
func (executor *StackKitExecutor) HoldNetworkRebind(ctx context.Context) (command string, supported bool, release func(), err error) {
	// Brings an old pin into its current form, which needs the runtime alone.
	if _, err := executor.resolveInstalledRelease(ctx); err != nil {
		return "", false, nil, err
	}
	executor.mu.RLock()
	lockCtx, cancel := context.WithTimeout(ctx, hostSecurityHelpTimeout)
	defer cancel()
	unlock, err := executor.lockRuntime(lockCtx, false)
	if err != nil {
		executor.mu.RUnlock()
		return "", false, nil, err
	}
	release = func() {
		unlock()
		executor.mu.RUnlock()
	}
	installed, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if err == nil {
		command, err = rootOnlyCommand(installed)
	}
	var result ReadOnlyResult
	if err == nil {
		result, err = runInstalledReadOnly(ctx, installed, ReadOnlyRun{Args: []string{"network", "rebind", "--help"}, Dir: os.TempDir()}, hostSecurityHelpTimeout)
	}
	if err != nil {
		release()
		return "", false, nil, err
	}
	supported = result.ExitCode == 0 && bytes.Contains(result.Stdout, []byte("--auto")) && bytes.Contains(result.Stdout, []byte("--yes"))
	return command, supported, release, nil
}

var backupEnsureHelpLine = regexp.MustCompile(`(?m)^\s+ensure\s`)

// BackupEnsureSupported reports whether the pinned StackKits release ships
// `stackkit backup ensure`. Older releases know the backup but not
// this command, which is no failed setup.
func (executor *StackKitExecutor) BackupEnsureSupported(ctx context.Context) bool {
	result, err := executor.RunReadOnly(ctx, ReadOnlyRun{Args: []string{"backup", "--help"}, Timeout: hostSecurityHelpTimeout})
	return err == nil && result.ExitCode == 0 && backupEnsureHelpLine.Match(result.Stdout)
}

var connectorHelpLine = regexp.MustCompile(`(?m)^\s+connector\s`)

// ConnectorSupported reports whether the pinned StackKits release ships
// `stackkit connector`, by the CLI's own command list. known is false when the
// CLI did not answer.
func (executor *StackKitExecutor) ConnectorSupported(ctx context.Context) (supported, known bool) {
	result, err := executor.RunReadOnly(ctx, ReadOnlyRun{Args: []string{"--help"}, Timeout: hostSecurityHelpTimeout})
	if err != nil || result.ExitCode != 0 {
		return false, false
	}
	return connectorHelpLine.Match(result.Stdout), true
}
