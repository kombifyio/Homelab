//go:build windows

package guardexec

import "syscall"

// TerminalOffSignal keeps the package building on Windows. The terminal
// executor runs only on Linux nodes, and Windows never delivers this signal.
const TerminalOffSignal = syscall.Signal(0xa)
