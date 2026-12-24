//go:build unix

package agent

import (
	"fmt"
	"os"
	"syscall"
)

func requireRootOwnedOperationsExecutable(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("operations executable ownership cannot be verified")
	}
	if stat.Uid != 0 {
		return fmt.Errorf("operations executable must be owned by root")
	}
	return nil
}
