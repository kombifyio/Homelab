package routes

import (
	"context"
	"database/sql"
	"errors"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/stackkits/contracts/runtimeinventory"
	"net/http"
	"slices"
	"strings"
	"time"
)

func (a *inventoryApplication) listServers(ctx context.Context, scope inventoryScope, options inventoryPageOptions) (inventoryServerList, error) {
	return a.listServersAs(ctx, scope, options, InventoryActionRead)
}

func (a *inventoryApplication) listServersAs(ctx context.Context, scope inventoryScope, options inventoryPageOptions, action InventoryAction) (inventoryServerList, error) {
	readScope, err := a.authorize(ctx, scope, action, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return inventoryServerList{}, err
	}
	cursorScope := inventoryCursorScopeKey(readScope, "")
	request, err := inventoryPageRequest("servers", cursorScope, options)
	if err != nil {
		return inventoryServerList{}, err
	}
	page, err := a.read.ListInventoryServers(ctx, readScope, request)
	if err != nil {
		return inventoryServerList{}, inventoryStoreError(err)
	}
	now := a.now().UTC()
	servers := make([]inventoryServer, 0, len(page.Servers))
	reads := newInventoryRowReads(a.read)
	for _, row := range page.Servers {
		rowScope, scopeErr := readScope.RestrictToServer(row.ID)
		if scopeErr != nil {
			return inventoryServerList{}, inventoryStoreError(scopeErr)
		}
		var stack *controlplane.Stack
		if strings.TrimSpace(row.StackID) != "" {
			stack, err = reads.stack(ctx, rowScope, row.StackID)
			if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
				return inventoryServerList{}, inventoryStoreError(err)
			}
		}
		servers = append(servers, a.projectServer(row, stack, now))
	}
	// Named as in /api/v1/servers, from all pages: a name must not depend on
	// the page it is read from.
	all := page.Servers
	if page.Next != nil || !request.After.IsZero() {
		if all, err = allInventoryServerRows(ctx, a.read, readScope); err != nil {
			return inventoryServerList{}, inventoryStoreError(err)
		}
	}
	names := serverNames(all, isCurrentServer)
	for i, row := range page.Servers {
		if name := names[row.ID]; name != "" {
			servers[i].Name = safeLabel(name, 256)
		}
	}
	freshness, revision := aggregateServerFreshness(servers)
	return inventoryServerList{
		ObservedAt: now, Freshness: freshness, InventoryRevision: revision,
		CollectionCursor: encodeInventoryCursor("servers", cursorScope, page.Watermark, nil, ""),
		NextCursor:       encodeInventoryNextCursor("servers", cursorScope, page.Watermark, page.Next, ""), PageSize: len(servers), Servers: servers,
	}, nil
}

func (a *inventoryApplication) serverSummary(ctx context.Context, scope inventoryScope, action InventoryAction) (inventoryServerSummary, error) {
	readScope, err := a.authorize(ctx, scope, action, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return inventoryServerSummary{}, err
	}
	counter, ok := a.read.(controlplane.InventoryServerCounter)
	if !ok {
		return inventoryServerSummary{}, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_summary_unavailable", message: "Inventory summary unavailable"}
	}
	count, err := counter.CountInventoryServers(ctx, readScope)
	if err != nil {
		return inventoryServerSummary{}, inventoryStoreError(err)
	}
	return inventoryServerSummary{Count: count, HasServers: count > 0, ObservedAt: a.now().UTC()}, nil
}

func (a *inventoryApplication) serverHealth(ctx context.Context, scope inventoryScope, serverID string) (inventoryServerHealth, error) {
	serverID = strings.TrimSpace(serverID)
	readScope, err := a.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServer, serverID)
	if err != nil {
		return inventoryServerHealth{}, err
	}
	server, err := a.authorizedServer(ctx, readScope, serverID)
	if err != nil {
		return inventoryServerHealth{}, err
	}
	projected := a.projectServer(*server, nil, a.now().UTC())
	return inventoryServerHealth{ServerID: projected.ID, ObservedAt: projected.ObservedAt, Freshness: projected.Freshness, InventoryRevision: projected.InventoryRevision, Connection: projected.Connection, Health: projected.Health, Metrics: projected.Metrics}, nil
}

func (a *inventoryApplication) serverPorts(ctx context.Context, scope inventoryScope, serverID string) (portinventory.Inventory, error) {
	if a.ports == nil {
		return portinventory.Inventory{}, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "port_inventory_unavailable", message: "Port inventory is unavailable"}
	}
	readScope, err := a.authorize(ctx, scope, InventoryActionRead, "server", serverID)
	if err != nil {
		return portinventory.Inventory{}, err
	}
	server, err := a.authorizedServer(ctx, readScope, serverID)
	if err != nil {
		return portinventory.Inventory{}, err
	}
	result, err := a.ports.ReadCurrent(ctx, portinventory.InventoryRequest{
		TenantID: scope.tenantID, ServerID: serverID, OwnerSubjectID: server.OwnerSubjectID,
	}, a.now())
	if errors.Is(err, sql.ErrNoRows) {
		return portinventory.Inventory{}, inventoryNotFound("server_not_found", "Server not found")
	}
	if err != nil {
		return portinventory.Inventory{}, inventoryStoreError(err)
	}
	return result, nil
}

func (a *inventoryApplication) listServices(ctx context.Context, scope inventoryScope, serverID string, options inventoryPageOptions) (inventoryServiceList, error) {
	if options.Name != "" {
		return a.servicesNamed(ctx, scope, serverID, options.Name)
	}
	list, _, err := a.listServicesWithheld(ctx, scope, serverID, options)
	return list, err
}

// servicesNamed are the services whose name or key contains name, whatever the
// case, from every page: a home with many apps spans several, and the one that
// was asked for can be on any of them. Freshness and revision stay those of the
// whole read, so "no such service" is not said more surely than it is known.
func (a *inventoryApplication) servicesNamed(ctx context.Context, scope inventoryScope, serverID, name string) (inventoryServiceList, error) {
	list, _, _, err := a.allServiceSources(ctx, scope, serverID)
	if err != nil {
		return inventoryServiceList{}, err
	}
	name = strings.ToLower(name)
	list.Services = slices.DeleteFunc(list.Services, func(service inventoryService) bool {
		return !strings.Contains(strings.ToLower(service.Name), name) && !strings.Contains(strings.ToLower(service.Key), name)
	})
	list.PageSize = len(list.Services)
	return list, nil
}

// listServicesWithheld is listServices plus the servers whose services the
// collection withheld because their projection is incomplete (sorted, empty
// when none): their apps are unknown, not absent.
func (a *inventoryApplication) listServicesWithheld(ctx context.Context, scope inventoryScope, serverID string, options inventoryPageOptions) (inventoryServiceList, []string, error) {
	list, _, withheld, err := a.listServiceSourcesWithheld(ctx, scope, serverID, options)
	return list, withheld, err
}

// inventoryServiceRow is the persisted row and server one projected
// inventory service was read from, for a read model that adds facts of its
// own beside the sanitized projection (the runtime summary's service card).
type inventoryServiceRow struct {
	row    controlplane.ServiceRuntime
	server *controlplane.ServerRuntime
}

// listServiceSourcesWithheld is listServicesWithheld that also returns, in
// the same order as the listed services, the row and server each was read
// from.
func (a *inventoryApplication) listServiceSourcesWithheld(ctx context.Context, scope inventoryScope, serverID string, options inventoryPageOptions) (inventoryServiceList, []inventoryServiceRow, []string, error) {
	serverID = strings.TrimSpace(serverID)
	resourceType, resourceID := controlplane.InventoryReadTargetServiceCollection, ""
	if serverID != "" {
		resourceType, resourceID = controlplane.InventoryReadTargetServer, serverID
	}
	readScope, err := a.authorize(ctx, scope, InventoryActionRead, resourceType, resourceID)
	if err != nil {
		return inventoryServiceList{}, nil, nil, err
	}
	if serverID != "" {
		if _, serverErr := a.authorizedServer(ctx, readScope, serverID); serverErr != nil {
			return inventoryServiceList{}, nil, nil, serverErr
		}
	}
	cursorScope := inventoryCursorScopeKey(readScope, serverID)
	request, err := inventoryPageRequest("services", cursorScope, options)
	if err != nil {
		return inventoryServiceList{}, nil, nil, err
	}
	page, err := a.read.ListInventoryServices(ctx, readScope, serverID, request)
	if err != nil {
		return inventoryServiceList{}, nil, nil, inventoryStoreError(err)
	}
	// A continuation is only consistent while the withheld servers are the
	// ones its traversal started with: a server that recovered or became
	// pending in between would come back skipped or split. The client then
	// starts again without a cursor.
	withheld := inventoryWithheldFingerprint(page.ProjectionPendingServerIDs)
	if strings.TrimSpace(options.Cursor) != "" {
		if started, decodeErr := decodeInventoryCursor("services", cursorScope, options.Cursor); decodeErr != nil || started.Withheld != withheld {
			return inventoryServiceList{}, nil, nil, inventoryValidationError("inventory_changed_restart", "Inventory changed while paging; start again without a cursor")
		}
	}
	rows, err := a.listedServiceRows(ctx, readScope, serverID, request, page)
	if err != nil {
		return inventoryServiceList{}, nil, nil, inventoryStoreError(err)
	}
	now := a.now().UTC()
	services := make([]inventoryService, 0, len(rows))
	sources := make([]inventoryServiceRow, 0, len(rows))
	reads := newInventoryRowReads(a.read)
	projectCtx := a.withScopedStackRows(ctx, readScope)
	for _, row := range rows {
		rowScope, scopeErr := readScope.RestrictToServer(row.ServerID)
		if scopeErr != nil {
			return inventoryServiceList{}, nil, nil, inventoryStoreError(scopeErr)
		}
		server, serverErr := reads.server(ctx, rowScope, row.ServerID)
		if errors.Is(serverErr, controlplane.ErrNotFound) {
			continue
		}
		if serverErr != nil {
			return inventoryServiceList{}, nil, nil, inventoryStoreError(serverErr)
		}
		services = append(services, a.projectService(projectCtx, row, server, now))
		sources = append(sources, inventoryServiceRow{row: row, server: server})
	}
	if a.repairs != nil && scope.householdOwnerID == "" && len(sources) > 0 {
		// A repair belongs to the row it was measured on, before an address was
		// joined into it.
		observations := make([]actions.ServiceObservation, 0, len(page.Services))
		for _, row := range page.Services {
			rowScope, scopeErr := readScope.RestrictToServer(row.ServerID)
			if scopeErr != nil {
				return inventoryServiceList{}, nil, nil, inventoryStoreError(scopeErr)
			}
			if server, serverErr := reads.server(ctx, rowScope, row.ServerID); serverErr == nil {
				observations = append(observations, actions.ServiceObservation{Server: server, Service: row})
			}
		}
		repairs, err := a.repairs.ListServiceRepairs(ctx, scope.tenantID, scope.ownerID, observations, now)
		if err != nil {
			return inventoryServiceList{}, nil, nil, inventoryStoreError(err)
		}
		for i, src := range sources {
			fact, ok := repairs[src.row.ID]
			if !ok {
				fact, ok = repairs[stringFromAnyMap(src.row.Metadata, serviceAddressID)]
			}
			if ok {
				services[i].RepairResult = &fact
			}
		}
	}
	freshness, revision := aggregateServiceFreshness(services)
	freshness = withheldServiceFreshness(freshness, page.ProjectionPendingServerIDs)
	return inventoryServiceList{ServiceList: runtimeinventory.ServiceList{
		ObservedAt: now, Freshness: freshness, InventoryRevision: revision,
		CollectionCursor: encodeInventoryCursor("services", cursorScope, page.Watermark, nil, withheld),
		NextCursor:       encodeInventoryNextCursor("services", cursorScope, page.Watermark, page.Next, withheld), PageSize: len(services)}, Services: services,
	}, sources, append([]string{}, page.ProjectionPendingServerIDs...), nil
}

// listedServiceRows are the rows of one page with each application once. A page
// that is the whole collection answers for itself.
func (a *inventoryApplication) listedServiceRows(ctx context.Context, readScope controlplane.InventoryReadScope, serverID string, request controlplane.InventoryPageRequest, page controlplane.InventoryServicePage) ([]controlplane.ServiceRuntime, error) {
	all := page.Services
	if page.Next != nil || !request.After.IsZero() {
		if !slices.ContainsFunc(page.Services, func(row controlplane.ServiceRuntime) bool {
			return row.Source == serviceregistry.SourceStackKitsInventory
		}) {
			return page.Services, nil
		}
		var err error
		if all, _, err = allInventoryServiceRows(ctx, a.read, readScope, serverID); err != nil {
			return nil, err
		}
	}
	return joinInventoryApplications(page.Services, all), nil
}

// verifyServerOwner marks the scope as the server's owner when an owner-scoped
// store read finds the server. Only the REST routes call it: MCP and agent
// callers keep the policy's per-server grant.
func (a *inventoryApplication) verifyServerOwner(ctx context.Context, scope inventoryScope, serverID string) inventoryScope {
	serverID = strings.TrimSpace(serverID)
	if scope.householdOwnerID != "" || a.read == nil {
		return scope
	}
	ownerScope, err := controlplane.NewOwnerInventoryReadScope(scope.tenantID, scope.ownerID)
	if err != nil {
		return scope
	}
	restricted, err := ownerScope.RestrictToServer(serverID)
	if err != nil {
		return scope
	}
	if owned, err := a.read.GetInventoryServer(ctx, restricted, serverID); err == nil && owned != nil {
		scope.ownerVerified = true
	}
	return scope
}

func (a *inventoryApplication) serverAccessContext(ctx context.Context, scope inventoryScope, serverID string) (inventoryServerAccessContext, error) {
	serverID = strings.TrimSpace(serverID)
	readScope, err := a.authorize(ctx, scope, InventoryActionOperate, controlplane.InventoryReadTargetServer, serverID)
	if err != nil {
		return inventoryServerAccessContext{}, err
	}
	server, err := a.authorizedServer(ctx, readScope, serverID)
	if err != nil {
		return inventoryServerAccessContext{}, err
	}
	now := a.now().UTC()
	projected := a.projectServer(*server, nil, now)
	services, err := a.allServicesForServer(ctx, readScope, server.ID, now)
	if err != nil {
		return inventoryServerAccessContext{}, err
	}
	links := make([]inventoryAccessServiceLink, 0)
	for _, service := range services {
		for _, link := range service.Links {
			links = append(links, inventoryAccessServiceLink{ServiceID: service.ID, ServiceName: service.Name, URL: link.URL, Mode: link.Mode, Health: service.Health.State})
		}
	}
	channels := sanitizedInventoryChannels(server.Channels)
	availability := inventoryAvailability{State: "available"}
	if projected.Freshness.State != inventoryFresh {
		availability = inventoryAvailability{State: inventoryUnavailable, ReasonCode: projected.Freshness.ReasonCode}
	} else if projected.Connection.State != string(serverregistry.ConnectionConnected) && projected.Connection.State != string(serverregistry.ConnectionDegraded) {
		availability = inventoryAvailability{State: inventoryUnavailable, ReasonCode: "server_connection_" + safeReasonToken(projected.Connection.State)}
	} else if !hasInventoryAddress(projected.Addresses) && len(links) == 0 {
		availability = inventoryAvailability{State: inventoryUnavailable, ReasonCode: "no_registered_access"}
	}
	return inventoryServerAccessContext{ServerID: projected.ID, ObservedAt: projected.ObservedAt, Freshness: projected.Freshness, InventoryRevision: projected.InventoryRevision, Availability: availability, Connection: projected.Connection, Addresses: projected.Addresses, Channels: channels, ServiceLinks: links}, nil
}

// allServiceSources is listServiceSourcesWithheld over every page. A new server
// reports the system units of its host before its first app, over fifty on some
// images, so the first page of a home can hold no app at all.
func (a *inventoryApplication) allServiceSources(ctx context.Context, scope inventoryScope, serverID string) (inventoryServiceList, []inventoryServiceRow, []string, error) {
	options := inventoryPageOptions{Limit: controlplane.MaxInventoryPageSize}
	list, sources, withheld, err := a.listServiceSourcesWithheld(ctx, scope, serverID, options)
	for err == nil && list.NextCursor != "" {
		var next inventoryServiceList
		var rows []inventoryServiceRow
		options.Cursor = list.NextCursor
		next, rows, withheld, err = a.listServiceSourcesWithheld(ctx, scope, serverID, options)
		list.Services, sources = append(list.Services, next.Services...), append(sources, rows...)
		list.NextCursor, list.PageSize = next.NextCursor, len(list.Services)
	}
	if err != nil {
		return inventoryServiceList{}, nil, nil, err
	}
	list.Freshness, list.InventoryRevision = aggregateServiceFreshness(list.Services)
	list.Freshness = withheldServiceFreshness(list.Freshness, withheld)
	return list, sources, withheld, nil
}

func (a *inventoryApplication) allServicesForServer(ctx context.Context, readScope controlplane.InventoryReadScope, serverID string, now time.Time) ([]inventoryService, error) {
	rows, _, err := allInventoryServiceRows(ctx, a.read, readScope, serverID)
	if err != nil {
		return nil, inventoryStoreError(err)
	}
	result := make([]inventoryService, 0, len(rows))
	reads := newInventoryRowReads(a.read)
	projectCtx := a.withScopedStackRows(ctx, readScope)
	for _, row := range joinInventoryApplications(rows, rows) {
		rowScope, scopeErr := readScope.RestrictToServer(row.ServerID)
		if scopeErr != nil {
			return nil, inventoryStoreError(scopeErr)
		}
		server, serverErr := reads.server(ctx, rowScope, row.ServerID)
		if serverErr != nil {
			return nil, inventoryStoreError(serverErr)
		}
		result = append(result, a.projectService(projectCtx, row, server, now))
	}
	return result, nil
}
