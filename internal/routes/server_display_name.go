package routes

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

func serverRuntimeDisplayName(server controlplane.ServerRuntime, target serverregistry.RuntimeTarget) string {
	// The owner's rename outranks every projected name.
	if chosen := strings.TrimSpace(server.DisplayName); chosen != "" {
		return chosen
	}
	name := serverregistry.DisplayName(server.Name, server.ProviderRef, target, observedServerHostname(server.Metadata))
	if name != "" {
		return name
	}
	return strings.TrimSpace(server.ID)
}

func observedServerHostname(metadata map[string]any) string {
	host, _ := metadata["host"].(map[string]any)
	return stringFromAnyMap(host, workerFieldHostname)
}

// serverMarkLength is how much of the server id's ending a mark shows; it grows
// only while two of them are still equal.
const serverMarkLength = 6

// ownServerNames gives each of the owner's servers the name read in the server
// list.
func ownServerNames(servers []controlplane.ServerRuntime, ownerID string) map[string]string {
	owned := make([]controlplane.ServerRuntime, 0, len(servers))
	for _, server := range servers {
		if serverRuntimeOwnedBy(server, ownerID) {
			owned = append(owned, server)
		}
	}
	return serverNames(owned, isCurrentServer)
}

func isCurrentServer(server controlplane.ServerRuntime) bool {
	return !controlplane.ServerHiddenFromCurrentInventory(server)
}

// serverNames gives every server one distinct name. The listed ones are named
// among themselves, as the server list names them; the others, such as a
// removed server, give way and never change a listed name. Pass the whole
// readable set: a page or a filtered part would name the same server
// differently.
func serverNames(servers []controlplane.ServerRuntime, listed func(controlplane.ServerRuntime) bool) map[string]string {
	current := make([]controlplane.ServerRuntime, 0, len(servers))
	for _, server := range servers {
		if listed(server) {
			current = append(current, server)
		}
	}
	names := distinctServerNames(current, nil)
	if len(current) == len(servers) {
		return names
	}
	taken := make(map[string]bool, len(names))
	for _, name := range names {
		taken[serverNameKey(name)] = true
	}
	for id, name := range distinctServerNames(servers, taken) {
		if _, ok := names[id]; !ok {
			names[id] = name
		}
	}
	return names
}

// distinctServerNames keeps a name nobody else has. Equal names get the
// provider or offering; where that is equal too, or reads like a name somebody
// chose for another server, the ending of the server id follows, which the
// server's own page shows in full.
func distinctServerNames(servers []controlplane.ServerRuntime, taken map[string]bool) map[string]string {
	type entry struct{ id, name, qualifier, label string }
	entries := make([]entry, len(servers))
	shared := map[string]int{}
	for i, server := range servers {
		target := servedRuntimeTarget(server)
		entries[i] = entry{
			id: server.ID, name: serverRuntimeDisplayName(server, target),
			qualifier: serverregistry.DisplayQualifier(target.ProviderID, string(target.Offering)),
		}
		shared[serverNameKey(entries[i].name)]++
	}
	labels := map[string]int{}
	for i := range entries {
		e := &entries[i]
		e.label = e.name
		if shared[serverNameKey(e.name)] > 1 && e.qualifier != "" && !strings.EqualFold(e.name, e.qualifier) {
			e.label += " · " + e.qualifier
		}
		labels[serverNameKey(e.label)]++
	}
	kept := map[string]bool{}
	marked := map[string][]string{}
	needsMark := func(e entry) bool {
		key := serverNameKey(e.label)
		return taken[key] || (shared[serverNameKey(e.name)] > 1 && labels[key] > 1)
	}
	for _, e := range entries {
		if key := serverNameKey(e.label); needsMark(e) {
			marked[key] = append(marked[key], e.id)
		} else {
			kept[key] = true
		}
	}
	names := make(map[string]string, len(entries))
	for _, e := range entries {
		names[e.id] = e.label
		if !needsMark(e) {
			continue
		}
		for length := serverMarkLength; ; length += 4 {
			mark := idEnding(e.id, length)
			names[e.id] = e.label + " · " + mark
			key := serverNameKey(names[e.id])
			equal := kept[key] || taken[key]
			for _, id := range marked[serverNameKey(e.label)] {
				equal = equal || (id != e.id && strings.EqualFold(idEnding(id, length), mark))
			}
			if !equal || length >= len(e.id) {
				break
			}
		}
	}
	return names
}

func idEnding(id string, length int) string {
	return id[max(0, len(id)-length):]
}

func serverNameKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
