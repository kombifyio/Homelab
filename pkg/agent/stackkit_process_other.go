//go:build !linux

package agent

import (
	"os/exec"
	"time"
)

// Non-Linux command execution retains its existing cancellation behavior.
func configureStackKitProcess(_ *exec.Cmd) {}

func configureTerminatingStackKitProcess(_ *exec.Cmd, _ time.Duration) {}

func endStackKitProcessGroup(_ *exec.Cmd) {}
