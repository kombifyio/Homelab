package httpguard

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	gopsutilnet "github.com/shirou/gopsutil/v4/net"

	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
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
	CPUPercent       float64  `json:"cpu_percent"`
	MemoryUsedBytes  int64    `json:"memory_used_bytes"`
	MemoryTotalBytes int64    `json:"memory_total_bytes"`
	DiskUsedBytes    int64    `json:"disk_used_bytes"`
	DiskTotalBytes   int64    `json:"disk_total_bytes"`
	UptimeSeconds    float64  `json:"uptime_seconds"`
	SSHHostKeys      []string `json:"ssh_host_keys,omitempty"`
	// Network is the observed network position (Linux only); a change of its
	// fingerprint is how the control plane detects a home network move.
	Network *Network `json:"network,omitempty"`
	// Hardware is the machine-level sysfs/procfs probe (CPU level, GPU, media,
	// disk and power class). Absent when the Guard has no probe or it read nothing.
	Hardware *HostHardware `json:"hardware,omitempty"`
	// Volumes are mounted filesystems other than the root disk. The root disk
	// stays in DiskGB. Absent when the host has no separate data volume.
	Volumes []HostVolume `json:"volumes,omitempty"`
	// StorageCapacity is the observed filesystem class, type, ownership support,
	// and free GiB of the container/application data root.
	StorageCapacity *HostStorageCapacity `json:"storage_capacity,omitempty"`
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

// SystemCollectorConfig configures honest host and StackKit observations.
type SystemCollectorConfig struct {
	AccessManifestFiles []string
	// HomeAccessManifest names the access manifest of the home installed on
	// this host, empty when there is none. It is read before the files above.
	HomeAccessManifest func(context.Context) string
	// ReadManifest reads an access manifest; nil reads the file directly. An
	// unprivileged Guard reads root-only manifests through the privileged
	// executor.
	ReadManifest     func(path string) ([]byte, error)
	PublicIP         string
	ProbeTimeout     time.Duration
	ProbeBudget      time.Duration
	ProbeConcurrency int
	ProbeClient      *http.Client
	// Discovery bounds unmanaged service discovery. The zero value enables it
	// with the documented defaults.
	Discovery DiscoveryConfig
	// HostHardware observes the machine's own hardware facts. It is called with
	// every host snapshot, so an implementation caches. Nil sends none.
	HostHardware func(context.Context) *HostHardware
}

// SystemCollector reads the host, the services actually running on it, and,
// when present, the StackKit access manifest. Service status is derived from a
// live HTTP probe or a measured runtime state, never copied from the manifest's
// desired/running placeholder.
type SystemCollector struct {
	cfg         SystemCollectorConfig
	probeClient *http.Client
	// routerClient asks the home's own router on this host; see newHomeRouterClient.
	routerClient *http.Client
	discovery    *hostDiscovery
	routeStarts  routeStarts
	connections  func(context.Context, string) ([]gopsutilnet.ConnectionStat, error)
}

func NewSystemCollector(cfg SystemCollectorConfig) *SystemCollector {
	if len(cfg.AccessManifestFiles) == 0 {
		cfg.AccessManifestFiles = defaultAccessManifestFiles()
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 5 * time.Second
	}
	if cfg.ProbeBudget <= 0 {
		cfg.ProbeBudget = 10 * time.Second
	}
	if cfg.ProbeConcurrency <= 0 {
		cfg.ProbeConcurrency = 8
	}
	if cfg.ProbeConcurrency > 32 {
		cfg.ProbeConcurrency = 32
	}
	client := cfg.ProbeClient
	routerClient := client
	if client == nil {
		client = &http.Client{
			Timeout: cfg.ProbeTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		routerClient = newHomeRouterClient(cfg.ProbeTimeout)
	}
	return &SystemCollector{
		cfg: cfg, probeClient: client, routerClient: routerClient, discovery: newHostDiscovery(cfg.Discovery),
		connections: gopsutilnet.ConnectionsWithContext,
	}
}

// newHomeRouterClient builds the client for names that exist only inside the home,
// such as vault.lab.home. The server itself usually cannot look such a name up (the
// household's DNS serves the other devices), and the certificate comes from the
// home's own authority, which the server does not trust. Both would report a running
// application as down. The home's router listens on this host, so it is asked
// directly.
func newHomeRouterClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			},
			// The connection never leaves this host, sends no secret and only the
			// status code of the answer is used.
			// #nosec G402 -- loopback only; the home's own authority signs the certificate.
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *SystemCollector) Collect(ctx context.Context) (Snapshot, error) {
	snapshot, err := c.CollectHostSnapshot(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return c.CollectInventory(ctx, snapshot)
}

// CollectHostSnapshot is intentionally independent from access-manifest IO and
// service probes so the client can publish server liveness first.
func (c *SystemCollector) CollectHostSnapshot(ctx context.Context) (Snapshot, error) {
	hostInventory, err := collectHost(ctx, c.cfg.PublicIP)
	if err != nil {
		return Snapshot{}, err
	}
	if c.cfg.HostHardware != nil {
		hostInventory.Hardware = c.cfg.HostHardware(ctx)
	}
	snapshot := Snapshot{
		Hostname: hostInventory.Hostname,
		OS:       hostInventory.OS,
		Arch:     hostInventory.Arch,
		Host:     hostInventory,
		Services: []Service{},
		HostMaintenanceFacts: HostMaintenanceFacts{
			HostBootID:          readHostBootID("/proc/sys/kernel/random/boot_id"),
			HostMachineIDSHA256: servermaintenance.LocalMachineIDDigest(""),
		},
	}
	snapshot.OpenPorts, snapshot.PortsObserved = c.collectOpenPorts(ctx)
	return snapshot, nil
}

func (c *SystemCollector) collectOpenPorts(ctx context.Context) ([]string, bool) {
	if c.connections == nil {
		return nil, false
	}
	connections, err := c.connections(ctx, "inet")
	if err != nil {
		return nil, false
	}
	seen := make(map[string]struct{})
	for _, connection := range connections {
		transport := ""
		switch connection.Type {
		case 1: // SOCK_STREAM on the supported agent operating systems.
			if !strings.EqualFold(connection.Status, "LISTEN") {
				continue
			}
			transport = "tcp"
		case 2: // Connected UDP sockets are outbound traffic, not listeners.
			if connection.Raddr.Port != 0 || (connection.Raddr.IP != "" && connection.Raddr.IP != "0.0.0.0" && connection.Raddr.IP != "::") {
				continue
			}
			transport = "udp"
		default:
			continue
		}
		if connection.Laddr.Port == 0 || connection.Laddr.Port > 65535 {
			continue
		}
		address := strings.TrimSpace(connection.Laddr.IP)
		if address == "" {
			address = "0.0.0.0"
		}
		listener := transport + "://" + net.JoinHostPort(address, strconv.FormatUint(uint64(connection.Laddr.Port), 10))
		seen[listener] = struct{}{}
	}
	result := make([]string, 0, len(seen))
	for listener := range seen {
		result = append(result, listener)
	}
	sort.Strings(result)
	return result, true
}

// CollectInventory enriches a previously collected host snapshot with the two
// halves of the service model: the managed half declared by a StackKit access
// manifest, and the unmanaged half discovered on the host itself.
//
// Discovery runs whether or not a manifest exists. Gating the whole service set
// on the manifest is what made every non-StackKit host report zero services
// while the control plane faithfully projected that empty set.
func (c *SystemCollector) CollectInventory(ctx context.Context, snapshot Snapshot) (Snapshot, error) {
	snapshot, err := c.collectManifestServices(ctx, snapshot)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot = c.appendDiscoveredServices(ctx, snapshot)
	c.routeStarts.settle(snapshot.Services, time.Now(), func() map[string]containerStart {
		return c.discovery.containerStarts(ctx)
	})
	return snapshot, nil
}

// appendDiscoveredServices adds the services running on the host that no
// StackKit declared. A discovered service never displaces a manifest service:
// the manifest carries a declared contract, discovery only carries evidence.

// discoveredApplicationBucket derives the application grouping for a
// discovered unit the manifest did not claim, with the same rule the control
// plane applies to rows persisted earlier (pkg/appcatalog.Group): a compose
// project is the operator's own application boundary, a recognized application
// becomes its catalog application, any other docker container is its own
// application, and everything else stays in the honest System bucket.
func discoveredApplicationBucket(service Service) (key string, display string) {
	subject := serviceSubject(service)
	if service.RuntimeIdentity["kind"] == "docker_compose_service" {
		subject.ComposeProject = service.RuntimeIdentity["project"]
	}
	grouping := appcatalog.Group(subject)
	return grouping.Key, grouping.DisplayName
}

// serviceSubject is what one discovered unit reports about itself, in the form
// the shared recognition layers read: its name and image, its allow-listed
// labels (layer 1) and the application the HTTP probe proved (layer 3).
func serviceSubject(service Service) appcatalog.Subject {
	return appcatalog.Subject{
		Name: service.Name, Image: service.Image, Platform: service.PlatformType,
		ComposeService: service.RuntimeIdentity["service"],
		Labels:         service.Labels, Fingerprint: service.Fingerprint,
	}
}

// finalizeDiscoveredService groups a discovered unit and gives it the one
// reachable address its published ports prove. An application key a caller
// already set is kept; an address the HTTP probe proved is kept too, and only
// a unit the probe proved nothing for falls back to publishedAddress.
func finalizeDiscoveredService(service Service, host Host) Service {
	if service.ApplicationKey == "" {
		service.ApplicationKey, service.ApplicationDisplayName = discoveredApplicationBucket(service)
	}
	if service.InternalAddress == "" {
		service.InternalAddress = publishedAddress(service, host)
	}
	return service
}

func (c *SystemCollector) appendDiscoveredServices(ctx context.Context, snapshot Snapshot) Snapshot {
	outcome := c.discovery.discover(ctx)
	// Ask the discovered applications' own published ports what they are before
	// grouping and the address are decided: the proof feeds both.
	c.discovery.recognize(ctx, outcome.Services, snapshot.Host)
	snapshot.DiscoveryObserved = outcome.Probed
	snapshot.DiscoveryComplete = outcome.Complete
	snapshot.DockerDiscoveryComplete = outcome.DockerComplete
	snapshot.Host.DockerVersion = outcome.DockerVersion
	// Without a container listing (no Docker on the host, or the engine is
	// down) the executor is not asked and the inventory carries no
	// terminal_eligibility: no evidence, which nothing reads as eligible.
	if outcome.DockerListed {
		snapshot.TerminalEligibility = c.discovery.terminalEligibility(ctx)
	}
	if len(snapshot.runtimeServices) > 0 {
		return wholeDiscoveryRelations(reconcileManifestRuntimeServices(snapshot, outcome))
	}
	declared := make(map[string]struct{}, len(snapshot.Services))
	for _, service := range snapshot.Services {
		declared[strings.ToLower(strings.TrimSpace(service.Key))] = struct{}{}
	}
	for _, service := range outcome.Services {
		if _, alreadyDeclared := declared[strings.ToLower(strings.TrimSpace(service.Key))]; alreadyDeclared {
			continue
		}
		snapshot.Services = append(snapshot.Services, finalizeDiscoveredService(service, snapshot.Host))
		snapshot.DiscoveredServiceCount++
	}
	return wholeDiscoveryRelations(snapshot)
}

// wholeDiscoveryRelations withdraws every relation's completeness when the
// discovery itself was not whole: a dropped container may be another replica
// or another service of the same name, so no single row speaks for its set.
func wholeDiscoveryRelations(snapshot Snapshot) Snapshot {
	if snapshot.DiscoveryComplete && snapshot.DockerDiscoveryComplete {
		return snapshot
	}
	for index := range snapshot.Services {
		snapshot.Services[index].ObservedRelations = partialRelations(snapshot.Services[index].ObservedRelations)
	}
	return snapshot
}

// reconcileManifestRuntimeServices joins StackKits' declared runtime identity
// to measured Docker/systemd rows. Matched discovery rows become components of
// the declared application and therefore do not reappear as duplicate
// technical services. Unmatched discovery remains honest System Services.
func reconcileManifestRuntimeServices(snapshot Snapshot, outcome discoveryOutcome) Snapshot {
	discovered := outcome.Services
	measurements := composeDaemonMeasurements(snapshot.runtimeServices, outcome)
	existing := make(map[string]int, len(snapshot.Services))
	for index := range snapshot.Services {
		existing[strings.ToLower(strings.TrimSpace(snapshot.Services[index].Key))] = index
	}
	usedDiscovery := make(map[int]bool, len(discovered))
	declared := make(map[string]bool, len(snapshot.runtimeServices))
	for _, fact := range snapshot.runtimeServices {
		serviceKey := strings.ToLower(strings.TrimSpace(fact.ServiceKey))
		applicationKey := strings.ToLower(strings.TrimSpace(fact.ApplicationKey))
		if serviceKey == "" || applicationKey == "" || declared[serviceKey] {
			continue
		}
		declared[serviceKey] = true
		component := runtimeFactService(fact, snapshot.StackKitVersion)
		if component.isComposeDaemon() {
			if index, ok := measurements[serviceKey]; ok {
				usedDiscovery[index] = true
				component = mergeRuntimeMeasurement(component, discovered[index])
				component.RuntimeIdentity["measurement"] = serviceregistry.ComposeDaemonMeasurementV1
			}
		} else {
			matches := 0
			for index := range discovered {
				if runtimeFactMatches(fact, discovered[index]) {
					matches++
				}
			}
			for index := range discovered {
				if usedDiscovery[index] || !runtimeFactMatches(fact, discovered[index]) {
					continue
				}
				usedDiscovery[index] = true
				component = mergeRuntimeMeasurement(component, discovered[index])
				break
			}
			if matches > 1 {
				// Several containers match, used or not: one container's
				// relations are not the declared service's whole set.
				component.ObservedRelations = partialRelations(component.ObservedRelations)
			}
		}
		if index, ok := existing[serviceKey]; ok {
			snapshot.Services[index] = mergeDeclaredService(snapshot.Services[index], component)
			continue
		}
		existing[serviceKey] = len(snapshot.Services)
		snapshot.Services = append(snapshot.Services, component)
	}
	for index, service := range discovered {
		if usedDiscovery[index] {
			continue
		}
		service = finalizeDiscoveredService(service, snapshot.Host)
		service.Role = firstNonEmpty(service.Role, "component")
		service.Lifecycle = firstNonEmpty(service.Lifecycle, "daemon")
		service.OperationalImpact = undeclaredImpact
		snapshot.Services = append(snapshot.Services, service)
		snapshot.DiscoveredServiceCount++
	}
	unique := boundedUniqueServices(snapshot.Services, len(snapshot.Services)+1)
	if len(unique) > discoveryDefaultMax {
		snapshot.DiscoveryComplete = false
	}
	snapshot.Services = boundedUniqueServices(unique, discoveryDefaultMax)
	return snapshot
}

func (s Service) isComposeDaemon() bool {
	return strings.EqualFold(s.Lifecycle, "daemon") && strings.EqualFold(strings.TrimSpace(s.RuntimeIdentity["kind"]), "docker_compose_service")
}

// undeclaredImpact marks a container the access manifest does not declare.
const undeclaredImpact = "unknown"

// Only a one-to-one match can speak for a declared daemon. Count claims
// before consuming any rows so neither manifest nor Docker order decides.
func composeDaemonMeasurements(facts []accessManifestRuntimeService, outcome discoveryOutcome) map[string]int {
	if !outcome.DockerComplete {
		return nil
	}
	// Compose operates on project and service. Two replicas under that
	// selector remain ambiguous even if only one reports the expected file.
	type selector struct{ project, service string }
	candidates := make(map[selector][]int)
	for i, service := range outcome.Services {
		if service.PlatformType != discoveryPlatformDocker || service.composeOneOff {
			continue
		}
		scope := selector{service.RuntimeIdentity["project"], service.RuntimeIdentity["service"]}
		candidates[scope] = append(candidates[scope], i)
	}
	declared := make(map[string]int)
	matches := make(map[string]int)
	claims := make([]int, len(outcome.Services))
	for _, fact := range facts {
		key := strings.ToLower(strings.TrimSpace(fact.ServiceKey))
		declared[key]++
		identity := fact.RuntimeIdentity
		if !strings.EqualFold(strings.TrimSpace(identity.Kind), "docker_compose_service") {
			continue
		}
		scope := selector{strings.TrimSpace(identity.Project), strings.TrimSpace(identity.Service)}
		rows := candidates[scope]
		if scope.project == "" || scope.service == "" || len(rows) != 1 {
			continue
		}
		i := rows[0]
		claims[i]++
		service := outcome.Services[i]
		// StackKits declares one file. A comma-separated Compose override
		// list could otherwise pass a suffix match on just the last file.
		file := service.RuntimeIdentity["file"]
		if service.ContainerID != "" && strings.TrimSpace(identity.File) != "" &&
			file != "" && !strings.Contains(file, ",") && runtimeFactMatches(fact, service) {
			matches[key] = i
		}
	}
	for key, i := range matches {
		if declared[key] != 1 || claims[i] != 1 {
			delete(matches, key)
		}
	}
	return matches
}

func runtimeFactService(fact accessManifestRuntimeService, stackKitVersion string) Service {
	identity := map[string]string{
		"kind": fact.RuntimeIdentity.Kind, "adapter": fact.RuntimeIdentity.Adapter,
		"runtime_ref": fact.RuntimeIdentity.RuntimeRef, "project": fact.RuntimeIdentity.Project,
		"file": fact.RuntimeIdentity.File, "deployment": fact.RuntimeIdentity.Deployment,
		"service": fact.RuntimeIdentity.Service, "unit": fact.RuntimeIdentity.Unit,
	}
	for key, value := range identity {
		if strings.TrimSpace(value) == "" {
			delete(identity, key)
		}
	}
	key := strings.ToLower(strings.TrimSpace(fact.ServiceKey))
	return Service{
		ID: key, ServiceID: key, Key: key, Name: firstNonEmpty(fact.DisplayName, key),
		Status: string(serviceregistry.ObservedUnknown), Source: serviceregistry.SourceStackKitsInventory,
		Instance: "default", StackKitVersion: stackKitVersion,
		ApplicationKey:         strings.ToLower(strings.TrimSpace(fact.ApplicationKey)),
		ApplicationDisplayName: firstNonEmpty(fact.ApplicationDisplayName, fact.DisplayName, fact.ApplicationKey),
		Role:                   strings.TrimSpace(fact.Role), Lifecycle: strings.TrimSpace(fact.Lifecycle),
		OperationalImpact: strings.TrimSpace(fact.OperationalImpact),
		InternalAddress:   strings.TrimSpace(fact.InternalAddress), RuntimeIdentity: identity,
		Health: map[string]any{"source": "stackkit-runtime-identity", "status": "unknown"},
	}
}

func mergeRuntimeMeasurement(declared, measured Service) Service {
	declared.Status, declared.ContainerID = measured.Status, measured.ContainerID
	if declared.RuntimeIdentity == nil {
		declared.RuntimeIdentity = map[string]string{}
	}
	declared.RuntimeIdentity["container_name"] = measured.RuntimeIdentity["container_name"]
	declared.PlatformID, declared.PlatformType, declared.Image = measured.PlatformID, measured.PlatformType, measured.Image
	declared.ImageVersion = measured.ImageVersion
	declared.Health = measured.Health
	declared.justStarted = measured.justStarted
	// What the unit says about itself travels with the component, so the
	// control plane recognizes a StackKit container the same way it recognizes
	// an unmanaged one.
	declared.Labels, declared.Fingerprint = measured.Labels, measured.Fingerprint
	declared.ObservedRelations = measured.ObservedRelations
	return declared
}

func mergeDeclaredService(access, runtime Service) Service {
	if runtime.Status == string(serviceregistry.ObservedUnknown) && !runtime.isComposeDaemon() {
		runtime.Status, runtime.Health = access.Status, access.Health
	}
	runtime.URL, runtime.Endpoints = access.URL, access.Endpoints
	runtime.Actions, runtime.DesiredState, runtime.EvidenceRef = access.Actions, access.DesiredState, access.EvidenceRef
	if runtime.ApplicationDisplayName == "" {
		runtime.ApplicationDisplayName = firstNonEmpty(access.Name, runtime.ApplicationKey)
	}
	return runtime
}

func runtimeFactMatches(fact accessManifestRuntimeService, measured Service) bool {
	kind := strings.ToLower(strings.TrimSpace(fact.RuntimeIdentity.Kind))
	switch kind {
	case "docker_compose_service":
		return measured.PlatformType == discoveryPlatformDocker &&
			strings.EqualFold(measured.RuntimeIdentity["kind"], kind) &&
			strings.EqualFold(measured.RuntimeIdentity["project"], strings.TrimSpace(fact.RuntimeIdentity.Project)) &&
			strings.EqualFold(measured.RuntimeIdentity["service"], strings.TrimSpace(fact.RuntimeIdentity.Service)) &&
			runtimeIdentityPathMatches(measured.RuntimeIdentity["file"], fact.RuntimeIdentity.File)
	case "systemd_unit":
		return measured.PlatformType == discoveryPlatformSystemd &&
			strings.EqualFold(measured.PlatformID, strings.TrimSpace(fact.RuntimeIdentity.Unit))
	default:
		return false
	}
}

func runtimeIdentityPathMatches(observed, declared string) bool {
	observed = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(observed))), "./")
	declared = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(declared))), "./")
	if declared == "" {
		return true
	}
	return observed == declared || strings.HasSuffix(observed, "/"+declared)
}

// collectManifestServices projects the StackKit access manifest, when one is
// present. Service probes share one bounded budget and run with bounded
// concurrency, keeping a broken endpoint set from delaying the next heartbeat
// indefinitely.
func (c *SystemCollector) collectManifestServices(ctx context.Context, snapshot Snapshot) (Snapshot, error) {
	snapshot.ManifestObserved = false
	files := c.cfg.AccessManifestFiles
	if c.cfg.HomeAccessManifest != nil {
		files = append([]string{c.cfg.HomeAccessManifest(ctx)}, files...)
	}
	manifest, err := readFirstAccessManifest(files, c.cfg.ReadManifest)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshot, nil
		}
		return Snapshot{}, err
	}
	snapshot.ManifestObserved = true
	applicationNames := make(map[string]string, len(manifest.Services))
	for _, service := range manifest.Services {
		applicationNames[strings.ToLower(strings.TrimSpace(firstNonEmpty(service.Key, service.Name)))] = firstNonEmpty(service.DisplayName, service.Name, service.Key)
	}
	snapshot.runtimeServices = append([]accessManifestRuntimeService(nil), manifest.RuntimeServices...)
	for index := range snapshot.runtimeServices {
		key := strings.ToLower(strings.TrimSpace(snapshot.runtimeServices[index].ApplicationKey))
		snapshot.runtimeServices[index].ApplicationDisplayName = applicationNames[key]
	}
	snapshot.ManifestServiceCount = len(manifest.Services)
	if len(manifest.RuntimeServices) > 0 {
		snapshot.ManifestServiceCount = len(manifest.RuntimeServices)
	}
	snapshot.StackKit = strings.TrimSpace(manifest.StackKit)
	snapshot.StackKitVersion = firstNonEmpty(manifest.StackKitVersion, manifest.Version)
	snapshot.StackKitMode = strings.TrimSpace(manifest.Mode)
	snapshot.Domain = strings.TrimSpace(manifest.Domain)
	snapshot.SignInOriginURL = strings.TrimSpace(manifest.SignInOriginURL)
	snapshot.HomeNames = manifest.homeNames()
	if len(manifest.Services) == 0 {
		return snapshot, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, c.cfg.ProbeBudget)
	defer cancel()
	type probeResult struct {
		service Service
		ok      bool
	}
	results := make([]probeResult, len(manifest.Services))
	jobs := make(chan int)
	workers := min(c.cfg.ProbeConcurrency, len(manifest.Services))
	var group sync.WaitGroup
	group.Add(workers)
	for range workers {
		go func() {
			defer group.Done()
			for index := range jobs {
				service, ok := c.probeService(probeCtx, manifest.Services[index], manifest, snapshot.StackKitVersion)
				results[index] = probeResult{service: service, ok: ok}
			}
		}()
	}
	for index := range manifest.Services {
		jobs <- index
	}
	close(jobs)
	group.Wait()
	for _, result := range results {
		if result.ok {
			snapshot.Services = append(snapshot.Services, result.service)
		}
	}
	return snapshot, nil
}

func collectHost(ctx context.Context, configuredPublicIP string) (Host, error) {
	info, err := host.InfoWithContext(ctx)
	if err != nil {
		return Host{}, fmt.Errorf("host info: %w", err)
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return Host{}, fmt.Errorf("memory info: %w", err)
	}
	root := "/"
	if runtime.GOOS == "windows" {
		root = filepath.VolumeName(os.Getenv("SystemRoot")) + `\`
	}
	du, err := disk.UsageWithContext(ctx, root)
	if err != nil {
		return Host{}, fmt.Errorf("disk info: %w", err)
	}
	cores, err := cpu.CountsWithContext(ctx, true)
	if err != nil {
		cores = runtime.NumCPU()
	}
	cpuPercent := 0.0
	if values, percentErr := cpu.PercentWithContext(ctx, 200*time.Millisecond, false); percentErr == nil && len(values) > 0 {
		cpuPercent = values[0]
	}
	publicIP, privateIP, localIP, publicIPs := observedHostIPs()
	if configured := net.ParseIP(strings.TrimSpace(configuredPublicIP)); configured != nil && configured.IsGlobalUnicast() && !configured.IsPrivate() {
		publicIP = configured.String()
	}
	return Host{
		Hostname:         strings.TrimSpace(info.Hostname),
		OS:               firstNonEmpty(info.Platform, info.OS, runtime.GOOS),
		OSVersion:        strings.TrimSpace(info.PlatformVersion),
		Arch:             runtime.GOARCH,
		PublicIP:         publicIP,
		PublicIPs:        publicIPs,
		PrivateIP:        privateIP,
		LocalIP:          localIP,
		CPUCores:         cores,
		RAMMB:            safeInt(vm.Total / (1024 * 1024)),
		DiskGB:           safeInt(du.Total / (1024 * 1024 * 1024)),
		CPUPercent:       cpuPercent,
		MemoryUsedBytes:  safeInt64(vm.Used),
		MemoryTotalBytes: safeInt64(vm.Total),
		DiskUsedBytes:    safeInt64(du.Used),
		DiskTotalBytes:   safeInt64(du.Total),
		UptimeSeconds:    float64(info.Uptime),
		SSHHostKeys:      observedSSHHostKeys(),
		Network:          collectNetwork(ctx, firstNonEmpty(localIP, privateIP, publicIP)),
		Volumes:          ObserveDataVolumes(ctx),
		StorageCapacity:  ObserveDataRootStorageCapacity(ctx),
	}, nil
}

func observedSSHHostKeys() []string {
	result := make([]string, 0, 3)
	for _, path := range []string{
		"/etc/ssh/ssh_host_ed25519_key.pub",
		"/etc/ssh/ssh_host_ecdsa_key.pub",
		"/etc/ssh/ssh_host_rsa_key.pub",
	} {
		data, err := os.ReadFile(path)
		if err != nil || len(data) > 16*1024 {
			continue
		}
		fields := strings.Fields(string(data))
		if len(fields) < 2 || len(fields[0]) > 128 || len(fields[1]) > 16*1024 {
			continue
		}
		if !strings.HasPrefix(fields[0], "ssh-") && !strings.HasPrefix(fields[0], "ecdsa-") && !strings.HasPrefix(fields[0], "sk-") {
			continue
		}
		result = append(result, fields[0]+" "+fields[1])
	}
	return result
}

func observedHostIPs() (publicIP, privateIP, localIP string, publicIPs []string) {
	publicIP, privateIP, localIP = classifyPrimaryIP(routeSelectedIP())
	public, private := observedInterfaceIPs()
	publicIP = firstCandidate(publicIP, public)
	privateIP = firstCandidate(privateIP, private)
	localIP = firstNonEmpty(localIP, privateIP, publicIP)
	publicIPs = public
	return publicIP, privateIP, localIP, publicIPs
}

// federationLinkPrefix is the internal WireGuard link subnet (RFC 2544) used
// between a homelab's Home and Cloud servers; it is never a server's public or
// private host address.
var federationLinkPrefix = netip.MustParsePrefix("198.18.0.0/15")

func isFederationLinkIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return ok && federationLinkPrefix.Contains(addr.Unmap())
}

func classifyPrimaryIP(primary net.IP) (publicIP, privateIP, localIP string) {
	if primary == nil || isFederationLinkIP(primary) {
		return "", "", ""
	}
	localIP = primary.String()
	if primary.IsPrivate() {
		return "", localIP, localIP
	}
	return localIP, "", localIP
}

func observedInterfaceIPs() (public, private []string) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}
	for _, iface := range interfaces {
		if !isObservedInterface(iface) {
			continue
		}
		addresses, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		for _, address := range addresses {
			ip := observedAddressIP(address)
			if ip == nil {
				continue
			}
			if ip.IsPrivate() {
				private = append(private, ip.String())
			} else {
				public = append(public, ip.String())
			}
		}
	}
	slices.Sort(public)
	slices.Sort(private)
	return public, private
}

func isObservedInterface(iface net.Interface) bool {
	if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return false
	}
	name := strings.ToLower(iface.Name)
	return !strings.HasPrefix(name, "docker") &&
		!strings.HasPrefix(name, "br-") &&
		!strings.HasPrefix(name, "veth")
}

func observedAddressIP(address net.Addr) net.IP {
	raw := address.String()
	if slash := strings.IndexByte(raw, '/'); slash >= 0 {
		raw = raw[:slash]
	}
	ip := net.ParseIP(raw)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() || isFederationLinkIP(ip) {
		return nil
	}
	return ip
}

func firstCandidate(current string, candidates []string) string {
	if current != "" || len(candidates) == 0 {
		return current
	}
	return candidates[0]
}

func routeSelectedIP() net.IP {
	connection, err := net.DialTimeout("udp", "1.1.1.1:53", 250*time.Millisecond)
	if err != nil {
		return nil
	}
	defer func() { _ = connection.Close() }()
	address, ok := connection.LocalAddr().(*net.UDPAddr)
	if !ok || address.IP == nil || !address.IP.IsGlobalUnicast() {
		return nil
	}
	return address.IP
}

type accessManifest struct {
	SchemaVersion   string                         `json:"schemaVersion"`
	StackKit        string                         `json:"stackkit"`
	StackKitVersion string                         `json:"stackkitVersion"`
	Version         string                         `json:"version"`
	Mode            string                         `json:"mode"`
	Domain          string                         `json:"domain"`
	SignInOriginURL string                         `json:"signInOriginUrl"`
	ClientTrust     *accessManifestClientTrust     `json:"clientTrust"`
	Services        []accessManifestService        `json:"services"`
	RuntimeServices []accessManifestRuntimeService `json:"runtime_services"`
}

type accessManifestClientTrust struct {
	CAFingerprint   string `json:"caFingerprint"`
	ResolverAddress string `json:"resolverAddress"`
}

// homeNames is nil for a home that opens under public names and certificates.
func (m accessManifest) homeNames() *HomeNames {
	if m.ClientTrust == nil {
		return nil
	}
	fingerprint, ok := strings.CutPrefix(strings.TrimSpace(m.ClientTrust.CAFingerprint), "SHA256:")
	address := strings.TrimSpace(m.ClientTrust.ResolverAddress)
	if !ok || address == "" {
		return nil
	}
	return &HomeNames{Address: address, CASHA256: strings.ToLower(strings.ReplaceAll(fingerprint, ":", ""))}
}

type accessManifestService struct {
	Key            string   `json:"key"`
	Name           string   `json:"name"`
	DisplayName    string   `json:"displayName"`
	URL            string   `json:"url"`
	DesiredState   string   `json:"desiredState"`
	AllowedActions []string `json:"allowedActions"`
	EvidenceRef    string   `json:"evidenceRef"`
}

type accessManifestRuntimeService struct {
	ServiceKey             string                        `json:"service_key"`
	ApplicationKey         string                        `json:"application_key"`
	DisplayName            string                        `json:"display_name"`
	Role                   string                        `json:"role"`
	Lifecycle              string                        `json:"lifecycle"`
	OperationalImpact      string                        `json:"operational_impact"`
	RuntimeIdentity        accessManifestRuntimeIdentity `json:"runtime_identity"`
	InternalAddress        string                        `json:"internal_address"`
	ApplicationDisplayName string                        `json:"-"`
}

type accessManifestRuntimeIdentity struct {
	Kind       string `json:"kind"`
	Adapter    string `json:"adapter"`
	RuntimeRef string `json:"runtime_ref"`
	Project    string `json:"project"`
	File       string `json:"file"`
	Deployment string `json:"deployment"`
	Service    string `json:"service"`
	Unit       string `json:"unit"`
}

func readFirstAccessManifest(paths []string, read func(string) ([]byte, error)) (accessManifest, error) {
	if read == nil {
		read = os.ReadFile
	}
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		data, err := read(filepath.Clean(path))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return accessManifest{}, fmt.Errorf("read access manifest: %w", err)
		}
		var manifest accessManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return accessManifest{}, fmt.Errorf("parse access manifest: %w", err)
		}
		switch strings.TrimSpace(manifest.SchemaVersion) {
		case "", "stackkit.access-manifest/v2", "stackkit.access-manifest/v3":
		default:
			return accessManifest{}, fmt.Errorf("parse access manifest: unsupported schema version %q", manifest.SchemaVersion)
		}
		return manifest, nil
	}
	return accessManifest{}, os.ErrNotExist
}

// ownName reports whether hostname is one of this home: its domain, a name under
// it or the address it signs people in at.
func (m accessManifest) ownName(hostname string) bool {
	name := func(value string) string {
		return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	}
	hostname = name(hostname)
	if domain := name(m.Domain); domain != "" && (hostname == domain || strings.HasSuffix(hostname, "."+domain)) {
		return true
	}
	signIn, err := url.Parse(strings.TrimSpace(m.SignInOriginURL))
	return err == nil && signIn.Hostname() != "" && hostname == name(signIn.Hostname())
}

// personURL is the address a person opens service at. A passkey works only at
// the address the home signs people in at, so its Pocket ID opens there and not
// at its other name in the home.
func (m accessManifest) personURL(service accessManifestService, probed *url.URL) string {
	signIn, err := url.Parse(strings.TrimSpace(m.SignInOriginURL))
	if err == nil && signIn.Scheme == "https" && signIn.Host != "" && signIn.User == nil &&
		strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(firstNonEmpty(service.Key, service.Name))) == "pocketid" {
		return signIn.String()
	}
	return probed.String()
}

func (c *SystemCollector) probeService(ctx context.Context, observed accessManifestService, manifest accessManifest, stackKitVersion string) (Service, bool) {
	rawURL := strings.TrimSpace(observed.URL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return Service{}, false
	}
	status := "unhealthy"
	health := map[string]any{"source": "http-probe"}
	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsed.String(), nil)
	if err == nil {
		client := c.probeClient
		// Not every part of a home is published, and one that is not would read as
		// broken from the internet, so the home's own router is asked first.
		if net.ParseIP(parsed.Hostname()) == nil && (endpointVisibility(parsed.Hostname()) == "local" || manifest.ownName(parsed.Hostname())) {
			client = c.routerClient
		}
		resp, probeErr := client.Do(req)
		if client != c.probeClient && (probeErr != nil || resp.StatusCode == http.StatusNotFound) {
			// No router on this host, or one that does not know the name: it may
			// belong to another server.
			if other, otherErr := c.probeClient.Do(req); otherErr == nil {
				if probeErr == nil {
					_ = resp.Body.Close()
				}
				resp, probeErr = other, nil
			}
		}
		if probeErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			health["status_code"] = resp.StatusCode
			if healthyProbeStatus(resp.StatusCode) {
				status = "healthy"
				health["healthy"] = true
			} else if reachableProbeStatus(resp.StatusCode) {
				status = "reachable"
				health["auth_or_redirect_required"] = true
			} else {
				health["healthy"] = false
			}
		} else {
			health["error_class"] = "transport"
			health["healthy"] = false
		}
	} else {
		health["healthy"] = false
	}
	health["status"] = status
	key := firstNonEmpty(observed.Key, observed.Name)
	name := firstNonEmpty(observed.DisplayName, observed.Name, key)
	opened := manifest.personURL(observed, parsed)
	endpoint := Endpoint{
		URL:        opened,
		Visibility: endpointVisibility(parsed.Hostname()),
		Provenance: "stackkit-access-manifest",
		Kind:       "web",
		Health:     status,
		TargetType: "direct",
	}
	return Service{
		ID:              key,
		ServiceID:       key,
		Key:             key,
		Name:            name,
		Status:          status,
		Source:          serviceregistry.SourceStackKitsInventory,
		URL:             opened,
		Instance:        "default",
		StackKitVersion: stackKitVersion,
		DesiredState:    strings.ToLower(strings.TrimSpace(observed.DesiredState)),
		Actions:         append([]string(nil), observed.AllowedActions...),
		EvidenceRef:     strings.TrimSpace(observed.EvidenceRef),
		Health:          health,
		Endpoints:       []Endpoint{endpoint},
	}, key != ""
}

func healthyProbeStatus(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

func reachableProbeStatus(status int) bool {
	return (status >= http.StatusMultipleChoices && status < http.StatusBadRequest) || status == http.StatusUnauthorized || status == http.StatusForbidden
}

func endpointVisibility(hostname string) string {
	hostname = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	ip := net.ParseIP(hostname)
	if hostname == "home" || strings.HasSuffix(hostname, ".home") || hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") || (ip != nil && (ip.IsLoopback() || ip.IsPrivate())) {
		return "local"
	}
	return "public"
}

// DefaultAccessManifestFiles lists where StackKits writes the access manifest.
// The privileged executor reads exactly these files for an unprivileged Guard.
func DefaultAccessManifestFiles() []string { return defaultAccessManifestFiles() }

func defaultAccessManifestFiles() []string {
	paths := []string{
		"/opt/stackkit/.stackkit/access.json",
		"/root/my-homelab/.stackkit/access.json",
		"/var/lib/stackkit/.stackkit/access.json",
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, "my-homelab", ".stackkit", "access.json"))
	}
	return paths
}

func safeInt64(value uint64) int64 {
	const maxInt64 = uint64(^uint64(0) >> 1)
	if value > maxInt64 {
		return int64(maxInt64)
	}
	return int64(value)
}

func safeInt(value uint64) int {
	const maxInt = int(^uint(0) >> 1)
	if value > uint64(maxInt) {
		return maxInt
	}
	return int(value)
}

// readHostBootID returns the kernel boot id, or "" when it is unreadable or
// not a boot id (a non-Linux host).
func readHostBootID(path string) string {
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed procfs path.
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(string(raw))
	if len(value) != 36 || strings.Trim(value, "0123456789abcdef-") != "" {
		return ""
	}
	return value
}
