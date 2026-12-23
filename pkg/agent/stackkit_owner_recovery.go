package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	recoveryResumeAttempts = 3
	recoveryResumePause    = 2 * time.Second
	recoveryResumeTimeout  = 30 * time.Second
)

var errIdentityRuntimePaused = errors.New(stackkitcommand.OwnerRecoveryRuntimePaused)

// ownerRecoveryRunFailure names why a recovery command did not succeed.
func ownerRecoveryRunFailure(ctx context.Context, process *exec.Cmd, runErr error) string {
	switch {
	case runErr == nil:
		// It counts only when the answer turns out unusable.
		return stackkitcommand.OwnerRecoveryInvalidAnswer
	case process.Process == nil:
		return stackkitcommand.OwnerRecoveryNotStarted
	case ctx.Err() != nil:
		return stackkitcommand.OwnerRecoveryTimedOut
	case process.ProcessState == nil || !process.ProcessState.Exited():
		return stackkitcommand.OwnerRecoveryInterrupted
	}
	return stackkitcommand.OwnerRecoveryCommandFailed
}

// RecoveryResumeArgs is the constant argument vector of the cleanup after an
// interrupted recovery command.
func RecoveryResumeArgs(workspace string) []string {
	return []string{"--no-log", "--chdir", workspace, "break-glass", "resume", "--json"}
}

// resumeIdentityRuntime unpauses what an ended recovery command left paused,
// with the release that ran it. The caller holds the runtime lock. It also runs
// when the command was cancelled: a cancelled caller is no reason to keep
// everyone from signing in.
func resumeIdentityRuntime(ctx context.Context, binary, workspace string) error {
	ctx = context.WithoutCancel(ctx)
	for attempt := range recoveryResumeAttempts {
		if attempt > 0 {
			time.Sleep(recoveryResumePause)
		}
		if resumeIdentityRuntimeOnce(ctx, binary, workspace) {
			return nil
		}
	}
	return errIdentityRuntimePaused
}

func resumeIdentityRuntimeOnce(ctx context.Context, binary, workspace string) bool {
	ctx, cancel := context.WithTimeout(ctx, recoveryResumeTimeout)
	defer cancel()
	output := newBoundedStackKitBuffer(MaxReadOnlyOutputBytes)
	process := newStackKitProcess(ctx, binary, RecoveryResumeArgs(workspace)...)
	process.Dir, process.Env, process.Stdout = workspace, stackKitChildEnvironment(os.Environ()), output
	return process.Run() == nil && stackkitcommand.OwnerRecoveryResumed([]byte(output.String()))
}
