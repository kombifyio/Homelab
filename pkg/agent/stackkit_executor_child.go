package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func (run *stackKitExecution) executeProcess(ctx, runCtx context.Context) *agentpb.StackKitResult {
	stdout := newBoundedStackKitBuffer(maxStackKitCommandOutputBytes)
	stderr := newBoundedStackKitBuffer(maxStackKitCommandOutputBytes)
	stderrLogs := newStackKitLineEmitter(run.command, "error", run.sink)
	// The wall-clock deadline of runCtx stays the upper cap. endProcess ends the
	// same process earlier, with its own cause, when an apply goes silent.
	processCtx, endProcess := context.WithCancelCause(runCtx)
	defer endProcess(nil)
	process := newStackKitProcess(processCtx, run.release.BinaryPath(), run.args...)
	process.Dir = run.workDir
	run.configureTermination(process)
	material, err := run.configureInput(process)
	if err != nil {
		return run.failure(err)
	}
	defer clear(material)
	if err := run.configureEnvironment(ctx, runCtx, process); err != nil {
		return run.failure(err)
	}
	// A repair and a reboot change the host, but only look at Docker. Not every
	// StackKits release leaves a stopped one alone there.
	if !stackkitcommand.IsMutatingCommand(run.command) || run.command.DryRun ||
		run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR ||
		run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT {
		if err := containerruntime.KeepEngineAsleep(runCtx, process); err != nil {
			return run.failure(err)
		}
	}
	process.Stdout = stdout
	switch {
	case run.recovery:
	case run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE:
		// This process holds the key of the copies. What it says goes into the
		// redacted result only, never into the live log.
		process.Stderr = stderr
	default:
		process.Stderr = io.MultiWriter(stderr, stderrLogs)
	}
	stop := run.watchProcess(runCtx, endProcess)
	if err := run.verifyStart(runCtx); err != nil {
		stop()
		stderrLogs.Close()
		return run.failure(err)
	}
	runErr := process.Start()
	if runErr == nil {
		observeStackKitProcess(ctx, process)
		runErr = process.Wait()
	}
	stop()
	stderrLogs.Close()
	runErr = run.processError(runCtx, processCtx, runErr)
	if run.recovery {
		run.recoveryFailure = ownerRecoveryRunFailure(runCtx, process, runErr)
		if runErr != nil && process.Process != nil {
			// The command did not end on its own terms, so it may have left
			// Pocket ID paused. Nothing of it runs on beside the cleanup.
			endStackKitProcessGroup(process)
			if err := resumeIdentityRuntime(ctx, run.release.BinaryPath(), run.workDir); err != nil {
				return guardbinding.UnknownOutcomeResult(run.command.CommandId, stackkitcommand.OwnerRecoveryRuntimePaused)
			}
		}
	}
	return run.collectResult(stdout, stderr, runErr)
}

func (run *stackKitExecution) configureTermination(process *exec.Cmd) {
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT && run.command.WorkloadRef == "paperwork-move" ||
		run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE || run.recovery {
		configureTerminatingStackKitProcess(process, stackKitTerminationGrace)
	} else if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE {
		configureTerminatingStackKitProcess(process, applicationUpdateRollbackGrace)
	} else if run.command.OwnApplicationOperation == stackkitcommand.OwnApplicationTrialOperation {
		configureTerminatingStackKitProcess(process, ownApplicationTrialRemovalGrace)
	}
}

func (run *stackKitExecution) configureInput(process *exec.Cmd) ([]byte, error) {
	var material []byte
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_INIT {
		process.Stdin = bytes.NewReader(run.command.CandidateSpecJson)
	}
	if (stackkitcommand.IsBackupTargetDeliveryOperation(run.command.Operation) || run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT ||
		run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY) && len(run.command.SealedDelivery) != 0 {
		// Ciphertext only: the pinned CLI opens it with the node's own key.
		process.Stdin = bytes.NewReader(run.command.SealedDelivery)
	}
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE {
		var err error
		material, err = openHomeRestore(run.command, time.Now())
		if err != nil {
			return nil, err
		}
		process.Stdin = bytes.NewReader(material)
	}
	if stackkitcommand.RelocationPlanOnStdin(run.command.Operation) {
		// The secret-free plan from the source; argv names only "-".
		process.Stdin = bytes.NewReader(run.command.RelocationPlanJson)
	}
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE && run.command.OwnerRecoveryConfirmation != "" {
		// Every process on the server can read an argument.
		process.Stdin = strings.NewReader(run.command.OwnerRecoveryConfirmation)
	}
	return material, nil
}

func (run *stackKitExecution) configureEnvironment(ctx, runCtx context.Context, process *exec.Cmd) error {
	process.Env = stackKitChildEnvironment(os.Environ())
	if deadline, ok := runCtx.Deadline(); ok && (stackkitcommand.IsAdvancedChangeOperation(run.command.Operation) ||
		run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL) {
		// Leave time for the CLI to answer after a change or an interrupted
		// snapshot check before this process group is killed.
		process.Env = append(process.Env, stackKitCommandDeadlineEnv+"="+deadline.Add(-stackKitAnswerReserve).UTC().Format(time.RFC3339))
	}
	if stackKitSplitGuardExecutorEnv(ctx, run.command.Operation) {
		// Select the fixed root-owned record. The child never takes a path
		// or an identity from the caller or the daemon's environment.
		process.Env = append(process.Env, "HOMELAB_GUARD_EXECUTOR=1")
	}
	// This value comes from the privileged executor's own configuration, never
	// from the command body. The child independently checks that its workspace
	// and evidence remain beneath this root before publishing a RIL profile.
	if os.Geteuid() == 0 {
		workspaceRoot, err := filepath.Abs(filepath.Clean(rilWorkspaceRoot(run.workDir)))
		if err != nil {
			return fmt.Errorf("resolve RIL workspace root: %w", err)
		}
		process.Env = append(process.Env, "HOMELAB_RIL_WORKSPACE_ROOT="+workspaceRoot)
	}
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_INIT {
		// INIT consumes only this non-secret mode marker. Its native image
		// admission enforces the CUE-owned managed target; prepare's separate
		// orchestration custody environment is never passed to this child.
		process.Env = append(process.Env, "HOMELAB_MANAGED=1")
	}
	return nil
}

func (run *stackKitExecution) watchProcess(runCtx context.Context, endProcess context.CancelCauseFunc) func() {
	eventsDone := make(chan struct{})
	eventsStopped := make(chan struct{})
	if run.sink != nil {
		go func() {
			defer close(eventsStopped)
			streamStackKitEventFile(runCtx, run.eventPath, run.command, run.sink, eventsDone)
		}()
	} else {
		close(eventsStopped)
	}
	silenceStopped := make(chan struct{})
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY {
		go func() {
			defer close(silenceStopped)
			ticker := time.NewTicker(stackKitProgressPollInterval)
			defer ticker.Stop()
			watchStackKitSilence(run.eventPath, newStackKitSilenceWatch(run.executor.applySilenceLimit()), ticker.C, eventsDone,
				func(stall stackkitcommand.ApplyStall) { endProcess(&stackKitApplyStalledError{stall: stall}) })
		}()
	} else {
		close(silenceStopped)
	}
	return func() {
		close(eventsDone)
		<-eventsStopped
		<-silenceStopped
	}
}

func (run *stackKitExecution) verifyStart(runCtx context.Context) error {
	// Recheck immediately before the OS process boundary after any queue,
	// runtime lock or release preparation: an expired claim never starts it.
	if run.command.RilExecutionProof != nil {
		if _, err := nodeproof.Verify(runCtx, run.command, rilPurposeKeyFile(), time.Now().UTC()); err != nil {
			return err
		}
	}
	if inspection := run.command.GetUpdateInspection(); inspection != nil {
		now := time.Now().Unix()
		if inspection.IssuedAtUnix <= 0 || inspection.IssuedAtUnix > now || inspection.ExpiresAtUnix <= now || inspection.ExpiresAtUnix <= inspection.IssuedAtUnix || inspection.ExpiresAtUnix-inspection.IssuedAtUnix > 90 {
			return errors.New("inspection authority is invalid or expired")
		}
	}
	return nil
}

func (run *stackKitExecution) processError(runCtx, processCtx context.Context, runErr error) error {
	var stalled *stackKitApplyStalledError
	switch cause := context.Cause(processCtx); {
	case errors.As(cause, &stalled) && runErr != nil:
		// The node ended the apply itself: it went silent, it was not slow.
		runErr = stalled
	case runCtx.Err() != nil:
		runErr = fmt.Errorf(stackKitTimedOut+"%s: %w", run.timeout, runCtx.Err())
	}
	return runErr
}
