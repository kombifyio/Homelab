package specv2

import (
	"fmt"
	"slices"
	"strings"
)

// StackKitInstanceID returns the explicit StackKits identity projected into a
// validated v2 spec. Callers must not fall back to a Homelab record id.
func StackKitInstanceID(spec map[string]any) string {
	metadata, _ := spec["metadata"].(map[string]any)
	value, _ := metadata["stackId"].(string)
	return strings.TrimSpace(value)
}

// ResolvedStackKitInstanceID mirrors StackKits' v2 resolution rule for
// existing documents: an explicit metadata.stackId wins, while metadata.name
// remains the compatibility identity for specs authored before stackId.
func ResolvedStackKitInstanceID(spec map[string]any) string {
	if explicit := StackKitInstanceID(spec); explicit != "" {
		return explicit
	}
	metadata, _ := spec["metadata"].(map[string]any)
	value, _ := metadata["name"].(string)
	return strings.TrimSpace(value)
}

// applyFoundRoles extends the seed's primary-node roles. Kit seeds own their
// required baseline roles (Basement needs its controller to remain a worker),
// while the wizard may add a more specific role such as storage.
func applyFoundRoles(spec map[string]any, roles []string) (string, error) {
	nodes, err := specNodes(spec)
	if err != nil {
		return "", err
	}
	primary := primaryNode(nodes)
	if primary == nil {
		return "", fmt.Errorf("specv2: seed has no controller node")
	}
	nodeID, _ := primary["id"].(string)
	if len(roles) == 0 {
		return nodeID, nil
	}
	merged := make([]string, 0, len(roles)+2)
	if seedRoles, ok := primary["roles"].([]any); ok {
		for _, raw := range seedRoles {
			if role, ok := raw.(string); ok && !slices.Contains(merged, role) {
				merged = append(merged, role)
			}
		}
	}
	for _, role := range normalizeRoles(roles) {
		if !slices.Contains(merged, role) {
			merged = append(merged, role)
		}
	}
	if !slices.Contains(merged, RoleController) {
		merged = append([]string{RoleController}, merged...)
	}
	primary["roles"] = toAnySlice(merged)
	return nodeID, nil
}

// appendJoinNode adds the run's server as a new node on the existing kit
// deployment. It lands on the site the intent names (a Modern two-site kit
// declares "home" and "cloud"), otherwise on the controller's site.
func appendJoinNode(spec map[string]any, server ServerIntent) (string, error) {
	nodes, err := specNodes(spec)
	if err != nil {
		return "", err
	}
	primary := primaryNode(nodes)
	if primary == nil {
		return "", fmt.Errorf("specv2: existing spec has no controller node")
	}
	siteRef, _ := primary["siteRef"].(string)
	if requested := strings.TrimSpace(server.SiteRef); requested != "" {
		if !specDeclaresSite(spec, requested) {
			return "", fmt.Errorf("specv2: server.site_ref %q is not a site of this kit deployment", requested)
		}
		siteRef = requested
	}

	roles := normalizeRoles(server.Roles)
	if slices.Contains(roles, RoleController) {
		filtered := make([]string, 0, len(roles))
		for _, role := range roles {
			if role != RoleController {
				filtered = append(filtered, role)
			}
		}
		roles = filtered
	}
	if len(roles) == 0 {
		roles = []string{RoleWorker}
	}

	prefix := roles[0]
	nodeID := nextNodeID(nodes, prefix)
	profile := "standard"
	if slices.Contains(roles, RoleStorage) {
		profile = "storage"
	}

	node := map[string]any{
		"id":            nodeID,
		"siteRef":       siteRef,
		"roles":         toAnySlice(roles),
		"failureDomain": "node-" + nodeID,
		"enabled":       true,
		"hardware": map[string]any{
			"arch":    "amd64",
			"profile": profile,
		},
	}
	spec["nodes"] = append(nodes, node)
	return nodeID, nil
}

// specDeclaresSite reports whether the spec's sites list declares the id.
func specDeclaresSite(spec map[string]any, id string) bool {
	sites, _ := spec["sites"].([]any)
	for _, raw := range sites {
		if site, ok := raw.(map[string]any); ok && site["id"] == id {
			return true
		}
	}
	return false
}

func specNodes(spec map[string]any) ([]any, error) {
	nodes, ok := spec["nodes"].([]any)
	if !ok || len(nodes) == 0 {
		return nil, fmt.Errorf("specv2: seed has no nodes")
	}
	return nodes, nil
}

// primaryNode returns the first controller-bearing node.
func primaryNode(nodes []any) map[string]any {
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		roles, _ := node["roles"].([]any)
		for _, role := range roles {
			if role == RoleController {
				return node
			}
		}
	}
	return nil
}

// nextNodeID allocates the lowest free "<prefix>-N" id.
func nextNodeID(nodes []any, prefix string) string {
	used := map[string]bool{}
	for _, raw := range nodes {
		if node, ok := raw.(map[string]any); ok {
			if id, ok := node["id"].(string); ok {
				used[id] = true
			}
		}
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s-%d", prefix, i)
		if !used[candidate] {
			return candidate
		}
	}
}

func normalizeRoles(roles []string) []string {
	var out []string
	for _, role := range roles {
		normalized := NormalizeRole(role)
		if normalized != "" && !slices.Contains(out, normalized) {
			out = append(out, normalized)
		}
	}
	return out
}

func toAnySlice(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func slugify(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == ' ' || r == '_' || r == '.':
			b.WriteRune('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "stack"
	}
	return slug
}

// contractID shapes a value into the #ContractID pattern ^[a-z][a-z0-9-]*$.
func contractID(value string) string {
	slug := slugify(value)
	if slug[0] >= '0' && slug[0] <= '9' {
		slug = "s-" + slug
	}
	return slug
}
