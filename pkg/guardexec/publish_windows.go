//go:build windows

package guardexec

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// A read-only directory handle cannot be flushed on Windows. Move the
// synced sibling with write-through, keeping replacement exclusive to state.
func publishSyncedFile(source, target string) error {
	return moveWriteThrough(source, target, windows.MOVEFILE_REPLACE_EXISTING)
}

func claimReplayFile(path string) (bool, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".claim-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return false, err
	}
	// No replace flag. Competing executors must never overwrite a marker.
	err = moveWriteThrough(name, path, 0)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return false, nil
	}
	return err == nil, err
}

// moveWriteThrough attempts to remove the temporary file on failure.
// An interruption can leave it behind. Both paths must be siblings.
func moveWriteThrough(source, target string, flags uint32) error {
	from, err := windows.UTF16PtrFromString(source)
	if err == nil {
		var to *uint16
		to, err = windows.UTF16PtrFromString(target)
		if err == nil {
			err = windows.MoveFileEx(from, to, flags|windows.MOVEFILE_WRITE_THROUGH)
		}
	}
	if err != nil {
		_ = os.Remove(source)
		return &os.LinkError{Op: "MoveFileEx", Old: source, New: target, Err: err}
	}
	return nil
}
