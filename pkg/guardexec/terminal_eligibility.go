package guardexec

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// Terminal eligibility reasons, a closed vocabulary shared with the inventory
// fact and the product. guardbinding owns it, because the daemon and the
// control plane read it too.
const (
	TerminalReasonNotFound       = guardbinding.TerminalReasonNotFound
	TerminalReasonAmbiguous      = guardbinding.TerminalReasonAmbiguous
	TerminalReasonNotRunning     = guardbinding.TerminalReasonNotRunning
	TerminalReasonPlatform       = guardbinding.TerminalReasonPlatform
	TerminalReasonNotManaged     = guardbinding.TerminalReasonNotManaged
	TerminalReasonOneShot        = guardbinding.TerminalReasonOneShot
	TerminalReasonHostEquivalent = guardbinding.TerminalReasonHostEquivalent
)

// TerminalMount is one mount as the engine reports it, with the bind source
// already resolved on the host (filepath.EvalSymlinks) and, for a volume, the
// driver and options VolumeInspect reports.
type TerminalMount struct {
	Type          string
	Source        string
	RW            bool
	Propagation   string
	Driver        string
	VolumeOptions map[string]string
	// RegularFile is true when the resolved bind source is a regular file.
	RegularFile bool
}

// TerminalDeviceRequest is one HostConfig.DeviceRequests entry.
type TerminalDeviceRequest struct {
	Driver    string
	DeviceIDs []string
}

// TerminalContainerFacts is everything the terminal rule reads about one
// container. Every field is something the engine reports from the container's
// own configuration; nothing comes from the request.
type TerminalContainerFacts struct {
	ID, Name                    string
	Labels                      map[string]string
	Running, Restarting, Paused bool
	Privileged                  bool
	NetworkMode, PidMode        string
	IpcMode, UTSMode            string
	UsernsMode, CgroupnsMode    string
	CapAdd                      []string
	Devices                     []string
	DeviceRequests              []TerminalDeviceRequest
	// DeviceCgroupRules is HostConfig.DeviceCgroupRules: device numbers the
	// container may create and open with mknod, whatever Devices lists.
	DeviceCgroupRules []string
	SecurityOpt       []string
	// MaskedPaths is HostConfig.MaskedPaths; MaskedPathsSet tells an engine
	// that reported a list (the daemon stores its defaults there when the
	// container is created) from one that reported none.
	MaskedPaths    []string
	MaskedPathsSet bool
	// ReadonlyPaths is HostConfig.ReadonlyPaths, with ReadonlyPathsSet as for
	// MaskedPaths.
	ReadonlyPaths    []string
	ReadonlyPathsSet bool
	Runtime          string
	VolumesFrom      []string
	GroupAdd         []string
	Env              []string
	Mounts           []TerminalMount
	Networks         []string
}

// TerminalHostFacts is what the rule reads about the host around a container.
type TerminalHostFacts struct {
	// Workspaces are the StackKits workspace roots whose generated config
	// files may be bound read-only.
	Workspaces []string
	// UnixSockets are the absolute paths of every bound Unix socket in the
	// host network namespace (/proc/net/unix), each with its directory
	// resolved through symlinks.
	UnixSockets []string
	// SocketHolderNetworks maps a Docker network name to the IDs of the
	// containers on it, running or not, that hold a container-engine socket.
	SocketHolderNetworks map[string][]string
	// DockerGroupID is the host's docker group ID, if it has one.
	DockerGroupID string
}

// TerminalWorkspaces are the two StackKits workspace roots the executor knows.
var TerminalWorkspaces = []string{"/opt/stackkit", "/root/my-homelab"}

// terminalCoreProjects are the canonical core Compose projects
// (internal/docker/compose_project.go in StackKits).
var terminalCoreProjects = []string{"stackkit-basement-core", "stackkit-cloud-core", "stackkit-cloud-core-standalone", "stackkit-cloud-core-joined"}

var terminalCoreControlNetworks = []string{
	"stackkit-basement-control", "stackkit-basement-backup", "stackkit-remote-connector", "stackkit-remote-signin",
	"stackkit-cloud-control", "stackkit-cloud-control-standalone", "stackkit-cloud-control-joined",
}

var terminalProjectPattern = regexp.MustCompile(`^stackkit-[a-z0-9][a-z0-9-]*$`)

// terminalDefaultCaps is Docker's default capability set; only these may be
// added back.
var terminalDefaultCaps = []string{
	"CHOWN", "DAC_OVERRIDE", "FSETID", "FOWNER", "MKNOD", "NET_RAW", "SETGID", "SETUID",
	"SETFCAP", "SETPCAP", "NET_BIND_SERVICE", "SYS_CHROOT", "KILL", "AUDIT_WRITE",
}

var terminalRuntimes = []string{"", "runc", "io.containerd.runc.v2", "runsc"}

// terminalRefusedSecurityOpts are compared lower case and without spaces.
var terminalRefusedSecurityOpts = []string{
	"label:disable", "label=disable", "apparmor:unconfined", "apparmor=unconfined",
	"seccomp:unconfined", "seccomp=unconfined", "systempaths:unconfined", "systempaths=unconfined",
}

// terminalRefusedSELinuxTypes are the SELinux process types that run a
// container unconfined.
var terminalRefusedSELinuxTypes = []string{"spc_t", "unconfined_t"}

// terminalDefaultReadonlyPaths are the procfs paths every supported Docker
// Engine mounts read-only by default and stores in HostConfig.ReadonlyPaths.
// A reported list that lacks one of them leaves it writable (for example
// /proc/sysrq-trigger or /proc/sys, which root in the container could then
// write on the host).
var terminalDefaultReadonlyPaths = []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"}

// terminalDefaultMaskedPaths are the paths every supported Docker Engine
// masks by default and stores in HostConfig.MaskedPaths when it creates a
// container. A reported list that lacks one of them unmasks it. Paths that
// only newer engines or some CPUs add (/proc/interrupts, thermal_throttle)
// are not required: a container created by an earlier engine keeps the list
// of that engine.
var terminalDefaultMaskedPaths = []string{
	"/proc/asound", "/proc/acpi", "/proc/kcore", "/proc/keys", "/proc/latency_stats", "/proc/timer_list",
	"/proc/timer_stats", "/proc/sched_debug", "/proc/scsi", "/sys/firmware", "/sys/devices/virtual/powercap",
}

// terminalSensitiveRoots may not be bound, nor any path inside them or above
// them.
var terminalSensitiveRoots = []string{
	"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc", "/root", "/run",
	"/sbin", "/sys", "/tmp", "/usr", "/var/run", "/var/tmp", "/var/log", "/var/lib", "/var/backups",
	"/var/spool/cron", "/opt/stackkit", "/app/.stackkit",
}

// TerminalEngineSockets are the container-engine sockets a bind may not reach.
var TerminalEngineSockets = []string{
	"/run/docker.sock", "/var/run/docker.sock", "/run/containerd/containerd.sock", "/run/podman/podman.sock",
}

// TerminalEligibility applies the container rule of the design (section 6) to
// one container. It returns an empty reason when a terminal may open, or the
// closed reason and a short detail for the refusal. Resolution by exact name
// happens before it.
func TerminalEligibility(c TerminalContainerFacts, h TerminalHostFacts) (reason, detail string) {
	if !c.Running || c.Restarting || c.Paused {
		return TerminalReasonNotRunning, ""
	}
	project := c.Labels["com.docker.compose.project"]
	name := strings.ToLower(strings.TrimPrefix(c.Name, "/"))
	if slices.Contains(terminalCoreProjects, project) || strings.HasPrefix(name, "homelab") || strings.HasPrefix(name, "kombify") {
		return TerminalReasonPlatform, project
	}
	lifecycle, hasLifecycle := c.Labels["io.stackkit.lifecycle"]
	if !hasLifecycle || !terminalProjectPattern.MatchString(project) {
		return TerminalReasonNotManaged, ""
	}
	if lifecycle != "daemon" {
		return TerminalReasonOneShot, lifecycle
	}
	if detail := terminalHostEquivalent(c, h); detail != "" {
		return TerminalReasonHostEquivalent, detail
	}
	if detail := terminalNetworkDetail(c, h); detail != "" {
		return TerminalReasonHostEquivalent, detail
	}
	return "", ""
}

// terminalNetworkDetail returns why a container reaches the engine through
// the network, or "".
func terminalNetworkDetail(c TerminalContainerFacts, h TerminalHostFacts) string {
	for _, holder := range h.SocketHolderNetworks[terminalNetnsKey(c.ID)] {
		if holder != c.ID {
			return "shares its network namespace with an engine-socket holder"
		}
	}
	for _, network := range c.Networks {
		if slices.Contains(terminalCoreControlNetworks, network) {
			return "joins core control network " + network
		}
		for _, holder := range h.SocketHolderNetworks[network] {
			if holder != c.ID {
				return "shares network " + network + " with an engine-socket holder"
			}
		}
	}
	return ""
}

// terminalHostEquivalent returns why a container's own configuration gives
// control of the host, or "".
func terminalHostEquivalent(c TerminalContainerFacts, h TerminalHostFacts) string {
	if detail := terminalPrivilegeDetail(c, h); detail != "" {
		return detail
	}
	project := c.Labels["com.docker.compose.project"]
	for _, m := range c.Mounts {
		if detail := terminalMountDetail(m, project, h); detail != "" {
			return detail
		}
	}
	return ""
}

func terminalPrivilegeDetail(c TerminalContainerFacts, h TerminalHostFacts) string {
	if c.Privileged {
		return "privileged"
	}
	for _, check := range []func(TerminalContainerFacts, TerminalHostFacts) string{
		terminalNamespaceDetail, terminalCapabilityDetail, terminalDeviceDetail, terminalConfinementDetail, terminalSharingDetail,
	} {
		if detail := check(c, h); detail != "" {
			return detail
		}
	}
	return ""
}

func terminalNamespaceDetail(c TerminalContainerFacts, _ TerminalHostFacts) string {
	for _, ns := range []struct{ name, mode string }{{"network_mode", c.NetworkMode}, {"pid", c.PidMode}, {"ipc", c.IpcMode}} {
		if ns.mode == "host" || strings.HasPrefix(ns.mode, "container:") {
			return ns.name + " " + ns.mode
		}
	}
	for _, ns := range []struct{ name, mode string }{{"uts", c.UTSMode}, {"userns_mode", c.UsernsMode}, {"cgroup", c.CgroupnsMode}} {
		if ns.mode == "host" {
			return ns.name + " host"
		}
	}
	return ""
}

func terminalCapabilityDetail(c TerminalContainerFacts, _ TerminalHostFacts) string {
	for _, capability := range c.CapAdd {
		normalized := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(capability)), "CAP_")
		if !slices.Contains(terminalDefaultCaps, normalized) {
			return "capability " + normalized
		}
	}
	return ""
}

func terminalDeviceDetail(c TerminalContainerFacts, _ TerminalHostFacts) string {
	for _, device := range c.Devices {
		if !terminalAllowedDevice(device) {
			return "device " + device
		}
	}
	for _, request := range c.DeviceRequests {
		if !terminalAllowedDeviceRequest(request) {
			return "device request " + request.Driver
		}
	}
	if len(c.DeviceCgroupRules) > 0 {
		return "device cgroup rule " + c.DeviceCgroupRules[0]
	}
	return ""
}

func terminalConfinementDetail(c TerminalContainerFacts, _ TerminalHostFacts) string {
	for _, option := range c.SecurityOpt {
		normalized := strings.ToLower(strings.ReplaceAll(option, " ", ""))
		if slices.Contains(terminalRefusedSecurityOpts, normalized) || terminalUnconfinedLabel(normalized) {
			return "security_opt " + option
		}
	}
	if c.MaskedPathsSet {
		if len(c.MaskedPaths) == 0 {
			return "masked paths empty"
		}
		for _, required := range terminalDefaultMaskedPaths {
			if !slices.Contains(c.MaskedPaths, required) {
				return "masked paths without " + required
			}
		}
	}
	if c.ReadonlyPathsSet {
		for _, required := range terminalDefaultReadonlyPaths {
			if !slices.Contains(c.ReadonlyPaths, required) {
				return "read-only paths without " + required
			}
		}
	}
	if !slices.Contains(terminalRuntimes, c.Runtime) {
		return "runtime " + c.Runtime
	}
	return ""
}

// terminalUnconfinedLabel reports an SELinux label option (label=type:… or
// label:type:…, already lower case without spaces) that selects an unconfined
// process type.
func terminalUnconfinedLabel(option string) bool {
	value, ok := strings.CutPrefix(option, "label=")
	if !ok {
		if value, ok = strings.CutPrefix(option, "label:"); !ok {
			return false
		}
	}
	selType, ok := strings.CutPrefix(value, "type:")
	return ok && slices.Contains(terminalRefusedSELinuxTypes, selType)
}

func terminalSharingDetail(c TerminalContainerFacts, h TerminalHostFacts) string {
	if len(c.VolumesFrom) > 0 {
		return "volumes_from"
	}
	for _, group := range c.GroupAdd {
		if group == "0" || group == "root" || group == "docker" || (h.DockerGroupID != "" && group == h.DockerGroupID) {
			return "group_add " + group
		}
	}
	for _, entry := range c.Env {
		if strings.HasPrefix(entry, "DOCKER_HOST=") {
			return "DOCKER_HOST"
		}
	}
	return ""
}

func terminalAllowedDevice(hostPath string) bool {
	clean := path.Clean(hostPath)
	return pathWithin(clean, "/dev/dri") || clean == "/dev/kfd"
}

func terminalAllowedDeviceRequest(r TerminalDeviceRequest) bool {
	switch r.Driver {
	case "nvidia":
		return true
	case "cdi":
		if len(r.DeviceIDs) == 0 {
			return false
		}
		for _, id := range r.DeviceIDs {
			if !strings.HasPrefix(id, "nvidia.com/gpu=") {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func terminalMountDetail(m TerminalMount, project string, h TerminalHostFacts) string {
	switch m.Type {
	case "volume":
		if (m.Driver == "" || m.Driver == "local") && len(m.VolumeOptions) == 0 {
			return ""
		}
		return "volume " + m.Driver + " with options"
	case "tmpfs", "image":
		return ""
	case "bind":
		return terminalBindDetail(m, project, h)
	default:
		return "mount type " + m.Type
	}
}

func terminalBindDetail(m TerminalMount, project string, h TerminalHostFacts) string {
	source := path.Clean(m.Source)
	if terminalConfigFileBind(m, source, project, h.Workspaces) {
		return ""
	}
	if m.RW {
		return "read-write bind " + source
	}
	if source == "/" || terminalHomeBind(source) || slices.ContainsFunc(terminalSensitiveRoots, func(root string) bool {
		return pathWithin(source, root) || pathWithin(root, source)
	}) {
		return "bind " + source
	}
	if slices.Contains([]string{"shared", "rshared", "slave", "rslave"}, m.Propagation) {
		return "bind propagation " + m.Propagation
	}
	for _, socket := range append(slices.Clone(h.UnixSockets), TerminalEngineSockets...) {
		if pathWithin(path.Clean(socket), source) {
			return "bind " + source + " holds socket " + socket
		}
	}
	return ""
}

// terminalConfigFileBind is the one bind exception: a read-only regular file
// inside the container's own project's generated files directory.
func terminalConfigFileBind(m TerminalMount, source, project string, workspaces []string) bool {
	if m.RW || !m.RegularFile || !terminalProjectPattern.MatchString(project) {
		return false
	}
	for _, workspace := range workspaces {
		dir := path.Join(workspace, ".stackkit/runtime/applications", project, "files")
		if strings.HasPrefix(source, dir+"/") {
			return true
		}
	}
	return false
}

// terminalHomeBind refuses /home, a home directory, and anything under a
// home directory's dot entries.
func terminalHomeBind(source string) bool {
	if pathWithin("/home", source) {
		return true
	}
	if !pathWithin(source, "/home") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(source, "/"), "/")
	return len(parts) <= 2 || strings.HasPrefix(parts[2], ".")
}

// pathWithin reports p == root or p inside root, on cleaned absolute paths.
func pathWithin(p, root string) bool {
	if root == "/" {
		return true
	}
	return p == root || strings.HasPrefix(p, root+"/")
}

// TerminalEngineSocketHolder reports a container that binds a container-engine
// socket, or a directory above one, directly or through a local volume whose
// options bind a host path (type none, o bind, device).
func TerminalEngineSocketHolder(c TerminalContainerFacts) bool {
	for _, m := range c.Mounts {
		source := ""
		switch {
		case m.Type == "bind":
			source = m.Source
		case m.Type == "volume" && (m.Driver == "" || m.Driver == "local") && terminalBindVolume(m.VolumeOptions):
			source = m.VolumeOptions["device"]
		default:
			continue
		}
		source = path.Clean(source)
		for _, socket := range TerminalEngineSockets {
			if pathWithin(socket, source) {
				return true
			}
		}
	}
	return false
}

// terminalBindVolume reports local volume options that bind a host path.
func terminalBindVolume(options map[string]string) bool {
	if options["device"] == "" {
		return false
	}
	for _, option := range strings.Split(options["o"], ",") {
		if option = strings.TrimSpace(option); option == "bind" || option == "rbind" {
			return true
		}
	}
	return false
}

// terminalNetnsKey is the SocketHolderNetworks key under which the holders
// that joined container id's network namespace (network_mode container:id)
// are listed. Docker network names cannot contain a colon.
func terminalNetnsKey(id string) string { return "container:" + id }

// terminalMaxNetnsHops bounds following network_mode container: references.
const terminalMaxNetnsHops = 8

// TerminalSocketHolderNetworks maps each Docker network to the IDs of the
// engine-socket holders a container on it can reach, from the facts of every
// container on the host, running or not. A holder that joined another
// container's network namespace (network_mode container:<id or name>) is
// reachable on that container's networks, and from that container itself,
// listed under terminalNetnsKey. A reference to a container that no longer
// exists adds nothing: the holder cannot start into a namespace that is gone.
func TerminalSocketHolderNetworks(all []TerminalContainerFacts) map[string][]string {
	holders := map[string][]string{}
	add := func(network, id string) {
		if !slices.Contains(holders[network], id) {
			holders[network] = append(holders[network], id)
		}
	}
	for _, c := range all {
		if !TerminalEngineSocketHolder(c) {
			continue
		}
		owner := &c
		for hop := 0; owner != nil && hop < terminalMaxNetnsHops; hop++ {
			ref, joined := strings.CutPrefix(owner.NetworkMode, "container:")
			if !joined {
				break
			}
			if owner = terminalFindContainer(all, ref); owner != nil {
				add(terminalNetnsKey(owner.ID), c.ID)
			}
		}
		if owner == nil {
			continue
		}
		for _, network := range owner.Networks {
			add(network, c.ID)
		}
	}
	return holders
}

// terminalFindContainer resolves a network_mode container: reference the way
// the engine accepts it: full ID, name, or an ID prefix of at least 12.
func terminalFindContainer(all []TerminalContainerFacts, ref string) *TerminalContainerFacts {
	for i := range all {
		if all[i].ID == ref || strings.TrimPrefix(all[i].Name, "/") == ref {
			return &all[i]
		}
	}
	if len(ref) >= 12 {
		for i := range all {
			if strings.HasPrefix(all[i].ID, ref) {
				return &all[i]
			}
		}
	}
	return nil
}
