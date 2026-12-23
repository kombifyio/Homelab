package guardexec

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Each socket connection can have its own Updater. Lock the root-owned state
// directory because the evidence files themselves are atomically replaced.
// The caller holds floorMu. A writer never takes the runtime lock here.
func (u *Updater) lockReleaseState(write bool) (func(), error) {
	dir, err := os.Open(u.cfg.StateDir)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_SH | unix.LOCK_NB
	if write {
		mode = unix.LOCK_EX | unix.LOCK_NB
	}
	// Readers defer immediately. Allow a writer a short wait for concurrent
	// signature checks, never an unbounded wait on a stalled process.
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := unix.Flock(int(dir.Fd()), mode)
		if err == nil {
			return func() { _ = dir.Close() }, nil
		}
		if !write || !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			_ = dir.Close()
			return nil, deny(CodeUnavailable, "cannot lock Guard release evidence")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// tryLock takes an exclusive lock on an open directory without waiting. The
// lock ends with the file or the process.
func tryLock(directory *os.File) error {
	return unix.Flock(int(directory.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
