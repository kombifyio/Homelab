package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const (
	StackKitAgentCapability = "stackkit"
	stackKitReleasePinEnv   = "HOMELAB_STACKKIT_RELEASE_PIN"
	stackKitReleaseCacheEnv = "HOMELAB_STACKKIT_RELEASE_CACHE"
	// defaultStackKitPersistentReleaseCache lies outside the runtime tree a
	// replacement deletes; guardlayout writes the same path into executor.env.
	defaultStackKitPersistentReleaseCache = "/var/lib/homelab/.stackkit/releases"
	stackKitCommandResultVersion          = "stackkit.command-result/v1"
	stackKitRolloutEventVersion           = "stackkit.rollout-event/v1"
	defaultStackKitCommandTimeout         = 30 * time.Minute
	// stackKitTerminationGrace is the time a cancelled CLI has to undo a pause.
	stackKitTerminationGrace = 20 * time.Second
	// applicationUpdateRollbackGrace lets a cancelled application update copy the
	// retained data back and start the prior release. It is the longest the CLI
	// reserves for that (databaseMoveRecovery).
	applicationUpdateRollbackGrace = 30 * time.Minute
	// ownApplicationTrialRemovalGrace lets a cancelled trial remove what it
	// started. It is the longest the CLI reserves for that.
	ownApplicationTrialRemovalGrace = 2 * time.Minute
	maxStackKitCommandOutputBytes   = 16 << 20
	maxStackKitCommandEventBytes    = 16 << 20
	maxStackKitCommandEventLine     = 1 << 20
	maxStackKitCommandEventCount    = 10_000
	maxStackKitInventoryBytes       = 2 << 20
	stackKitOutputTruncationMessage = "\n<output truncated by Homelab Runtime agent>"
	// stackKitAdvancedTrustBundlePath is the workspace-relative file the
	// agent hands to `stackkit advanced trust import --bundle`; the CLI reads
	// the bundle from a file only. It is removed after the command.
	stackKitAdvancedTrustBundlePath = ".stackkit/homelab-advanced-trust-bundle.json"
	// stackKitAgentLinkRequestPath is the workspace-relative file the agent
	// hands to `stackkit identity agent-link install --file`; it holds only
	// public values and is removed after the command.
	stackKitAgentLinkRequestPath = ".stackkit/agent-link-request.json"
)

var stackKitTargetReleasePattern = regexp.MustCompile(
	`^(latest|v[0-9]+\.[0-9]+\.[0-9]+(?:-(?:beta|edge)\.[0-9]+)?|channel:(?:stable|beta|edge))$`,
)

var stackKitExpectedSpecHashPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var stackKitServiceKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var stackKitAddressPrefixPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// StackKitExecutor is the agent-side adapter for the typed StackKitCommand
// seam. It resolves the local immutable release pin on every operation and
// never accepts an executable, argv, environment, or shell fragment from Core.
type StackKitExecutor struct {
	pinPath                  string
	cacheRoot                string
	candidateAdmission       func(stackkitrelease.Pin) error
	automaticAdmission       AutomaticUpdateAdmission
	preinstalledManifestPath string
	// commandDir receives a link to each host command the runtime tree
	// carries (stackkit_command_links.go); empty links nothing.
	commandDir string
	// operationsPath is the operations executable this Guard installed; empty
	// leaves the Inventory's digest alone (stackkit_operations_digest.go).
	operationsPath string
	// silenceLimit overrides stackKitApplySilenceLimit; zero keeps the default.
	silenceLimit time.Duration
	// driveSupport remembers per release whether it ships `stackkit drive`.
	driveSupport sync.Map
	// agentLinkAttempts remembers per release whether its agent link answers
	// numbered attempts.
	agentLinkAttempts sync.Map
	mu                sync.RWMutex
}

// NewStackKitExecutorFromEnv creates a lazy executor. Missing configuration is
// reported when a command arrives, so agents that do not advertise the
// "stackkit" command class can still start.
func NewStackKitExecutorFromEnv() *StackKitExecutor {
	return NewStackKitExecutorFromConfig(os.Getenv(stackKitReleasePinEnv), os.Getenv(stackKitReleaseCacheEnv))
}

// NewStackKitExecutorFromConfig accepts only host-owned runtime configuration.
// The privileged Guard uses its own EnvironmentFile, never request fields.
func NewStackKitExecutorFromConfig(pinPath, cacheRoot string) *StackKitExecutor {
	pinPath = strings.TrimSpace(pinPath)
	cacheRoot = strings.TrimSpace(cacheRoot)
	if runtime.GOOS == "linux" {
		if pinPath == "" {
			pinPath = "/app/.stackkit/stackkits-release-pin.json"
		}
		if cacheRoot == "" {
			cacheRoot = defaultStackKitPersistentReleaseCache
		}
	}
	return &StackKitExecutor{
		pinPath:                  pinPath,
		cacheRoot:                cacheRoot,
		preinstalledManifestPath: defaultStackKitPreinstalledManifest(),
	}
}

// AutomaticUpdateAdmission verifies the installed runtime for updates nobody
// approves one by one. With announce the answer goes into a heartbeat, a hint
// that may rest on what an earlier pass read of files that did not change;
// before an update runs, every file is read.
type AutomaticUpdateAdmission func(ctx context.Context, release stackkitrelease.Release, announce bool) error

// WithRuntimeAdmission returns a separate executor with the privileged host's
// verifiers. A plain executor cannot admit candidates or unattended updates.
func (executor *StackKitExecutor) WithRuntimeAdmission(candidate func(stackkitrelease.Pin) error, automatic AutomaticUpdateAdmission) *StackKitExecutor {
	return &StackKitExecutor{
		pinPath: executor.pinPath, cacheRoot: executor.cacheRoot,
		preinstalledManifestPath: executor.preinstalledManifestPath, silenceLimit: executor.silenceLimit,
		commandDir:         executor.commandDir,
		operationsPath:     executor.operationsPath,
		candidateAdmission: candidate, automaticAdmission: automatic,
	}
}

func (executor *StackKitExecutor) admitAutomaticUpdate(ctx context.Context, release stackkitrelease.Release, announce bool) error {
	if executor.automaticAdmission == nil {
		return fmt.Errorf("automatic application updates require signed installed runtime evidence")
	}
	return executor.automaticAdmission(ctx, release, announce)
}

func (executor *StackKitExecutor) releaseCache() stackkitrelease.Cache {
	return stackkitrelease.Cache{Root: executor.cacheRoot, CandidateAdmission: executor.candidateAdmission}
}
func (executor *StackKitExecutor) Available() bool {
	return executor != nil && executor.pinPath != "" && executor.cacheRoot != ""
}

const (
	// stackKitCommandDeadlineEnv tells the CLI when an Advanced change or drill must have
	// answered (StackKits docs/ARCHITECTURE.md, "Interruption").
	stackKitCommandDeadlineEnv = "STACKKIT_COMMAND_DEADLINE"
	stackKitAnswerReserve      = time.Minute
)

// ReleasePin returns the exact release this executor resolved, so a local
// command the Guard builds itself carries the same pin a dispatched command
// would. It is host-owned configuration, never a request field.
func (executor *StackKitExecutor) ReleasePin() (*agentpb.StackKitReleasePin, error) {
	if !executor.Available() {
		return nil, fmt.Errorf("the pinned StackKits release is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
	defer cancel()
	release, err := executor.resolveInstalledRelease(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve pinned StackKits release: %w", err)
	}
	receipt := release.Receipt()
	return &agentpb.StackKitReleasePin{
		Version: receipt.Version, PlatformOs: receipt.Platform.OS, PlatformArch: receipt.Platform.Arch,
		ArchiveSha256: receipt.ArchiveSHA256, ReleaseIndexSha256: receipt.IndexSHA256,
	}, nil
}

func (executor *StackKitExecutor) Validate() error {
	if !executor.Available() {
		return fmt.Errorf("StackKits runtime is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
	defer cancel()
	_, err := executor.resolveInstalledRelease(ctx)
	return err
}

func (executor *StackKitExecutor) validate() error {
	if !executor.Available() {
		return fmt.Errorf("StackKits runtime is not configured")
	}
	_, err := executor.releaseCache().ResolvePin(executor.pinPath)
	return err
}

// The privileged executor reads only this host-configured public key custody;
// a command or JWS never supplies its verifier key or a key URL.
func rilPurposeKeyFile() string {
	if path := strings.TrimSpace(os.Getenv("HOMELAB_RIL_PURPOSE_KEYS_FILE")); path != "" {
		return path
	}
	return "/etc/homelab/ril-purpose-keys.json"
}

// Execute validates one typed command, revalidates its exact published
// release, executes the fixed operation, and returns bounded/redacted
// command-result and rollout-event data.
func (executor *StackKitExecutor) Execute(ctx context.Context, command *agentpb.StackKitCommand) *agentpb.StackKitResult {
	return executor.execute(ctx, command, nil)
}

// ExecuteStreaming executes the same closed typed command while forwarding
// redacted progress and stderr records as they are produced.
func (executor *StackKitExecutor) ExecuteStreaming(ctx context.Context, command *agentpb.StackKitCommand, sink func(*agentpb.LogEntry)) *agentpb.StackKitResult {
	return executor.execute(ctx, command, sink)
}
