package jobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/secrets"
)

func (b *SSHRuntimeTargetBootstrapper) bootstrapRuntimeTarget(ctx context.Context, requested *RuntimeActionTarget, progress func(stackKitCLIProgressEvent)) (*RuntimeTargetBootstrapResult, error) {
	if b == nil {
		return nil, nil
	}
	started := b.now()
	target := normalizeRuntimeActionTarget(requested)
	if target == nil {
		return nil, nil
	}
	authMethods, authErr := runtimeDiagnosticsSSHAuthMethods(target)
	if authErr != nil {
		return nil, authErr
	}
	if len(authMethods) == 0 {
		return nil, nil
	}
	// The execution budget covers the whole convergence, including retries.
	// Giving each attempt a fresh deadline can turn a four-minute bootstrap
	// into three four-minute waits and consume the caller's observation window.
	executionCtx, cancelExecution := context.WithTimeout(ctx, b.executionTimeout(ctx))
	defer cancelExecution()
	var lastErr error
	var lastOutput string
	attempts := 0
	for attempts < b.maxAttempts {
		attempts++
		// Each attempt is a bounded, idempotent convergence phase. A package
		// install or first-boot preparation that consumes one phase resumes from
		// the observed host state instead of exhausting the whole rollout budget.
		client, login, err := b.dial(executionCtx, target, authMethods)
		if err == nil {
			// The remaining rollout addresses the node through the login that
			// actually answered, not the one the record was written with.
			target.User = login
			if requested != nil {
				requested.User = login
			}
			output, runErr := b.runCommand(executionCtx, client, runtimeTargetBootstrapScript(), progress)
			_ = client.Close()
			lastOutput = appendBootstrapAttemptOutput(lastOutput, attempts, output)
			if runErr == nil {
				durationMS := maxInt64(0, b.now().Sub(started).Milliseconds())
				output = truncateRuntimeDiagnosticsOutput(secrets.Redact(lastOutput), b.maxOutputSize)
				agentStatus, agentSHA256 := runtimeTargetAgentConvergenceProof(output)
				return &RuntimeTargetBootstrapResult{
					Status:      "ready",
					ReasonCode:  RuntimeTargetBootstrapReady,
					Message:     runtimeTargetBootstrapReadyMessage(agentStatus),
					Output:      output,
					DurationMS:  durationMS,
					Attempts:    attempts,
					AgentStatus: agentStatus,
					AgentSHA256: agentSHA256,
				}, nil
			}
			err = runErr
		}
		lastErr = err
		if executionCtx.Err() != nil {
			lastErr = errors.Join(executionCtx.Err(), err)
			break
		}
		reason := classifyRuntimeTargetBootstrapError(err, lastOutput)
		if !isRuntimeTargetBootstrapRetryable(reason) || attempts >= b.maxAttempts {
			break
		}
		if waitErr := waitForRuntimeTargetSSHRetry(executionCtx, b.retryInterval); waitErr != nil {
			lastErr = errors.Join(waitErr, lastErr)
			break
		}
	}

	durationMS := maxInt64(0, b.now().Sub(started).Milliseconds())
	output := truncateRuntimeDiagnosticsOutput(secrets.Redact(lastOutput), b.maxOutputSize)
	reason := classifyRuntimeTargetBootstrapError(lastErr, output)
	agentStatus, agentSHA256 := runtimeTargetAgentConvergenceProof(output)
	return &RuntimeTargetBootstrapResult{
		Status:      "failed",
		ReasonCode:  reason,
		Message:     secrets.Redact(errorString(lastErr)),
		Output:      output,
		DurationMS:  durationMS,
		Attempts:    attempts,
		AgentStatus: agentStatus,
		AgentSHA256: agentSHA256,
	}, lastErr
}

func (b *SSHRuntimeTargetBootstrapper) executionTimeout(ctx context.Context) time.Duration {
	configuredTimeout := b.timeout
	if b.timeoutDefaulted {
		// Preserve the distinction between the product default and an explicit
		// four-minute operator budget. The execution helper reserves the queue
		// return window only for the default.
		configuredTimeout = 0
	}
	return runtimeTargetBootstrapExecutionTimeout(ctx, configuredTimeout)
}

// runtimeTargetBootstrapExecutionTimeout prevents the default child bootstrap
// deadline from consuming the entire queue observation budget. Explicit
// non-zero timeouts are execution budgets and remain unchanged when the parent
// has no deadline, including intentionally short fast-fail configurations.
// When a parent deadline exists, the caller retains an interval to return from
// bootstrap, collect bounded diagnostics, and hand the terminal result back to
// the queue for persistence.
func runtimeTargetBootstrapExecutionTimeout(ctx context.Context, configured time.Duration) time.Duration {
	postExecutionReserve := runtimeTargetBootstrapDiagnosticsReserve + runtimeTargetBootstrapTerminalPersistenceReserve
	if configured <= 0 {
		configured = defaultRuntimeTargetBootstrapTimeout - postExecutionReserve
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		return configured
	}
	remaining := time.Until(deadline)
	if remaining <= postExecutionReserve {
		// The caller is already too close to its own deadline to run a
		// bootstrap. Return promptly so it can record a truthful timeout.
		return time.Nanosecond
	}
	return minDuration(configured, remaining-postExecutionReserve)
}

func runtimeTargetAgentConvergenceProof(output string) (string, string) {
	status := ""
	digest := ""
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 || fields[0] != "phase=agent_convergence" {
			continue
		}
		digest = ""
		for _, field := range fields[1:] {
			key, value, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			switch key {
			case "status":
				status = value
			case "sha256":
				if len(value) == sha256.Size*2 {
					digest = value
				}
			}
		}
		if status != "current" && status != "updated" {
			digest = ""
		}
	}
	return status, digest
}

func runtimeTargetBootstrapReadyMessage(agentStatus string) string {
	switch agentStatus {
	case "updated":
		return "Docker is reachable and the enrolled Agent was updated to the exact control-plane artifact"
	case "current":
		return "Docker is reachable and the enrolled Agent already matches the exact control-plane artifact"
	case "delegated":
		return "Docker is reachable; authenticated Guard runtime convergence is delegated and readiness is pending"
	default:
		return "Docker is installed and reachable"
	}
}

// The SSH bootstrap admits the host, but never replaces the enrolled Guard.
// Its authenticated convergence loop owns artifact proof, signed activation,
// restart and runtime readiness before typed commands may execute.
const runtimeTargetEnrolledAgentConvergenceScript = `converge_enrolled_agent() {
  admit_ufw_nftables
  admit_docker_firewall || return 1
  admit_guard_host_writes || return 1
  enrollment_file="/etc/homelab/agent-enrollment.json"
  state_enrollment="/var/lib/homelab/guard/agent-enrollment.json"
  # Match hostidentity.LocateEnrollment: the newer protected copy wins.
  if $SUDO test -f "$state_enrollment" && { ! $SUDO test -f "$enrollment_file" || $SUDO test "$state_enrollment" -nt "$enrollment_file"; }; then
    enrollment_file="$state_enrollment"
  fi
  if ! $SUDO test -f "$enrollment_file"; then
    log "phase=agent_convergence status=not_applicable reason=enrollment_missing"
    return 0
  fi
  guard_uid="$(id -u kombify-guard 2>/dev/null || echo 0)"
  enrollment_owner="$($SUDO stat -c '%u:%a' "$enrollment_file" 2>/dev/null || true)"
  if [ "$enrollment_owner" != "0:600" ] && [ "$enrollment_owner" != "${guard_uid}:600" ]; then
    log "phase=agent_convergence status=failed reason=enrollment_permissions_invalid"
    return 1
  fi
  if ! $SUDO test -s "$enrollment_file"; then
    log "phase=agent_convergence status=failed reason=enrollment_empty"
    return 1
  fi
  if ! $SUDO systemctl is-enabled --quiet homelab-agent.service; then
    log "phase=agent_convergence status=failed reason=service_not_enabled"
    return 1
  fi
  # The Guard may be trialling an authenticated update and restarting now.
  for i in $(seq 1 30); do
    if $SUDO systemctl is-active --quiet homelab-agent.service; then
      log "phase=agent_convergence status=delegated reason=authenticated_guard_runtime"
      return 0
    fi
    sleep 1
  done
  log "phase=agent_convergence status=failed reason=service_not_active"
  return 1
}
`
