package routes

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// runtimeSummaryServiceList is the InventoryServiceList projection of the
// runtime summary with the service card facts of each service. The embedded
// list keeps its fields; its services are replaced by the card entries.
type runtimeSummaryServiceList struct {
	inventoryServiceList
	Services []runtimeSummaryServiceCard `json:"services"`
}

// runtimeSummaryServiceCard is one InventoryService plus what Cloud's service
// card offers beside opening the application: the catalog facts the Homelab
// detail sheet shows (the `catalog` object of GET /api/v1/services, with its
// guide, vendor documentation, website, official clients and the embed
// decision) and the owner's container terminal.
type runtimeSummaryServiceCard struct {
	inventoryService
	Catalog  *appcatalog.Entry      `json:"catalog,omitempty"`
	Terminal runtimeSummaryTerminal `json:"terminal"`
}

// runtimeSummaryTerminal says whether the signed owner can open a terminal
// into this service's container, and where: Href is the Homelab app path of
// the service sheet that opens it, empty while unavailable. Reason is the
// closed reason while unavailable (design 9.2): the service's own, or the
// server's application terminal reason.
type runtimeSummaryTerminal struct {
	Available bool   `json:"available"`
	Href      string `json:"href"`
	Reason    string `json:"reason,omitempty"`
}

const (
	// embedBlocked is the summary's explicit value for an application the
	// pinned catalog does not allow in a kombify.io frame.
	embedBlocked = "blocked"
	// serviceTerminalQuery opens the container terminal from the service
	// sheet deep link (/services?service=<id>&terminal=1).
	serviceTerminalQuery = "terminal"
)

// containerNamePattern is Docker's container name grammar. A container name
// reaches a remote command only after it matched a managed service of the
// server and this pattern, and then only single-quoted.
var containerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// serviceContainerName is the measured Docker container of a service row:
// the container name the Guard reported for it, never a display name.
func serviceContainerName(service controlplane.ServiceRuntime) string {
	identity := stringMapFromAny(service.Metadata["runtime_identity"])
	name := strings.TrimPrefix(firstNonEmptyString(stringFromAnyMap(service.Metadata, "container_name"), identity["container_name"]), "/")
	if !containerNamePattern.MatchString(name) {
		return ""
	}
	return name
}

// serviceTerminalTarget reports whether the owner may open a terminal into
// this service's container: a service StackKits manages on a server the owner
// owns, with a measured container name. The terminal session route checks the
// same predicate against the live rows.
func serviceTerminalTarget(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, ownerID string) (string, bool) {
	if !serviceOnOwnedServer(service, server, ownerID) {
		return "", false
	}
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged {
		return "", false
	}
	container := serviceContainerName(service)
	return container, container != ""
}

// serviceOnOwnedServer reports a service placed on a server the owner owns.
func serviceOnOwnedServer(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, ownerID string) bool {
	return server != nil && serverRuntimeOwnedBy(*server, ownerID) && strings.TrimSpace(service.ServerID) == strings.TrimSpace(server.ID)
}

// serviceTerminalHref is the Homelab app path that opens the container
// terminal of one service: its service sheet with the terminal open.
func serviceTerminalHref(serviceID string) string {
	query := url.Values{"service": {serviceID}, serviceTerminalQuery: {"1"}}
	return "/services?" + query.Encode()
}

// runtimeSummaryServices adds the card facts to the projected services. The
// terminal is offered only to the server's owner, never to the demo account,
// for a managed service whose container runs by fresh evidence on a server
// whose application terminal is available (serviceTerminalFact).
func runtimeSummaryServices(ctx context.Context, list inventoryServiceList, sources []inventoryServiceRow, scope inventoryScope, facts *ServerTerminalFacts) runtimeSummaryServiceList {
	result := runtimeSummaryServiceList{inventoryServiceList: list, Services: make([]runtimeSummaryServiceCard, 0, len(list.Services))}
	result.inventoryServiceList.Services = nil
	demo := serverTerminalDemoRestricted(ctx, scope.tenantID, scope.ownerID)
	servers := &serverTerminalFactCache{ctx: ctx, facts: facts, ownerID: scope.ownerID}
	shown := facts.shown(ctx, scope.ownerID)
	for index, service := range list.Services {
		card := runtimeSummaryServiceCard{inventoryService: service}
		if index < len(sources) {
			source := sources[index]
			card.Catalog = serviceCatalogEntry(source.row)
			if card.Catalog != nil && card.Catalog.Embed != stackkitrelease.ApplicationEmbedAllowed {
				card.Catalog.Embed = embedBlocked
			}
			if !shown {
				card.Terminal = runtimeSummaryTerminalBase(source, scope.ownerID, demo, service)
			} else if serviceOnOwnedServer(source.row, source.server, scope.ownerID) && !demo {
				fact := serviceTerminalFact(source.row, source.server, servers.of(*source.server), service.Freshness.State == inventoryFresh)
				card.Terminal = runtimeSummaryTerminal{Available: fact.Available, Reason: fact.Reason}
				if fact.Available {
					card.Terminal.Href = serviceTerminalHref(service.ID)
				}
			}
		}
		result.Services = append(result.Services, card)
	}
	return result
}

// runtimeSummaryTerminalBase is the card's terminal without the
// guard_terminal_relay flag, as before the Guard terminal existed: a running
// managed container on a reachable server with a managed SSH lease, by fresh
// evidence; no reason. A stored off holds without the flag as every open
// honors it, so the card never offers what the session route refuses.
func runtimeSummaryTerminalBase(source inventoryServiceRow, ownerID string, demo bool, service inventoryService) runtimeSummaryTerminal {
	_, managed := serviceTerminalTarget(source.row, source.server, ownerID)
	if !managed || demo || source.server == nil || storedTurnedOff(*source.server) || !terminalServerConnected(*source.server) || strings.TrimSpace(source.server.LeaseID) == "" ||
		service.Freshness.State != inventoryFresh || canonicalServiceObservedState(source.row.ObservedState) != string(serviceregistry.ObservedRunning) {
		return runtimeSummaryTerminal{}
	}
	return runtimeSummaryTerminal{Available: true, Href: serviceTerminalHref(service.ID)}
}
