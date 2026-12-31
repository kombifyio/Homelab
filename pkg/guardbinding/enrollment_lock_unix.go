//go:build unix

package guardbinding

import (
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

const enrollmentLockFile = "guard-enrollment.lock"

// lockEnrollment holds the enrollment for one change, against every other
// process of this host. It ends with the returned function or the process.
func lockEnrollment(root *os.Root) (func(), error) {
	file, err := privatefs.OpenFile(root, enrollmentLockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if errors.Is(err, os.ErrExist) {
		// Another process created it in the same moment.
		file, err = privatefs.OpenFile(root, enrollmentLockFile, os.O_RDWR, 0)
	}
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) // #nosec G115 -- a file descriptor fits an int.
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) || !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, errors.New("the enrollment of this server is locked by another process")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
