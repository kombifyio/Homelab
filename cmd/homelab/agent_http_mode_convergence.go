package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
)

const stackKitRuntimeConvergenceInterval = 5 * time.Minute
const runtimePackageConvergenceRetryInterval = 15 * time.Second

// runtimePackageConvergenceMaxRetryInterval bounds the backoff of a Guard whose
// runtime packages have not converged yet. It equals the control plane's
// StackKits download budget window (Retry-After 900), so a refused or
// rate-limited node asks at most once per window instead of every 15 s for the
// token lifetime (platform-f4ine: about 33,000 refused downloads from one node
// in 13 days).
const runtimePackageConvergenceMaxRetryInterval = 15 * time.Minute

// runtimePackageConvergenceRetryDelay doubles the first retry interval for each
// consecutive failed attempt before the first convergence: 15 s, 30 s, 1 min,
// 2 min, 4 min, 8 min, then 15 min until the packages converge.
func runtimePackageConvergenceRetryDelay(consecutiveFailures int) time.Duration {
	delay := runtimePackageConvergenceRetryInterval
	for i := 1; i < consecutiveFailures && delay < runtimePackageConvergenceMaxRetryInterval; i++ {
		delay *= 2
	}
	return min(delay, runtimePackageConvergenceMaxRetryInterval)
}

type runtimePackageConverger interface {
	EnsureHomelabRuntime(context.Context, agentpkg.HomelabRuntimeConvergenceConfig) (agentpkg.HomelabRuntimeConvergenceResult, error)
	EnsureRuntimeEvidence(context.Context, agentpkg.StackKitRuntimeBootstrapConfig) (agentpkg.StackKitRuntimeConvergenceResult, error)
}

// artifactRetryAfter is the wait a control-plane answer (429 or 503 with
// Retry-After) asked for; zero for every other error.
func artifactRetryAfter(err error) time.Duration {
	var status *agentpkg.ArtifactHTTPError
	if errors.As(err, &status) {
		return status.RetryAfter
	}
	return 0
}

func convergeRuntimePackages(
	ctx context.Context,
	stop context.CancelFunc,
	executor runtimePackageConverger,
	homelabCfg agentpkg.HomelabRuntimeConvergenceConfig,
	stackKitCfg agentpkg.StackKitRuntimeBootstrapConfig,
	interval time.Duration,
	markReady func(bool),
	log *slog.Logger,
	tryMigration func(context.Context) bool,
	statusPublishers ...func(runtimeconvergence.Snapshot),
) {
	if interval < time.Minute {
		interval = time.Minute
	}
	ready := false
	failures := 0
	for {
		status := convergeRuntimePackagesOnceStatus(ctx, stop, executor, homelabCfg, stackKitCfg, log, tryMigration)
		for _, publish := range statusPublishers {
			if publish != nil {
				publish(status.snapshot)
			}
		}
		keepRunning, converged := status.keepRunning, status.converged
		if !keepRunning {
			return
		}
		if converged && !ready {
			ready, failures = true, 0
			if markReady != nil {
				markReady(true)
			}
		}
		delay := interval
		if !ready {
			failures++
			delay = runtimePackageConvergenceRetryDelay(failures)
			log.Info("runtime_convergence_retry_scheduled", "attempt", failures, "delay", delay.String())
		}
		// A control plane that asked for a pause (429 or 503 with Retry-After)
		// is not asked again before it.
		delay = max(delay, status.retryAfter)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}
	}
}

type runtimePackageConvergenceStatus struct {
	keepRunning bool
	converged   bool
	snapshot    runtimeconvergence.Snapshot
	// retryAfter is the pause the control plane asked for when it refused the
	// Guard binary download or its release evidence.
	retryAfter time.Duration
}

func convergeRuntimePackagesOnceStatus(
	ctx context.Context,
	stop context.CancelFunc,
	executor runtimePackageConverger,
	homelabCfg agentpkg.HomelabRuntimeConvergenceConfig,
	stackKitCfg agentpkg.StackKitRuntimeBootstrapConfig,
	log *slog.Logger,
	migration ...func(context.Context) bool,
) runtimePackageConvergenceStatus {
	observedAt := time.Now().UTC()
	if len(migration) != 0 && migration[0] != nil && migration[0](ctx) {
		stop()
		return runtimePackageConvergenceStatus{snapshot: runtimeconvergence.Aggregate(observedAt,
			runtimeconvergence.Component{Name: runtimeconvergence.HomelabRuntimeComponent, State: runtimeconvergence.ComponentPending, ObservedAt: observedAt, ErrorCode: runtimeconvergence.AgentRestartRequiredError},
			runtimeconvergence.Component{Name: runtimeconvergence.StackKitsRuntimeComponent, State: runtimeconvergence.ComponentPending, ObservedAt: observedAt})}
	}
	result, err := executor.EnsureHomelabRuntime(ctx, homelabCfg)
	homelabReady := err == nil
	var denied *guardexec.UpdateDeniedError
	if errors.As(err, &denied) {
		// A refused candidate leaves the installed Guard exactly as it was, so the
		// runtime is as ready as it was before the candidate appeared.
		log.Warn("guard_update_denied", "code", denied.Code, "reason", denied.Message)
		homelabReady, err = true, nil
	}
	if err != nil {
		log.Warn("homelab_runtime_convergence_failed", "error", err.Error())
	} else if result.AgentUpdated {
		log.Info("homelab_runtime_updated", "sha256", result.SHA256, "restart", true)
		pending := runtimeconvergence.Aggregate(observedAt,
			runtimeconvergence.Component{Name: runtimeconvergence.HomelabRuntimeComponent, State: runtimeconvergence.ComponentPending, ObservedAt: observedAt, ErrorCode: runtimeconvergence.AgentRestartRequiredError},
			runtimeconvergence.Component{Name: runtimeconvergence.StackKitsRuntimeComponent, State: runtimeconvergence.ComponentPending, ObservedAt: observedAt},
		)
		stop()
		return runtimePackageConvergenceStatus{snapshot: pending}
	}
	stackKitResult, stackKitErr := executor.EnsureRuntimeEvidence(ctx, stackKitCfg)
	if stackKitErr != nil {
		log.Warn("stackkit_runtime_convergence_failed", "error", stackKitErr.Error())
	}
	state := runtimeconvergence.Aggregate(observedAt,
		runtimeconvergence.Component{
			Name: runtimeconvergence.HomelabRuntimeComponent,
			State: func() string {
				if homelabReady {
					return runtimeconvergence.ComponentReady
				}
				return runtimeconvergence.ComponentFailed
			}(),
			ObservedAt: observedAt,
			Version: func() string {
				if homelabReady {
					return result.Version
				}
				return ""
			}(),
			ArtifactSHA256: func() string {
				if homelabReady {
					return result.SHA256
				}
				return ""
			}(),
			ErrorCode: func() string {
				if !homelabReady {
					return runtimeconvergence.HomelabRuntimeUnavailableError
				}
				return ""
			}(),
		},
		runtimeconvergence.Component{
			Name: runtimeconvergence.StackKitsRuntimeComponent,
			State: func() string {
				if stackKitErr == nil {
					return runtimeconvergence.ComponentReady
				}
				return runtimeconvergence.ComponentFailed
			}(),
			ObservedAt: observedAt,
			Version: func() string {
				if stackKitErr == nil {
					return stackKitResult.Version
				}
				return ""
			}(),
			ArtifactSHA256: func() string {
				if stackKitErr == nil {
					return stackKitResult.SHA256
				}
				return ""
			}(),
			ErrorCode: func() string {
				if stackKitErr != nil {
					return runtimeconvergence.StackKitsRuntimeUnavailableError
				}
				return ""
			}(),
			Release:         stackKitInstalledRelease(stackKitResult, stackKitErr),
			UpdateAvailable: stackKitUpdateAvailable(stackKitResult, stackKitErr),
		},
	)
	return runtimePackageConvergenceStatus{keepRunning: true, converged: homelabReady && stackKitErr == nil, snapshot: state, retryAfter: artifactRetryAfter(err)}
}

// stackKitInstalledRelease reports the installed release pin, which the
// control plane addresses while an update waits for the owner.
func stackKitInstalledRelease(result agentpkg.StackKitRuntimeConvergenceResult, err error) *runtimeconvergence.Release {
	if err != nil || result.IndexSHA256 == "" {
		return nil
	}
	return &runtimeconvergence.Release{Version: result.Version, PlatformOS: result.OS, PlatformArch: result.Arch, ArchiveSHA256: result.SHA256, ReleaseIndexSHA256: result.IndexSHA256}
}

// stackKitUpdateAvailable reports the published runtime the Guard proposed
// instead of installing.
func stackKitUpdateAvailable(result agentpkg.StackKitRuntimeConvergenceResult, err error) *runtimeconvergence.Update {
	if err != nil || result.UpdateAvailable == nil {
		return nil
	}
	return &runtimeconvergence.Update{Version: result.UpdateAvailable.Version, ArtifactSHA256: result.UpdateAvailable.SHA256}
}
