package routes

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/substrate"
	"github.com/kombifyio/homelab/internal/wikibaseline"
	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// Proxmox substrate and kit facts of the Wiki report (platform-184qg0.3). A
// hypervisor node reports the platform and every QEMU guest its enrolled
// substrate Guard last observed; the immutable guest custody record marks the
// guests kombify created as managed and names the server each one became.
// Every server reports its installed kit and the catalog use cases of its
// managed services. LXC containers are not in the Guard's guest inventory and
// are never rollout targets.

const substrateNodeRole = "substrate"

var (
	wikiGuestName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	wikiGuestStatus  = regexp.MustCompile(`^[a-z]{1,16}$`)
	wikiSubstrateVer = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+~-]{0,31}$`)
	wikiKitID        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

func isSubstrateNode(server controlplane.ServerRuntime) bool {
	return stringFromAnyMap(server.Metadata, "server_node_role") == substrateNodeRole
}

// wikiServerKitID is the kit a server's deployment names, lower case, or "".
func wikiServerKitID(server controlplane.ServerRuntime) string {
	deployment := safeAnyMap(server.Metadata["deployment"])
	return strings.ToLower(strings.TrimSpace(firstNonEmptyString(stringFromAnyMap(server.Metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit"))))
}

// wikiServerUseCases answers the catalog use cases of a server's managed
// services, the first exact selection by service ID winning, as the baseline
// composes them.
func wikiServerUseCases(serverID string, services []wikisource.Service) map[string]string {
	sorted := slices.Clone(services)
	slices.SortFunc(sorted, func(left, right wikisource.Service) int {
		return cmp.Or(cmp.Compare(left.ID, right.ID), cmp.Compare(left.BaselineSelection, right.BaselineSelection),
			cmp.Compare(left.BaselineOrigin, right.BaselineOrigin))
	})
	useCases := map[string]string{}
	for _, service := range sorted {
		if service.ServerID != serverID || service.ManagementState != string(serviceregistry.ManagementManaged) || service.BaselineUseCase == "" {
			continue
		}
		if prior, exists := useCases[service.BaselineUseCase]; !exists || prior == "" {
			useCases[service.BaselineUseCase] = service.BaselineSelection
		}
	}
	return useCases
}

// wikiKitsAndUseCases projects each server's kit and active use cases. A
// hypervisor node is not a kit target and reports neither.
func wikiKitsAndUseCases(inventory []controlplane.ServerRuntime, services []wikisource.Service) (map[string]wikisource.Kit, map[string][]wikisource.UseCase) {
	byServer := make(map[string][]wikisource.Service, len(inventory))
	for _, service := range services {
		byServer[service.ServerID] = append(byServer[service.ServerID], service)
	}
	kits := make(map[string]wikisource.Kit, len(inventory))
	useCases := make(map[string][]wikisource.UseCase, len(inventory))
	for _, server := range inventory {
		if server.ID == "" || isSubstrateNode(server) {
			continue
		}
		if kitID := wikiServerKitID(server); wikiKitID.MatchString(kitID) {
			name, known := wikibaseline.KitName(kitID)
			if !known {
				name = kitID
			}
			kits[server.ID] = wikisource.Kit{ID: kitID, Name: name}
		}
		for slug, selection := range wikiServerUseCases(server.ID, byServer[server.ID]) {
			useCases[server.ID] = append(useCases[server.ID], wikisource.UseCase{Slug: slug, Selection: selection})
		}
	}
	return kits, useCases
}

// wikiSubstrates projects every visible hypervisor node: its Guard-observed
// Proxmox version and guests, and the guests whose custody record names a
// visible server, even when the latest inventory is missing or stale. A
// custody record whose guest server is not in the report adds nothing:
// wikisource.Build reports only guests the Guard observes or a visible server
// manages.
func (a *inventoryApplication) wikiSubstrates(ctx context.Context, scope controlplane.InventoryReadScope, inventory []controlplane.ServerRuntime) (map[string]wikisource.Substrate, error) {
	substrates := map[string]wikisource.Substrate{}
	for _, server := range inventory {
		if server.ID == "" || !isSubstrateNode(server) {
			continue
		}
		projected := wikisource.Substrate{Platform: wikisource.SubstrateProxmox}
		// A node without a stored observation (nil or JSON null) reports no
		// version, node or observation time, only its managed guests.
		if raw, err := json.Marshal(server.Metadata["substrate_inventory"]); err == nil && string(raw) != "null" {
			var observed substrate.GuardObservation
			// The stored observation passed admission at heartbeat time; image
			// pins that moved since do not hide which guests the node runs.
			if json.Unmarshal(raw, &observed) == nil {
				if wikiGuestName.MatchString(observed.Node) {
					projected.Node = observed.Node
				}
				if wikiSubstrateVer.MatchString(observed.Inventory.Version) {
					projected.Version = observed.Inventory.Version
				}
				// The heartbeat stores the Guard clock with nanoseconds; the wire
				// carries second-precision UTC like every other Wiki timestamp.
				if at, err := time.Parse(time.RFC3339Nano, stringFromAnyMap(server.Metadata, "inventory_observed_at")); err == nil {
					projected.ObservedAt = at.UTC().Format(time.RFC3339)
				}
				for _, guest := range observed.Inventory.Guests {
					entry := wikisource.SubstrateGuest{GuestID: guest.ID, Management: wikisource.GuestObserved}
					if wikiGuestName.MatchString(guest.Name) {
						entry.Name = guest.Name
					}
					if wikiGuestStatus.MatchString(guest.Status) {
						entry.Status = guest.Status
					}
					projected.Guests = append(projected.Guests, entry)
				}
			}
		}
		substrates[server.ID] = projected
	}
	if len(substrates) == 0 {
		return substrates, nil
	}
	reader, ok := a.read.(controlplane.InventorySubstrateReader)
	if !ok {
		return substrates, nil
	}
	placements, err := reader.ListInventorySubstrateGuests(ctx, scope)
	if err != nil {
		return nil, inventoryStoreError(err)
	}
	for _, placement := range placements {
		projected, known := substrates[placement.SubstrateServerID]
		if !known {
			continue
		}
		projected.Guests = append(projected.Guests, wikisource.SubstrateGuest{GuestID: placement.GuestID,
			Management: wikisource.GuestManaged, ServerID: placement.ServerID})
		substrates[placement.SubstrateServerID] = projected
	}
	return substrates, nil
}
