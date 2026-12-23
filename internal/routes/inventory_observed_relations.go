package routes

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// serviceObservedRelationsKey holds, on a service runtime row, the relations
// the Guard read for that service (platform-a0lwcb.2.4): for each relation
// its members and whether the Guard read it whole. Only the Wiki projection
// reads it, to decide which lists it may declare complete.
const serviceObservedRelationsKey = "observed_relations"

const (
	observedRelationExposesPort = "exposes_port"
	observedRelationDependsOn   = "depends_on"
	// maxObservedRelationMembers matches the Guard's bound; a longer list is
	// cut here and loses its completeness.
	maxObservedRelationMembers = 32
)

var observedComposeServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// inventoryObservedRelations keeps the relations this control plane knows and
// only members of their shape. A dropped, unknown-shaped or excess member
// withdraws the relation's completeness instead of shrinking a complete set.
func inventoryObservedRelations(reported map[string]workerInventoryRelation) map[string]any {
	out := make(map[string]any, 2)
	for _, key := range []string{observedRelationExposesPort, observedRelationDependsOn} {
		relation, ok := reported[key]
		if !ok {
			continue
		}
		complete := relation.ObservedComplete && relation.Members != nil
		members := make([]string, 0, min(len(relation.Members), maxObservedRelationMembers+1))
		for _, member := range relation.Members {
			if valid := validObservedRelationMember(key, member); !valid {
				complete = false
				continue
			}
			members = append(members, member)
		}
		slices.Sort(members)
		members = slices.Compact(members)
		if len(members) > maxObservedRelationMembers {
			members, complete = members[:maxObservedRelationMembers], false
		}
		out[key] = map[string]any{"members": members, "observed_complete": complete}
	}
	return out
}

func validObservedRelationMember(key, member string) bool {
	switch key {
	case observedRelationExposesPort:
		port, err := strconv.Atoi(member)
		return err == nil && port >= 1 && port <= 65535 && strconv.Itoa(port) == member
	case observedRelationDependsOn:
		return observedComposeServiceName.MatchString(member)
	}
	return false
}

// storedObservedRelation reads one relation back from a service row. ok is
// false when the row carries none, as for a row an older Guard reported;
// complete is true only when the Guard marked it read whole and every stored
// member still reads.
func storedObservedRelation(metadata map[string]any, key string) (members []string, complete, ok bool) {
	relations, _ := metadata[serviceObservedRelationsKey].(map[string]any)
	relation, _ := relations[key].(map[string]any)
	if relation == nil {
		return nil, false, false
	}
	complete, _ = relation["observed_complete"].(bool)
	var raw []any
	switch list := relation["members"].(type) {
	case []any:
		if list == nil {
			complete = false
		}
		raw = list
	case []string:
		if list == nil {
			complete = false
		}
		for _, member := range list {
			raw = append(raw, member)
		}
	default:
		complete = false
	}
	for _, entry := range raw {
		member, isString := entry.(string)
		if !isString || !validObservedRelationMember(key, member) {
			complete = false
			continue
		}
		members = append(members, member)
	}
	if len(members) > maxObservedRelationMembers {
		members, complete = members[:maxObservedRelationMembers], false
	}
	return members, complete, true
}

// observedPorts reads the exposes_port relation as port numbers.
func observedPorts(metadata map[string]any) (ports []int, complete, ok bool) {
	members, complete, ok := storedObservedRelation(metadata, observedRelationExposesPort)
	for _, member := range members {
		port, _ := strconv.Atoi(strings.TrimSpace(member))
		ports = append(ports, port)
	}
	return ports, complete, ok
}
