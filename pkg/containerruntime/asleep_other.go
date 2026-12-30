//go:build !linux

package containerruntime

import (
	"context"
	"os/exec"
)

// KeepEngineAsleep changes nothing: only systemd wakes an engine by its socket.
func KeepEngineAsleep(context.Context, *exec.Cmd) error { return nil }
