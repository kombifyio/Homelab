//go:build windows

package jobs

import (
	"errors"
	"fmt"
	"os"

	"github.com/kombifyio/homelab/internal/privatefs"
	"golang.org/x/sys/windows"
)

const boundSpecLockFilename = ".stack-spec.address-bound.lock"

func acquireBoundSpecFileLock(workDir string) (func(), error) {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, fmt.Errorf("open renderer workspace for bound StackSpec lock: %w", err)
	}
	file, err := privatefs.OpenFile(root, boundSpecLockFilename, os.O_RDWR|os.O_CREATE, 0o600)
	_ = root.Close()
	if err != nil {
		return nil, fmt.Errorf("open bound StackSpec lock: %w", err)
	}
	overlapped := new(windows.Overlapped)
	err = windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errors.New("another rollout process is updating the bound StackSpec working copy")
		}
		return nil, fmt.Errorf("lock bound StackSpec working copy: %w", err)
	}
	return func() {
		unlockOverlapped := new(windows.Overlapped)
		_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, unlockOverlapped)
		_ = file.Close()
	}, nil
}
