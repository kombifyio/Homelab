package agent

import "github.com/kombifyio/homelab/pkg/containerruntime"

// HostPreparationRunning reports whether the container runtime of this server
// is being prepared right now.
func HostPreparationRunning() bool { return containerruntime.Preparing() }
