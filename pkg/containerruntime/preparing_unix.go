//go:build !windows

package containerruntime

import (
	"errors"
	"os"
	"syscall"
)

// Preparing reports whether a preparation of this server runs right now. The
// kernel frees the lock when that process ends in any way.
func Preparing() bool {
	file, err := os.Open(PreparationLock)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}
