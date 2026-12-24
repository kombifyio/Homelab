package guardexec

import (
	"context"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// observedCapabilities are the host capabilities only the privileged executor
// measures, through its observer.
var observedCapabilities = []struct {
	name      string
	available func(*Observer, context.Context) bool
}{
	{stackkitcommand.HostSecurityCapability, (*Observer).Supported},
}

// relayedCapability is what the daemon says for one name on the socket.
type relayedCapability struct {
	name string
	// host: the capability belongs to the machine, not to the installed release.
	host bool
}

// relayed maps every name on the socket the daemon may pass on to what Homelab
// reads. It is built from the lists the privileged half measures from, so a new
// capability needs no second entry. A name that is not here is dropped: a mark
// between the two processes (PowerCapability, TerminalContainerCapability), or
// something a newer executor measures and this daemon does not know.
var relayed = func() map[string]relayedCapability {
	names := map[string]relayedCapability{}
	for _, name := range agentpkg.HostCapabilityNames() {
		names[name] = relayedCapability{name: name, host: true}
	}
	for _, capability := range observedCapabilities {
		names[capability.name] = relayedCapability{name: capability.name, host: true}
	}
	for _, capability := range stackkitcommand.ReleaseCapabilities {
		names[capability.SocketName()] = relayedCapability{name: capability.Name}
	}
	return names
}()

func (r *Remote) relayedCapabilities(host bool) []string {
	var capabilities []string
	for _, reported := range r.capabilities() {
		if capability, ok := relayed[reported]; ok && capability.host == host {
			capabilities = append(capabilities, capability.name)
		}
	}
	return capabilities
}

// HostMaintenanceCapabilities passes on what the executor may do on this host,
// cached for a minute so a heartbeat never waits on the socket.
func (r *Remote) HostMaintenanceCapabilities() []string { return r.relayedCapabilities(true) }

// ApplicationCapabilities passes on what the executor measured in the installed
// StackKits release, from the same cached answer.
func (r *Remote) ApplicationCapabilities() []string { return r.relayedCapabilities(false) }

// forgetCapabilities drops the cached answers after something that can change
// the installed release, so the next heartbeat and the next request for work
// say what the executor measures now.
func (r *Remote) forgetCapabilities() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capsAt, r.support = time.Time{}, nil
}
