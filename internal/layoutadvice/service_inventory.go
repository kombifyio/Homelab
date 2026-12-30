package layoutadvice

import (
	"math"
	"net/netip"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/specv2"
)

func plannedLayoutNode(nodeRef string, projected map[string]any, planned *PlannedNode, ownerID string) layout.Node {
	node := layout.Node{
		ID: plannedPrefix + nodeRef, SpecNodeRef: nodeRef, Name: nodeRef, Operator: ownerID,
		TrustClass: layout.TrustOwnerControlled, State: layout.NodePlanned, Roles: nodeRoles(projected)[nodeRef],
		Availability: layout.Availability{Class: layout.AvailabilityUnknown, Source: "none"}, CapacitySource: "unknown",
		Missing: []string{"capacity"},
	}
	if planned != nil {
		node.Name = firstNonEmpty(planned.Name, nodeRef)
		if planned.CPUCores > 0 && planned.RAMGB > 0 {
			node.Capacity = layout.Resources{CPUCores: float64(planned.CPUCores), RAMGB: planned.RAMGB, StorageGB: float64(planned.StorageGB)}
			node.CapacitySource, node.Missing = firstNonEmpty(planned.Source, "declared"), nil
			node.Arch = strings.ToLower(firstNonEmpty(planned.Arch, "amd64"))
		}
	}
	return node
}

func nodeRoles(spec map[string]any) map[string][]string {
	out := map[string][]string{}
	nodes, _ := spec["nodes"].([]any)
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		id, _ := node["id"].(string)
		if id == "" {
			continue
		}
		if enabled, set := node["enabled"].(bool); set && !enabled {
			continue
		}
		var roles []string
		list, _ := node["roles"].([]any)
		for _, role := range list {
			if text, ok := role.(string); ok {
				roles = append(roles, text)
			}
		}
		out[id] = roles
	}
	return out
}

func primarySpecNode(spec map[string]any) string {
	nodes, _ := spec["nodes"].([]any)
	first := ""
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		id, _ := node["id"].(string)
		if first == "" {
			first = id
		}
		roles, _ := node["roles"].([]any)
		for _, role := range roles {
			if role == specv2.RoleController {
				return id
			}
		}
	}
	return first
}

func specNodeOfServer(stackID string, server controlplane.ServerRuntime, nodes map[string][]string) string {
	if ref, _ := server.Metadata["spec_node_id"].(string); ref != "" {
		if _, declared := nodes[ref]; declared {
			return ref
		}
	}
	for ref := range nodes {
		if runtimeidentity.StackServerID(stackID, ref) == server.ID {
			return ref
		}
	}
	if len(nodes) == 1 && strings.TrimSpace(server.StackID) == stackID {
		for ref := range nodes {
			return ref // the single node of a single-node deployment
		}
	}
	return ""
}

// existingComponents are the deployed workloads: they stay where they are.
func existingComponents(spec map[string]any, catalog stackkitrelease.UseCaseCatalog, profile string, serverOfNode map[string]string, primary string) []layout.Component {
	workloads, _ := spec["workloads"].(map[string]any)
	ids := make([]string, 0, len(workloads))
	for id := range workloads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var components []layout.Component
	for _, id := range ids {
		entry, _ := workloads[id].(map[string]any)
		nodeRef, assumed := workloadNode(entry, primary)
		serverID := serverOfNode[nodeRef]
		if serverID == "" {
			continue
		}
		component := layout.Component{ID: id, Workload: id, NodeID: serverID, Management: layout.ManagementManaged, Assumed: assumed, Band: layout.DefaultBand(id)}
		alternative, _ := entry["alternative"].(string)
		if facts, err := catalog.WorkloadFootprints(id, alternative, profile, ""); err == nil {
			for _, fact := range facts {
				component.Modules = append(component.Modules, fact.Module)
				component.Reservation = component.Reservation.Add(layout.Resources{CPUCores: fact.Reservation.CPUCores, RAMGB: fact.Reservation.RAMGB, StorageGB: fact.Reservation.StorageGB})
			}
		}
		components = append(components, component)
	}
	return components
}

func workloadNode(entry map[string]any, primary string) (string, bool) {
	placement, _ := entry["placement"].(map[string]any)
	refs, _ := placement["nodeRefs"].([]any)
	if len(refs) == 1 {
		if ref, ok := refs[0].(string); ok && ref != "" {
			return ref, false
		}
	}
	return primary, true
}

// authoredRequiredRoles reads requiresRoles of the workloads the projection
// adds, as the pinned release authored them.
func authoredRequiredRoles(stored, projected map[string]any) map[string][]string {
	before, _ := stored["workloads"].(map[string]any)
	after, _ := projected["workloads"].(map[string]any)
	out := map[string][]string{}
	for id, raw := range after {
		if _, existed := before[id]; existed {
			continue
		}
		entry, _ := raw.(map[string]any)
		placement, _ := entry["placement"].(map[string]any)
		roles, _ := placement["requiresRoles"].([]any)
		for _, role := range roles {
			if text, ok := role.(string); ok {
				out[id] = append(out[id], text)
			}
		}
	}
	return out
}

func inventoryDocument(snapshot layout.Snapshot) specv2.InventoryDocument {
	document := specv2.InventoryDocument{SchemaVersion: "stackkit.inventory/v1", Nodes: map[string]specv2.InventoryNodeFact{}}
	for _, node := range snapshot.Nodes {
		if node.SpecNodeRef == "" || node.Capacity.RAMGB <= 0 {
			continue
		}
		document.Nodes[node.SpecNodeRef] = inventoryNodeFact(node)
	}
	return document
}

func inventoryNodeFact(node layout.Node) specv2.InventoryNodeFact {
	fact := specv2.InventoryNodeFact{
		SiteAddress: siteAddress(node.Address),
		Arch:        node.Arch, AMD64MicroarchitectureLevel: node.AMD64Level,
		CPUCores: int(node.Capacity.CPUCores), RAMGB: int(math.Floor(node.Capacity.RAMGB)), StorageGB: int(node.Capacity.StorageGB),
	}
	if node.Accelerator != nil && node.Accelerator.Vendor != "" {
		fact.Accelerators = []specv2.InventoryAccelerator{{Vendor: node.Accelerator.Vendor}}
	}
	if sc := node.StorageCapacity; sc != nil && sc.FilesystemClass != "" {
		fact.StorageCapacity = &specv2.InventoryStorageCapacity{
			SourceRef:         sc.SourceRef,
			Path:              sc.Path,
			FreeGiB:           sc.FreeGiB,
			FilesystemType:    sc.FilesystemType,
			FilesystemClass:   sc.FilesystemClass,
			SupportsOwnership: sc.SupportsOwnership,
		}
	}
	return fact
}

// siteAddress keeps an observed node IP only when it is a concrete unicast
// address; anything else stays absent, so StackKits reports it unknown.
func siteAddress(value string) string {
	address, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil {
		return ""
	}
	address = address.Unmap().WithZone("")
	if !address.IsGlobalUnicast() || address.IsLoopback() {
		return ""
	}
	return address.String()
}
