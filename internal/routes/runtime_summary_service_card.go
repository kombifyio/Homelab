package routes

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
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
// the service sheet that opens it, empty while unavailable.
type runtimeSummaryTerminal struct {
	Available bool   `json:"available"`
	Href      string `json:"href"`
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
	if server == nil || !serverRuntimeOwnedBy(*server, ownerID) || strings.TrimSpace(service.ServerID) != strings.TrimSpace(server.ID) {
		return "", false
	}
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged {
		return "", false
	}
	container := serviceContainerName(service)
	return container, container != ""
}

// serviceTerminalHref is the Homelab app path that opens the container
// terminal of one service: its service sheet with the terminal open.
func serviceTerminalHref(serviceID string) string {
	query := url.Values{"service": {serviceID}, serviceTerminalQuery: {"1"}}
	return "/services?" + query.Encode()
}

// runtimeSummaryServices adds the card facts to the projected services. The
// terminal is available only to the server's owner, for a managed service
// whose container runs on a connected server by fresh evidence (an operate
// surface, fail-closed like the access links), and never to the demo account.
func runtimeSummaryServices(ctx context.Context, list inventoryServiceList, sources []inventoryServiceRow, scope inventoryScope) runtimeSummaryServiceList {
	result := runtimeSummaryServiceList{inventoryServiceList: list, Services: make([]runtimeSummaryServiceCard, 0, len(list.Services))}
	result.inventoryServiceList.Services = nil
	demo := serverTerminalDemoRestricted(ctx, scope.tenantID, scope.ownerID)
	for index, service := range list.Services {
		card := runtimeSummaryServiceCard{inventoryService: service}
		if index < len(sources) {
			source := sources[index]
			card.Catalog = serviceCatalogEntry(source.row)
			if card.Catalog != nil && card.Catalog.Embed != stackkitrelease.ApplicationEmbedAllowed {
				card.Catalog.Embed = embedBlocked
			}
			_, terminal := serviceTerminalTarget(source.row, source.server, scope.ownerID)
			if terminal && !demo && serverTerminalReachable(source.server) && service.Freshness.State == inventoryFresh &&
				canonicalServiceObservedState(source.row.ObservedState) == string(serviceregistry.ObservedRunning) {
				card.Terminal = runtimeSummaryTerminal{Available: true, Href: serviceTerminalHref(service.ID)}
			}
		}
		result.Services = append(result.Services, card)
	}
	return result
}

// serverTerminalReachable mirrors the connection precondition of the browser
// terminal (resolveAccess): only a connected or degraded server answers.
func serverTerminalReachable(server *controlplane.ServerRuntime) bool {
	if server == nil {
		return false
	}
	connection := strings.ToLower(strings.TrimSpace(server.ConnectionState))
	return connection == string(serverregistry.ConnectionConnected) || connection == string(serverregistry.ConnectionDegraded)
}
