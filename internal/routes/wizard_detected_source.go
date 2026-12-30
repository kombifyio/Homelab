package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const (
	homeAssistantAppID = "home-assistant"

	detectedProfileContainer  = "container"
	detectedProfileSupervised = "supervised"
	detectedProfileHAOS       = "haos"
	detectedUnknown           = "unknown"

	detectedStateCurrent = "current"
	detectedStateStale   = "stale"
)

// DetectedAppSource says which installation an entry stands for and what the
// statement rests on. It is read from the Guard inventory alone: nothing on the
// server is asked, started or changed. What the inventory does not prove is
// "unknown", never a default.
type DetectedAppSource struct {
	// Ref names the installation on this server. It survives a restart and a
	// recreated container; ContainerID on the entry does not.
	Ref string `json:"ref"`
	// Name is the observed container or unit Ref was made from. People tell two
	// installations on one server apart by it; it selects nothing.
	Name string `json:"name,omitempty"`
	// Platform tells two installations of one name on one server apart.
	Platform string `json:"platform,omitempty"`
	ServerID string `json:"server_id"`
	// Binding names the exact container and image behind Ref. A decision holds
	// only for the binding it was made on: a replacement of the same name has
	// another one. Empty when the inventory names no container.
	Binding string `json:"binding,omitempty"`
	// Profile is how Home Assistant runs: container, haos, supervised (a
	// Supervisor on another system) or unknown, also for any other app.
	Profile           string     `json:"profile"`
	ProfileEvidence   string     `json:"profile_evidence,omitempty"`
	Version           string     `json:"version,omitempty"`
	VersionEvidence   string     `json:"version_evidence,omitempty"`
	Provenance        string     `json:"provenance"`
	InventoryRevision int64      `json:"inventory_revision"`
	ObservedAt        *time.Time `json:"observed_at,omitempty"`
	// State is stale when the server is not connected, its inventory is old or
	// the latest one did not report the installation.
	State string `json:"state"`
}

// observedServerServices lists what the Guard last saw on the server. Service
// rows exist only within a stack, so a server without one is read from the
// inventory revision it holds. searched reports that these very rows come from
// a finished search of the current inventory of a server that still reports;
// dockerComplete reports that the Docker container listing itself was complete
// (and fully projected for an in-stack server).
func observedServerServices(
	ctx context.Context,
	serverStore controlplane.ServerRuntimeStore,
	serviceStore controlplane.ServiceRuntimeStore,
	server *controlplane.ServerRuntime,
	now time.Time,
) (rows []controlplane.ServiceRuntime, searched bool, dockerComplete bool, err error) {
	inStack := strings.TrimSpace(server.StackID) != ""
	if inStack {
		if rows, err = serviceStore.ListServiceRuntimes(ctx, server.TenantID, "", server.ID); err != nil {
			return nil, false, false, err
		}
	}
	reader, ok := serverStore.(controlplane.ServerInventoryReader)
	if !ok || server.InventoryRevision <= 0 {
		return rows, false, false, nil
	}
	snapshot, err := reader.GetServerInventory(ctx, server.TenantID, server.ID, server.InventoryRevision)
	if errors.Is(err, controlplane.ErrNotFound) {
		return rows, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	services := sliceOfMapsFromAny(snapshot.Inventory["services"])
	searched = serverConnected(*server) && freshObservation(server.LastHeartbeatAt, now) &&
		freshObservation(inventoryObservedAt(*server, &snapshot.ObservedAt), now) &&
		controlplane.InventoryDiscoveryComplete(snapshot.Inventory)
	dockerComplete = controlplane.InventoryDockerDiscoveryComplete(snapshot.Inventory)
	if inStack {
		projected := projectionComplete(*server, rows, len(services))
		return rows, searched && projected, dockerComplete && projected, nil
	}
	rows = make([]controlplane.ServiceRuntime, 0, len(services))
	for _, service := range services {
		source := stringFromAnyMap(service, "source")
		metadata := mergeAnyMaps(service, map[string]any{"inventory_revision": snapshot.Revision})
		observedAt := snapshot.ObservedAt
		rows = append(rows, controlplane.ServiceRuntime{
			TenantID: server.TenantID, ServerID: server.ID,
			ServiceKey: stringFromAnyMap(service, "key"), Name: stringFromAnyMap(service, "name"),
			Source: source, ManagementState: string(serviceregistry.ManagementStateForSource(source)),
			ObservedAt: &observedAt, Metadata: metadata,
		})
	}
	return rows, searched, dockerComplete, nil
}

// serverDockerDiscoveryComplete reports whether rows reflect a complete Docker
// container listing for server's current inventory revision.
func serverDockerDiscoveryComplete(
	ctx context.Context,
	serverStore controlplane.ServerRuntimeStore,
	server *controlplane.ServerRuntime,
	rows []controlplane.ServiceRuntime,
) bool {
	if server == nil || serverStore == nil || server.InventoryRevision <= 0 {
		return false
	}
	reader, ok := serverStore.(controlplane.ServerInventoryReader)
	if !ok {
		return false
	}
	snapshot, err := reader.GetServerInventory(ctx, server.TenantID, server.ID, server.InventoryRevision)
	if err != nil || snapshot == nil || !controlplane.InventoryDockerDiscoveryComplete(snapshot.Inventory) {
		return false
	}
	if strings.TrimSpace(server.StackID) != "" {
		services := sliceOfMapsFromAny(snapshot.Inventory["services"])
		return projectionComplete(*server, rows, len(services))
	}
	return true
}

// projectionComplete reports whether the service rows of a server in a stack
// hold everything its current inventory named. The inventory itself is counted,
// because a server that had no stack when it reported promised no rows. Rows a
// person linked and rows kept from an earlier report stand for nothing in it.
func projectionComplete(server controlplane.ServerRuntime, rows []controlplane.ServiceRuntime, reported int) bool {
	projected := 0
	for _, row := range rows {
		if row.StackID == server.StackID && metadataInt64(row.Metadata, "inventory_revision") == server.InventoryRevision &&
			row.Metadata["inventory_observed"] != false && !recordedByHand(row) && !absentObservation(row) {
			projected++
		}
	}
	return projected >= reported
}

func detectedAppSource(server controlplane.ServerRuntime, service controlplane.ServiceRuntime, now time.Time) DetectedAppSource {
	name := detectedInstallationName(service)
	platform := stringFromAnyMap(service.Metadata, "platform_type")
	source := DetectedAppSource{
		Ref:  detectedInstallationRef(server.ID, platform, name),
		Name: name, Platform: platform, ServerID: server.ID, Profile: detectedUnknown, Provenance: "guard_inventory",
		InventoryRevision: metadataInt64(service.Metadata, "inventory_revision"),
		ObservedAt:        service.ObservedAt, State: detectedStateStale,
	}
	source.Version, source.VersionEvidence = detectedVersion(service)
	if container := controlplane.ServiceContainerIdentity(service); container != "" {
		source.Binding = "sha256:" + detectedDigest("binding", source.Ref, container, stringFromAnyMap(service.Metadata, "image"), source.Version)
	}
	// A row an incomplete listing left out keeps the revision, not the sighting.
	if source.InventoryRevision <= 0 || source.InventoryRevision != server.InventoryRevision ||
		service.Metadata["inventory_observed"] == false || absentObservation(service) || recordedByHand(service) ||
		!inventoryServerActive(server) || isHomeAssistantHelper(service) ||
		service.ObservedAt == nil || service.ObservedAt.IsZero() || service.ObservedAt.After(now.Add(30*time.Second)) {
		return source
	}
	source.ObservedAt = inventoryObservedAt(server, source.ObservedAt)
	if serverConnected(server) &&
		freshObservation(server.LastHeartbeatAt, now) && freshObservation(source.ObservedAt, now) {
		source.State = detectedStateCurrent
	}
	return source
}

// A service read before its listing may already have been replaced.
// Match both the inventory and the installation, including the image.
func (s DetectedAppSource) sameCurrentInstallation(other DetectedAppSource) bool {
	return s.State == detectedStateCurrent && other.State == detectedStateCurrent &&
		s.InventoryRevision == other.InventoryRevision && s.Binding != "" && s.Binding == other.Binding
}

func listedAdoptionSource(server *controlplane.ServerRuntime, service controlplane.ServiceRuntime, rows []controlplane.ServiceRuntime, now time.Time) bool {
	if server == nil || service.ID == "" || service.ServerID == "" ||
		(service.ServerID != server.ID && service.ServerID != server.NodeID) {
		return false
	}
	requested := detectedAppSource(*server, service, now)
	listed := false
	for _, row := range rows {
		if row.ID != service.ID {
			continue
		}
		if row.TenantID != service.TenantID || row.StackID != service.StackID || row.ServerID != service.ServerID ||
			row.ManagementState != service.ManagementState || row.Revision != service.Revision ||
			!requested.sameCurrentInstallation(detectedAppSource(*server, row, now)) {
			return false
		}
		listed = true
	}
	return listed
}

func inventoryServerActive(server controlplane.ServerRuntime) bool {
	return server.LifecycleState != string(serverregistry.LifecycleDecommissioning) &&
		server.LifecycleState != string(serverregistry.LifecycleDecommissioned)
}

func serverConnected(server controlplane.ServerRuntime) bool {
	return server.ConnectionState == "connected" || server.ConnectionState == "degraded"
}

// inventoryObservedAt is when the server last confirmed its inventory. An
// unchanged inventory only moves this time on the server. A heartbeat does not,
// so it never makes an old inventory look current.
func inventoryObservedAt(server controlplane.ServerRuntime, recorded *time.Time) *time.Time {
	if at, err := time.Parse(time.RFC3339Nano, stringFromAnyMap(server.Metadata, "inventory_observed_at")); err == nil {
		return &at
	}
	return recorded
}

func freshObservation(at *time.Time, now time.Time) bool {
	return at != nil && !at.After(now.Add(30*time.Second)) && now.Sub(*at) <= runtimehealth.FreshHeartbeatWindow
}

func detectedInstallationRef(serverID, platform, name string) string {
	return "installation_" + detectedDigest("installation", serverID, platform, name)[:24]
}

func detectedDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

var detectedVersionTag = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?([a-z.-]*[0-9]+)?$`)

// detectedVersion reads the version the image states. A moving tag such as
// stable or latest names no version.
func detectedVersion(service controlplane.ServiceRuntime) (version, evidence string) {
	if version = stringFromAnyMap(service.Metadata, "image_version"); version != "" {
		return version, "image_label"
	}
	if tag := appcatalog.ParseImage(stringFromAnyMap(service.Metadata, "image")).Tag; detectedVersionTag.MatchString(tag) {
		return tag, "image_tag"
	}
	return "", ""
}

// recordedByHand reports a row no Guard ever reported: a person linked or
// imported it. A Guard names itself on every row it reports.
func recordedByHand(service controlplane.ServiceRuntime) bool {
	return service.Source == serviceregistry.SourceLegacyRegistryBackfill &&
		stringFromAnyMap(service.Metadata, workerInventoryRuntimeAgentIDKey) == ""
}

// absentObservation reports a unit a complete listing no longer contained.
func absentObservation(service controlplane.ServiceRuntime) bool {
	return stringFromAnyMap(service.Access, "reason_code") == "discovery_service_absent"
}

// A Compose service without a container name is identified inside its own
// project. Two projects may use exactly the same service name.
func detectedInstallationName(service controlplane.ServiceRuntime) string {
	id := stringMapFromAny(service.Metadata["runtime_identity"])
	if name := dockerInventoryName(id["container_name"]); name != "" {
		return name
	}
	if project := strings.TrimSpace(id["project"]); id["kind"] == "docker_compose_service" && project != "" {
		return project + "/" + firstNonEmptyString(dockerInventoryName(id["service"]), dockerInventoryName(service.Name))
	}
	return firstNonEmptyString(dockerInventoryName(id["unit"]), dockerInventoryName(service.Name))
}

func dockerInventoryName(name string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "/"))
}

func observedContainerName(service controlplane.ServiceRuntime) string {
	identity := stringMapFromAny(service.Metadata["runtime_identity"])
	return firstNonEmptyString(dockerInventoryName(identity["container_name"]), dockerInventoryName(service.Name))
}

func matchesDockerContainerName(service controlplane.ServiceRuntime, target string) bool {
	return dockerInventoryName(service.Name) == target || observedContainerName(service) == target
}

// isHomeAssistantHelper reports the Supervisor's own containers and its add-ons.
func isHomeAssistantHelper(service controlplane.ServiceRuntime) bool {
	if stringFromAnyMap(service.Metadata, "platform_type") != "docker" {
		return false
	}
	for _, name := range []string{dockerInventoryName(service.Name), observedContainerName(service)} {
		if strings.HasPrefix(name, "hassio_") || strings.HasPrefix(name, "addon_") {
			return true
		}
	}
	return false
}

func isHomeAssistantSupervisor(service controlplane.ServiceRuntime) bool {
	return stringFromAnyMap(service.Metadata, "platform_type") == "docker" &&
		matchesDockerContainerName(service, "hassio_supervisor")
}

// isHomeAssistantSupervisorRuntime reports the Supervisor container or one of
// its fixed system plugin containers. Any of them proves a Supervisor owns the
// host even while hassio_supervisor itself is being recreated during an update.
func isHomeAssistantSupervisorRuntime(service controlplane.ServiceRuntime) bool {
	if stringFromAnyMap(service.Metadata, "platform_type") != "docker" {
		return false
	}
	for _, target := range []string{
		"hassio_supervisor",
		"hassio_observer",
		"hassio_dns",
		"hassio_audio",
		"hassio_cli",
		"hassio_multicast",
	} {
		if matchesDockerContainerName(service, target) {
			return true
		}
	}
	return false
}

// isHAOSHostOS reports the os-release ID of Home Assistant OS (current "haos"
// and pre-6.0 "hassos").
func isHAOSHostOS(hostOS string) bool {
	return hostOS == detectedProfileHAOS || hostOS == "hassos"
}

// Machine images use the same registry and namespace pairs as the
// StackKits Supervisor reader. A matching repository on another registry
// never establishes the installation type.
var homeAssistantMachineImage = regexp.MustCompile(`^(ghcr\.io/home-assistant|docker\.io/homeassistant)/[a-z0-9_-]+-homeassistant$`)

// homeAssistantProfile tells a container the person runs from one a Supervisor
// owns. The image Supervisor pulls names the machine type; only the host's own
// os-release tells Home Assistant OS from a Supervisor on another system.
// Without a complete Docker listing, a container named "homeassistant" cannot
// prove that no Supervisor runs beside it.
func homeAssistantProfile(service controlplane.ServiceRuntime, supervisor bool, dockerComplete bool, hostOS string) (profile, evidence string) {
	if stringFromAnyMap(service.Metadata, "platform_type") != "docker" || isHomeAssistantHelper(service) {
		return detectedUnknown, ""
	}
	image := appcatalog.ParseImage(stringFromAnyMap(service.Metadata, "image"))
	repo := image.Registry + "/" + image.Repo
	container := containsString(inPlaceProfiles[homeAssistantAppID].images, repo)
	namedHomeAssistant := matchesDockerContainerName(service, "homeassistant")
	managed := homeAssistantMachineImage.MatchString(repo) ||
		(container && supervisor && namedHomeAssistant)
	switch {
	case managed && isHAOSHostOS(hostOS):
		return detectedProfileHAOS, "host_os"
	case managed && hostOS != "":
		return detectedProfileSupervised, "host_os"
	case !managed && !isHAOSHostOS(hostOS) && container && (dockerComplete || !namedHomeAssistant):
		return detectedProfileContainer, "image"
	default:
		return detectedUnknown, ""
	}
}

// detectedHostOS is the distribution the host states about itself, or "".
func detectedHostOS(server controlplane.ServerRuntime) string {
	host, _ := mapFromJSONAny(server.Metadata["host"])
	if system := observedOSFromHost(host); system != nil {
		return system.Distribution
	}
	return ""
}
