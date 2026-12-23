package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardlayout"
)

// isGuardTerminalMode reports whether the binary was invoked as
// `homelab guard terminal ...`.
func isGuardTerminalMode(args []string) bool {
	return len(args) > 2 && args[1] == "guard" && args[2] == "terminal"
}

// runGuardTerminal implements `homelab guard terminal off|on`, the root-owned
// host switch of container terminal sessions. off writes
// HOMELAB_GUARD_EXECUTOR_TERMINAL=0 into the executor environment file and asks
// every running terminal session to end; on removes the line. The control
// plane cannot change this file, so it is the owner's own control.
func runGuardTerminal(args []string) error {
	if len(args) != 1 || (args[0] != "off" && args[0] != "on") {
		return errors.New("usage: homelab guard terminal off|on")
	}
	if os.Geteuid() != 0 {
		return errors.New("changing the terminal switch requires root")
	}
	on := args[0] == "on"
	if err := guardexec.SetTerminalSwitch(guardlayout.ExecutorEnvFile, on); err != nil {
		return err
	}
	ended := 0
	if !on {
		ended = guardexec.SignalTerminalOff(guardexec.TerminalRecordDir)
	}
	_, _ = fmt.Fprintf(os.Stdout, "GUARD_TERMINAL on=%t sessions_ended=%d\n", on, ended)
	return nil
}
