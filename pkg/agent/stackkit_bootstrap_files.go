package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// Socket-activated Guard executors are separate processes. The sibling lock
// survives runtime renames and protects the selected CLI through completion.
func (executor *StackKitExecutor) lockRuntime(ctx context.Context, exclusive bool) (func(), error) {
	if !executor.Available() {
		return nil, fmt.Errorf("StackKits runtime paths are not configured")
	}
	parent := filepath.Dir(executor.RuntimeRoot())
	if err := stackKitTrustedDirectoryPath(parent); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkStackKitRuntimeAncestor(root, false); err != nil {
		return nil, err
	}
	name := "." + filepath.Base(executor.RuntimeRoot()) + ".runtime.lock"
	file, err := privatefs.OpenFile(root, name, os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		file, err = privatefs.OpenFile(root, name, os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, err
		}
		locked, err := tryStackKitRuntimeLock(file, exclusive)
		if err != nil {
			_ = file.Close()
			return nil, err
		}
		if locked {
			return func() { releaseStackKitRuntimeLock(file) }, nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = file.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// lostRuntimeFile reports a file a power cut left without its content: it is
// missing or empty, or the file system kept its length and nothing but zero
// bytes.
func lostRuntimeFile(path string) bool {
	file, err := os.Open(path) // #nosec G304 -- a path below the installed runtime root.
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer func() { _ = file.Close() }()
	head := make([]byte, 4096)
	n, err := io.ReadFull(file, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false
	}
	return len(bytes.Trim(head[:n], "\x00")) == 0
}

// RemoveAbandonedRuntimeFiles deletes what an install or download left behind
// when the server lost power or the Guard was stopped in the middle of it. One
// that HoldRuntimeFiles still holds is running, however old it is.
func RemoveAbandonedRuntimeFiles(dir, pattern string) {
	if dir == "" {
		return // Not the folder the process happens to run in.
	}
	paths, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return
	}
	for _, path := range paths {
		if info, err := os.Lstat(path); err == nil && time.Since(info.ModTime()) > abandonedRuntimeFileAge && !runtimeFilesHeld(path) {
			_ = os.RemoveAll(path)
		}
	}
}

// HoldRuntimeFiles marks path as in use until release is called or the process
// ends, so RemoveAbandonedRuntimeFiles leaves it alone.
func HoldRuntimeFiles(path string) (release func()) {
	file, err := os.Open(path) // #nosec G304 -- a working folder the caller just created.
	if err != nil {
		return func() {}
	}
	if held, err := tryStackKitRuntimeLock(file, true); err != nil || !held {
		_ = file.Close()
		return func() {}
	}
	return func() { releaseStackKitRuntimeLock(file) }
}

func runtimeFilesHeld(path string) bool {
	file, err := os.Open(path) // #nosec G304 -- a name the installer's own pattern matched.
	if err != nil {
		return false
	}
	free, err := tryStackKitRuntimeLock(file, true)
	if err != nil || !free {
		_ = file.Close()
		return err == nil
	}
	releaseStackKitRuntimeLock(file)
	return false
}
