package routes

import (
	"context"
	"net/http"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// StackKits installs the application itself, but nothing takes over one
	// that already runs.
	routeProfileMissing = "adoption_profile_missing"
	// StackKits has an in-place profile that only its own CLI runs.
	routeProfileNotExecutable = "adoption_profile_not_executable"
	routeTypeNotOperable      = "installation_type_not_operable"
	routeTypeNotProven        = "installation_type_not_proven"
	// No StackKits standard exists, or only the name suggests one.
	routeNoStandard = "application_without_standard"
	// Its Compose project also runs an application with a standard.
	routePartOfKnown = "application_part_of_known"
)

// adoptionRoute says which way one existing installation can come under
// kombify. It is derived from what the Guard observed and grants nothing:
// ProfileOperations lists what the profile allows once the person approved it.
type adoptionRoute struct {
	// Mode is adopt_in_place, stack_it, connect_existing or unsupported. Only
	// stack_it may be rebuilt as an own application, and only on request.
	Mode          string `json:"mode"`
	ReasonCode    string `json:"reason_code,omitempty"`
	ApplicationID string `json:"application_id,omitempty"`
	// InstallationType is container, haos, supervised or unknown.
	InstallationType  string   `json:"installation_type"`
	Version           string   `json:"version,omitempty"`
	ProfileRef        string   `json:"profile_ref,omitempty"`
	ProfileOperations []string `json:"profile_operations,omitempty"`
}

// inPlaceProfile is one in-place adoption profile of the StackKits producer
// (internal/applicationlifecycle). Executable marks the ones Homelab can run
// through the Guard; the others exist only in the StackKits CLI.
type inPlaceProfile struct {
	ref string
	// images are the producer's official repositories, registry included.
	images     []string
	executable bool
}

var inPlaceProfiles = map[string]inPlaceProfile{
	homeAssistantAppID: {ref: stackkitcommand.HomeAssistantAdoptionProfile, executable: true, images: []string{
		"ghcr.io/home-assistant/home-assistant", "docker.io/homeassistant/home-assistant", "lscr.io/linuxserver/homeassistant"}},
	"vaultwarden": {ref: "vaultwarden-container-in-place/v1", images: []string{"docker.io/vaultwarden/server", "ghcr.io/dani-garcia/vaultwarden"}},
	"cloudreve":   {ref: "cloudreve-container-in-place/v1", images: []string{"docker.io/cloudreve/cloudreve", "ghcr.io/cloudreve/cloudreve"}},
}

var inPlaceProfileOperations = []string{"verify", "start", "stop", "restart", "release"}

// adoptionRouteFor selects the way for one observed service. rows are the
// services of the same server: they prove a Supervisor around Home Assistant and
// show whether the Compose project runs an application with a standard.
func adoptionRouteFor(service controlplane.ServiceRuntime, hostOS string, rows []controlplane.ServiceRuntime, dockerComplete bool) adoptionRoute {
	neighbours := make([]controlplane.ServiceRuntime, 0, len(rows))
	// Home Assistant OS always runs a Supervisor, also when its row is missing.
	supervisor := isHAOSHostOS(hostOS)
	for _, row := range rows {
		if absentObservation(row) {
			continue
		}
		supervisor = supervisor || isHomeAssistantSupervisorRuntime(row)
		neighbours = append(neighbours, row)
	}
	route := ownAdoptionRoute(service, supervisor, dockerComplete, hostOS)
	if route.ApplicationID == homeAssistantAppID && conflictingHomeAssistantSource(service, neighbours) {
		// Choose no target until a single installation is proven. Ordering
		// inventory rows by ID or time cannot establish which one is intended.
		return adoptionRoute{ApplicationID: homeAssistantAppID, Mode: appcatalog.AdoptionModeUnsupported, ReasonCode: routeTypeNotProven, InstallationType: detectedUnknown}
	}
	project := composeProjectOf(service)
	if route.Mode != appcatalog.AdoptionModeStackIt || project == "" {
		return route
	}
	// A rebuilt project takes its members along.
	for _, row := range neighbours {
		if composeProjectOf(row) != project {
			continue
		}
		if known := ownAdoptionRoute(row, supervisor, dockerComplete, hostOS); known.Mode != appcatalog.AdoptionModeStackIt {
			route.Mode, route.ReasonCode, route.ApplicationID = appcatalog.AdoptionModeUnsupported, routePartOfKnown, known.ApplicationID
			return route
		}
	}
	return route
}

// Conflicting observations in the same inventory cannot authorize an
// assessment. Rows from an earlier inventory do not override the new one.
func conflictingHomeAssistantSource(service controlplane.ServiceRuntime, rows []controlplane.ServiceRuntime) bool {
	revision := metadataInt64(service.Metadata, "inventory_revision")
	name := detectedInstallationName(service)
	platform := stringFromAnyMap(service.Metadata, "platform_type")
	container := controlplane.ServiceContainerIdentity(service)
	for _, row := range rows {
		if metadataInt64(row.Metadata, "inventory_revision") != revision || row.Metadata["inventory_observed"] == false {
			continue
		}
		// The same container can appear by Docker name and by Compose
		// project/service. Neither alias can establish exclusive ownership.
		sameName := stringFromAnyMap(row.Metadata, "platform_type") == platform && detectedInstallationName(row) == name
		other := controlplane.ServiceContainerIdentity(row)
		if !sameName && (container == "" || other != container) {
			continue
		}
		if row.ID != service.ID || !sameName || other != container || row.ManagementState != service.ManagementState ||
			stringFromAnyMap(row.Metadata, "image") != stringFromAnyMap(service.Metadata, "image") {
			return true
		}
	}
	return false
}

// ownAdoptionRoute is the route of the installation regardless of its project.
func ownAdoptionRoute(service controlplane.ServiceRuntime, supervisor bool, dockerComplete bool, hostOS string) adoptionRoute {
	if isHomeAssistantHelper(service) {
		route := adoptionRoute{ApplicationID: homeAssistantAppID, Mode: appcatalog.AdoptionModeUnsupported, ReasonCode: routeTypeNotProven, InstallationType: detectedUnknown}
		route.Version, _ = detectedVersion(service)
		switch {
		case isHAOSHostOS(hostOS):
			route.InstallationType, route.ReasonCode = detectedProfileHAOS, routeTypeNotOperable
		case hostOS != "":
			route.InstallationType, route.ReasonCode = detectedProfileSupervised, routeTypeNotOperable
		}
		return route
	}
	entry := serviceCatalogEntry(service)
	route := adoptionRoute{Mode: appcatalog.AdoptionModeStackIt, ReasonCode: routeNoStandard, InstallationType: detectedUnknown}
	route.Version, _ = detectedVersion(service)
	image := appcatalog.ParseImage(stringFromAnyMap(service.Metadata, "image"))
	if image.Repo != "" && stringFromAnyMap(service.Metadata, "platform_type") == "docker" {
		route.InstallationType = detectedProfileContainer
	}
	if entry == nil {
		return route
	}
	if entry.ID != "custom" {
		route.ApplicationID = entry.ID
	}
	if entry.ID == homeAssistantAppID {
		route.InstallationType, _ = homeAssistantProfile(service, supervisor, dockerComplete, hostOS)
	} else if entry.AdoptionMode == appcatalog.AdoptionModeStackIt {
		return route
	}
	route.Mode, route.ReasonCode = appcatalog.AdoptionModeUnsupported, routeProfileMissing
	if entry.AdoptionMode == appcatalog.AdoptionModeConnectExisting {
		route.Mode = entry.AdoptionMode
	}
	switch route.InstallationType {
	case detectedProfileContainer:
		if profile, ok := inPlaceProfiles[entry.ID]; ok && containsString(profile.images, image.Registry+"/"+image.Repo) {
			route.useProfile(profile)
		}
	case detectedProfileHAOS, detectedProfileSupervised:
		route.ReasonCode = routeTypeNotOperable
	default:
		if _, ok := inPlaceProfiles[entry.ID]; ok {
			route.ReasonCode = routeTypeNotProven
		}
	}
	return route
}

func (r *adoptionRoute) useProfile(profile inPlaceProfile) {
	r.ProfileRef = profile.ref
	if !profile.executable {
		r.Mode, r.ReasonCode = appcatalog.AdoptionModeUnsupported, routeProfileNotExecutable
		return
	}
	r.Mode, r.ReasonCode, r.ProfileOperations = appcatalog.AdoptionModeInPlace, "", inPlaceProfileOperations
}

// serviceAdoptionRoute reads the route from the row, its server and the rows
// listed with it, which may include other servers.
func (h *serviceRuntimeHandlers) serviceAdoptionRoute(ctx context.Context, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, rows []controlplane.ServiceRuntime) adoptionRoute {
	hostOS, ids := "", []string{service.ServerID}
	if server != nil {
		// A row may still name its server by the node.
		hostOS, ids = detectedHostOS(*server), append(ids, server.ID, server.NodeID)
	}
	same := make([]controlplane.ServiceRuntime, 0, len(rows))
	for _, row := range rows {
		if row.ServerID != "" && containsString(ids, row.ServerID) {
			same = append(same, row)
		}
	}
	// Only a Docker container named "homeassistant" needs Docker completeness to
	// prove that no Supervisor container was omitted from the listing.
	dockerComplete := true
	if stringFromAnyMap(service.Metadata, "platform_type") == "docker" &&
		matchesDockerContainerName(service, "homeassistant") && !isHAOSHostOS(hostOS) {
		dockerComplete = serverDockerDiscoveryComplete(ctx, h.servers, server, same)
	}
	return adoptionRouteFor(service, hostOS, same, dockerComplete)
}

// currentAdoptionRoute reads the route for a decision: without the rows around
// the service nothing is decided.
func (h *serviceRuntimeHandlers) currentAdoptionRoute(ctx context.Context, t adoptionTarget) (adoptionRoute, error) {
	rows, err := h.store.ListServiceRuntimes(ctx, t.tenant, t.stack.ID, t.service.ServerID)
	if err != nil {
		return adoptionRoute{}, err
	}
	if t.service.ManagementState == "observed" && inPlaceAdoptionProfile(*t.service) && !listedAdoptionSource(t.server, *t.service, rows, h.now()) {
		return adoptionRoute{Mode: appcatalog.AdoptionModeUnsupported, ReasonCode: "server_not_current", InstallationType: detectedUnknown}, nil
	}
	return h.serviceAdoptionRoute(ctx, *t.service, t.server, rows), nil
}

// refuseStackItRoute admits a rebuild only when neither the container nor any
// other member of its Compose project belongs to an application with a standard.
func (h *serviceRuntimeHandlers) refuseStackItRoute(e *httpx.Event, t adoptionTarget) error {
	route, err := h.currentAdoptionRoute(e.Request.Context(), t)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	if route.Mode == appcatalog.AdoptionModeStackIt {
		return nil
	}
	details := map[string]any{"reason_code": firstNonEmptyString(route.ReasonCode, "application_adopted_in_place"), "application_id": route.ApplicationID, "installation_type": route.InstallationType}
	if route.ProfileRef != "" {
		details["profile_ref"] = route.ProfileRef
	}
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "kombify knows this application and does not rebuild it as an own application; it stays as it is", details)
}

func composeProjectOf(service controlplane.ServiceRuntime) string {
	return strings.TrimSpace(serviceSubject(service).ComposeProject)
}
