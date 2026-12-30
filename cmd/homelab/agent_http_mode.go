package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"strings"
	"syscall"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/agent/hostidentity"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// identityMaintenanceInterval paces key-age checks and, for a Guard still on
// the bearer credential, the retry of host-key binding.
const identityMaintenanceInterval = 10 * time.Minute

type currentStackKitCommandRuntime interface {
	EnsureRuntime(context.Context, agentpkg.StackKitRuntimeBootstrapConfig) error
	Execute(context.Context, *agentpb.StackKitCommand) *agentpb.StackKitResult
	FailureResult(*agentpb.StackKitCommand, error) *agentpb.StackKitResult
}

type currentStackKitCommandExecutor struct {
	runtime currentStackKitCommandRuntime
	cfg     agentpkg.StackKitRuntimeBootstrapConfig
	ready   func() bool
	// upgraded runs after the owner-approved governed upgrade succeeded on the
	// installed release it names.
	upgraded func(context.Context, string)
	// started runs before every command that reaches StackKits, ended after it.
	// ended returns the answer that leaves: a command that was killed may have
	// left applications stopped, and its outcome stays open.
	started func(context.Context, *agentpb.StackKitCommand)
	ended   func(context.Context, *agentpb.StackKitCommand, *agentpb.StackKitResult) *agentpb.StackKitResult
}

func (executor currentStackKitCommandExecutor) Execute(ctx context.Context, command *agentpb.StackKitCommand) *agentpb.StackKitResult {
	return executor.ExecuteStreaming(ctx, command, nil)
}

func (executor currentStackKitCommandExecutor) ExecuteStreaming(ctx context.Context, command *agentpb.StackKitCommand, sink func(*agentpb.LogEntry)) *agentpb.StackKitResult {
	// A host read is Guard code with fixed arguments: a fresh server answers it
	// while its StackKits runtime is still being installed.
	hostRead := command != nil && stackkitcommand.IsGuardHostOperation(command.Operation) &&
		!stackkitcommand.IsGuardHostMutation(command.Operation)
	// A server whose installed StackKits is the command's own release runs it
	// right away: a Guard download that still waits or failed does not concern
	// the command, and the switch of the Guard waits for running commands.
	if executor.ready != nil && !hostRead && !executor.ready() && !installedRuntimeMatches(ctx, executor.runtime, command.GetRelease()) {
		return executor.runtime.FailureResult(command, errors.New("runtime convergence is pending; retry after the Guard reports runtime readiness"))
	}
	// An automatic update never waits: StackKits itself says what became of it.
	if !hostRead && !command.GetAutomaticPolicyAuthorized() && agentpkg.HostPreparationRunning() {
		return executor.runtime.FailureResult(command, stackkitcommand.ErrHostPreparation)
	}
	if command == nil || !stackkitcommand.IsGuardHostOperation(command.Operation) {
		if err := executor.runtime.EnsureRuntime(ctx, executor.cfg); err != nil {
			// A candidate upgrade in bounded backoff must not block commands
			// whose exact pinned StackKits release is already validly installed
			// on the node; the executor still verifies the release pin before run.
			if !guardexec.IsRuntimeRetry(err) || !installedRuntimeMatches(ctx, executor.runtime, command.GetRelease()) {
				return executor.runtime.FailureResult(command, fmt.Errorf("converge current StackKits release before command: %w", err))
			}
		}
	}
	if executor.started != nil {
		executor.started(ctx, command)
	}
	var result *agentpb.StackKitResult
	if streaming, ok := executor.runtime.(interface {
		ExecuteStreaming(context.Context, *agentpb.StackKitCommand, func(*agentpb.LogEntry)) *agentpb.StackKitResult
	}); ok {
		result = streaming.ExecuteStreaming(ctx, command, sink)
	} else {
		result = executor.runtime.Execute(ctx, command)
	}
	if executor.upgraded != nil && approvedStackKitsUpgrade(command, result) {
		executor.upgraded(ctx, command.GetRelease().GetVersion())
	}
	if executor.ended != nil {
		result = executor.ended(ctx, command, result)
	}
	return result
}

func installedRuntimeMatches(ctx context.Context, runtime currentStackKitCommandRuntime, pin *agentpb.StackKitReleasePin) bool {
	if pin == nil {
		return false
	}
	matcher, ok := runtime.(interface {
		InstalledRuntimeMatches(context.Context, *agentpb.StackKitReleasePin) bool
	})
	return ok && matcher.InstalledRuntimeMatches(ctx, pin)
}

func runHTTPAgentMode(ctx context.Context, cfg *agentModeConfig, log *slog.Logger) (result error) {
	runCtx, stop := signalContext(ctx)
	defer stop()
	cfg.stateDir = resolveGuardStateDir(cfg.stateDir)
	manager, stateErr := hostidentity.Open(cfg.stateDir)
	if stateErr != nil {
		return fmt.Errorf("admit Guard identity custody: %w", stateErr)
	}
	if manager != nil && strings.TrimSpace(cfg.enrollmentFile) != "" {
		resumeBootstrapEnrollment(runCtx, manager, cfg.enrollmentFile, log)
	}
	if manager != nil && manager.Record().State == hostidentity.StateRevoked {
		// A revoked Guard holds no secrets and starts no work: it finishes
		// destroying them (a restart can interrupt that) and idles until it is
		// paired again.
		decommissionRevokedGuard(manager, cfg, log)
		return holdUntilStopped(runCtx, hostidentity.ErrRevoked, log, cfg.progress)
	}
	if cfg.waitForEnrollment {
		if err := waitForInstanceEnrollment(runCtx, cfg, log); err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			return err
		}
		// Enrollment runs in the installer process. Reload its confirmed record
		// and key instead of writing over it with the pre-enrollment Manager.
		manager, err := hostidentity.Open(cfg.stateDir)
		if err != nil {
			return err
		}
		return runEnrolledHTTPAgentMode(runCtx, stop, cfg, log, manager)
	}
	return runEnrolledHTTPAgentMode(runCtx, stop, cfg, log, manager)
}

func splitNonEmpty(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func firstCLIValue(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

var signalContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
}
