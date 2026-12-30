//go:build !windows

package jobs

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/kombifyio/homelab/internal/privatefs"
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
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.New("another rollout process is updating the bound StackSpec working copy")
		}
		return nil, fmt.Errorf("lock bound StackSpec working copy: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}
