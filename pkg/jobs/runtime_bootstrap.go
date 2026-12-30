package jobs

import (
	"context"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kombifyio/homelab/pkg/containerruntime"
)

const (
	// Keep the SSH host-convergence phase inside the five-minute managed
	// rollout observation window. The four-minute bootstrap budget itself
	// reserves one minute for bounded diagnostics and durable terminal-job
	// projection, so a slow target cannot leave the operator at docker_ready
	// until the caller gives up observing the job.
	defaultRuntimeTargetBootstrapTimeout             = 4 * time.Minute
	runtimeTargetBootstrapDiagnosticsReserve         = defaultRuntimeDiagnosticsTimeout + 15*time.Second
	runtimeTargetBootstrapTerminalPersistenceReserve = 20 * time.Second
	defaultRuntimeTargetBootstrapMaxLog              = 12 * 1024
	defaultRuntimeTargetBootstrapDialRetryInterval   = 5 * time.Second
	defaultRuntimeTargetBootstrapRetryInterval       = 10 * time.Second
	defaultRuntimeTargetBootstrapMaxAttempts         = 3

	RuntimeTargetBootstrapReady = "target_bootstrap_ready"
	// RuntimeTargetBootstrapNotApplicable marks a preparation step that has
	// nothing to run rather than one that succeeded. The StackKits v2 line has
	// no governed host preparation, so claiming readiness it never checked
	// would be a false receipt.
	RuntimeTargetBootstrapNotApplicable = "target_bootstrap_not_applicable"
	RuntimeTargetBootstrapUnknown       = "target_bootstrap_failed"
	RuntimeTargetBootstrapSSHNotReady   = "target_bootstrap_ssh_not_ready"
	RuntimeTargetBootstrapSSHAuth       = "target_bootstrap_ssh_auth_failed"
	RuntimeTargetBootstrapSessionLost   = "target_bootstrap_session_lost"
	RuntimeTargetBootstrapAgentFailed   = "target_bootstrap_agent_convergence_failed"
	RuntimeTargetBootstrapDockerFailed  = "target_bootstrap_docker_failed"
	RuntimeTargetBootstrapTimeout       = "target_bootstrap_timeout"
	RuntimeTargetBootstrapCanceled      = "target_bootstrap_canceled"
)

type sshBootstrapDialFunc func(network, addr string, config *ssh.ClientConfig) (*ssh.Client, error)

type SSHRuntimeTargetBootstrapperConfig struct {
	Timeout           time.Duration
	MaxOutputSize     int
	DialRetryInterval time.Duration
	RetryInterval     time.Duration
	MaxAttempts       int
	Now               func() time.Time
	// Dial preserves the explicit injection seam. Nil selects the context-aware,
	// conditionally guarded production connection.
	Dial sshBootstrapDialFunc
	// HostKeys pins the first observed host key per target address and
	// verifies later connections against it. Without a store the connection
	// is refused rather than trusting an unverifiable host.
	HostKeys *RuntimeHostKeyStore
}

type SSHRuntimeTargetBootstrapper struct {
	timeout           time.Duration
	timeoutDefaulted  bool
	maxOutputSize     int
	dialRetryInterval time.Duration
	retryInterval     time.Duration
	maxAttempts       int
	now               func() time.Time
	dialSSH           sshBootstrapDialFunc
	hostKeys          *RuntimeHostKeyStore
}

type RuntimeTargetBootstrapResult struct {
	Status      string                     `json:"status"`
	ReasonCode  string                     `json:"reason_code,omitempty"`
	Message     string                     `json:"message,omitempty"`
	Output      string                     `json:"output,omitempty"`
	Events      []stackKitCLIProgressEvent `json:"events,omitempty"`
	DurationMS  int64                      `json:"duration_ms"`
	Attempts    int                        `json:"attempts,omitempty"`
	AgentStatus string                     `json:"agent_status,omitempty"`
	AgentSHA256 string                     `json:"agent_sha256,omitempty"`
}

// preferExecutedBootstrapProof keeps the receipt of the bootstrap that actually
// ran on the target. The pinned StackKits CLI prep answers a canonical v2
// StackSpec with a bare not-applicable receipt; persisting that over the real
// SSH/Docker bootstrap proof would erase the only evidence of what executed.
func preferExecutedBootstrapProof(executed, prep *RuntimeTargetBootstrapResult) *RuntimeTargetBootstrapResult {
	if prep == nil {
		return executed
	}
	if executed == nil || prep.ReasonCode != RuntimeTargetBootstrapNotApplicable {
		return prep
	}
	merged := *executed
	if note := strings.TrimSpace(prep.Message); note != "" {
		if strings.TrimSpace(merged.Message) != "" {
			merged.Message += "; " + note
		} else {
			merged.Message = note
		}
	}
	return &merged
}

func NewSSHRuntimeTargetBootstrapper(cfg SSHRuntimeTargetBootstrapperConfig) *SSHRuntimeTargetBootstrapper {
	timeout := cfg.Timeout
	timeoutDefaulted := timeout <= 0
	if timeout <= 0 {
		timeout = defaultRuntimeTargetBootstrapTimeout
	}
	maxOutputSize := cfg.MaxOutputSize
	if maxOutputSize <= 0 {
		maxOutputSize = defaultRuntimeTargetBootstrapMaxLog
	}
	dialRetryInterval := cfg.DialRetryInterval
	if dialRetryInterval <= 0 {
		dialRetryInterval = defaultRuntimeTargetBootstrapDialRetryInterval
	}
	retryInterval := cfg.RetryInterval
	if retryInterval <= 0 {
		retryInterval = defaultRuntimeTargetBootstrapRetryInterval
	}
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultRuntimeTargetBootstrapMaxAttempts
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &SSHRuntimeTargetBootstrapper{
		timeout:           timeout,
		timeoutDefaulted:  timeoutDefaulted,
		maxOutputSize:     maxOutputSize,
		dialRetryInterval: dialRetryInterval,
		retryInterval:     retryInterval,
		maxAttempts:       maxAttempts,
		now:               now,
		dialSSH:           cfg.Dial,
		hostKeys:          cfg.HostKeys,
	}
}

func (b *SSHRuntimeTargetBootstrapper) BootstrapRuntimeTarget(ctx context.Context, target *RuntimeActionTarget) (*RuntimeTargetBootstrapResult, error) {
	return b.bootstrapRuntimeTarget(ctx, target, nil)
}

func (b *SSHRuntimeTargetBootstrapper) BootstrapRuntimeTargetWithProgress(ctx context.Context, target *RuntimeActionTarget, progress func(stackKitCLIProgressEvent)) (*RuntimeTargetBootstrapResult, error) {
	return b.bootstrapRuntimeTarget(ctx, target, progress)
}

var runtimeComposePrerequisiteScript = containerruntime.PrepareScript
