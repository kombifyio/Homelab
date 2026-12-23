//go:build windows

package guardexec

// syncDir is a no-op on Windows. A directory opened for reading cannot be
// flushed (FlushFileBuffers reports access denied), so the shared helpers
// publish through a write-through move instead (publish_windows.go), and the
// remaining callers are the Linux-only update machinery. This mirrors
// pkg/agent/journal's Windows directory sync.
func syncDir(string) error { return nil }
