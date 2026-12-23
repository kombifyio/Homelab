//go:build windows

package agent

import "os"

// custodyOpenFlags opens the custody file read-only. Windows has no
// O_NOFOLLOW; checkCustodyPath already refuses a link at every step
// (Lstat), and os.Root keeps the open inside the workspace.
const custodyOpenFlags = os.O_RDONLY

// ownedByRootWhenRoot is true on Windows: there is no root user
// (os.Geteuid is -1), which the Unix variant also treats as true.
func ownedByRootWhenRoot(os.FileInfo) bool {
	return true
}
