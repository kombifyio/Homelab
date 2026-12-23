//go:build !windows

package guardexec

import "syscall"

// TerminalOffSignal is what `homelab guard terminal off` sends the running
// terminal executor.
const TerminalOffSignal = syscall.SIGUSR1
