package agent

import "os"

// hostPreparationLock is held by install.sh while it installs the container
// runtime on a server that is already connected. The kernel frees it when that
// process ends in any way; the file itself stays until the server restarts.
const hostPreparationLock = "/run/homelab-host-preparation.lock"

// HostPreparationRunning reports whether the installer still prepares this server.
func HostPreparationRunning() bool {
	file, err := os.Open(hostPreparationLock)
	if err != nil {
		return false
	}
	free, err := tryStackKitRuntimeLock(file, false)
	if err == nil && !free {
		_ = file.Close()
		return true
	}
	releaseStackKitRuntimeLock(file)
	return false
}
