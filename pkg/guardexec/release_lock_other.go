//go:build !linux

package guardexec

import "os"

// The privileged socket is Linux-only. Offline tooling still uses floorMu.
func (u *Updater) lockReleaseState(write bool) (func(), error) {
	if !write {
		return nil, deny(CodeUnavailable, "installed automatic update evidence requires Linux")
	}
	return func() {}, nil
}

func tryLock(*os.File) error { return nil }
