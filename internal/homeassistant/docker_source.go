package homeassistant

import (
	"context"
	"errors"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// DockerSourceGrant is a local administrator's exact existing-container grant.
// It permits power operations only; missing containers are never recreated.
type DockerSourceGrant struct {
	Endpoint    string            `json:"endpoint"`
	ContainerID string            `json:"container_id"`
	Name        string            `json:"name"`
	ImageID     string            `json:"image_id"`
	Labels      map[string]string `json:"labels"`
}
type SourceLifecycle interface {
	Stop(context.Context) (bool, error)
	Start(context.Context) (bool, error)
	Stopped(context.Context) (bool, error)
	VerifyNoRadios(context.Context) error
	// VerifyStaysOff fails when the host would start a stopped source again.
	VerifyStaysOff(context.Context) error
}
type DockerSource struct {
	cli   *client.Client
	grant DockerSourceGrant
}

var immutableDockerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

func NewDockerSource(grant DockerSourceGrant) (*DockerSource, error) {
	if (!strings.HasPrefix(grant.Endpoint, "unix:///") && !strings.HasPrefix(grant.Endpoint, "npipe:////./pipe/")) || !immutableDockerID.MatchString(grant.ContainerID) || !strings.HasPrefix(grant.ImageID, "sha256:") || !immutableDockerID.MatchString(strings.TrimPrefix(grant.ImageID, "sha256:")) || grant.Name == "" || grant.Labels == nil {
		return nil, ErrUnauthorized
	}
	cli, err := client.New(client.WithHost(grant.Endpoint), client.WithTimeout(45*time.Second))
	if err != nil {
		return nil, err
	}
	return &DockerSource{cli: cli, grant: grant}, nil
}

// ContainerID names the exact granted container.
func (d *DockerSource) ContainerID() string { return d.grant.ContainerID }
func (d *DockerSource) inspect(ctx context.Context) (container.InspectResponse, error) {
	out, err := d.cli.ContainerInspect(ctx, d.grant.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return out.Container, err
	}
	c := out.Container
	if c.ID != d.grant.ContainerID || strings.TrimPrefix(c.Name, "/") != strings.TrimPrefix(d.grant.Name, "/") || c.Image != d.grant.ImageID || c.Config == nil || !reflect.DeepEqual(c.Config.Labels, d.grant.Labels) || c.State == nil || c.HostConfig == nil {
		return c, ErrUnauthorized
	}
	if c.HostConfig.AutoRemove || c.State.Dead || c.State.Restarting || c.State.Paused {
		return c, errors.New("source container cannot safely retain its original lifecycle")
	}
	return c, nil
}

// sharesEngine says whether both containers run on the same Docker engine. Two
// sockets can lead to one engine, and a local socket to one on another machine.
func (d *DockerSource) sharesEngine(ctx context.Context, other *DockerSource) (bool, error) {
	if other == nil {
		return false, nil
	}
	if d.grant.Endpoint == other.grant.Endpoint {
		return true, nil
	}
	own, err := d.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return false, err
	}
	others, err := other.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return false, err
	}
	return own.Info.ID != "" && own.Info.ID == others.Info.ID, nil
}
func (d *DockerSource) VerifyNoRadios(ctx context.Context) error {
	c, err := d.inspect(ctx)
	if err != nil {
		return err
	}
	return noRadios(c)
}

// VerifyStaysOff accepts only the restart policies under which Docker leaves a
// container off that was stopped on purpose, also after Docker restarts.
func (d *DockerSource) VerifyStaysOff(ctx context.Context) error {
	c, err := d.inspect(ctx)
	if err != nil {
		return err
	}
	switch c.HostConfig.RestartPolicy.Name {
	case "", container.RestartPolicyDisabled, container.RestartPolicyUnlessStopped:
		return nil
	}
	return errors.New("source container restarts with Docker; set its restart policy to unless-stopped before the move")
}

func noRadios(c container.InspectResponse) error {
	if c.HostConfig.Privileged || len(c.HostConfig.Devices) > 0 || len(c.HostConfig.DeviceRequests) > 0 || len(c.HostConfig.DeviceCgroupRules) > 0 {
		return errors.New("container radio passthrough requires a separately authorized transfer adapter")
	}
	for _, m := range c.Mounts {
		if m.Source == "/dev" || strings.HasPrefix(m.Source, "/dev/") || m.Destination == "/dev" || strings.HasPrefix(m.Destination, "/dev/") {
			return errors.New("container device mount cannot be migrated implicitly")
		}
	}
	return nil
}

// ContainerParts is what the running container has besides its configuration
// directory. Only names leave the host, never environment values.
type ContainerParts struct {
	Volumes        []string
	HostDevices    bool
	ReleaseVersion string
	// The remaining fields only tell a restore target apart from this container.
	ContainerID string
	Networks    []string
}

// ContainerInventory reads the source and can do nothing else to it.
type ContainerInventory interface {
	Parts(context.Context) (ContainerParts, error)
}

func (d *DockerSource) Parts(ctx context.Context) (ContainerParts, error) {
	c, err := d.inspect(ctx)
	if err != nil {
		return ContainerParts{}, err
	}
	out := ContainerParts{ReleaseVersion: c.Config.Labels["io.hass.version"], HostDevices: noRadios(c) != nil, ContainerID: c.ID}
	if c.NetworkSettings != nil {
		for _, attached := range c.NetworkSettings.Networks {
			if attached != nil {
				out.Networks = append(out.Networks, attached.NetworkID)
			}
		}
	}
	for _, m := range c.Mounts {
		switch {
		case m.Destination == "/config", strings.HasPrefix(m.Destination, "/config/"), m.Destination == "/etc/localtime", m.Destination == "/etc/timezone",
			m.Destination == "/dev", strings.HasPrefix(m.Destination, "/dev/"):
		default:
			out.Volumes = append(out.Volumes, m.Destination)
		}
	}
	return out, nil
}
func (d *DockerSource) Stopped(ctx context.Context) (bool, error) {
	c, err := d.inspect(ctx)
	return err == nil && !c.State.Running, err
}
func (d *DockerSource) Stop(ctx context.Context) (bool, error) {
	c, err := d.inspect(ctx)
	if err != nil {
		return false, err
	}
	if !c.State.Running {
		return true, nil
	}
	timeout := 30
	if _, err = d.cli.ContainerStop(ctx, d.grant.ContainerID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		return false, err
	}
	return d.Stopped(ctx)
}
func (d *DockerSource) Start(ctx context.Context) (bool, error) {
	c, err := d.inspect(ctx)
	if err != nil {
		return false, err
	}
	if c.State.Running {
		return true, nil
	}
	if _, err = d.cli.ContainerStart(ctx, d.grant.ContainerID, client.ContainerStartOptions{}); err != nil {
		return false, err
	}
	c, err = d.inspect(ctx)
	return err == nil && c.State.Running, err
}
