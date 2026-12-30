//nolint:goconst // moved unchanged from deploy_handler.go; repeated field names predate the split
package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	typedStackKitRuntimePendingMaxAttempts   = 8
	typedStackKitRuntimePendingRetryInterval = 15 * time.Second
)

// typedStackKitRuntimePendingRetryDelay is the wait between convergence retries;
// tests shorten it.
var typedStackKitRuntimePendingRetryDelay = typedStackKitRuntimePendingRetryInterval

// typedStackKitCommandID names each attempt of one operation: the first by its
// scope and operation alone, every retry by its number too.
func typedStackKitCommandID(scope, operation string, attempt int) string {
	if attempt > 1 {
		return fmt.Sprintf("%s-%s-%d", scope, operation, attempt)
	}
	return scope + "-" + operation
}

func dispatchTypedStackKitOperation(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	request StackKitLifecycleRequest,
	release stackkitrelease.Release,
	prepare func(*agentpb.StackKitCommand),
) (*agentpb.StackKitResult, string, error) {
	var lastID string
	var lastResult *agentpb.StackKitResult
	busyUntil := time.Now().Add(stackKitServerBusyWait)
	busyAttempts := 0
	for attempt := 1; attempt-busyAttempts <= typedStackKitRuntimePendingMaxAttempts; attempt++ {
		commandID := typedStackKitCommandID(jobID, request.Operation, attempt)
		lastID = commandID
		command, err := stackKitLifecycleCommand(commandID, request, release)
		if err != nil {
			return nil, commandID, err
		}
		if prepare != nil {
			prepare(command)
		}
		bindBudget := bindManagedStackKitCommandBudget
		if request.ownServer {
			bindBudget = bindOwnServerStackKitCommandBudget
		}
		if err := bindBudget(ctx, command, request.Operation); err != nil { //nolint:govet // moved unchanged from deploy_handler.go
			return nil, commandID, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
		}
		result, err := sendStackKitCommandBoundedWithGraceForTenant(ctx, sender, request.TenantID, request.AgentID, command, managedStackKitResultGrace)
		if err != nil {
			return nil, commandID, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
		}
		if result == nil {
			return nil, commandID, fmt.Errorf("typed StackKits %s result is missing", request.Operation)
		}
		if result.Success {
			return result, commandID, nil
		}
		lastResult = result
		if stackKitServerBusy(result) {
			// The server's own work, usually its scheduled backup, holds the
			// lock the command takes before it changes anything: wait for it.
			if time.Now().Add(stackKitServerBusyPoll).Before(busyUntil) && waitForStackKitServer(ctx) == nil {
				busyAttempts++
				continue
			}
			return result, commandID, &typedStackKitOperationError{
				Operation: request.Operation, CommandID: commandID, ExitCode: result.ExitCode,
				Err: fmt.Errorf("%w: StackKits %s did not start, try again later", errStackKitServerBusy, request.Operation),
			}
		}
		if !stackKitRuntimeConvergencePending(result) || attempt-busyAttempts == typedStackKitRuntimePendingMaxAttempts {
			err := fmt.Errorf("StackKits %s failed with exit code %d: %s", request.Operation, result.ExitCode, strings.TrimSpace(result.Stderr))
			return result, commandID, &typedStackKitOperationError{
				Operation: request.Operation, CommandID: commandID, Err: err,
				AgentTimedOut: stackKitResultTimedOut(result), AgentStall: stackKitResultStall(result),
				Failure: typedStackKitFailureFromResult(result), ExitCode: result.ExitCode,
			}
		}
		if waitErr := waitForTypedStackKitRuntimeRetry(ctx); waitErr != nil {
			err := fmt.Errorf("StackKits %s failed with exit code %d: %s", request.Operation, result.ExitCode, strings.TrimSpace(result.Stderr))
			return result, commandID, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
		}
	}
	return lastResult, lastID, fmt.Errorf("typed StackKits %s exhausted runtime-convergence retries", request.Operation)
}

// stackKitRuntimeConvergencePending recognizes a Guard that did not run the
// command because its server is still catching up: its runtime is not ready, or
// it runs another StackKits release than the command names because it has not
// reported its own yet. Both pass within a minute or two, and the command sent
// again is addressed to what the server reports by then.
func stackKitRuntimeConvergencePending(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	stderr := strings.ToLower(result.Stderr)
	return strings.Contains(stderr, "runtime convergence is pending") ||
		strings.Contains(stderr, "command release does not match the locally verified release")
}

func waitForTypedStackKitRuntimeRetry(ctx context.Context) error {
	delay := typedStackKitRuntimePendingRetryDelay
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func bindManagedStackKitCommandBudget(ctx context.Context, command *agentpb.StackKitCommand, operation string) error {
	if command == nil {
		return errors.New("typed StackKits command is required")
	}
	budget := managedStackKitOperationTimeout(operation)
	if copyBudget := relayCopyBudget(command); copyBudget > 0 {
		budget = copyBudget
	}
	if waitsForOwnerStepUp(command.HandoffStep) {
		// The shared pre-apply cap ends before the Owner's five minutes do.
		budget = identityJoinStepUpTimeout
	}
	return bindStackKitCommandBudget(ctx, command, budget)
}

// bindOwnServerStackKitCommandBudget differs from the managed budget only for
// Apply, the one command that downloads the images of the home.
func bindOwnServerStackKitCommandBudget(ctx context.Context, command *agentpb.StackKitCommand, operation string) error {
	if command == nil || operation != StackKitLifecycleApply {
		return bindManagedStackKitCommandBudget(ctx, command, operation)
	}
	return bindStackKitCommandBudget(ctx, command, ownServerStackKitApplyBudget)
}

func bindStackKitCommandBudget(ctx context.Context, command *agentpb.StackKitCommand, budget time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline) - managedStackKitResultGrace
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		if remaining < budget {
			budget = remaining
		}
	}
	seconds := clampInt64ToInt32(int64(budget / time.Second))
	if seconds < 1 {
		seconds = 1
	}
	command.TimeoutSeconds = seconds
	return nil
}

type typedStackKitOperationError struct {
	Operation     string
	CommandID     string
	Err           error
	AgentTimedOut bool
	// ExitCode is the exit code of a failed command the node returned; zero
	// when no command result exists.
	ExitCode int32
	// AgentStall is set when the node ended the command because its apply
	// stopped reporting progress. That is not a timeout: the budget was not
	// used up, the run went silent.
	AgentStall *stackkitcommand.ApplyStall
	// Failure is the closed StackKits recovery fact, when the command
	// reported one.
	Failure typedStackKitFailure
}

// IsStackKitIntentConflictText reports that text carries StackKits' refusal to
// replace a node intent because the expected hash does not match it. The CLI
// (v0.58 to v0.61) prints the cause text of stackspecintent, not its code,
// wrapped by init as "...Review the current intent, then retry with
// --expected-spec-hash"; the codes are matched for a CLI that prints them.
func IsStackKitIntentConflictText(text string) bool {
	text = strings.ToLower(text)
	for _, marker := range []string{
		"expected_spec_hash does not match current cue-normalized intent",
		"expected_spec_hash is required to replace existing stackspec v2 intent",
		"compare-and-swap-conflict", "compare-and-swap-required",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// CompareAndSwapConflict reports that StackKits refused the INIT because the
// node's intent differs from the hash the caller bound (its own message asks a
// person to review the current intent).
func (e *typedStackKitOperationError) CompareAndSwapConflict() bool {
	if e == nil {
		return false
	}
	return (e.Err != nil && IsStackKitIntentConflictText(e.Err.Error())) || strings.Contains(e.Failure.ReasonCode, "compare_and_swap")
}

// Stalled reports that the node ended the command because it went silent.
func (e *typedStackKitOperationError) Stalled() bool { return e.AgentStall != nil }

// stackKitResultStall reads the stall a node reported in a failed command.
func stackKitResultStall(result *agentpb.StackKitResult) *stackkitcommand.ApplyStall {
	if result == nil || result.Success {
		return nil
	}
	if stall, ok := stackkitcommand.ParseApplyStall(result.Stderr); ok {
		return &stall
	}
	return nil
}

func (e *typedStackKitOperationError) TimedOut() bool {
	return e.AgentTimedOut || errors.Is(e.Err, context.DeadlineExceeded)
}

// commandInterrupted reports that the server restarted or lost power while it
// ran the command. Its Guard then settles the command without a result.
func commandInterrupted(err error) bool {
	return err != nil && (strings.Contains(err.Error(), unwindResolvedNotApplied) || strings.Contains(err.Error(), unwindResolvedConverged))
}

// restartable reports that the next setup sends the command again and can
// finish: it ended on the clock, was interrupted, or left parts to reconcile,
// which is what a new Apply does.
func (e *typedStackKitOperationError) restartable() bool {
	return e.TimedOut() || e.Stalled() || commandInterrupted(e.Err) ||
		strings.Contains(e.Error(), "product Apply requires reconciliation")
}

func stackKitResultTimedOut(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(result.Stderr))
	return strings.Contains(message, "stackkits command timed out") && strings.Contains(message, "context deadline exceeded")
}
