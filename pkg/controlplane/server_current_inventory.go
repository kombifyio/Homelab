package controlplane

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// ServerHiddenFromCurrentInventory is the one rule that decides whether a
// server still belongs to its owner's current inventory. A decommissioned
// server (the decommissioned, desired-absent tombstone included) is revoked:
// its Guard never reports or projects again, so it lists no current services
// and can never hold an inventory read as pending. The owner server API
// (/api/v1/servers) and the inventory read model both apply it; the SQL form
// below is the same rule for a servers row.
func ServerHiddenFromCurrentInventory(server ServerRuntime) bool {
	return strings.EqualFold(strings.TrimSpace(server.LifecycleState), string(serverregistry.LifecycleDecommissioned))
}

// serverInCurrentInventorySQL is the negation of
// ServerHiddenFromCurrentInventory for the servers row aliased alias.
func serverInCurrentInventorySQL(alias string) string {
	return `lower(btrim(COALESCE(` + alias + `.lifecycle_state, ''))) <> '` + string(serverregistry.LifecycleDecommissioned) + `'`
}
