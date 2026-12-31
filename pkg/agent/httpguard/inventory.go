package httpguard

import (
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Heartbeat is the existing worker heartbeat wire contract.
type Heartbeat struct {
	InstalledUpdateSupport *stackkitcommand.InstalledUpdateSupport `json:"installed_update_support,omitempty"`
	SourceEpoch            string                                  `json:"source_epoch"`
	SourceSequence         int64                                   `json:"source_sequence"`
	ObservedAt             time.Time                               `json:"observed_at"`
	CPUPercent             float64                                 `json:"cpu_percent"`
	MemoryUsedBytes        int64                                   `json:"memory_used_bytes"`
	MemoryTotalBytes       int64                                   `json:"memory_total_bytes"`
	DiskUsedBytes          int64                                   `json:"disk_used_bytes"`
	DiskTotalBytes         int64                                   `json:"disk_total_bytes"`
	UptimeSeconds          float64                                 `json:"uptime_seconds"`
	RuntimeConvergence     *runtimeconvergence.Snapshot            `json:"runtime_convergence,omitempty"`
	StackKitCapabilities   []string                                `json:"stackkit_capabilities,omitempty"`
	// GuardJournal is the durable-operations health of this Guard; it is
	// omitted by a Guard that does not journal command outcomes.
	GuardJournal *guardbinding.JournalHealth `json:"guard_journal,omitempty"`
	// GuardPosture says how this Guard is isolated and how its latest update
	// went.
	GuardPosture *guardbinding.Posture `json:"guard_posture,omitempty"`
	// StackKitHome is the StackKits home this Guard found on its server. It is
	// an observation: only the owner's confirmation binds a home.
	StackKitHome *nodehome.Observation `json:"stackkit_home,omitempty"`
	// GuardTenantRebindStaged acknowledges the tenant rebind offer this Guard
	// stored, by directive id.
	GuardTenantRebindStaged string `json:"guard_tenant_rebind_staged,omitempty"`
	HostMaintenanceFacts
}

// HostMaintenanceFacts are the node facts server maintenance reads: the boot
// id proves a reboot happened, the machine-id digest identifies the host
// running the control plane, and host_maintenance reports that this agent
// can run the StackKits host commands (stackkit.host-maintenance.v1).
type HostMaintenanceFacts struct {
	HostBootID          string `json:"host_boot_id,omitempty"`
	HostMachineIDSHA256 string `json:"host_machine_id_sha256,omitempty"`
	HostMaintenance     bool   `json:"host_maintenance"`
}

// HomeNames is what a device needs to open a home whose names only the home's
// own DNS server knows and only its own certificate authority vouches for.
// StackKits writes both facts into the access manifest of such a home alone.
type HomeNames struct {
	// Address is the site address of the home's DNS server and of its device
	// setup page.
	Address string `json:"address"`
	// CASHA256 is the fingerprint of the home's root certificate, lower-case hex.
	CASHA256 string `json:"ca_sha256"`
}

// Snapshot is the existing worker inventory wire contract plus optional
// StackKit identity fields. Older control planes safely ignore the latter.
type Snapshot struct {
	Substrate        json.RawMessage `json:"substrate,omitempty"`
	SourceEpoch      string          `json:"source_epoch"`
	SourceSequence   int64           `json:"source_sequence"`
	ObservedAt       time.Time       `json:"observed_at"`
	TenantID         string          `json:"tenant_id,omitempty"`
	OwnerID          string          `json:"owner_id,omitempty"`
	StackID          string          `json:"stack_id,omitempty"`
	LeaseID          string          `json:"lease_id,omitempty"`
	ServerID         string          `json:"server_id,omitempty"`
	RuntimeAgentID   string          `json:"runtime_agent_id"`
	Hostname         string          `json:"hostname,omitempty"`
	OS               string          `json:"os,omitempty"`
	Arch             string          `json:"arch,omitempty"`
	AgentVersion     string          `json:"agent_version,omitempty"`
	StackKit         string          `json:"stackkit,omitempty"`
	StackKitVersion  string          `json:"stackkit_version,omitempty"`
	StackKitMode     string          `json:"stackkit_mode,omitempty"`
	Domain           string          `json:"domain,omitempty"`
	SignInOriginURL  string          `json:"sign_in_origin_url,omitempty"`
	HomeNames        *HomeNames      `json:"home_names,omitempty"`
	ManifestObserved bool            `json:"manifest_observed"`
	// ManifestServiceCount is the number of services the access manifest
	// declares, before probing. It lets the control plane distinguish "the
	// manifest itself declares zero services" (legitimate prune-to-zero) from
	// "probing produced none" (no evidence — must not prune).
	ManifestServiceCount int `json:"manifest_service_count,omitempty"`
	// DiscoveryObserved reports whether at least one unmanaged-service probe
	// actually ran on this host. It lets the control plane distinguish "the
	// host runs nothing we can see" from "discovery never produced evidence",
	// which an empty service array alone cannot express.
	DiscoveryObserved bool `json:"discovery_observed"`
	// DiscoveryComplete proves every supported discovery probe finished without
	// failed reads, malformed output, or truncation. Older payloads omit it.
	DiscoveryComplete bool `json:"discovery_complete,omitempty"`
	// A missing Docker CLI can coexist with a successful systemd inventory.
	// Only a complete container listing can retire Docker observations.
	DockerDiscoveryComplete bool `json:"docker_discovery_complete,omitempty"`
	// DiscoveredServiceCount is the number of unmanaged services discovery
	// enumerated, before any control-plane filtering.
	DiscoveredServiceCount  int                          `json:"discovered_service_count,omitempty"`
	Host                    Host                         `json:"host"`
	Services                []Service                    `json:"services"`
	Channels                []Channel                    `json:"channels,omitempty"`
	Endpoints               []Endpoint                   `json:"endpoints,omitempty"`
	RuntimeConvergence      *runtimeconvergence.Snapshot `json:"runtime_convergence,omitempty"`
	StackKitCapabilities    []string                     `json:"stackkit_capabilities,omitempty"`
	OpenPorts               []string                     `json:"open_ports,omitempty"`
	PortsObserved           bool                         `json:"ports_observed"`
	InventoryMaterialDigest string                       `json:"inventory_material_digest,omitempty"`
	// TerminalEligibility is the executor's answer to probe.docker kind
	// terminal: per running container, whether the terminal rule admits it
	// (design 9.5). Absent when the Guard has no privileged executor or the
	// probe failed; older control planes ignore it.
	TerminalEligibility []guardbinding.TerminalEligibility `json:"terminal_eligibility,omitempty"`
	// MeasuredAfterCommands names the latest changing commands that had ended
	// before this measurement began, so what it shows includes their effect.
	MeasuredAfterCommands []string `json:"measured_after_commands,omitempty"`
	HostMaintenanceFacts
	runtimeServices []accessManifestRuntimeService
}

// MaxMeasuredAfterCommands bounds MeasuredAfterCommands.
const MaxMeasuredAfterCommands = 8

// HostAddressCheck describes how the addresses in a single snapshot were
// obtained. An older Guard omits it. None of these flags proves reachability.
type HostAddressCheck struct {
	InterfacesListed    bool `json:"interfaces_listed"`
	InterfaceReadFailed bool `json:"interface_read_failed"`
	RouteSelected       bool `json:"route_selected"`
	RouteOnLink         bool `json:"route_on_link"`
	OverridePresent     bool `json:"override_present"`
	OverrideUsed        bool `json:"override_used"`
}

type Host struct {
	Hostname         string   `json:"hostname"`
	OS               string   `json:"os"`
	OSVersion        string   `json:"os_version,omitempty"`
	Arch             string   `json:"arch"`
	PublicIP         string   `json:"public_ip,omitempty"`
	PublicIPs        []string `json:"public_ips,omitempty"`
	PrivateIP        string   `json:"private_ip,omitempty"`
	LocalIP          string   `json:"local_ip,omitempty"`
	CPUCores         int      `json:"cpu_cores"`
	RAMMB            int      `json:"ram_mb"`
	DiskGB           int      `json:"disk_gb"`
	DockerVersion    string   `json:"docker_version,omitempty"`
	CPUPercent       *float64 `json:"cpu_percent,omitempty"`
	MemoryUsedBytes  int64    `json:"memory_used_bytes"`
	MemoryTotalBytes int64    `json:"memory_total_bytes"`
	DiskUsedBytes    int64    `json:"disk_used_bytes"`
	DiskTotalBytes   int64    `json:"disk_total_bytes"`
	UptimeSeconds    float64  `json:"uptime_seconds"`
	SSHHostKeys      []string `json:"ssh_host_keys,omitempty"`
	// Network is the observed network position (Linux only); a change of its
	// fingerprint is how the control plane detects a home network move.
	Network *Network `json:"network,omitempty"`
	// AddressCheck describes address collection separately from network moves.
	AddressCheck *HostAddressCheck `json:"address_check,omitempty"`
	// Hardware is the machine-level sysfs/procfs probe (CPU level, GPU, media,
	// disk and power class). Absent when the Guard has no probe or it read nothing.
	Hardware *HostHardware `json:"hardware,omitempty"`
	// Volumes are mounted filesystems other than the root disk. The root disk
	// stays in DiskGB. Absent when the host has no separate data volume.
	Volumes []HostVolume `json:"volumes,omitempty"`
	// Drives is every attached physical disk with its filesystems, the time
	// it was observed and what each may be offered for. Absent when the Guard
	// could not look; older than HostDrivesMaxAge it decides nothing.
	Drives *HostDrives `json:"drives,omitempty"`
	// StorageCapacity is the observed filesystem class, type, ownership support,
	// and free GiB of the container/application data root.
	StorageCapacity *HostStorageCapacity `json:"storage_capacity,omitempty"`
	// ObservedOS is the distribution and version from the host's os-release;
	// absent on another system and when the host does not state both.
	ObservedOS *HostObservedOS `json:"observed_os,omitempty"`
	// ContainerRuntime says whether the engine is there and runs, measured
	// without contacting it. Absent from a Guard without discovery: unknown.
	ContainerRuntime *containerruntime.Observation `json:"container_runtime,omitempty"`
}

type Service struct {
	ID        string `json:"id,omitempty"`
	ServiceID string `json:"service_id,omitempty"`
	Key       string `json:"key,omitempty"`
	Name      string `json:"name,omitempty"`
	Status    string `json:"status"`
	// Source is the provenance of this observation on the closed
	// pkg/serviceregistry vocabulary. `stackkits-inventory` is a StackKit
	// service that has a declared contract; `observed` is a service discovered
	// on the host without one. An absent value is read as
	// `stackkits-inventory` by the control plane, which is what every agent
	// predating unmanaged discovery could ever report.
	Source       string `json:"source,omitempty"`
	URL          string `json:"url,omitempty"`
	OwnerStack   string `json:"owner_stack,omitempty"`
	TargetServer string `json:"target_server,omitempty"`
	ContainerID  string `json:"container_id,omitempty"`
	PlatformID   string `json:"platform_id,omitempty"`
	PlatformType string `json:"platform_type,omitempty"`
	Image        string `json:"image,omitempty"`
	// ImageVersion is the image's own org.opencontainers.image.version label,
	// reported only when the container carries it.
	ImageVersion           string            `json:"image_version,omitempty"`
	Description            string            `json:"description,omitempty"`
	Instance               string            `json:"instance,omitempty"`
	StackKitVersion        string            `json:"stackkit_version,omitempty"`
	Actions                []string          `json:"actions,omitempty"`
	DesiredState           string            `json:"desired_state,omitempty"`
	EvidenceRef            string            `json:"evidence_ref,omitempty"`
	Health                 map[string]any    `json:"health,omitempty"`
	Endpoints              []Endpoint        `json:"endpoints,omitempty"`
	ApplicationKey         string            `json:"application_key,omitempty"`
	ApplicationDisplayName string            `json:"application_display_name,omitempty"`
	Role                   string            `json:"role,omitempty"`
	Lifecycle              string            `json:"lifecycle,omitempty"`
	OperationalImpact      string            `json:"operational_impact,omitempty"`
	InternalAddress        string            `json:"internal_address,omitempty"`
	RuntimeIdentity        map[string]string `json:"runtime_identity,omitempty"`
	// Labels are the container's allow-listed recognition labels
	// (appcatalog.RecognitionLabels): gethomepage, Glance, OCI and Traefik
	// metadata only. The rest of a container's label set never leaves the host.
	Labels map[string]string `json:"labels,omitempty"`
	// Fingerprint is the application id the Guard proved over HTTP on this
	// unit's own published port; empty when the probe proved nothing.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Favicon is the unit's own icon as an inline image, read when the probe
	// could not name the application (fingerprint_mark.go).
	Favicon string `json:"favicon,omitempty"`
	// ObservedRelations are the relations this Guard read for the unit, keyed
	// by RelationExposesPort and RelationDependsOn, each saying whether it was
	// read whole (discovery_relations.go). Absent from a Guard without the
	// probe and for a unit no probe reads, which the control plane keeps
	// partial.
	ObservedRelations map[string]ObservedRelation `json:"observed_relations,omitempty"`

	// publishedPorts carries the discovered host port mappings from discovery
	// to the collector, which turns them into InternalAddress. Never serialized.
	publishedPorts []publishedPort
	// A one-off Compose command can carry the daemon's exact service labels.
	composeOneOff bool
	// justStarted: the container has been up for less than two minutes.
	justStarted bool
	// exited: Docker reports the container as ended, not only as not serving.
	exited bool
}

type Endpoint struct {
	URL              string `json:"url"`
	Address          string `json:"address,omitempty"`
	Visibility       string `json:"visibility,omitempty"`
	Provenance       string `json:"provenance,omitempty"`
	Kind             string `json:"kind,omitempty"`
	Health           string `json:"health,omitempty"`
	TargetType       string `json:"target_type,omitempty"`
	AccessProfileRef string `json:"access_profile_ref,omitempty"`
}

type Channel struct {
	Kind       string `json:"kind"`
	URL        string `json:"url,omitempty"`
	Status     string `json:"status,omitempty"`
	Provenance string `json:"provenance,omitempty"`
}
