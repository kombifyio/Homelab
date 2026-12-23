//go:build !windows

package guardexec

import (
	"errors"
	"os"
	"path/filepath"
)

// publishSyncedFile takes ownership of a closed, synced sibling of target.
func publishSyncedFile(source, target string) error {
	if err := os.Rename(source, target); err != nil {
		_ = os.Remove(source)
		return err
	}
	return syncDir(filepath.Dir(target))
}

func claimReplayFile(path string) (bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- a hashed name below the root-only directory.
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return false, err
	}
	return true, nil
}
