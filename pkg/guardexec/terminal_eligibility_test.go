package guardexec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// The terminal container rule decides, on the host, whether a shell may open
// in a container. These tests evaluate the Go rule over every module's rendered
// compose file (homelab lives in the StackKits repository, so the golden files
// are at ../../../modules) and over the renderer's own shapes, and compare the
// result with Appendix A of the design document. The rule and the document
// therefore cannot drift apart: changing one without the other fails here.

const (
	terminalDesignDoc  = "../../docs/APPLICATION-TERMINAL-GUARD-EXECUTOR.md"
	terminalGoldenGlob = "../../../modules/*/golden/compose.yaml"
)

// composeDoc is the part of a compose file the rule's inputs come from.
type composeDoc struct {
	Name     string                    `yaml:"name"`
	Services map[string]map[string]any `yaml:"services"`
	Networks map[string]map[string]any `yaml:"networks"`
}

type composeSet struct {
	source string // "modules/<m>" or a variant group label
	doc    composeDoc
}

// composeFacts maps one compose service onto the facts Docker reports for the
// container it creates: labels plus com.docker.compose.project, the
// HostConfig fields, mounts (named volume = local volume without options,
// ./x = bind under the project directory, absolute = bind) and resolved
// network names.
func composeFacts(project, service string, svc map[string]any, networks map[string]map[string]any) TerminalContainerFacts {
	c := TerminalContainerFacts{
		ID: project + "-" + service, Name: project + "-" + service + "-1", Running: true,
		Labels: map[string]string{"com.docker.compose.project": project},
	}
	if name, ok := svc["container_name"].(string); ok {
		c.Name = name
	}
	switch labels := svc["labels"].(type) {
	case map[string]any:
		for k, v := range labels {
			c.Labels[k] = fmt.Sprint(v)
		}
	case []any:
		for _, l := range labels {
			k, v, _ := strings.Cut(fmt.Sprint(l), "=")
			c.Labels[k] = v
		}
	}
	str := func(key string) string { s, _ := svc[key].(string); return s }
	c.NetworkMode, c.PidMode, c.IpcMode = str("network_mode"), str("pid"), str("ipc")
	if peer, ok := strings.CutPrefix(c.NetworkMode, "service:"); ok {
		c.NetworkMode = "container:" + project + "-" + peer
	}
	c.UTSMode, c.UsernsMode, c.CgroupnsMode, c.Runtime = str("uts"), str("userns_mode"), str("cgroup"), str("runtime")
	c.Privileged, _ = svc["privileged"].(bool)
	c.CapAdd = composeStrings(svc["cap_add"])
	c.SecurityOpt = composeStrings(svc["security_opt"])
	c.VolumesFrom = composeStrings(svc["volumes_from"])
	c.GroupAdd = composeStrings(svc["group_add"])
	for _, d := range composeStrings(svc["devices"]) {
		host, _, _ := strings.Cut(d, ":")
		c.Devices = append(c.Devices, host)
	}
	if deploy, ok := svc["deploy"].(map[string]any); ok {
		if resources, ok := deploy["resources"].(map[string]any); ok {
			if reservations, ok := resources["reservations"].(map[string]any); ok {
				devices, _ := reservations["devices"].([]any)
				for _, raw := range devices {
					r, _ := raw.(map[string]any)
					driver, _ := r["driver"].(string)
					c.DeviceRequests = append(c.DeviceRequests, TerminalDeviceRequest{Driver: driver, DeviceIDs: composeStrings(r["device_ids"])})
				}
			}
		}
	}
	switch env := svc["environment"].(type) {
	case map[string]any:
		for k, v := range env {
			c.Env = append(c.Env, k+"="+fmt.Sprint(v))
		}
	case []any:
		c.Env = composeStrings(env)
	}
	c.Mounts = composeMounts(project, svc["volumes"])
	if c.NetworkMode == "" {
		c.Networks = composeNetworks(project, svc["networks"], networks)
	}
	return c
}

func composeStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

func composeMounts(project string, v any) []TerminalMount {
	list, _ := v.([]any)
	var out []TerminalMount
	for _, raw := range list {
		var m TerminalMount
		switch entry := raw.(type) {
		case string:
			parts := strings.Split(entry, ":")
			m.Source = parts[0]
			m.RW = len(parts) <= 2 || !strings.Contains(parts[2], "ro")
			m.Type = "volume"
			if strings.HasPrefix(m.Source, "/") || strings.HasPrefix(m.Source, "./") {
				m.Type = "bind"
			}
		case map[string]any:
			m.Type, _ = entry["type"].(string)
			m.Source, _ = entry["source"].(string)
			ro, _ := entry["read_only"].(bool)
			m.RW = !ro
			if bind, ok := entry["bind"].(map[string]any); ok {
				m.Propagation, _ = bind["propagation"].(string)
			}
		}
		if m.Type == "volume" {
			m.Driver, m.Source = "local", "/var/lib/docker/volumes/"+project+"_"+m.Source+"/_data"
		}
		if m.Type == "bind" && strings.HasPrefix(m.Source, "./") {
			// Compose resolves ./ against the project directory the StackKits
			// renderer writes; generated config files are regular files.
			m.Source = path.Join(TerminalWorkspaces[1], ".stackkit/runtime/applications", project, m.Source[2:])
			m.RegularFile = strings.Contains(m.Source, "/files/")
		}
		out = append(out, m)
	}
	return out
}

func composeNetworks(project string, v any, declared map[string]map[string]any) []string {
	var keys []string
	switch nets := v.(type) {
	case []any:
		keys = composeStrings(nets)
	case map[string]any:
		for k := range nets {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		keys = []string{"default"}
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if name, ok := declared[k]["name"].(string); ok && name != "" {
			out = append(out, name)
			continue
		}
		out = append(out, project+"_"+k)
	}
	return out
}

// renderAtRuntime adds what the StackKits renderer injects at apply time that
// the golden files do not show: Wings' Docker lifecycle mounts
// (DockerLifecycleOwner in standalone_compose_workload.go).
func renderAtRuntime(set composeSet) composeSet {
	switch set.source {
	case "modules/calagopus", "modules/pelican", "modules/pterodactyl":
	default:
		return set
	}
	services := map[string]map[string]any{}
	for name, svc := range set.doc.Services {
		copied := map[string]any{}
		for k, v := range svc {
			copied[k] = v
		}
		if name == "wings" {
			volumes, _ := copied["volumes"].([]any)
			copied["volumes"] = append(append([]any{}, volumes...),
				map[string]any{"type": "bind", "source": "/var/run/docker.sock"},
				map[string]any{"type": "bind", "source": "/var/lib/docker/containers", "read_only": true})
		}
		services[name] = copied
	}
	set.doc.Services = services
	return set
}

// terminalVariants are the renderer's own shapes the golden files do not
// cover: stacked own applications, optional renderer features and the
// Basement core as basement_core.go renders it (no io.stackkit labels).
const terminalVariants = `
own:
  name: stackkit-own-notes-main
  networks: {stackkit-routing: {name: stackkit-basement-core, external: true}}
  services:
    own-notes: &own
      labels: {io.stackkit.health-failure: blocking, io.stackkit.lifecycle: daemon}
      cap_drop: [ALL]
      cap_add: [CHOWN, SETUID, SETGID, NET_BIND_SERVICE]
      security_opt: ["no-new-privileges:true"]
      volumes: ["own-notes-data:/data"]
      networks: [stackkit-routing]
    own-notes-firewalled:
      <<: *own
      labels: {io.stackkit.health-failure: blocking, io.stackkit.lifecycle: daemon, io.stackkit.own-egress: v1}
      dns: [1.1.1.1]
    own-notes-config:
      <<: *own
      volumes: ["own-notes-data:/data", "./files/etc_app.conf:/etc/app.conf:ro"]
variants:
  name: stackkit-variants-main
  networks: {stackkit-routing: {name: stackkit-basement-core, external: true}, wings-internal: {}}
  services:
    gpu-nvidia-cdi: &w
      labels: {io.stackkit.health-failure: blocking, io.stackkit.lifecycle: daemon}
      volumes: ["app-data:/data"]
      networks: [stackkit-routing]
      deploy: {resources: {reservations: {devices: [{driver: cdi, device_ids: ["nvidia.com/gpu=all"], capabilities: [gpu]}]}}}
    gpu-amd-rocm: {<<: *w, deploy: {}, devices: ["/dev/kfd:/dev/kfd", "/dev/dri:/dev/dri"]}
    kvm: {<<: *w, deploy: {}, devices: ["/dev/kvm:/dev/kvm"]}
    tun: {<<: *w, deploy: {}, devices: ["/dev/net/tun:/dev/net/tun"], cap_add: [NET_ADMIN]}
    android-binder: {<<: *w, deploy: {}, devices: ["/dev/binder:/dev/binder"], privileged: true}
    media-library-ro: {<<: *w, deploy: {}, volumes: [{type: bind, source: /srv/media, target: /media, read_only: true}]}
    media-library-under-home: {<<: *w, deploy: {}, volumes: [{type: bind, source: /home/owner/Media, target: /media, read_only: true}]}
    lan-announcer-host-network: {<<: *w, deploy: {}, network_mode: host, networks: []}
    sandbox-runsc: {<<: *w, deploy: {}, runtime: runsc}
    wings:
      <<: *w
      deploy: {}
      volumes:
        - {type: bind, source: /var/run/docker.sock, target: /var/run/docker.sock}
        - {type: bind, source: /var/lib/docker/containers, target: /var/lib/docker/containers, read_only: true}
      networks: [wings-internal]
    wings-network-peer: {<<: *w, deploy: {}, networks: [wings-internal]}
    zigbee-usb-adapter: {<<: *w, deploy: {}, devices: ["/dev/serial/by-id/usb-dongle:/dev/zigbee"]}
    matter-or-homekit-companion: {<<: *w, deploy: {}, network_mode: host, networks: []}
    dockur-windows: {<<: *w, deploy: {}, devices: ["/dev/kvm:/dev/kvm", "/dev/net/tun:/dev/net/tun"], cap_add: [NET_ADMIN]}
    redroid: {<<: *w, deploy: {}, devices: ["/dev/binder:/dev/binder"], privileged: true}
    rw-media-bind: {<<: *w, deploy: {}, volumes: [{type: bind, source: /srv/media, target: /media}]}
    home-user-bind-ro: {<<: *w, deploy: {}, volumes: [{type: bind, source: /home/owner, target: /h, read_only: true}]}
    home-dotdir-bind-ro: {<<: *w, deploy: {}, volumes: [{type: bind, source: /home/owner/.config, target: /c, read_only: true}]}
    tmp-bind-ro: {<<: *w, deploy: {}, volumes: [{type: bind, source: /tmp, target: /t, read_only: true}]}
core:
  name: stackkit-basement-core
  networks: {basement-core: {name: stackkit-basement-core}, basement-control: {name: stackkit-basement-control}}
  services:
    router: {networks: [basement-core, basement-control]}
    router-remote: {networks: [basement-core, basement-control]}
    socket-proxy:
      networks: [basement-control]
      volumes: ["/var/run/docker.sock:/var/run/docker.sock:ro"]
    pocketid: {networks: [basement-core]}
    tinyauth: {networks: [basement-core]}
    step-ca: {networks: [basement-core]}
    lan-dns: {networks: [basement-core]}
    coolify: {networks: [basement-core, basement-control]}
    coolify-postgres: {networks: [basement-control]}
    coolify-redis: {networks: [basement-control]}
    coolify-realtime: {networks: [basement-control]}
    kopia-agent: {networks: [basement-core]}
    hub: {networks: [basement-core]}
    stackkit-server: {networks: [basement-core]}
`

var terminalVariantSources = map[string]string{"own": "(own application)", "variants": "(renderer variants)", "core": "(core, basement)"}

func loadTerminalSets(t *testing.T) []composeSet {
	t.Helper()
	paths, err := filepath.Glob(terminalGoldenGlob)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Skip("module golden files are not in this tree (exported Homelab without StackKits modules)")
	}
	sort.Strings(paths)
	var sets []composeSet
	for _, p := range paths {
		raw, err := os.ReadFile(p) // #nosec G304 -- the repository's own golden files, matched by a fixed glob.
		if err != nil {
			t.Fatal(err)
		}
		var doc composeDoc
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		sets = append(sets, composeSet{source: "modules/" + filepath.Base(filepath.Dir(filepath.Dir(p))), doc: doc})
	}
	var variants map[string]composeDoc
	if err := yaml.Unmarshal([]byte(terminalVariants), &variants); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"own", "variants", "core"} {
		sets = append(sets, composeSet{source: terminalVariantSources[key], doc: variants[key]})
	}
	return sets
}

// evaluateTerminalSets runs the rule over every service: first it finds the
// engine-socket holders across everything rendered (their networks), then it
// judges each container against them.
func evaluateTerminalSets(sets []composeSet) map[string]string {
	type entry struct {
		key   string
		facts TerminalContainerFacts
	}
	var all []entry
	var facts []TerminalContainerFacts
	for _, set := range sets {
		for name, svc := range set.doc.Services {
			c := composeFacts(set.doc.Name, name, svc, set.doc.Networks)
			all = append(all, entry{key: set.source + "|" + name, facts: c})
			facts = append(facts, c)
		}
	}
	host := TerminalHostFacts{Workspaces: TerminalWorkspaces, SocketHolderNetworks: TerminalSocketHolderNetworks(facts)}
	out := map[string]string{}
	for _, e := range all {
		reason, _ := TerminalEligibility(e.facts, host)
		if reason == "" {
			out[e.key] = "eligible"
		} else {
			out[e.key] = "refused: " + reason
		}
	}
	return out
}

// appendixA reads the Appendix A table of the design document: for each
// source and service, the result as committed and as rendered at runtime.
func appendixA(t *testing.T) (committed, rendered map[string]string) {
	t.Helper()
	f, err := os.Open(terminalDesignDoc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	committed, rendered = map[string]string{}, map[string]string{}
	in := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "## ") {
			in = strings.HasPrefix(line, "## Appendix A.")
			continue
		}
		if !in || (!strings.HasPrefix(line, "| `modules/") && !strings.HasPrefix(line, "| (")) {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 4 {
			t.Fatalf("Appendix A row has %d cells: %s", len(cells), line)
		}
		source := strings.Trim(strings.TrimSpace(cells[0]), "`")
		key := source + "|" + strings.Trim(strings.TrimSpace(cells[1]), "`")
		verdict := func(cell string) string {
			cell = strings.TrimSpace(cell)
			if cell == "eligible" {
				return cell
			}
			reason, _, _ := strings.Cut(strings.TrimPrefix(cell, "refused: "), " ")
			return "refused: " + reason
		}
		committed[key] = verdict(cells[2])
		if strings.TrimSpace(cells[3]) == "same" {
			rendered[key] = committed[key]
		} else {
			rendered[key] = verdict(cells[3])
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return committed, rendered
}

// E01, E19, E33 and the variant rows: the rule over every golden file, as
// committed and as rendered at runtime, matches Appendix A row for row.
func TestTerminalEligibilityMatchesAppendixA(t *testing.T) {
	sets := loadTerminalSets(t)
	wantCommitted, wantRendered := appendixA(t)
	var renderedSets []composeSet
	for _, set := range sets {
		renderedSets = append(renderedSets, renderAtRuntime(set))
	}
	for label, pair := range map[string]struct {
		got, want map[string]string
	}{
		"as committed":           {evaluateTerminalSets(sets), wantCommitted},
		"as rendered at runtime": {evaluateTerminalSets(renderedSets), wantRendered},
	} {
		for key, want := range pair.want {
			if got, ok := pair.got[key]; !ok {
				t.Errorf("%s: Appendix A row %s has no service in the evaluated files", label, key)
			} else if got != want {
				t.Errorf("%s: %s: rule says %q, Appendix A says %q", label, key, got, want)
			}
		}
		for key := range pair.got {
			if _, ok := pair.want[key]; !ok {
				t.Errorf("%s: service %s is missing from Appendix A", label, key)
			}
		}
	}
}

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

// E16 and E17 through indirections: a holder whose socket comes from a
// bind-backed local volume, and a holder that joined another container's
// network namespace, still make their network neighbors (and the container
// whose namespace they joined) host-equivalent.
func TestTerminalSocketHolderIndirections(t *testing.T) {
	app := func(id string, networks ...string) TerminalContainerFacts {
		return TerminalContainerFacts{
			ID: id, Name: "stackkit-app-main-" + id + "-1", Running: true,
			Labels:   map[string]string{"com.docker.compose.project": "stackkit-app-main", "io.stackkit.lifecycle": "daemon"},
			Networks: networks,
		}
	}
	volumeHolder := TerminalContainerFacts{ID: "proxy-volume", Networks: []string{"apps"}, Mounts: []TerminalMount{{
		Type: "volume", Driver: "local", VolumeOptions: map[string]string{"type": "none", "o": "bind", "device": "/var/run/docker.sock"},
	}}}
	if !TerminalEngineSocketHolder(volumeHolder) {
		t.Fatal("a local volume bound to /var/run/docker.sock must count as an engine-socket holder")
	}
	nfs := TerminalContainerFacts{ID: "nfs", Mounts: []TerminalMount{{
		Type: "volume", Driver: "local", VolumeOptions: map[string]string{"type": "nfs", "o": "addr=10.0.0.1", "device": ":/var/run"},
	}}}
	if TerminalEngineSocketHolder(nfs) {
		t.Error("an NFS volume is not a host bind")
	}
	peerApp := app("peer", "media")
	joined := TerminalContainerFacts{ID: "proxy-joined", NetworkMode: "container:stackkit-app-main-peer-1",
		Mounts: []TerminalMount{{Type: "bind", Source: "/run/docker.sock"}}}
	isolated := app("isolated")
	joinedIsolated := TerminalContainerFacts{ID: "proxy-joined-isolated", NetworkMode: "container:isolated",
		Mounts: []TerminalMount{{Type: "bind", Source: "/run/docker.sock"}}}
	dangling := TerminalContainerFacts{ID: "proxy-dangling", NetworkMode: "container:gone",
		Mounts: []TerminalMount{{Type: "bind", Source: "/run/docker.sock"}}}
	onApps, onMedia, unrelated := app("on-apps", "apps"), app("on-media", "media"), app("unrelated", "other")
	all := []TerminalContainerFacts{volumeHolder, peerApp, joined, isolated, joinedIsolated, dangling, onApps, onMedia, unrelated}
	host := TerminalHostFacts{Workspaces: TerminalWorkspaces, SocketHolderNetworks: TerminalSocketHolderNetworks(all)}
	for _, tc := range []struct {
		name   string
		c      TerminalContainerFacts
		reason string
	}{
		{"neighbor of a bind-backed volume holder", onApps, TerminalReasonHostEquivalent},
		{"container whose namespace a holder joined", peerApp, TerminalReasonHostEquivalent},
		{"neighbor of that container", onMedia, TerminalReasonHostEquivalent},
		{"container without networks whose namespace a holder joined", isolated, TerminalReasonHostEquivalent},
		{"unrelated network", unrelated, ""},
	} {
		if reason, detail := TerminalEligibility(tc.c, host); reason != tc.reason {
			t.Errorf("%s: reason %q (%s), want %q", tc.name, reason, detail, tc.reason)
		}
	}
}

// inventoryEngine is a fake engine for probe.docker kind terminal.
type inventoryEngine struct {
	running  []terminalRunningContainer
	facts    map[string]TerminalContainerFacts
	errs     map[string]error
	listErr  error
	inspects []string
}

type inventoryNotFound struct{}

func (inventoryNotFound) Error() string { return "No such container" }
func (inventoryNotFound) NotFound()     {}

func (e *inventoryEngine) RunningContainers(context.Context) ([]terminalRunningContainer, error) {
	return e.running, e.listErr
}

func (e *inventoryEngine) Facts(_ context.Context, id string) (TerminalContainerFacts, int, error) {
	e.inspects = append(e.inspects, id)
	if err := e.errs[id]; err != nil {
		return TerminalContainerFacts{}, 0, err
	}
	return e.facts[id], 1, nil
}

func (e *inventoryEngine) SocketHolders(context.Context) (map[string][]string, error) {
	all := make([]TerminalContainerFacts, 0, len(e.facts))
	for _, f := range e.facts {
		all = append(all, f)
	}
	return TerminalSocketHolderNetworks(all), nil
}

// inventoryProcs is the process view the inventory reads: it asks only for
// the host socket table, which this fake reports as empty on every platform.
type inventoryProcs struct{}

func (inventoryProcs) Open(int) (terminalPidfd, error) { return nil, errProcessGone }
func (inventoryProcs) Stat(int) (procStat, error)      { return procStat{}, errProcessGone }
func (inventoryProcs) Cgroup(int) (string, error)      { return "", errProcessGone }
func (inventoryProcs) PIDs() ([]int, error)            { return nil, errProcessGone }
func (inventoryProcs) UnixSockets() ([]string, error)  { return nil, nil }

// TestTerminalInventoryProbe covers probe.docker kind terminal (design 9.5):
// the same rule as at open, per running container, with only id, name,
// eligible and reason in the answer, and no partial answer on failure.
func TestTerminalInventoryProbe(t *testing.T) {
	hexID := func(c byte) string { return strings.Repeat(string(c), 64) }
	managed := func(id, name, project string, networks ...string) TerminalContainerFacts {
		return TerminalContainerFacts{ID: id, Name: name, Running: true, Networks: networks,
			Labels: map[string]string{"com.docker.compose.project": project, "io.stackkit.lifecycle": "daemon"}}
	}
	app := managed(hexID('a'), "stackkit-media-main-jellyfin-1", "stackkit-media-main", "media")
	wings := managed(hexID('b'), "stackkit-game-main-wings-1", "stackkit-game-main", "game-internal")
	wings.Mounts = []TerminalMount{{Type: "bind", Source: "/var/run/docker.sock", RW: true}}
	panel := managed(hexID('c'), "stackkit-game-main-panel-1", "stackkit-game-main", "game-internal")
	core := TerminalContainerFacts{ID: hexID('d'), Name: "stackkit-basement-core-pocketid-1", Running: true,
		Labels: map[string]string{"com.docker.compose.project": "stackkit-basement-core"}}
	paused := managed(hexID('e'), "stackkit-files-main-filebrowser-1", "stackkit-files-main")
	paused.Paused = true
	unmanaged := TerminalContainerFacts{ID: hexID('f'), Name: "owner-thing", Running: true}
	entry := func(f TerminalContainerFacts) terminalRunningContainer {
		return terminalRunningContainer{ID: f.ID, Name: f.Name}
	}
	unresolved := terminalRunningContainer{ID: hexID('1'), Name: "stackkit-photos-main-immich-1"}
	vanished := terminalRunningContainer{ID: hexID('2'), Name: "stackkit-gone-main-app-1"}
	engine := &inventoryEngine{
		running: []terminalRunningContainer{entry(app), entry(wings), entry(panel), entry(core), entry(paused), entry(unmanaged), unresolved, vanished},
		facts:   map[string]TerminalContainerFacts{app.ID: app, wings.ID: wings, panel.ID: panel, core.ID: core, paused.ID: paused, unmanaged.ID: unmanaged},
		errs: map[string]error{
			unresolved.ID: &terminalUnresolvedError{path: "/srv/missing"},
			vanished.ID:   fmt.Errorf("inspect volume x: %w", inventoryNotFound{}),
		},
	}
	procs := inventoryProcs{}
	items, err := terminalInventory(context.Background(), engine, procs, TerminalWorkspaces, "")
	if err != nil {
		t.Fatal(err)
	}
	if invalid := guardbinding.ValidateTerminalEligibility(items); invalid != nil {
		t.Fatalf("answer is not a valid inventory fact: %v", invalid)
	}
	got := map[string]string{}
	var names []string
	for _, item := range items {
		names = append(names, item.Name)
		got[item.Name] = item.Reason
		if item.Eligible != (item.Reason == "") {
			t.Errorf("%s: eligible %v with reason %q", item.Name, item.Eligible, item.Reason)
		}
	}
	if !slices.IsSorted(names) {
		t.Errorf("answer is not sorted by name: %v", names)
	}
	want := map[string]string{
		app.Name: "", wings.Name: TerminalReasonHostEquivalent, panel.Name: TerminalReasonHostEquivalent,
		core.Name: TerminalReasonPlatform, paused.Name: TerminalReasonNotRunning, unmanaged.Name: TerminalReasonNotManaged,
		unresolved.Name: TerminalReasonHostEquivalent,
	}
	if len(got) != len(want) {
		t.Errorf("answer %v, want %v (a vanished container is left out)", got, want)
	}
	for name, reason := range want {
		if r, ok := got[name]; !ok || r != reason {
			t.Errorf("%s: reason %q (present %v), want %q", name, r, ok, reason)
		}
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := guardbinding.DecodeTerminalEligibility(raw); err != nil || len(decoded) != len(items) {
		t.Errorf("round trip: %v, %d entries", err, len(decoded))
	}

	t.Run("failures give no partial answer", func(t *testing.T) {
		failing := &inventoryEngine{running: engine.running, facts: engine.facts,
			errs: map[string]error{unresolved.ID: errors.New("engine stopped answering")}}
		if items, err := terminalInventory(context.Background(), failing, procs, TerminalWorkspaces, ""); err == nil || items != nil {
			t.Errorf("inspect failure: %v, %v", items, err)
		}
		listing := &inventoryEngine{listErr: errors.New("engine down")}
		if _, err := terminalInventory(context.Background(), listing, procs, TerminalWorkspaces, ""); err == nil {
			t.Error("list failure must fail the answer")
		}
		many := &inventoryEngine{running: make([]terminalRunningContainer, guardbinding.MaxTerminalEligibility+1)}
		_, err := terminalInventory(context.Background(), many, procs, TerminalWorkspaces, "")
		var denial *Denial
		if !errors.As(err, &denial) || denial.Code != CodeProbeTruncated || len(many.inspects) != 0 {
			t.Errorf("over the bound: %v after %d inspections", err, len(many.inspects))
		}
	})

	t.Run("the kind takes no other parameter", func(t *testing.T) {
		s := &Server{Backend: &pinBoundaryBackend{}}
		for params, code := range map[string]string{
			`{"kind":"terminal"}`:                     "",
			`{"kind":"terminal","container":"x"}`:     CodeInvalidRequest,
			`{"kind":"terminal","name":"^/stackkit"}`: CodeInvalidRequest,
			`{"kind":"exec"}`:                         CodeNotAllowed,
		} {
			var buf bytes.Buffer
			denial := s.dispatch(context.Background(), Request{Version: ProtocolVersion, Op: OpProbeDocker, Params: json.RawMessage(params)}, &frameWriter{w: &buf})
			if (code == "" && denial != nil) || (code != "" && (denial == nil || denial.Code != code)) {
				t.Errorf("%s: %v, want %q", params, denial, code)
			}
		}
	})
}

// A legacy --link alias ("/<parent>/<alias>") is never taken for the
// container's name, whatever order the engine lists the names in: in the
// inventory it would reject the whole fact, and for an engine-socket holder
// it would hide which container's namespace it joined.
func TestTerminalCanonicalName(t *testing.T) {
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"/stackkit-media-main-jellyfin-1"}, "stackkit-media-main-jellyfin-1"},
		{[]string{"/web/db", "/stackkit-db-main-postgres-1"}, "stackkit-db-main-postgres-1"},
		{[]string{"/a/b", "/c/d"}, ""},
		{nil, ""},
	} {
		if got := terminalCanonicalName(tc.names); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.names, got, tc.want)
		}
	}
}
