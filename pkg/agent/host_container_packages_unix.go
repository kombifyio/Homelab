//go:build !windows

package agent

import (
	"os"
	"syscall"
)

// custodyOpenFlags opens the custody file read-only and refuses a symbolic
// link at its last step.
const custodyOpenFlags = os.O_RDONLY | syscall.O_NOFOLLOW

// ownedByRootWhenRoot is true when the Guard does not run as root, or the
// entry belongs to root and no one else may write it.
func ownedByRootWhenRoot(info os.FileInfo) bool {
	if os.Geteuid() != 0 {
		return true
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && info.Mode().Perm()&0o022 == 0
}
