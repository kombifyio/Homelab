package wikisource

import (
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const (
	WorkloadApp     = "app"
	WorkloadRuntime = "runtime"
	WorkloadOSUnit  = "os_unit"

	RoleSystemService = "system_service"
	RoleAppComponent  = "app_component"
	maxDependencies   = 8
)

type ServiceEvidence struct {
	RuntimeName      string
	SystemdUnit      bool
	HTTPAccess       bool
	KnownApplication bool
}

func ClassifyService(service *Service, evidence ServiceEvidence) {
	management := serviceregistry.CanonicalManagementState(service.ManagementState)
	service.ManagementState = string(management)
	if management == serviceregistry.ManagementManaged || service.BaselineUseCase != "" || evidence.HTTPAccess {
		service.WorkloadClass, service.ServiceRole = WorkloadApp, "application"
		return
	}

	name := strings.ToLower(firstNonEmpty(evidence.RuntimeName, service.Name, service.Key))
	unit := strings.TrimSuffix(name, ".service")
	if role := runtimeRole(unit); role != "" {
		service.WorkloadClass, service.ServiceRole = WorkloadRuntime, role
	} else if role := osUnitRole(unit); role != "" {
		service.WorkloadClass, service.ServiceRole = WorkloadOSUnit, role
	} else if evidence.KnownApplication {
		service.WorkloadClass, service.ServiceRole = WorkloadApp, "application"
	} else if evidence.SystemdUnit || strings.HasSuffix(name, ".service") {
		service.WorkloadClass, service.ServiceRole = WorkloadOSUnit, RoleSystemService
	} else {
		service.WorkloadClass, service.ServiceRole = WorkloadRuntime, RoleSystemService
	}
}

func runtimeRole(name string) string {
	switch name {
	case "docker", "containerd", "podman", "kubelet", "k3s":
		return "container_runtime"
	case "caddy", "traefik", "nginx":
		return "reverse_proxy"
	case "tailscaled", "wireguard":
		return "networking"
	case "techstack-agent":
		return "agent"
	}
	switch {
	case strings.HasPrefix(name, "kombify-"):
		return "agent"
	case strings.HasPrefix(name, "wg-"):
		return "networking"
	default:
		return ""
	}
}

func osUnitRole(name string) string {
	switch {
	case hasServicePrefix(name, "cloud-init", "cloud-final", "cloud-config", "grub-"):
		return "boot_init"
	case hasServicePrefix(name, "systemd-resolved", "systemd-networkd", "networkmanager", "modemmanager", "avahi-", "ssh"):
		return "networking"
	case hasServicePrefix(name, "apparmor", "ufw", "secureboot", "polkit", "unattended-upgrades"):
		return "security"
	case hasServicePrefix(name, "open-vm-tools", "qemu-"):
		return "virtualization"
	case hasServicePrefix(name, "multipathd", "e2scrub"):
		return "storage"
	case hasServicePrefix(name, "systemd-", "getty@", "dmesg", "snapd.", "cron", "rsyslog", "dbus", "udev"), name == "snapd":
		return RoleSystemService
	default:
		return ""
	}
}

func hasServicePrefix(name string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

func workloadPriority(class string) int {
	switch class {
	case WorkloadApp:
		return 0
	case WorkloadRuntime:
		return 1
	default:
		return 2
	}
}

func projectServiceDependencies(serviceName string, names []string) []string {
	var dependencies []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && name != serviceName {
			dependencies = append(dependencies, name)
		}
	}
	slices.Sort(dependencies)
	dependencies = slices.Compact(dependencies)
	return dependencies[:min(len(dependencies), maxDependencies)]
}
