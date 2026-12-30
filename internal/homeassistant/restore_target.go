package homeassistant

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"slices"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// RestoreTargetGrant is a person's separate permission to overwrite one lab
// Container with a retained copy. It follows from no backup, read or adoption
// grant and authorizes nothing on the source.
type RestoreTargetGrant struct {
	BindingRef     string `json:"binding_ref"`
	RestoreGranted bool   `json:"restore_granted"`
	// DataExpendable confirms that Core may clear the target's configuration.
	DataExpendable bool `json:"data_expendable"`
	// Core is the target's own address on its internal network and the token of
	// the account created there. It is read per operation: a lab target exists
	// only for the try and must not be needed to start the server.
	Core   LocalAPIConfig    `json:"core"`
	Docker DockerSourceGrant `json:"docker"`
	// ManagementContainerID names the container that runs this server, if any. It
	// is the only other container allowed on the target's network.
	ManagementContainerID string `json:"management_container_id,omitempty"`
}

// restoreTargetLabel has to be on the target itself, set when it was created. A
// mistyped container ID can therefore never select an installation in use.
const restoreTargetLabel = "com.kombify.home-assistant.restore-target"

// RestoreTarget reaches the one granted target. It cannot start, stop or create.
type RestoreTarget struct {
	BindingRef  string
	ContainerID string
	Container   IsolatedContainer
	Connect     func(ctx context.Context, address netip.Addr) (*Client, error)
}

// IsolatedContainer reads the target and says why it is unsuitable.
type IsolatedContainer interface {
	Isolation(ctx context.Context, source ContainerParts) (TargetContainer, error)
	HasDirectory(ctx context.Context, name string) bool
}

// TargetContainer is suitable only when Reasons is empty.
type TargetContainer struct {
	Address netip.Addr
	Reasons []string
}

type dockerTarget struct {
	docker *DockerSource
	// source is only asked which Docker engine the original runs on.
	source     *DockerSource
	bindingRef string
	management string
}

func newRestoreTarget(grant RestoreTargetGrant, source *DockerSource) (*RestoreTarget, error) {
	if grant.BindingRef == "" || !grant.RestoreGranted || !grant.DataExpendable || grant.Core.ViaCore || grant.Core.TokenFile == "" ||
		grant.Docker.Labels[restoreTargetLabel] != grant.BindingRef || (grant.ManagementContainerID != "" && !immutableDockerID.MatchString(grant.ManagementContainerID)) {
		return nil, ErrUnauthorized
	}
	// A literal address can be matched to the inspected container; a name could
	// lead to another instance.
	endpoint, err := url.Parse(grant.Core.Endpoint)
	if err != nil || endpoint.Scheme != "http" {
		return nil, errors.New("a restore target is addressed over HTTP at its container address")
	}
	address, err := netip.ParseAddr(endpoint.Hostname())
	if err != nil || !address.IsPrivate() {
		return nil, errors.New("a restore target is addressed over HTTP at its container address")
	}
	docker, err := NewDockerSource(grant.Docker)
	if err != nil {
		return nil, err
	}
	return &RestoreTarget{BindingRef: grant.BindingRef, ContainerID: grant.Docker.ContainerID,
		Container: &dockerTarget{docker: docker, source: source, bindingRef: grant.BindingRef, management: grant.ManagementContainerID},
		Connect: func(ctx context.Context, observed netip.Addr) (*Client, error) {
			if observed != address {
				return nil, refuse("target_address_differs")
			}
			return localCore(ctx, grant.Core)
		}}, nil
}

func (t *dockerTarget) Isolation(ctx context.Context, source ContainerParts) (TargetContainer, error) {
	c, err := t.docker.inspect(ctx)
	if errors.Is(err, ErrUnauthorized) {
		return TargetContainer{Reasons: []string{"target_container_not_identified"}}, nil
	}
	if err != nil {
		return TargetContainer{}, errors.New("restore target container unavailable")
	}
	sameEngine, err := t.docker.sharesEngine(ctx, t.source)
	if err != nil {
		return TargetContainer{}, errors.New("docker engine of source or restore target unavailable")
	}
	out := TargetContainer{}
	add := func(refused bool, reason string) {
		if refused && !slices.Contains(out.Reasons, reason) {
			out.Reasons = append(out.Reasons, reason)
		}
	}
	add(source.ContainerID == "" || c.ID == source.ContainerID, "target_is_source")
	// Another engine is another place for the home, which only a move may choose.
	// Its networks and addresses also say nothing about what answers here.
	add(!sameEngine, "target_on_another_docker_engine")
	add(c.Config.Labels[restoreTargetLabel] != t.bindingRef, "target_not_labeled")
	add(!c.State.Running, "target_not_running")
	add(noRadios(c) != nil, "target_has_devices")
	add(hostAccess(c), "target_has_host_access")
	add(!ownStorage(c), "target_storage_not_its_own")
	if err = t.network(ctx, c, source, &out, add); err != nil {
		return TargetContainer{}, err
	}
	return out, nil
}

// hostAccess covers what lets a container leave its network or act on the host.
func hostAccess(c container.InspectResponse) bool {
	h := c.HostConfig
	return len(h.CapAdd) > 0 || h.PidMode.IsHost() || h.PidMode.IsContainer() || h.IpcMode.IsHost() || h.IpcMode.IsContainer() || h.UTSMode.IsHost() || h.CgroupnsMode.IsHost() ||
		len(h.ExtraHosts) > 0 || len(h.Links) > 0 || len(h.VolumesFrom) > 0
}

// ownStorage says whether everything the container writes lands in the layer
// Docker made for it alone. Core clears the configuration directory, and nothing
// Docker reports can prove a mounted path separate from the source: links, host
// mounts and network shares give the same data other names.
func ownStorage(c container.InspectResponse) bool {
	h := c.HostConfig
	return len(c.Mounts) == 0 && len(h.Binds) == 0 && len(h.Mounts) == 0 && len(h.Tmpfs) == 0 && !h.ReadonlyRootfs
}

// HasDirectory looks into the target without changing it.
func (t *dockerTarget) HasDirectory(ctx context.Context, name string) bool {
	found, err := t.docker.cli.ContainerStatPath(ctx, t.docker.grant.ContainerID, client.ContainerStatPathOptions{Path: name})
	return err == nil && found.Stat.Mode.IsDir()
}

// published says whether the host forwards a port to the container. The restored
// copy accepts the source's accounts and webhooks and must not be reachable.
func published(c container.InspectResponse) bool {
	if c.HostConfig.PublishAllPorts || len(c.HostConfig.PortBindings) > 0 {
		return true
	}
	for _, bindings := range c.NetworkSettings.Ports {
		if len(bindings) > 0 {
			return true
		}
	}
	return false
}

// network accepts only internal bridges without another container on them: the
// restored copy holds the source's accounts and would otherwise reach its broker,
// its cloud services and its devices.
func (t *dockerTarget) network(ctx context.Context, c container.InspectResponse, source ContainerParts, out *TargetContainer, add func(bool, string)) error {
	const reason = "target_network_not_isolated"
	if c.NetworkSettings == nil || len(c.NetworkSettings.Networks) != 1 || c.HostConfig.NetworkMode.IsHost() || c.HostConfig.NetworkMode.IsContainer() {
		add(true, reason)
		return nil
	}
	add(published(c), "target_port_published")
	for _, attached := range c.NetworkSettings.Networks {
		if attached == nil || attached.NetworkID == "" {
			add(true, reason)
			return nil
		}
		result, err := t.docker.cli.NetworkInspect(ctx, attached.NetworkID, client.NetworkInspectOptions{})
		if err != nil {
			return errors.New("restore target network unavailable")
		}
		n := result.Network
		add(!n.Internal || n.Driver != "bridge" || n.Scope != "local" || slices.Contains(source.Networks, n.ID), reason)
		for id := range n.Containers {
			add(id != c.ID && (t.management == "" || id != t.management || id == source.ContainerID), "target_network_shared")
		}
		out.Address = attached.IPAddress
	}
	add(!out.Address.IsValid(), reason)
	return nil
}
