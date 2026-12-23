//go:build !windows

package guardexec

import (
	"errors"
	"os"
)

// syncDir flushes a directory so a publication inside it survives a crash.
// Windows cannot flush a read-only directory handle; see syncdir_windows.go.
func syncDir(dir string) error {
	handle, err := os.Open(dir) // #nosec G304 -- a fixed state directory.
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	if err := handle.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}
