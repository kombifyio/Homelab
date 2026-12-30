package guardexec

import (
	"slices"
	"testing"
)

// The matrix rows of section 6 that the golden files do not exercise, one
// mutation of an ordinary eligible workload each.
func TestTerminalEligibilityMatrix(t *testing.T) {
	base := func() TerminalContainerFacts {
		return TerminalContainerFacts{
			ID: "c1", Name: "stackkit-media-main-jellyfin-1", Running: true,
			Labels:   map[string]string{"com.docker.compose.project": "stackkit-media-main", "io.stackkit.lifecycle": "daemon"},
			Mounts:   []TerminalMount{{Type: "volume", Driver: "local", Source: "/var/lib/docker/volumes/stackkit-media-main_config/_data", RW: true}},
			Networks: []string{"stackkit-basement-core"},
		}
	}
	host := TerminalHostFacts{
		Workspaces:           TerminalWorkspaces,
		UnixSockets:          []string{"/run/homelab-guard-executor.sock", "/srv/apps/agent/control.sock"},
		SocketHolderNetworks: map[string][]string{"stackkit-game-main_game-internal": {"wings"}, "bridge": {"proxy"}},
		DockerGroupID:        "998",
	}
	bind := func(source string, rw, file bool) TerminalMount {
		return TerminalMount{Type: "bind", Source: source, RW: rw, RegularFile: file}
	}
	cases := []struct {
		row    string
		mutate func(*TerminalContainerFacts)
		reason string
	}{
		{"E03 named volume", func(*TerminalContainerFacts) {}, ""},
		{"E04 bind of /var/lib/docker", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/var/lib/docker/volumes/x/_data", false, false))
		}, TerminalReasonHostEquivalent},
		{"E04 bind of /", func(c *TerminalContainerFacts) { c.Mounts = []TerminalMount{bind("/", false, false)} }, TerminalReasonHostEquivalent},
		{"E04 bind of /var (ancestor of /var/run)", func(c *TerminalContainerFacts) { c.Mounts = []TerminalMount{bind("/var", false, false)} }, TerminalReasonHostEquivalent},
		{"E05 own config file under /root/my-homelab", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/root/my-homelab/.stackkit/runtime/applications/stackkit-media-main/files/config_x.yaml", false, true))
		}, ""},
		{"E06 config file of another project", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/root/my-homelab/.stackkit/runtime/applications/stackkit-files-main/files/x", false, true))
		}, TerminalReasonHostEquivalent},
		{"E06 config file read-write", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/opt/stackkit/.stackkit/runtime/applications/stackkit-media-main/files/x", true, true))
		}, TerminalReasonHostEquivalent},
		{"E06 config files directory", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/opt/stackkit/.stackkit/runtime/applications/stackkit-media-main/files", false, false))
		}, TerminalReasonHostEquivalent},
		{"E07 media library under /home/<user>/Media", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/home/owner/Media", false, false))
		}, ""},
		{"E08 directory holding a host socket", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/srv/apps", false, false))
		}, TerminalReasonHostEquivalent},
		{"E09 local volume with bind options", func(c *TerminalContainerFacts) {
			c.Mounts = []TerminalMount{{Type: "volume", Driver: "local", VolumeOptions: map[string]string{"type": "none", "o": "bind", "device": "/etc"}}}
		}, TerminalReasonHostEquivalent},
		{"E10 network container:", func(c *TerminalContainerFacts) { c.NetworkMode = "container:abc" }, TerminalReasonHostEquivalent},
		{"E10 pid host", func(c *TerminalContainerFacts) { c.PidMode = "host" }, TerminalReasonHostEquivalent},
		{"E10 ipc container:", func(c *TerminalContainerFacts) { c.IpcMode = "container:abc" }, TerminalReasonHostEquivalent},
		{"E10 cgroupns host", func(c *TerminalContainerFacts) { c.CgroupnsMode = "host" }, TerminalReasonHostEquivalent},
		{"E11 label=disable", func(c *TerminalContainerFacts) { c.SecurityOpt = []string{"label=disable"} }, TerminalReasonHostEquivalent},
		{"E11 systempaths:unconfined", func(c *TerminalContainerFacts) { c.SecurityOpt = []string{"systempaths:unconfined"} }, TerminalReasonHostEquivalent},
		{"E11 masked paths emptied", func(c *TerminalContainerFacts) { c.MaskedPathsSet, c.MaskedPaths = true, []string{} }, TerminalReasonHostEquivalent},
		{"E11 no-new-privileges is fine", func(c *TerminalContainerFacts) { c.SecurityOpt = []string{"no-new-privileges:true"} }, ""},
		{"E11 LABEL=DISABLE in upper case", func(c *TerminalContainerFacts) { c.SecurityOpt = []string{"LABEL=DISABLE"} }, TerminalReasonHostEquivalent},
		{"E11 SELinux type spc_t", func(c *TerminalContainerFacts) { c.SecurityOpt = []string{"label=type:SPC_T"} }, TerminalReasonHostEquivalent},
		{"E11 SELinux type unconfined_t, legacy separator", func(c *TerminalContainerFacts) {
			c.SecurityOpt = []string{"label:type:unconfined_t"}
		}, TerminalReasonHostEquivalent},
		{"E11 SELinux level is fine", func(c *TerminalContainerFacts) { c.SecurityOpt = []string{"label=level:s0:c100,c200"} }, ""},
		{"E11 masked paths without /proc/kcore", func(c *TerminalContainerFacts) {
			c.MaskedPathsSet, c.MaskedPaths = true, []string{"/nonexistent"}
		}, TerminalReasonHostEquivalent},
		{"E11 Docker's default masked paths plus newer ones", func(c *TerminalContainerFacts) {
			c.MaskedPathsSet = true
			c.MaskedPaths = append(slices.Clone(terminalDefaultMaskedPaths), "/proc/interrupts", "/sys/devices/system/cpu/cpu0/thermal_throttle")
		}, ""},
		{"E11 read-only paths emptied", func(c *TerminalContainerFacts) { c.ReadonlyPathsSet, c.ReadonlyPaths = true, []string{} }, TerminalReasonHostEquivalent},
		{"E11 read-only paths without /proc/sysrq-trigger", func(c *TerminalContainerFacts) {
			c.ReadonlyPathsSet, c.ReadonlyPaths = true, []string{"/nonexistent"}
		}, TerminalReasonHostEquivalent},
		{"E11 read-only paths unset", func(c *TerminalContainerFacts) { c.ReadonlyPathsSet, c.ReadonlyPaths = false, nil }, ""},
		{"E11 Docker's default read-only paths", func(c *TerminalContainerFacts) {
			c.ReadonlyPathsSet, c.ReadonlyPaths = true, []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"}
		}, ""},
		{"E12 SYS_ADMIN", func(c *TerminalContainerFacts) { c.CapAdd = []string{"cap_sys_admin"} }, TerminalReasonHostEquivalent},
		{"E12 ALL", func(c *TerminalContainerFacts) { c.CapAdd = []string{"ALL"} }, TerminalReasonHostEquivalent},
		{"E02 dropped ALL, added four defaults", func(c *TerminalContainerFacts) {
			c.CapAdd = []string{"CHOWN", "SETUID", "SETGID", "NET_BIND_SERVICE"}
		}, ""},
		{"E13 /dev/net/tun", func(c *TerminalContainerFacts) { c.Devices = []string{"/dev/net/tun"} }, TerminalReasonHostEquivalent},
		{"E14 /dev/dri/renderD128", func(c *TerminalContainerFacts) { c.Devices = []string{"/dev/dri/renderD128", "/dev/kfd"} }, ""},
		{"E15 privileged", func(c *TerminalContainerFacts) { c.Privileged = true }, TerminalReasonHostEquivalent},
		{"E13 device cgroup rule for block devices", func(c *TerminalContainerFacts) { c.DeviceCgroupRules = []string{"b 8:* rwm"} }, TerminalReasonHostEquivalent},
		{"E13 device cgroup rule for every device", func(c *TerminalContainerFacts) { c.DeviceCgroupRules = []string{"a *:* rwm"} }, TerminalReasonHostEquivalent},
		{"E16 docker socket", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/run/docker.sock", true, false))
		}, TerminalReasonHostEquivalent},
		{"E17 default bridge with a proxy", func(c *TerminalContainerFacts) { c.Networks = []string{"bridge"} }, TerminalReasonHostEquivalent},
		{"E17 core control network", func(c *TerminalContainerFacts) {
			c.Networks = []string{"stackkit-basement-control"}
		}, TerminalReasonHostEquivalent},
		{"E17 joined Cloud core control network", func(c *TerminalContainerFacts) {
			c.Networks = []string{"stackkit-cloud-control-joined"}
		}, TerminalReasonHostEquivalent},
		{"E18 DOCKER_HOST", func(c *TerminalContainerFacts) { c.Env = []string{"DOCKER_HOST=tcp://socket-proxy:2375"} }, TerminalReasonHostEquivalent},
		{"E19 core project", func(c *TerminalContainerFacts) {
			c.Labels = map[string]string{"com.docker.compose.project": "stackkit-basement-core"}
		}, TerminalReasonPlatform},
		{"E19 joined Cloud core project", func(c *TerminalContainerFacts) {
			c.Labels = map[string]string{"com.docker.compose.project": "stackkit-cloud-core-joined", "io.stackkit.lifecycle": "daemon"}
		}, TerminalReasonPlatform},
		{"E19 Guard's own container", func(c *TerminalContainerFacts) { c.Name = "kombify-guard" }, TerminalReasonPlatform},
		{"E20 no lifecycle label", func(c *TerminalContainerFacts) { delete(c.Labels, "io.stackkit.lifecycle") }, TerminalReasonNotManaged},
		{"E20 owner's project", func(c *TerminalContainerFacts) { c.Labels["com.docker.compose.project"] = "media" }, TerminalReasonNotManaged},
		{"E21 one-shot", func(c *TerminalContainerFacts) { c.Labels["io.stackkit.lifecycle"] = "one-shot" }, TerminalReasonOneShot},
		{"E23 paused", func(c *TerminalContainerFacts) { c.Paused = true }, TerminalReasonNotRunning},
		{"E23 restarting", func(c *TerminalContainerFacts) { c.Restarting = true }, TerminalReasonNotRunning},
		{"E26 writable media bind", func(c *TerminalContainerFacts) { c.Mounts = append(c.Mounts, bind("/srv/media", true, false)) }, TerminalReasonHostEquivalent},
		{"E27 /home/<user> without .ssh", func(c *TerminalContainerFacts) { c.Mounts = append(c.Mounts, bind("/home/owner", false, false)) }, TerminalReasonHostEquivalent},
		{"E27 /home/<user>/.config", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/home/owner/.config/app", false, false))
		}, TerminalReasonHostEquivalent},
		{"E28 /var/tmp", func(c *TerminalContainerFacts) { c.Mounts = append(c.Mounts, bind("/var/tmp", false, false)) }, TerminalReasonHostEquivalent},
		{"E28 /var/lib/podman", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/var/lib/podman/x", false, false))
		}, TerminalReasonHostEquivalent},
		{"E28 /var/backups (shadow.bak)", func(c *TerminalContainerFacts) { c.Mounts = append(c.Mounts, bind("/var/backups", false, false)) }, TerminalReasonHostEquivalent},
		{"E28 /var/lib/cloud", func(c *TerminalContainerFacts) { c.Mounts = append(c.Mounts, bind("/var/lib/cloud", false, false)) }, TerminalReasonHostEquivalent},
		{"E28 /var/lib/tailscale", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/var/lib/tailscale/tailscaled.state", false, true))
		}, TerminalReasonHostEquivalent},
		{"E29 local volume with any option", func(c *TerminalContainerFacts) {
			c.Mounts = []TerminalMount{{Type: "volume", Driver: "local", VolumeOptions: map[string]string{"type": "nfs"}}}
		}, TerminalReasonHostEquivalent},
		{"E29 other volume driver", func(c *TerminalContainerFacts) { c.Mounts = []TerminalMount{{Type: "volume", Driver: "rclone"}} }, TerminalReasonHostEquivalent},
		{"E30 CDI without IDs", func(c *TerminalContainerFacts) {
			c.DeviceRequests = []TerminalDeviceRequest{{Driver: "cdi"}}
		}, TerminalReasonHostEquivalent},
		{"E30 CDI other vendor", func(c *TerminalContainerFacts) {
			c.DeviceRequests = []TerminalDeviceRequest{{Driver: "cdi", DeviceIDs: []string{"vendor.com/fpga=0"}}}
		}, TerminalReasonHostEquivalent},
		{"E30 NVIDIA CDI", func(c *TerminalContainerFacts) {
			c.DeviceRequests = []TerminalDeviceRequest{{Driver: "cdi", DeviceIDs: []string{"nvidia.com/gpu=all"}}}
		}, ""},
		{"E31 socket bound under a resolved directory", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, bind("/srv/apps/agent", false, false))
		}, TerminalReasonHostEquivalent},
		{"E32 network peer of a stopped holder", func(c *TerminalContainerFacts) {
			c.Networks = []string{"stackkit-game-main_game-internal"}
		}, TerminalReasonHostEquivalent},
		{"E34 serial adapter", func(c *TerminalContainerFacts) { c.Devices = []string{"/dev/serial/by-id/usb-dongle"} }, TerminalReasonHostEquivalent},
		{"bind propagation rshared", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, TerminalMount{Type: "bind", Source: "/srv/media", Propagation: "rshared"})
		}, TerminalReasonHostEquivalent},
		{"bind propagation slave", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, TerminalMount{Type: "bind", Source: "/srv/media", Propagation: "slave"})
		}, TerminalReasonHostEquivalent},
		{"bind propagation rslave", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, TerminalMount{Type: "bind", Source: "/srv/media", Propagation: "rslave"})
		}, TerminalReasonHostEquivalent},
		{"bind propagation rprivate is fine", func(c *TerminalContainerFacts) {
			c.Mounts = append(c.Mounts, TerminalMount{Type: "bind", Source: "/srv/media", Propagation: "rprivate"})
		}, ""},
		{"group_add docker GID", func(c *TerminalContainerFacts) { c.GroupAdd = []string{"998"} }, TerminalReasonHostEquivalent},
		{"volumes_from", func(c *TerminalContainerFacts) { c.VolumesFrom = []string{"other"} }, TerminalReasonHostEquivalent},
		{"custom runtime", func(c *TerminalContainerFacts) { c.Runtime = "kata" }, TerminalReasonHostEquivalent},
		{"E35 runsc admitted pending B1", func(c *TerminalContainerFacts) { c.Runtime = "runsc" }, ""},
	}
	for _, tc := range cases {
		c := base()
		tc.mutate(&c)
		reason, detail := TerminalEligibility(c, host)
		if reason != tc.reason {
			t.Errorf("%s: reason %q (%s), want %q", tc.row, reason, detail, tc.reason)
		}
	}
	holder := base()
	holder.Mounts = []TerminalMount{{Type: "bind", Source: "/var/run"}}
	if !TerminalEngineSocketHolder(holder) {
		t.Error("a bind of /var/run reaches the docker socket and must count as an engine-socket holder")
	}
}
