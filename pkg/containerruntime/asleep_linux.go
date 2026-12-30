package containerruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const engineSocket = "/run/docker.sock"

// KeepEngineAsleep prepares a program that only observes: while the engine is
// stopped, the program and its children run in a mount namespace of their own
// where nothing listens on the engine's socket. An environment variable would
// not do, because StackKits names the socket itself (`docker --host`). Without
// the right to do that the program must not run.
func KeepEngineAsleep(ctx context.Context, process *exec.Cmd) error {
	stopped := EngineMayBeAsked(ctx)
	if stopped == nil {
		return nil
	}
	return hideEngineSocket(process, engineSocket, stopped)
}

func hideEngineSocket(process *exec.Cmd, socket string, stopped error) error {
	if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if os.Geteuid() != 0 {
		const write = 2
		if errors.Is(syscall.Access(socket, write), syscall.EACCES) {
			return nil // This user cannot reach the engine at all.
		}
		return stopped
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		return errors.Join(stopped, err)
	}
	process.Args = append([]string{shell, "-c", `mount --bind /dev/null "$0" && exec "$@"`, socket, process.Path}, process.Args[1:]...)
	process.Path = shell
	if process.SysProcAttr == nil {
		process.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Go makes the mounts of the new namespace private before the program runs.
	process.SysProcAttr.Unshareflags |= syscall.CLONE_NEWNS
	return nil
}
