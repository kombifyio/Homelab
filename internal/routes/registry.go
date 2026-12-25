package routes

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const (
	registryCollectionServices = "services"
	registryCollectionStacks   = "stacks"

	registryResponseServersKey = "servers"

	registryBaseKit                   = "basement-kit"
	registryCloudKit                  = "cloud-kit"
	registryFoundationRole            = "foundation"
	registryServicePocketID           = "pocket_id"
	registryServiceTypeAuth           = "auth"
	registryServiceTraefik            = "traefik"
	registryServiceMonitor            = "monitoring"
	registryServiceVault              = "vaultwarden"
	registryServiceImmich             = "immich"
	registryServiceFiles              = "files"
	registryUnknownStatus             = "unknown"
	registryObservedState             = "observed"
	registryManagedState              = "managed"
	registryCustomService             = "custom"
	registryStatusArchived            = "archived"
	registryStatusDeploying           = "deploying"
	registryStatusError               = "error"
	registryStatusMigrating           = "migrating"
	registryStatusPendingVerification = "pending_verification"
	registryStatusRunning             = "running"
	registryStatusStopped             = "stopped"
	registryPlacementScopeStack       = "stack"
	stackKitOutputKey                 = "stackkit_outputs"
	stackKitsInventorySource          = "stackkits-inventory"
	runtimeLeaseIDKey                 = "lease_id"
	runtimeHealthDegraded             = "degraded"
)

// stackKitOutputManagementState pins the StackKit job-output projection to the
// canonical source rule instead of hard-coding "managed" a second time.
var stackKitOutputManagementState = string(serviceregistry.ManagementStateForSource(stackKitOutputKey))

type RegistryRouteStores struct {
	// AllowLocalHomeAssistant permits network probes from a self-hosted executor.
	// Hosted instances need a separately authorized LAN executor instead.
	AllowLocalHomeAssistant bool
	Stacks                  controlplane.StackStore
	Workers                 controlplane.WorkerStore
	Registry                controlplane.RegistryStore
	Jobs                    controlplane.JobStore
	// Servers is the canonical serverregistry read model. The Registry Services
	// BFF sources Node lifecycle, connection, health, and last-heartbeat from it
	// instead of composing runtime state from `nodes` + `workers`.
	Servers  controlplane.ServerRuntimeStore
	Services controlplane.ServiceRuntimeStore
	// Page reads everything the registry read needs in one tenant transaction.
	// It must read the same database as the stores above; nil reads them one
	// by one.
	Page controlplane.RegistryPageReader
	// Wallet resolves token_wallet_item_id on the Home Assistant import.
	Wallet WalletSecretReferences
	// TransferRelayActive indicates whether the HTTPS ciphertext relay is
	// configured for NAT-traversed native application relocations.
	TransferRelayActive bool
	// NativeMoveChannelFenced reports that the StackKits command channel of
	// this installation carries the native move protocol
	// (jobs.NativeMoveCommandChannelSupported). Without it the relocation API
	// refuses every native move, so the registry offers no destination.
	NativeMoveChannelFenced bool
}

func RegisterRegistryRoutesWithStores(r *httpx.Router, stores RegistryRouteStores) {
	h := registryRouteHandlers{
		stackStore:    stores.Stacks,
		workerStore:   stores.Workers,
		registryStore: stores.Registry,
		jobStore:      stores.Jobs,
		serverStore:   stores.Servers,
		serviceStore:  stores.Services,
		page:          stores.Page,
		pagePause:     &pageReadPause{},
		serviceProjector: &serviceRuntimeHandlers{
			store: stores.Services, stacks: stores.Stacks, servers: stores.Servers, jobs: stores.Jobs,
			now: func() time.Time { return time.Now().UTC() }, applicationAdmission: jobs.ApplicationAdoptionRelease, projectionAdmission: jobs.CachedApplicationAdoptionRelease,
			updates: appcatalog.NewUpdateChecker(), stackKitRelease: pinnedStackKitRelease(),
		},
		allowLocalHomeAssistant: stores.AllowLocalHomeAssistant,
		transferRelayActive:     stores.TransferRelayActive,
		nativeMoveChannelFenced: stores.NativeMoveChannelFenced,
		wallet:                  stores.Wallet,
	}
	r.GET("/api/v1/registry/services", h.services)
	r.POST("/api/v1/registry/services/import", h.importUnmanagedService)
	r.POST("/api/v1/registry/services/home-assistant/probe", h.probeHomeAssistant)
	r.POST("/api/v1/registry/services/home-assistant/import", h.importHomeAssistant)
	r.DELETE("/api/v1/registry/services/{id}", h.deleteService)
}

type registryRouteHandlers struct {
	allowLocalHomeAssistant bool
	transferRelayActive     bool
	nativeMoveChannelFenced bool
	wallet                  WalletSecretReferences
	stackStore              controlplane.StackStore
	workerStore             controlplane.WorkerStore
	registryStore           controlplane.RegistryStore
	jobStore                controlplane.JobStore
	serverStore             controlplane.ServerRuntimeStore
	serviceStore            controlplane.ServiceRuntimeStore
	page                    controlplane.RegistryPageReader
	pagePause               *pageReadPause
	serviceProjector        *serviceRuntimeHandlers
}

type registryPayload struct {
	Catalog  []registryCatalogService `json:"catalog"`
	Stacks   []registryStack          `json:"kit_deployments"`
	Servers  []registryServer         `json:"servers"`
	Services []registryService        `json:"services"`
}

type registryStack struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	Status                 string `json:"status"`
	StackKitFoundation     string `json:"stackkit_foundation"`
	ServerMode             string `json:"server_mode,omitempty"`
	RuntimeLane            string `json:"runtime_lane,omitempty"`
	RuntimeOfferingID      string `json:"runtime_offering_id,omitempty"`
	LeaseProvider          string `json:"lease_provider,omitempty"`
	ProviderRegion         string `json:"provider_region,omitempty"`
	IONOSDatacenter        string `json:"ionos_datacenter,omitempty"`
	ServerProvisioningMode string `json:"server_provisioning_mode,omitempty"`
}

type registryServer struct {
	ID              string `json:"id"`
	KitDeploymentID string `json:"kit_deployment_id"`
	Name            string `json:"name"`
	Hostname        string `json:"hostname"`
	Role            string `json:"role"`
	RoleLabel       string `json:"role_label"`
	WorkerID        string `json:"worker_id,omitempty"`
	LeaseID         string `json:"lease_id,omitempty"`
	Status          string `json:"status,omitempty"`
	HealthState     string `json:"health_state,omitempty"`
	LastSeen        string `json:"last_seen,omitempty"`
	RolloutReady    bool   `json:"rollout_ready"`
	// EnvironmentClass is the canonical server's hosting class (local, cloud or
	// unknown), identical to `environment_class` on /api/v1/servers. A row
	// without a canonical aggregate has no placement evidence and is unknown.
	EnvironmentClass string `json:"environment_class"`
}

type registryService struct {
	AllowedActions    []string                   `json:"allowed_actions"`
	InventoryRevision int64                      `json:"inventory_revision"`
	DesiredState      string                     `json:"desired_state"`
	ObservedState     string                     `json:"observed_state"`
	Version           *serviceVersion            `json:"version"`
	Catalog           *appcatalog.Entry          `json:"catalog"`
	MutationLock      serviceRuntimeMutationLock `json:"mutation_lock"`
	Provenance        map[string]interface{}     `json:"provenance,omitempty"`
	ActionGuard       map[string]any             `json:"action_guard,omitempty"`
	ID                string                     `json:"id,omitempty"`
	Name              string                     `json:"name"`
	DisplayName       string                     `json:"display_name"`
	ApplicationKey    string                     `json:"application_key"`
	ApplicationName   string                     `json:"application_name"`
	Type              string                     `json:"type"`
	Status            string                     `json:"status"`
	HealthState       string                     `json:"health_state,omitempty"`
	ObservedAt        string                     `json:"observed_at,omitempty"`
	ManagementState   string                     `json:"management_state"`
	MigrationStatus   string                     `json:"migration_status,omitempty"`
	PlacementScope    string                     `json:"placement_scope"`
	// Move is present when the Placement Board has native move eligibility
	// metadata for this application (admitted destinations, blocked
	// destinations with reasons, and pre-flight warnings).
	Move *registryServiceMove `json:"move,omitempty"`
	// MoveStatus is the newest unfinished native move that covers this
	// application (APPLICATION-MOVE-UNWIND.md, section 10).
	MoveStatus *registryMoveStatus `json:"move_status,omitempty"`
	// moveRuntimeRef, moveRuntimeAdapter, and moveHostDeviceBound are internal
	// runtime facts used by attachRegistryMoves; never serialized.
	moveRuntimeRef      string
	moveRuntimeAdapter  string
	moveHostDeviceBound bool
	// statusRuntimeRef is the StackKits runtime ref of the application
	// whatever its move eligibility, used by attachRegistryMoveStatuses.
	statusRuntimeRef string
	KitDeploymentID  string `json:"kit_deployment_id"`
	StackName        string `json:"stack_name"`
	ServerID         string `json:"server_id"`
	ServerName       string `json:"server_name"`
	Port             int    `json:"port,omitempty"`
	URL              string `json:"url,omitempty"`
	// EnvironmentClass is the hosting class of the server this service runs on,
	// resolved through the same canonical-server match as `servers`, so a
	// legacy node's services carry their server's class. It is omitted when the
	// service has no server: ADR-039 gives serverless placements no class.
	EnvironmentClass string `json:"environment_class,omitempty"`
}

type registryCatalogService struct {
	IconURL     string   `json:"icon_url"`
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Required    bool     `json:"required"`
	Recommended bool     `json:"recommended"`
	Foundations []string `json:"foundations"`
}

type registryServiceRequest struct {
	StackID     string `json:"stack_id"`
	ServerID    string `json:"server_id"`
	ServiceID   string `json:"service_id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	Port        int    `json:"port"`
	URL         string `json:"url"`
}

func (h registryRouteHandlers) services(e *httpx.Event) error {
	payload, err := h.registryPayload(e)
	if err != nil {
		return err
	}
	return httpx.ConditionalSuccess(e, payload, nil)
}

func (h registryRouteHandlers) importUnmanagedService(e *httpx.Event) error {
	ownerID, err := requireAuth(e)
	if err != nil {
		return err
	}
	req, err := readRegistryServiceRequest(e)
	if err != nil {
		return httpx.BadRequest(e, err.Error(), nil)
	}

	name := normalizeServiceKey(firstNonEmptyString(req.Name, req.ServiceID))
	if name == "" {
		return httpx.BadRequest(e, "Service name is required", nil)
	}

	tenantID, err := h.requireRegistryMutationTenant(e, ownerID, "homelab.registry.services.import")
	if err != nil {
		return err
	}
	stack, node, ok, err := h.ownedRegistryNode(e, tenantID, ownerID, req.StackID, req.ServerID)
	if err != nil || !ok {
		return err
	}
	metadata := map[string]any{
		"display_name": firstNonEmptyString(req.DisplayName, canonicalServiceDisplayName(name), name),
		"type":         firstNonEmptyString(req.Type, registryCustomService),
	}
	if req.Port > 0 {
		metadata["port"] = req.Port
	}
	service, err := h.registryStore.UpsertService(e.Request.Context(), controlplane.Service{
		ID: runtimeidentity.ServiceID(stack.ID, node.ID, name, "default"), TenantID: tenantID,
		InstanceID: stack.InstanceID, StackID: stack.ID, NodeID: node.ID, ServiceKey: name,
		Name: name, Status: registryObservedState, Source: serviceregistry.SourceObserved,
		URL: strings.TrimSpace(req.URL), Metadata: metadata,
	})
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to import unmanaged service", nil)
	}

	return httpx.Success(e, http.StatusOK, map[string]any{
		"service": serviceRegistryRecordFromStore(*service, *stack, *node),
	})
}

func (h registryRouteHandlers) registryPayload(e *httpx.Event) (registryPayload, error) {
	ownerID, err := requireAuth(e)
	if err != nil {
		return registryPayload{}, err
	}
	tenantID, err := requireRegistryRouteTenant(e, ownerID, "homelab.registry.read")
	if err != nil {
		return registryPayload{}, err
	}
	if h.stackStore == nil || h.registryStore == nil {
		return registryPayload{}, httpx.NewInternalServerError("Canonical registry stores are unavailable", nil)
	}
	return h.registryPayloadFromStore(e, tenantID, ownerID)
}

func requireRegistryRouteTenant(e *httpx.Event, ownerID, capability string) (string, error) {
	return tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
}

//nolint:gocyclo // Aggregates services, workers, runtime metrics, and stack ownership into one registry BFF payload.
func (h registryRouteHandlers) registryPayloadFromStore(e *httpx.Event, tenantID, ownerID string) (registryPayload, error) {
	page := h.readPage(e, tenantID, ownerID)
	var stacks []controlplane.Stack
	if page != nil {
		stacks = page.Stacks
	} else {
		var err error
		if stacks, err = h.stackStore.ListStacksByTenant(e.Request.Context(), tenantID); err != nil {
			return registryPayload{}, httpx.NewInternalServerError("Failed to fetch stacks", nil)
		}
	}

	payload := registryPayload{
		Catalog:  registryServiceCatalog(),
		Stacks:   []registryStack{},
		Servers:  []registryServer{},
		Services: []registryService{},
	}
	workersByID := map[string]controlplane.Worker{}
	var workers []controlplane.Worker
	if page != nil {
		workers = page.Workers
	} else if h.workerStore != nil {
		// Optional: without its workers the registry still answers.
		workers, _ = h.workerStore.ListWorkersByTenant(e.Request.Context(), tenantID)
	}
	for _, worker := range workers {
		if worker.OwnerSubjectID == ownerID {
			workersByID[worker.ID] = worker
		}
	}
	now := time.Now().UTC()
	var canonicalServers map[string][]controlplane.ServerRuntime
	if page != nil {
		canonicalServers = ownedServersByStack(page.Servers, ownerID)
	} else {
		canonicalServers = h.canonicalServersByStack(e.Request.Context(), tenantID, ownerID)
	}
	projectRuntime := h.registryRuntimeProjectionForRequest(now)
	ownedStacks := make([]controlplane.Stack, 0, len(stacks))
	for _, stack := range stacks {
		if stack.OwnerSubjectID == ownerID {
			ownedStacks = append(ownedStacks, stack)
		}
	}
	var rows registryStackRows
	if page != nil {
		rows = groupRegistryStackRows(page.Nodes, page.Services, page.Runtimes)
	} else if len(ownedStacks) > 0 {
		var rowsErr error
		if rows, rowsErr = h.loadRegistryStackRows(e, tenantID); rowsErr != nil {
			return registryPayload{}, rowsErr
		}
	}
	// Worker order only matters for the node-less fallback below; map order
	// would make two reads of the same state differ.
	workerIDs := slices.Sorted(maps.Keys(workersByID))
	for _, stack := range ownedStacks {
		payload.Stacks = append(payload.Stacks, stackRegistryRecordFromStore(stack))

		nodes := rows.nodes[stack.ID]
		nodesByID := make(map[string]controlplane.Node, len(nodes))
		for _, node := range nodes {
			nodesByID[node.ID] = node
		}
		stackServers, classByServerRef := registryServersForStack(canonicalServers[stack.ID], nodes, workersByID, now)
		payload.Servers = append(payload.Servers, stackServers...)
		if len(nodesByID) == 0 && len(canonicalServers[stack.ID]) == 0 && h.workerStore != nil {
			for _, workerID := range workerIDs {
				worker := workersByID[workerID]
				if worker.OwnerSubjectID != ownerID || strings.TrimSpace(worker.StackID) != stack.ID {
					continue
				}
				server := serverRegistryRecordFromWorkerStore(worker)
				payload.Servers = append(payload.Servers, server)
				stackServers = append(stackServers, server)
				classByServerRef[server.ID] = server.EnvironmentClass
			}
		}

		services := rows.services[stack.ID]
		stackServices := make([]registryService, 0, len(services))
		for _, service := range services {
			node := nodesByID[service.NodeID]
			record := serviceRegistryRecordFromStoreWithHealth(service, stack, node, workersByID[node.WorkerID], now)
			record.EnvironmentClass = registryServiceEnvironmentClass(record.ServerID, classByServerRef)
			stackServices = append(stackServices, record)
		}
		// Every measured row is a service row too, and the page read leaves it
		// out of services.
		if len(stackServices) == 0 && len(rows.runtimes[stack.ID]) == 0 {
			var outputs map[string]any
			if page != nil {
				outputs = stackKitOutputsFromJobs(page.StackJobs[stack.ID])
			} else {
				outputs = stackKitOutputsFromLatestDeployJob(e.Request.Context(), h.jobStore, tenantID, stack.ID)
			}
			stackServices = registryServicesFromStackKitOutputs(outputs, stack, stackServers)
		}
		if h.serviceStore != nil {
			stackServices = h.projectRegistryRuntimeServices(stack, rows.runtimes[stack.ID], canonicalServers[stack.ID], stackServices, projectRuntime)
		}
		payload.Services = append(payload.Services, stackServices...)
	}
	attachRegistryMoves(&payload, ownedStacks, workersByID, canonicalServers, h.transferRelayActive, h.nativeMoveChannelFenced)
	if page != nil {
		applyRegistryMoveStatuses(&payload, page.Moves, ownedStacks)
	} else if err := h.attachRegistryMoveStatuses(e, &payload, tenantID, ownerID, ownedStacks, now); err != nil {
		return registryPayload{}, err
	}

	sort.SliceStable(payload.Servers, func(i, j int) bool {
		if payload.Servers[i].KitDeploymentID != payload.Servers[j].KitDeploymentID {
			return payload.Servers[i].KitDeploymentID < payload.Servers[j].KitDeploymentID
		}
		return strings.ToLower(payload.Servers[i].Name) < strings.ToLower(payload.Servers[j].Name)
	})
	sort.SliceStable(payload.Services, func(i, j int) bool {
		if payload.Services[i].StackName != payload.Services[j].StackName {
			return strings.ToLower(payload.Services[i].StackName) < strings.ToLower(payload.Services[j].StackName)
		}
		return strings.ToLower(payload.Services[i].DisplayName) < strings.ToLower(payload.Services[j].DisplayName)
	})
	return payload, nil
}

// readPage reads the whole page in one transaction. After a failure the caller
// reads part by part, as without a page reader: those reads decide which part
// is optional and which one ends the request. The page stands in for every
// store, so an installation that lacks one keeps the separate reads.
func (h registryRouteHandlers) readPage(e *httpx.Event, tenantID, ownerID string) *controlplane.RegistryPage {
	if h.page == nil || h.workerStore == nil || h.serverStore == nil || h.serviceStore == nil || h.jobStore == nil || h.pagePause.active() {
		return nil
	}
	page, err := h.page.ReadRegistryPage(e.Request.Context(), tenantID, ownerID, time.Now().UTC())
	if err != nil {
		h.pagePause.note(err)
		httpx.RecordDependencyFailure(e, "registry.list.page", err)
		return nil
	}
	return page
}

// registryStackRows holds the per-stack rows of one Registry read. Each kind is
// read once for the whole tenant and grouped by stack, so the read issues the
// same number of queries for one stack as for fifty.
type registryStackRows struct {
	nodes    map[string][]controlplane.Node
	services map[string][]controlplane.Service
	runtimes map[string][]controlplane.ServiceRuntime
}

func (h registryRouteHandlers) loadRegistryStackRows(e *httpx.Event, tenantID string) (registryStackRows, error) {
	ctx := e.Request.Context()
	nodes, err := h.registryStore.ListNodesByTenant(ctx, tenantID)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		httpx.RecordDependencyFailure(e, "registry.list.nodes", err)
		return registryStackRows{}, httpx.NewInternalServerError("Failed to fetch servers", nil)
	}
	services, err := h.registryStore.ListServicesByTenant(ctx, tenantID)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		httpx.RecordDependencyFailure(e, "registry.list.services", err)
		return registryStackRows{}, httpx.NewInternalServerError("Failed to fetch services", nil)
	}
	var runtimes []controlplane.ServiceRuntime
	if h.serviceStore != nil {
		var runtimeErr error
		if runtimes, runtimeErr = h.serviceStore.ListServiceRuntimes(ctx, tenantID, "", ""); runtimeErr != nil {
			httpx.RecordDependencyFailure(e, "registry.list.service_runtimes", runtimeErr)
			return registryStackRows{}, httpx.NewInternalServerError("Failed to fetch service inventory", nil)
		}
	}
	return groupRegistryStackRows(nodes, services, runtimes), nil
}

func groupRegistryStackRows(nodes []controlplane.Node, services []controlplane.Service, runtimes []controlplane.ServiceRuntime) registryStackRows {
	return registryStackRows{
		nodes:    groupByStack(nodes, func(node controlplane.Node) string { return node.StackID }),
		services: groupByStack(services, func(service controlplane.Service) string { return service.StackID }),
		runtimes: groupByStack(runtimes, func(runtime controlplane.ServiceRuntime) string { return runtime.StackID }),
	}
}

// groupByStack keeps the relative order of the input inside each stack, so a
// grouped tenant-wide read yields exactly what the per-stack read would.
func groupByStack[T any](items []T, stackID func(T) string) map[string][]T {
	grouped := make(map[string][]T)
	for _, item := range items {
		id := stackID(item)
		grouped[id] = append(grouped[id], item)
	}
	return grouped
}

func (h registryRouteHandlers) ownedRegistryNode(e *httpx.Event, tenantID, ownerID, stackID, nodeID string) (*controlplane.Stack, *controlplane.Node, bool, error) {
	stackID = strings.TrimSpace(stackID)
	nodeID = strings.TrimSpace(nodeID)
	if stackID == "" {
		return nil, nil, false, httpx.BadRequest(e, "Stack ID is required", nil)
	}
	if nodeID == "" {
		return nil, nil, false, httpx.BadRequest(e, "Server ID is required", nil)
	}
	stack, err := h.stackStore.GetStack(e.Request.Context(), tenantID, stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil, false, httpx.NotFound(e, "Stack not found")
	}
	if err != nil {
		return nil, nil, false, httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Indistinguishable from a missing stack (platform-s95wlq).
		return nil, nil, false, httpx.NotFound(e, "Stack not found")
	}
	node, err := h.registryStore.GetNode(e.Request.Context(), tenantID, nodeID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil, false, httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return nil, nil, false, httpx.NewInternalServerError("Failed to fetch server", nil)
	}
	if node.StackID != stack.ID {
		return nil, nil, false, httpx.NotFound(e, "Server not found for stack")
	}
	return stack, node, true, nil
}

func readRegistryServiceRequest(e *httpx.Event) (registryServiceRequest, error) {
	var req registryServiceRequest
	if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
		return req, err
	}
	req.StackID = strings.TrimSpace(req.StackID)
	req.ServerID = strings.TrimSpace(req.ServerID)
	req.ServiceID = normalizeServiceKey(req.ServiceID)
	req.Name = normalizeServiceKey(req.Name)
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.Type = normalizeServiceKey(req.Type)
	req.URL = strings.TrimSpace(req.URL)
	return req, nil
}

func stackRegistryRecordFromStore(stack controlplane.Stack) registryStack {
	foundation := normalizeRegistryStackKitFoundation(firstNonEmptyString(
		stringFromAnyMap(stack.RuntimeSummary, "stackkit_catalog_ref"),
		stringFromAnyMap(stack.Config, "stackkit_catalog_ref"),
		stringFromAnyMap(stack.Config, "stackkit"),
		registryBaseKit,
	))
	return registryStack{
		ID:                     stack.ID,
		Name:                   firstNonEmptyString(stack.Name, stack.ID),
		Status:                 firstNonEmptyString(stack.Status, registryUnknownStatus),
		StackKitFoundation:     foundation,
		ServerMode:             firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "server_mode"), stringFromAnyMap(stack.Config, "server_mode")),
		RuntimeLane:            firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "runtime_lane"), stringFromAnyMap(stack.Config, "runtime_lane")),
		RuntimeOfferingID:      firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "runtime_offering_id"), stringFromAnyMap(stack.Config, "runtime_offering_id")),
		LeaseProvider:          firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "lease_provider"), stringFromAnyMap(stack.Config, "lease_provider")),
		ProviderRegion:         firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "provider_region"), stringFromAnyMap(stack.Config, "provider_region")),
		IONOSDatacenter:        firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "ionos_datacenter"), stringFromAnyMap(stack.Config, "ionos_datacenter")),
		ServerProvisioningMode: firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, "server_provisioning_mode"), stringFromAnyMap(stack.Config, "server_provisioning_mode")),
	}
}

func normalizeRegistryStackKitFoundation(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "basement", "basementkit":
		return registryBaseKit
	case "cloud", "cloudkit", "kombify-cloud-kit":
		return registryCloudKit
	default:
		return strings.TrimSpace(value)
	}
}

// canonicalServersByStack loads the canonical serverregistry read model for
// the tenant and groups it by stack. A missing or failing canonical store is
// not an error here: the legacy projection then falls back to its historical
// `nodes` + `workers` composition until the Wave 2 cutover removes it.
func (h registryRouteHandlers) canonicalServersByStack(ctx context.Context, tenantID, ownerID string) map[string][]controlplane.ServerRuntime {
	if h.serverStore == nil {
		return nil
	}
	runtimes, err := h.serverStore.ListServerRuntimesByTenant(ctx, tenantID, "")
	if err != nil {
		return nil
	}
	return ownedServersByStack(runtimes, ownerID)
}

func ownedServersByStack(runtimes []controlplane.ServerRuntime, ownerID string) map[string][]controlplane.ServerRuntime {
	byStack := make(map[string][]controlplane.ServerRuntime, len(runtimes))
	for _, runtime := range runtimes {
		// Same owner filter as /api/v1/servers. Keeping it identical is what
		// makes the two routes return the same server set; a row this owner
		// cannot see canonically must not appear in the legacy list either.
		if runtime.OwnerSubjectID != ownerID {
			continue
		}
		stackID := strings.TrimSpace(runtime.StackID)
		byStack[stackID] = append(byStack[stackID], runtime)
	}
	for stackID := range byStack {
		servers := byStack[stackID]
		sort.SliceStable(servers, func(i, j int) bool { return servers[i].ID < servers[j].ID })
	}
	return byStack
}

// registryServersForStack composes the legacy server list for one stack. The
// canonical aggregate is authoritative for identity, lifecycle, connection,
// health, heartbeat, lease, and stack association; the legacy `nodes` row only
// contributes the shape fields that have no canonical equivalent yet
// (hostname, role, role_label). Nodes without a canonical counterpart keep the
// historical worker-heartbeat composition so an un-migrated deployment does
// not lose its server list; that fallback disappears with the legacy tables in
// kombify-Techstack-nzy1.7.
//
// The returned map resolves every server reference a stored service can carry
// (legacy node id or canonical server id) to that server's hosting class, so a
// service on a node linked by worker or lease identity reports the class of
// the canonical server the node matched.
func registryServersForStack(
	runtimes []controlplane.ServerRuntime,
	nodes []controlplane.Node,
	workersByID map[string]controlplane.Worker,
	now time.Time,
) ([]registryServer, map[string]string) {
	servers := make([]registryServer, 0, len(runtimes)+len(nodes))
	classByServerRef := make(map[string]string, len(runtimes)+len(nodes))
	consumed := make(map[string]bool, len(runtimes))
	for _, node := range nodes {
		runtime, ok := matchCanonicalServerForNode(runtimes, consumed, node)
		var server registryServer
		if ok {
			consumed[runtime.ID] = true
			server = registryServerFromCanonical(runtime, node)
		} else {
			server = serverRegistryRecordFromStoreWithHealth(node, workersByID[node.WorkerID], now)
		}
		servers = append(servers, server)
		classByServerRef[node.ID] = server.EnvironmentClass
		classByServerRef[server.ID] = server.EnvironmentClass
	}
	for _, runtime := range runtimes {
		if consumed[runtime.ID] {
			continue
		}
		server := registryServerFromCanonical(runtime, controlplane.Node{})
		servers = append(servers, server)
		classByServerRef[server.ID] = server.EnvironmentClass
	}
	return servers, classByServerRef
}

// registryServerEnvironmentClass serves the same class as /api/v1/servers and
// never an empty value: a target without a class is unknown, not local.
func registryServerEnvironmentClass(runtime controlplane.ServerRuntime) string {
	if class := servedRuntimeTarget(runtime).EnvironmentClass; class != "" {
		return string(class)
	}
	return string(serverregistry.EnvironmentUnknown)
}

// registryServiceEnvironmentClass resolves a service's server reference to its
// server's class. A reference no listed server claims has no placement
// evidence (unknown); a service without any server has no class at all.
func registryServiceEnvironmentClass(serverID string, classByServerRef map[string]string) string {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return ""
	}
	if class, ok := classByServerRef[serverID]; ok && class != "" {
		return class
	}
	return string(serverregistry.EnvironmentUnknown)
}

// matchCanonicalServerForNode binds a legacy node row to its canonical
// aggregate. The Guard inventory path already writes the node under the
// canonical server identity, so identity equality is the primary match; worker
// and lease identity cover rows written before that convention.
func matchCanonicalServerForNode(runtimes []controlplane.ServerRuntime, consumed map[string]bool, node controlplane.Node) (controlplane.ServerRuntime, bool) {
	nodeID := strings.TrimSpace(node.ID)
	nodeWorkerID := strings.TrimSpace(node.WorkerID)
	nodeLeaseID := strings.TrimSpace(stringFromAnyMap(node.Metadata, runtimeLeaseIDKey))
	for _, match := range []func(controlplane.ServerRuntime) bool{
		func(runtime controlplane.ServerRuntime) bool { return nodeID != "" && runtime.ID == nodeID },
		func(runtime controlplane.ServerRuntime) bool {
			return nodeWorkerID != "" && strings.TrimSpace(runtime.WorkerID) == nodeWorkerID
		},
		func(runtime controlplane.ServerRuntime) bool {
			return nodeLeaseID != "" && strings.TrimSpace(runtime.LeaseID) == nodeLeaseID
		},
	} {
		for _, runtime := range runtimes {
			if consumed[runtime.ID] || !match(runtime) {
				continue
			}
			return runtime, true
		}
	}
	return controlplane.ServerRuntime{}, false
}

// registryServerFromCanonical maps the canonical aggregate onto the Registry
// Services BFF Node projection. Documented mapping (canonical -> projection):
//
//	id            <- Aggregate.ID                (same value as /api/v1/servers `id`)
//	kit_deployment_id <- Aggregate.StackID
//	name          <- Aggregate.Name
//	worker_id     <- Aggregate.WorkerID
//	lease_id      <- Aggregate.LeaseID
//	last_seen     <- Aggregate.LastHeartbeatAt   (RFC3339Nano, same instant as
//	                                              connection.last_heartbeat_at)
//	status        <- serverregistry.LegacyServerState(connection, health)
//	health_state  <- same value as status; the BFF shape carries the single
//	                 collapsed state twice and clients read both
//	rollout_ready <- serverregistry.LegacyRolloutReady(lifecycle, connection, health)
//
// Fields with no canonical equivalent are taken from the legacy node row and
// are never invented: `hostname`, `role`, and `role_label` stay node-derived,
// and `role` keeps its historical "foundation" default when the node carries
// none. Nothing here recomputes freshness — persisted canonical state is the
// only source, per kombify-Techstack-nzy1.4 / #577.
func registryServerFromCanonical(runtime controlplane.ServerRuntime, node controlplane.Node) registryServer {
	role := strings.TrimSpace(node.Role)
	if role == "" {
		role = registryFoundationRole
	}
	name := firstNonEmptyString(runtime.Name, node.Name, runtime.WorkerID, runtime.ID)
	health, _ := runtime.ShownHealth()
	state := serverregistry.LegacyServerState(runtime.ConnectionState, string(health))
	return registryServer{
		ID:              runtime.ID,
		KitDeploymentID: firstNonEmptyString(runtime.StackID, node.StackID),
		Name:            name,
		Hostname:        firstNonEmptyString(node.Name, name),
		Role:            role,
		RoleLabel:       registryRoleLabel(role),
		WorkerID:        firstNonEmptyString(runtime.WorkerID, node.WorkerID),
		LeaseID:         firstNonEmptyString(runtime.LeaseID, stringFromAnyMap(node.Metadata, runtimeLeaseIDKey)),
		Status:          string(state),
		HealthState:     string(state),
		LastSeen:        formatOptionalTime(runtime.LastHeartbeatAt),
		RolloutReady:    serverregistry.LegacyRolloutReady(runtime.LifecycleState, runtime.ConnectionState, runtime.HealthState),

		EnvironmentClass: registryServerEnvironmentClass(runtime),
	}
}

// serverRegistryRecordFromStoreWithHealth shapes a legacy `nodes` row that has
// no canonical server aggregate behind it.
//
// Wave 2 (kombify-Techstack-nzy1.7) collapsed the read here: it no longer
// recomputes freshness from the satellite `workers.last_seen_at` at request
// time. `nodes` and `workers` are read-only satellites now — they contribute
// identity and shape (hostname, role), never a runtime verdict. A row without
// an aggregate projects as `provisioned` and is never rollout-ready, so the
// Registry Services can still show that the server exists without claiming a
// health state nothing persisted. The row itself is untouched.
func serverRegistryRecordFromStoreWithHealth(node controlplane.Node, worker controlplane.Worker, _ time.Time) registryServer {
	role := strings.TrimSpace(node.Role)
	if role == "" {
		role = registryFoundationRole
	}
	name := firstNonEmptyString(node.Name, node.WorkerID, node.ID)
	state := serverregistry.LegacySatelliteState()
	return registryServer{
		ID:              node.ID,
		KitDeploymentID: node.StackID,
		Name:            name,
		Hostname:        name,
		Role:            role,
		RoleLabel:       registryRoleLabel(role),
		WorkerID:        node.WorkerID,
		LeaseID:         firstNonEmptyString(stringFromAnyMap(node.Metadata, "lease_id"), stringFromAnyMap(worker.Capabilities, "lease_id")),
		Status:          string(state),
		HealthState:     string(state),
		LastSeen:        formatOptionalTime(worker.LastSeenAt),
		RolloutReady:    state == runtimehealth.ServerHealthy,

		EnvironmentClass: string(serverregistry.EnvironmentUnknown),
	}
}

// serverRegistryRecordFromWorkerStore shapes a `workers` row that has neither a
// canonical aggregate nor a `nodes` row. Same Wave 2 collapse as above: the
// worker heartbeat is satellite evidence, not a persisted runtime verdict, so
// it is reported as `last_seen` and nothing more.
func serverRegistryRecordFromWorkerStore(worker controlplane.Worker) registryServer {
	role := strings.TrimSpace(worker.Type)
	if role == "" {
		role = registryFoundationRole
	}
	name := firstNonEmptyString(worker.Hostname, worker.ID)
	state := serverregistry.LegacySatelliteState()
	return registryServer{
		ID:              worker.ID,
		KitDeploymentID: worker.StackID,
		Name:            name,
		Hostname:        name,
		Role:            role,
		RoleLabel:       registryRoleLabel(role),
		WorkerID:        worker.ID,
		LeaseID:         stringFromAnyMap(worker.Capabilities, "lease_id"),
		Status:          string(state),
		HealthState:     string(state),
		LastSeen:        formatOptionalTime(worker.LastSeenAt),
		RolloutReady:    worker.Approved && state == runtimehealth.ServerHealthy,

		EnvironmentClass: string(serverregistry.EnvironmentUnknown),
	}
}

func serviceRegistryRecordFromStore(service controlplane.Service, stack controlplane.Stack, node controlplane.Node) registryService {
	return serviceRegistryRecordFromStoreWithHealth(service, stack, node, controlplane.Worker{}, time.Now().UTC())
}

func serviceRegistryRecordFromStoreWithHealth(service controlplane.Service, stack controlplane.Stack, node controlplane.Node, worker controlplane.Worker, now time.Time) registryService {
	name := normalizeServiceKey(firstNonEmptyString(service.ServiceKey, service.Name, service.ID))
	status := firstNonEmptyString(service.Status, registryUnknownStatus)
	healthState, observedAt, accessFresh := registryStoreServiceHealthState(service, node, worker, now)
	migrationState := registryServiceActiveMigrationState(service)
	if migrationState != "" {
		status = migrationState
	} else {
		switch service.Source {
		case stackKitsInventorySource:
			status = string(healthState)
		case stackKitOutputKey:
			status = registryUnknownStatus
		}
	}
	managementState := registryStoreManagementState(service)
	displayName := firstNonEmptyString(stringFromAnyMap(service.Metadata, "display_name"), canonicalServiceDisplayName(name), name)
	nodeName := firstNonEmptyString(node.Name, node.WorkerID, node.ID, service.NodeID)
	serviceURL := service.URL
	if migrationState != "" || (service.Source == stackKitsInventorySource && !accessFresh) {
		serviceURL = ""
	}
	return registryService{
		ID:              service.ID,
		Name:            name,
		DisplayName:     displayName,
		ApplicationKey:  name,
		ApplicationName: displayName,
		Type:            firstNonEmptyString(stringFromAnyMap(service.Metadata, "type"), canonicalServiceType(name)),
		Status:          status,
		HealthState:     string(healthState),
		ObservedAt:      observedAt,
		ManagementState: managementState,
		MigrationStatus: strings.TrimSpace(service.MigrationStatus),
		PlacementScope:  registryPlacementScopeStack,
		KitDeploymentID: stack.ID,
		StackName:       firstNonEmptyString(stack.Name, stack.ID),
		ServerID:        firstNonEmptyString(node.ID, service.NodeID),
		ServerName:      nodeName,
		Port:            intFromAnyMap(service.Metadata, "port"),
		URL:             serviceURL,
	}
}

func registryStoreServiceHealthState(service controlplane.Service, node controlplane.Node, worker controlplane.Worker, now time.Time) (runtimehealth.ServiceState, string, bool) {
	if service.Source != stackKitsInventorySource {
		return runtimehealth.ServiceUnknown, "", false
	}
	observedAtRaw := stringFromAnyMap(service.Metadata, "observed_at")
	observedAt, observedErr := time.Parse(time.RFC3339Nano, observedAtRaw)
	observationAge := now.Sub(observedAt.UTC())
	observationFresh := observedErr == nil && observationAge >= -30*time.Second && observationAge <= runtimehealth.FreshHeartbeatWindow
	if !observationFresh {
		return runtimehealth.ServiceUnknown, observedAtRaw, false
	}
	serverState := runtimehealth.DeriveServerState(runtimehealth.ServerInput{
		Now:           now,
		HeartbeatAt:   worker.LastSeenAt,
		ObservedState: firstNonEmptyString(stringFromAnyMap(node.Metadata, "health_state"), node.Status),
	})
	if serverState != runtimehealth.ServerHealthy && serverState != runtimehealth.ServerDegraded {
		return runtimehealth.ServiceUnknown, observedAtRaw, false
	}
	health, _ := service.Metadata["health"].(map[string]any)
	endpointHealths := []string{}
	for _, endpoint := range sliceOfMapsFromAny(service.Metadata["endpoints"]) {
		endpointHealths = append(endpointHealths, stringFromAnyMap(endpoint, "health"))
	}
	return runtimehealth.DeriveServiceState(serverState, firstNonEmptyString(stringFromAnyMap(service.Metadata, "reported_status"), service.Status), health, endpointHealths), observedAtRaw, true
}

func registryServicesFromStackKitOutputs(outputs map[string]any, stack controlplane.Stack, servers []registryServer) []registryService {
	items := stackKitServiceOutputItems(outputs)
	if len(items) == 0 {
		return []registryService{}
	}
	services := make([]registryService, 0, len(items))
	for _, item := range items {
		name := normalizeServiceKey(firstNonEmptyString(stringFromAnyMap(item, "name"), stringFromAnyMap(item, "service_key"), stringFromAnyMap(item, "key")))
		if name == "" {
			continue
		}
		server := registryServerForStackKitOutput(item, servers)
		displayName := firstNonEmptyString(stringFromAnyMap(item, "display_name"), canonicalServiceDisplayName(name), name)
		// Generic StackKits job output is never health. The only exception is
		// the explicit, fresh, versioned runtime observation normalized by
		// stackKitServiceOutputItems.
		now := time.Now().UTC()
		status := stackKitObservedServiceStatus(item, now)
		// StackKit job output is by construction a rollout of ours, so its
		// ownership comes from the same source rule the aggregate applies.
		services = append(services, registryService{
			ID:               firstNonEmptyString(stringFromAnyMap(item, "id"), stack.ID+":"+name),
			Name:             name,
			DisplayName:      displayName,
			ApplicationKey:   name,
			ApplicationName:  displayName,
			Type:             firstNonEmptyString(stringFromAnyMap(item, "type"), canonicalServiceType(name)),
			Status:           status,
			HealthState:      status,
			ObservedAt:       stringFromAnyMap(item, "observed_at"),
			ManagementState:  stackKitOutputManagementState,
			MigrationStatus:  strings.TrimSpace(stringFromAnyMap(item, "migration_status")),
			PlacementScope:   registryPlacementScopeStack,
			KitDeploymentID:  stack.ID,
			StackName:        firstNonEmptyString(stack.Name, stack.ID),
			ServerID:         server.ID,
			ServerName:       firstNonEmptyString(server.Name, server.Hostname),
			Port:             intFromAnyMap(item, "port"),
			URL:              stackKitObservedServiceURL(item, now),
			EnvironmentClass: server.EnvironmentClass,
		})
	}
	// A name alone cannot identify two placements. Keep old stack:name IDs
	// where unambiguous and use the existing server-bound identity otherwise.
	counts := make(map[string]int, len(services))
	for _, service := range services {
		counts[service.ID]++
	}
	for i := range services {
		if counts[services[i].ID] > 1 && services[i].ServerID != "" {
			services[i].ID = runtimeidentity.ServiceID(stack.ID, services[i].ServerID, services[i].Name, "default")
		}
	}
	return services
}

func registryServerForStackKitOutput(item map[string]any, servers []registryServer) registryServer {
	target := firstNonEmptyString(stringFromAnyMap(item, "target_server"), stringFromAnyMap(item, "target_server_id"), stringFromAnyMap(item, "server"), stringFromAnyMap(item, "node"), stringFromAnyMap(item, "node_id"))
	for _, server := range servers {
		if strings.EqualFold(target, server.ID) || strings.EqualFold(target, server.Name) || strings.EqualFold(target, server.Hostname) || strings.EqualFold(target, server.WorkerID) {
			return server
		}
	}
	if len(servers) == 1 && target == "" {
		return servers[0]
	}
	return registryServer{}
}

func stringFromAnyMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	switch value := values[key].(type) {
	case string:
		return strings.TrimSpace(value)
	case []byte:
		return strings.TrimSpace(string(value))
	default:
		return ""
	}
}

func intFromAnyMap(values map[string]any, key string) int {
	if values == nil {
		return 0
	}
	switch value := values[key].(type) {
	case int:
		return value
	case int8:
		return int(value)
	case int16:
		return int(value)
	case int32:
		return int(value)
	case int64:
		return int(value)
	case uint:
		return int(value)
	case uint8:
		return int(value)
	case uint16:
		return int(value)
	case uint32:
		return int(value)
	case uint64:
		if value > uint64(math.MaxInt) {
			return math.MaxInt
		}
		return int(value) // #nosec G115 -- value is clamped to the platform int range above.
	case float32:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func registryRoleLabel(role string) string {
	switch role {
	case registryFoundationRole, "main", "standalone", "control-plane":
		return "Foundation Node"
	case "storage":
		return "Storage Node"
	default:
		return "Worker Node"
	}
}

func registryServiceCatalog() []registryCatalogService {
	catalog := []registryCatalogService{
		{ID: registryServicePocketID, DisplayName: "Pocket ID", Type: registryServiceTypeAuth, Description: "Identity head for StackKit login and owner activation.", Required: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceTraefik, DisplayName: "Traefik", Type: "reverse-proxy", Description: "Ingress and routing layer for StackKit services.", Required: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceMonitor, DisplayName: "Monitoring", Type: registryServiceMonitor, Description: "OTLP collector and service health baseline.", Recommended: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceVault, DisplayName: "Vaultwarden", Type: registryServiceTypeAuth, Description: "Password vault managed by the StackKit gateway.", Recommended: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceImmich, DisplayName: "Immich", Type: "media", Description: "Photo and video service with supporting database/cache services.", Recommended: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceFiles, DisplayName: "Files", Type: "storage", Description: "File storage service slot for the StackKit storage module.", Foundations: []string{registryBaseKit}},
	}
	for i := range catalog {
		catalog[i].IconURL = appcatalog.IconURL(catalog[i].ID)
	}
	return catalog
}

func (h registryRouteHandlers) deleteService(e *httpx.Event) error {
	ownerID, err := requireAuth(e)
	if err != nil {
		return err
	}
	serviceID := e.Request.PathValue("id")
	if serviceID == "" {
		return httpx.BadRequest(e, "Service ID is required", nil)
	}
	tenantID, err := h.requireRegistryMutationTenant(e, ownerID, "homelab.registry.services.delete")
	if err != nil {
		return err
	}
	handled, err := h.deleteServiceFromStore(e, tenantID, ownerID, serviceID)
	if !handled && err == nil {
		return httpx.NotFound(e, "Service not found")
	}
	return err
}

func (h registryRouteHandlers) requireRegistryMutationTenant(e *httpx.Event, ownerID, capability string) (string, error) {
	tenantID, err := requireRegistryRouteTenant(e, ownerID, capability)
	if err != nil {
		return "", err
	}
	if h.registryStore == nil || h.stackStore == nil {
		return "", httpx.NewInternalServerError("Canonical registry stores are unavailable", nil)
	}
	return tenantID, nil
}

func (h registryRouteHandlers) deleteServiceFromStore(e *httpx.Event, tenantID, ownerID, serviceID string) (bool, error) {
	if blocked, response := h.blockUnfencedCanonicalServiceMutation(e, "delete"); blocked {
		return true, response
	}
	ctx := e.Request.Context()
	service, err := h.registryStore.GetService(ctx, tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch service", nil)
	}
	stack, err := h.stackStore.GetStack(ctx, tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return true, httpx.NotFound(e, "Stack not found")
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Another owner's service answers exactly like a missing one, and
		// before its server is read, so a tenant member cannot confirm a
		// guessed id (platform-s95wlq).
		return false, nil
	}
	_, err = h.registryStore.GetNode(ctx, tenantID, service.NodeID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return true, httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch server", nil)
	}
	if service.Status != registryStatusArchived {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Only archived application copies can be deleted from the Registry", map[string]any{
			"service_id": serviceID,
			"status":     service.Status,
		})
	}
	if err := h.registryStore.DeleteService(ctx, tenantID, serviceID); err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to delete service", nil)
	}
	return true, httpx.Success(e, http.StatusOK, map[string]any{
		"message": "Service successfully deleted",
		"id":      serviceID,
	})
}

// blockUnfencedCanonicalServiceMutation keeps the current canonical
// PostgreSQL/Memory inventory lane read-only for service-control transitions.
// Those transitions must join the same server-row fence as Guard before they
// can safely change migration/archival state; the former multi-transaction
// Registry sequence could race an authoritative inventory prune.
func (h registryRouteHandlers) blockUnfencedCanonicalServiceMutation(e *httpx.Event, action string) (bool, error) {
	if h.registryStore == nil {
		return false, nil
	}
	if _, canonical := h.registryStore.(controlplane.GuardInventoryProjectionStore); !canonical {
		return false, nil
	}
	return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal,
		"Service control is temporarily unavailable until the atomic server fence is active",
		map[string]any{"action": action, "reason": "service_control_server_fence_unavailable"})
}

// registryStoreManagementState is the ONE read of the persisted management
// dimension for store-backed rows. It never recomputes ownership from `source`
// or `status`: the aggregate write boundary resolved that once and persisted it
// (migration 074). An empty value can only come from a row written before that
// migration, and it fails closed to `observed` rather than claiming a contract
// that was never declared.
func registryStoreManagementState(service controlplane.Service) string {
	if strings.TrimSpace(service.ManagementState) == "" {
		return registryObservedState
	}
	return string(serviceregistry.CanonicalManagementState(service.ManagementState))
}

func registryServiceActiveMigrationState(service controlplane.Service) string {
	for _, state := range []string{service.MigrationStatus, service.Status} {
		switch strings.ToLower(strings.TrimSpace(state)) {
		case registryStatusMigrating, registryStatusDeploying, registryStatusPendingVerification:
			return strings.ToLower(strings.TrimSpace(state))
		}
	}
	return ""
}
