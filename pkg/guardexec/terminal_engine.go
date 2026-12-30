package guardexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kombifyio/homelab/pkg/containerruntime"
)

// TerminalExecCommand is the constant command of every terminal session: an
// interactive bash when the image has one, else sh. exec makes the shell the
// session leader the kill sequence targets.
var TerminalExecCommand = []string{"/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash || exec sh"}

// TerminalExecEnv is the whole environment of a session.
var TerminalExecEnv = []string{"TERM=xterm-256color"}

// terminalEngineSocket is the only engine endpoint the terminal executor dials.
const terminalEngineSocket = "unix://" + terminalEngineSocketPath

// terminalEngineSocketPath is the local engine socket.
const terminalEngineSocketPath = "/var/run/docker.sock"

// terminalEngineCallTimeout bounds every Engine API call of a session and
// of the reaper. It is below the unit's TimeoutStopSec, so teardown never
// outlives the unit waiting for a stalled engine.
const terminalEngineCallTimeout = 5 * time.Second

// errTerminalNotFound and errTerminalAmbiguous are resolution refusals.
var (
	errTerminalNotFound  = errors.New(TerminalReasonNotFound)
	errTerminalAmbiguous = errors.New(TerminalReasonAmbiguous)
)

// errTerminalExecNotStarted marks an attach failure that proves the exec was
// never started: the engine was not reached, or it answered without the
// upgrade, which the engine sends before it starts an exec. Every other
// attach failure leaves open whether the exec runs.
var errTerminalExecNotStarted = errors.New("the exec was never started")

// terminalAttachNeverStarted classifies an ExecAttach error from the client:
// a failed dial (the request never left this host) or the client's answer to
// a response other than 101 Switching Protocols. A message that does not
// match counts as possibly started.
func terminalAttachNeverStarted(err error) bool {
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "unable to upgrade to ")
}

// terminalUnresolvedError is a bind source or device path that cannot be
// resolved on the host. The container is refused: the rule cannot judge a
// path it cannot see.
type terminalUnresolvedError struct{ path string }

func (e *terminalUnresolvedError) Error() string { return "unresolvable host path " + e.path }

// terminalExecState is the engine's view of one exec.
type terminalExecState struct {
	Running  bool
	PID      int
	ExitCode int
}

// terminalEngine is the container engine as the terminal executor uses it.
// Every container argument is a full ID the executor resolved itself.
type terminalEngine interface {
	// Rootless reports an engine whose PIDs live in another namespace.
	Rootless(ctx context.Context) (bool, error)
	// Resolve returns the full ID of the one container with exactly this
	// name; an ID prefix is never interpreted.
	Resolve(ctx context.Context, name string) (string, error)
	// Facts returns the rule's facts and the PID of the container's init
	// process.
	Facts(ctx context.Context, id string) (TerminalContainerFacts, int, error)
	// SocketHolders maps each network to the IDs of the containers on it,
	// running or not, that hold a container-engine socket.
	SocketHolders(ctx context.Context) (map[string][]string, error)
	ExecCreate(ctx context.Context, id string, cols, rows int) (string, error)
	ExecAttach(ctx context.Context, execID string) (net.Conn, error)
	ExecInspect(ctx context.Context, execID string) (terminalExecState, error)
	ExecResize(ctx context.Context, execID string, cols, rows int) error
}

// mobyTerminalEngine is the Docker Engine API on the local socket.
type mobyTerminalEngine struct{ cli *client.Client }

func newMobyTerminalEngine(ctx context.Context) (*mobyTerminalEngine, error) {
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return nil, err
	}
	cli, err := client.New(client.WithHost(terminalEngineSocket))
	if err != nil {
		return nil, err
	}
	return &mobyTerminalEngine{cli: cli}, nil
}

func (e *mobyTerminalEngine) Close() error { return e.cli.Close() }

func (e *mobyTerminalEngine) Rootless(ctx context.Context) (bool, error) {
	info, err := e.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return false, err
	}
	for _, option := range info.Info.SecurityOptions {
		if strings.Contains(option, "name=rootless") {
			return true, nil
		}
	}
	return false, nil
}

func (e *mobyTerminalEngine) Resolve(ctx context.Context, name string) (string, error) {
	list, err := e.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("name", "^/"+name+"$")})
	if err != nil {
		return "", err
	}
	var ids []string
	for _, item := range list.Items {
		if slices.Contains(item.Names, "/"+name) {
			ids = append(ids, item.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", errTerminalNotFound
	case 1:
		return ids[0], nil
	default:
		return "", errTerminalAmbiguous
	}
}

func (e *mobyTerminalEngine) Facts(ctx context.Context, id string) (TerminalContainerFacts, int, error) {
	inspect, err := e.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return TerminalContainerFacts{}, 0, err
	}
	c := inspect.Container
	if c.ID != id || c.State == nil || c.HostConfig == nil || c.Config == nil {
		return TerminalContainerFacts{}, 0, errors.New("the engine returned an incomplete container record")
	}
	facts, err := terminalFactsFromInspect(c)
	if err != nil {
		return TerminalContainerFacts{}, 0, err
	}
	for i, m := range facts.Mounts {
		if m.Type == "volume" {
			volume, err := e.cli.VolumeInspect(ctx, c.Mounts[i].Name, client.VolumeInspectOptions{})
			if err != nil {
				return TerminalContainerFacts{}, 0, fmt.Errorf("inspect volume %s: %w", c.Mounts[i].Name, err)
			}
			facts.Mounts[i].Driver, facts.Mounts[i].VolumeOptions = volume.Volume.Driver, volume.Volume.Options
		}
	}
	return facts, c.State.Pid, nil
}

// terminalFactsFromInspect maps an inspect record onto the rule's facts and
// resolves every bind source and device path on the host. A path that cannot
// be resolved is a terminalUnresolvedError: the container is refused.
func terminalFactsFromInspect(c container.InspectResponse) (TerminalContainerFacts, error) {
	hc := c.HostConfig
	facts := TerminalContainerFacts{
		ID: c.ID, Name: strings.TrimPrefix(c.Name, "/"), Labels: c.Config.Labels,
		Running: c.State.Running, Restarting: c.State.Restarting, Paused: c.State.Paused,
		Privileged: hc.Privileged, NetworkMode: string(hc.NetworkMode), PidMode: string(hc.PidMode),
		IpcMode: string(hc.IpcMode), UTSMode: string(hc.UTSMode), UsernsMode: string(hc.UsernsMode),
		CgroupnsMode: string(hc.CgroupnsMode), CapAdd: hc.CapAdd, SecurityOpt: hc.SecurityOpt,
		DeviceCgroupRules: hc.DeviceCgroupRules,
		MaskedPaths:       hc.MaskedPaths, MaskedPathsSet: hc.MaskedPaths != nil,
		ReadonlyPaths: hc.ReadonlyPaths, ReadonlyPathsSet: hc.ReadonlyPaths != nil, Runtime: hc.Runtime,
		VolumesFrom: hc.VolumesFrom, GroupAdd: hc.GroupAdd, Env: c.Config.Env,
	}
	if facts.Labels == nil {
		facts.Labels = map[string]string{}
	}
	for _, d := range hc.Devices {
		resolved, err := filepath.EvalSymlinks(d.PathOnHost)
		if err != nil {
			return TerminalContainerFacts{}, &terminalUnresolvedError{path: d.PathOnHost}
		}
		facts.Devices = append(facts.Devices, resolved)
	}
	for _, r := range hc.DeviceRequests {
		facts.DeviceRequests = append(facts.DeviceRequests, TerminalDeviceRequest{Driver: r.Driver, DeviceIDs: r.DeviceIDs})
	}
	for _, m := range c.Mounts {
		mount := TerminalMount{Type: string(m.Type), Source: m.Source, RW: m.RW, Propagation: string(m.Propagation), Driver: m.Driver}
		if mount.Type == "bind" {
			resolved, err := filepath.EvalSymlinks(m.Source)
			if err != nil {
				return TerminalContainerFacts{}, &terminalUnresolvedError{path: m.Source}
			}
			mount.Source = resolved
			if info, err := os.Stat(mount.Source); err == nil {
				mount.RegularFile = info.Mode().IsRegular()
			}
		}
		facts.Mounts = append(facts.Mounts, mount)
	}
	if c.NetworkSettings != nil {
		for name := range c.NetworkSettings.Networks {
			facts.Networks = append(facts.Networks, name)
		}
		slices.Sort(facts.Networks)
	}
	return facts, nil
}

// SocketHolders lists every container, running or not, with what
// TerminalSocketHolderNetworks needs: its names, its network mode, its
// networks and its mounts, a local volume with its options. A bind source or
// volume device that cannot be resolved is compared as written: a path that
// does not exist holds no socket now, and its literal form still matches an
// engine socket path.
func (e *mobyTerminalEngine) SocketHolders(ctx context.Context) (map[string][]string, error) {
	list, err := e.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	all := make([]TerminalContainerFacts, 0, len(list.Items))
	for _, item := range list.Items {
		facts := TerminalContainerFacts{ID: item.ID, NetworkMode: item.HostConfig.NetworkMode, Name: terminalCanonicalName(item.Names)}
		for _, m := range item.Mounts {
			mount := TerminalMount{Type: string(m.Type), Source: resolvedOrWritten(m.Source), Driver: m.Driver}
			if mount.Type == "volume" && (m.Driver == "" || m.Driver == "local") {
				volume, err := e.cli.VolumeInspect(ctx, m.Name, client.VolumeInspectOptions{})
				if err != nil {
					return nil, fmt.Errorf("inspect volume %s: %w", m.Name, err)
				}
				mount.VolumeOptions = maps.Clone(volume.Volume.Options)
				if device := mount.VolumeOptions["device"]; device != "" {
					mount.VolumeOptions["device"] = resolvedOrWritten(device)
				}
			}
			facts.Mounts = append(facts.Mounts, mount)
		}
		if item.NetworkSettings != nil {
			// The default bridge appears here as "bridge"; containers on it
			// reach each other by IP.
			for network := range item.NetworkSettings.Networks {
				facts.Networks = append(facts.Networks, network)
			}
		}
		all = append(all, facts)
	}
	return TerminalSocketHolderNetworks(all), nil
}

func resolvedOrWritten(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func (e *mobyTerminalEngine) ExecCreate(ctx context.Context, id string, cols, rows int) (string, error) {
	created, err := e.cli.ExecCreate(ctx, id, client.ExecCreateOptions{
		TTY: true, AttachStdin: true, AttachStdout: true, AttachStderr: true,
		ConsoleSize: client.ConsoleSize{Height: uint(rows), Width: uint(cols)}, // #nosec G115 -- clamped to 5..200 and 20..400.
		Env:         TerminalExecEnv, Cmd: TerminalExecCommand,
	})
	return created.ID, err
}

// ExecAttach honors ctx's deadline also while the engine answers the
// upgrade: the client reads that answer on the raw connection, which its
// context does not bound. A late attach is closed when it arrives.
func (e *mobyTerminalEngine) ExecAttach(ctx context.Context, execID string) (net.Conn, error) {
	type attachResult struct {
		conn net.Conn
		err  error
	}
	done := make(chan attachResult, 1)
	go func() {
		attached, err := e.cli.ExecAttach(ctx, execID, client.ExecAttachOptions{TTY: true})
		if err != nil {
			if terminalAttachNeverStarted(err) {
				err = fmt.Errorf("%w: %w", errTerminalExecNotStarted, err)
			}
			done <- attachResult{err: err}
			return
		}
		done <- attachResult{conn: &hijackedConn{Conn: attached.Conn, reader: attached.Reader}}
	}()
	select {
	case result := <-done:
		return result.conn, result.err
	case <-ctx.Done():
		go func() {
			if late := <-done; late.conn != nil {
				_ = late.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func (e *mobyTerminalEngine) ExecInspect(ctx context.Context, execID string) (terminalExecState, error) {
	inspect, err := e.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	return terminalExecState{Running: inspect.Running, PID: inspect.PID, ExitCode: inspect.ExitCode}, err
}

func (e *mobyTerminalEngine) ExecResize(ctx context.Context, execID string, cols, rows int) error {
	_, err := e.cli.ExecResize(ctx, execID, client.ExecResizeOptions{Height: uint(rows), Width: uint(cols)}) // #nosec G115 -- clamped.
	return err
}

// hijackedConn reads through the client's buffered reader, which may already
// hold bytes the engine sent with the upgrade response.
type hijackedConn struct {
	net.Conn
	reader interface{ Read([]byte) (int, error) }
}

func (h *hijackedConn) Read(p []byte) (int, error) { return h.reader.Read(p) }

// dockerGroupID is the host's docker group ID, or "".
func dockerGroupID() string {
	if group, err := user.LookupGroup("docker"); err == nil {
		return group.Gid
	}
	return ""
}
