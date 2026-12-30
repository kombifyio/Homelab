package agent

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configureStackKitProcess(cmd *exec.Cmd) {
	// The CLI and its ordinary children share a private process group. Killing
	// only the CLI can leave a child mutating and keeping stdout/stderr open,
	// preventing the agent from returning its bounded failure result.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// Bound inherited-pipe completion inside the existing result grace even
	// when a descendant has deliberately left the process group.
	cmd.WaitDelay = time.Second
}

// Four commands undo something on TERM: the move CLI cancels its pipe protocol
// and removes its exactly owned daemon container, an owner recovery set
// unpauses the identity runtime it paused for the snapshot, an application
// update brings the application it stopped back with its data, and the trial of
// an own application removes what it started. Killing the process
// group immediately would prevent that; WaitDelay still bounds an unresponsive
// CLI.
func configureTerminatingStackKitProcess(cmd *exec.Cmd, grace time.Duration) {
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = grace
}

// endStackKitProcessGroup ends the children a killed CLI left behind.
func endStackKitProcessGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
