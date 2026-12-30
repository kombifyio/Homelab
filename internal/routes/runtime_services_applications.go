package routes

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type serviceApplicationAccess struct {
	Kind    string `json:"kind"`
	Address string `json:"address,omitempty"`
	OpenURL string `json:"open_url,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type serviceApplicationResponse struct {
	ID              string                   `json:"application_id"`
	KitDeploymentID string                   `json:"kit_deployment_id"`
	ServerID        string                   `json:"server_id"`
	ApplicationKey  string                   `json:"application_key"`
	DisplayName     string                   `json:"display_name"`
	Status          string                   `json:"status"`
	Access          serviceApplicationAccess `json:"access"`
	Components      []serviceRuntimeResponse `json:"components"`
	ObservedAt      *time.Time               `json:"observed_at,omitempty"`
	System          bool                     `json:"system"`
	Provenance      map[string]any           `json:"provenance"`
	// AllowedActions is the union of the actions its components offer.
	AllowedActions []string `json:"allowed_actions"`
	// Catalog, Version and PlacementClass describe the primary component: the
	// recognized application component, else the first running one.
	Catalog        *appcatalog.Entry `json:"catalog,omitempty"`
	Version        *serviceVersion   `json:"version,omitempty"`
	PlacementClass string            `json:"placement_class"`
	// Setup is what StackKits last set up in this application for the
	// household. Only the read of one application carries it, and only when
	// StackKits reported it.
	Setup *serviceApplicationSetup `json:"setup,omitempty"`
}

type serviceApplicationSetup struct {
	jobs.ApplicationSetup
	// ServiceID is the component a further setup names. It is absent while
	// the pinned StackKits release does not run one on request.
	ServiceID string `json:"service_id,omitempty"`
}

func (h *serviceRuntimeHandlers) listApplications(e *httpx.Event) error {
	applications, err := h.applicationReadModel(e)
	if err != nil {
		return err
	}
	return httpx.Success(e, http.StatusOK, applications)
}

func (h *serviceRuntimeHandlers) getApplication(e *httpx.Event) error {
	want := strings.TrimSpace(e.Request.PathValue("applicationId"))
	if want == "" {
		return httpx.BadRequest(e, "Application ID is required", nil)
	}
	e.Request = e.Request.WithContext(withAdoptedIncident(e.Request.Context()))
	applications, err := h.applicationReadModel(e)
	if err != nil {
		return err
	}
	for _, application := range applications {
		if application.ID == want {
			application.Setup = h.applicationSetup(e, application)
			return httpx.Success(e, http.StatusOK, application)
		}
	}
	return httpx.NotFound(e, "Application not found")
}

// applicationSetup finds the setup receipt of an application by the runtime
// refs of its components. A record it cannot read leaves the application
// without one.
func (h *serviceRuntimeHandlers) applicationSetup(e *httpx.Event, application serviceApplicationResponse) *serviceApplicationSetup {
	ownerID, _, _ := authenticatedUser(e)
	tenantID, err := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.service-applications.read")
	if err != nil {
		return nil
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, application.KitDeploymentID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.application_setup", err)
		return nil
	}
	for _, component := range application.Components {
		if component.Source != serviceregistry.SourceStackKitsInventory {
			continue
		}
		workload, setup := setupWorkload(stack, component.RuntimeIdentity["runtime_ref"])
		if setup == nil {
			continue
		}
		view := &serviceApplicationSetup{ApplicationSetup: *setup}
		if stackkitcommand.ValidTailoringWorkload(workload) &&
			h.catalogDispatches(e.Request.Context(), tenantID, stack.ID, jobs.ApplicationSetupCatalogOperations()...) {
			view.ServiceID = component.ID
		}
		return view
	}
	return nil
}

func (h *serviceRuntimeHandlers) applicationReadModel(e *httpx.Event) ([]serviceApplicationResponse, error) {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return nil, httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.service-applications.read")
	if tenantErr != nil {
		return nil, tenantErr
	}
	stackID := strings.TrimSpace(e.Request.URL.Query().Get("kit_deployment_id"))
	serverID := strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	page := h.readPage(e, tenantID, stackID)
	ownedStacks, err := h.ownedStackIDs(e, page, tenantID, ownerID, isInstanceOwner)
	if err != nil {
		return nil, err
	}
	if stackID != "" && !ownedStacks[stackID] {
		return nil, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Stack not found", nil)
	}
	rows, err := h.pageRuntimes(e, page, tenantID, stackID)
	if err != nil {
		return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	servers, err := h.serverMap(e, page, tenantID, stackID)
	if err != nil {
		return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	rows = projectDeclaredServiceControls(rows, servers)
	grouped := make(map[string]*serviceApplicationResponse)
	response := h.responseForRequest(h.withStackedRows(withOwnApplicationNames(authenticatedRequestContext(e), rows), rows))
	for _, row := range rows {
		if !ownedStacks[row.StackID] || serviceLeftOutOfLists(row) {
			continue
		}
		server := servers[row.ServerID]
		if serviceregistry.NormalizePlacement(row.ServerID, row.Placement).TargetKind == serviceregistry.TargetKindServer &&
			(server == nil || controlplane.ServerHiddenFromCurrentInventory(*server)) {
			continue
		}
		if server != nil {
			row.ServerID = server.ID
		}
		if serverID != "" && row.ServerID != serverID {
			continue
		}
		key := applicationKeyForService(row)
		id := runtimeidentity.ApplicationID(row.StackID, row.ServerID, key)
		if id == "" {
			continue
		}
		application := grouped[id]
		if application == nil {
			application = &serviceApplicationResponse{
				ID: id, KitDeploymentID: row.StackID, ServerID: row.ServerID, ApplicationKey: key,
				DisplayName: applicationDisplayName(row, key), Status: monitoringStatusUnknown,
				Access: serviceApplicationAccess{Kind: serviceAccessUnavailable, Reason: "no_reachable_address_reported"},
				System: key == "system", Provenance: map[string]any{"definition_authority": serviceStackKits, "runtime_authority": serviceRuntimeAuthority},
			}
			grouped[id] = application
		}
		component := response(row, servers[row.ServerID])
		application.Components = append(application.Components, component)
		application.Status = aggregateApplicationStatus(application.Status, component.Health.State, component.ObservedState)
		if row.ObservedAt != nil && (application.ObservedAt == nil || row.ObservedAt.After(*application.ObservedAt)) {
			observed := row.ObservedAt.UTC()
			application.ObservedAt = &observed
		}
	}
	result := make([]serviceApplicationResponse, 0, len(grouped))
	for _, application := range grouped {
		// Stable: components with one name keep the inventory row order, so the
		// access choice below never depends on which sidecar happened to sort last.
		sort.SliceStable(application.Components, func(i, j int) bool { return application.Components[i].Name < application.Components[j].Name })
		primary := primaryApplicationComponent(application.Components)
		if primary.OwnApplication != nil {
			application.DisplayName = primary.ApplicationDisplayName
		}
		application.Access = applicationAccessFor(application.Components)
		application.AllowedActions = applicationActionUnion(application.Components)
		application.Catalog, application.Version, application.PlacementClass = primary.Catalog, primary.Version, primary.PlacementClass
		result = append(result, *application)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].System != result[j].System {
			return !result[i].System
		}
		return result[i].DisplayName < result[j].DisplayName
	})
	return result, nil
}

// primaryApplicationComponent picks the component that speaks for its
// application: the container an own application opens with, else a recognized,
// non-infrastructure, non-database component first,
// then any recognized one, then the first running one, then the first.
func primaryApplicationComponent(components []serviceRuntimeResponse) serviceRuntimeResponse {
	if len(components) == 0 {
		return serviceRuntimeResponse{PlacementClass: placementClassUnknown}
	}
	best, bestRank := components[0], -1
	for _, component := range components {
		if rank := applicationComponentRank(component); rank > bestRank {
			best, bestRank = component, rank
		}
	}
	return best
}

// applicationComponentRank orders the components of one application by how
// well they speak for it: the container people open of an own application (4),
// a recognized non-infrastructure, non-database component (3), any recognized
// one (2), a running one (1), the rest (0).
func applicationComponentRank(component serviceRuntimeResponse) int {
	switch {
	case component.OwnApplication != nil && component.OwnApplication.entry:
		return 4
	case component.Catalog != nil && !component.Catalog.Infra && component.Catalog.Category != "database":
		return 3
	case component.Catalog != nil:
		return 2
	case component.ObservedState == string(serviceregistry.ObservedRunning):
		return 1
	}
	return 0
}

func aggregateApplicationStatus(current, health, observed string) string {
	health = strings.ToLower(strings.TrimSpace(health))
	observed = strings.ToLower(strings.TrimSpace(observed))
	rank := func(state string) int {
		switch state {
		case runtimeHealthDegraded:
			return 5
		case "starting":
			return 4
		case "healthy":
			return 3
		case "running":
			return 2
		case "stopped":
			return 1
		default:
			return 0
		}
	}
	candidate := monitoringStatusUnknown
	switch {
	case health == "unhealthy" || health == "failed" || health == "error" ||
		observed == "unhealthy" || observed == "failed" || observed == "error":
		candidate = runtimeHealthDegraded
	case health == "starting" || observed == "starting":
		candidate = "starting"
	case health == "healthy":
		candidate = "healthy"
	case observed == "running":
		candidate = "running"
	case observed == "stopped":
		candidate = "stopped"
	}
	if rank(candidate) > rank(current) {
		return candidate
	}
	return current
}

// applicationAccessFor derives the one access an application shows from all of
// its components, independent of the order they arrive in. A public address of
// any component wins; without one, the internal address of the component that
// best speaks for the application (applicationComponentRank) is used, so an app
// links to its web UI and not to the port of a database or cache sidecar that
// merely sorts after it. Any non-database, non-infrastructure component ranks
// the same (an unrecognized one carries the generic catalog entry), so equal
// ranks prefer an address that carries a scheme, which Guard emits only when it
// proves a web UI, over a bare host:port; after that the first component in the
// given order wins.
func applicationAccessFor(components []serviceRuntimeResponse) serviceApplicationAccess {
	var public, internal serviceApplicationAccess
	publicRank, internalScore := -1, -1
	for _, component := range components {
		rank := applicationComponentRank(component)
		if address := publicApplicationAddress(component.Access); address != "" {
			if rank > publicRank {
				public, publicRank = serviceApplicationAccess{Kind: "public", Address: address, OpenURL: address}, rank
			}
			continue
		}
		address := boundedInternalServiceAddress(component.InternalAddress)
		if address == "" {
			continue
		}
		// Rank decides; a proven scheme only breaks a tie.
		score := rank * 2
		if lower := strings.ToLower(address); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			score++
		}
		if score > internalScore {
			internal, internalScore = serviceApplicationAccess{Kind: "internal", Address: address, Reason: "internal_address_only"}, score
		}
	}
	switch {
	case publicRank >= 0:
		return public
	case internalScore >= 0:
		return internal
	}
	return serviceApplicationAccess{Kind: serviceAccessUnavailable, Reason: "no_reachable_address_reported"}
}

// publicApplicationAddress is the address a component's access contract allows
// to be opened from outside the node: an observed direct URL or a relay URL.
func publicApplicationAddress(access map[string]any) string {
	address := stringFromAnyMap(access, serviceAccessURLKey)
	switch stringFromAnyMap(access, serviceAccessModeKey) {
	case serviceAccessDirect:
		return safeObservedDirectServiceURL(address)
	case serviceAccessRelay:
		return safeKombifyRelayURL(address)
	}
	return ""
}
