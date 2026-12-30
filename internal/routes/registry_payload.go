package routes

import (
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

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
