//go:build windows

package containerruntime

// Preparing is always false: only a Linux server is prepared.
func Preparing() bool { return false }
