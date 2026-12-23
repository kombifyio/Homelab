//go:build !linux

package guardexec

import "errors"

var errTerminalLinuxOnly = errors.New("container terminal sessions are only available on Linux")

type unsupportedProcs struct{}

func newHostProcs() terminalProcs { return unsupportedProcs{} }

func (unsupportedProcs) Open(int) (terminalPidfd, error) { return nil, errTerminalLinuxOnly }
func (unsupportedProcs) Stat(int) (procStat, error)      { return procStat{}, errTerminalLinuxOnly }
func (unsupportedProcs) Cgroup(int) (string, error)      { return "", errTerminalLinuxOnly }
func (unsupportedProcs) PIDs() ([]int, error)            { return nil, errTerminalLinuxOnly }
func (unsupportedProcs) UnixSockets() ([]string, error)  { return nil, errTerminalLinuxOnly }

// QuietStdio is unsupported outside Linux.
func QuietStdio() error { return errTerminalLinuxOnly }
