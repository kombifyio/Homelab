package monitoring

import (
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// DefaultAlertRules returns built-in alert rules for common infrastructure conditions.
func DefaultAlertRules() []AlertRule {
	return DefaultAlertRulesForOutboxRetention(serverregistry.DefaultOutboxRetention)
}

// DefaultAlertRulesForOutboxRetention returns built-in alert rules with the
// server_registry_outbox prune-stall threshold aligned to the active outbox
// retention window.
func DefaultAlertRulesForOutboxRetention(outboxRetention time.Duration) []AlertRule {
	stallThreshold, stallLabel := outboxPruneStallThreshold(outboxRetention)
	return []AlertRule{
		{
			Name:        "HighCPU",
			Expr:        `node_cpu_usage_percent{core="total"} > 90`,
			For:         5 * time.Minute,
			Severity:    "critical",
			Message:     "CPU usage above 90%% on agent",
			MessageCode: "high_cpu",
		},
		{
			Name:        "LowMemory",
			Expr:        `(node_memory_available_bytes / node_memory_total_bytes) * 100 < 10`,
			For:         5 * time.Minute,
			Severity:    "critical",
			Message:     "Available memory below 10%%",
			MessageCode: "low_memory",
		},
		{
			Name:        "DiskFull",
			Expr:        `node_disk_usage_percent > 90`,
			For:         0,
			Severity:    "warning",
			Message:     "Disk usage above 90%%",
			MessageCode: "disk_full",
		},
		{
			Name:        containerDownRule,
			Expr:        `container_running == 0`,
			For:         1 * time.Minute,
			Severity:    "warning",
			Message:     "Container is not running",
			MessageCode: "container_down",
		},
		{
			// server_registry_outbox is bounded by the registry sweeper's
			// retention prune; a growing estimate means the prune is not
			// keeping up with accepted revisions.
			Name:        "ServerRegistryOutboxBacklog",
			Expr:        `server_registry_outbox_rows_estimate > 500000`,
			For:         30 * time.Minute,
			Severity:    "warning",
			Message:     "server_registry_outbox above 500k rows; retention prune is not keeping up (%v rows)",
			MessageCode: "server_registry_outbox_backlog",
		},
		{
			// Oldest row far beyond the active retention window means the prune
			// loop has stalled entirely.
			Name:        "ServerRegistryOutboxPruneStalled",
			Expr:        fmt.Sprintf("server_registry_outbox_oldest_age_seconds > %d", int64(stallThreshold/time.Second)),
			For:         1 * time.Hour,
			Severity:    "warning",
			Message:     fmt.Sprintf("server_registry_outbox oldest row is older than %s; retention prune stalled (%%v seconds)", stallLabel),
			MessageCode: "server_registry_outbox_prune_stalled",
		},
	}
}

func outboxPruneStallThreshold(retention time.Duration) (time.Duration, string) {
	if retention <= 0 {
		retention = serverregistry.DefaultOutboxRetention
	}
	grace := min(3*24*time.Hour, max(time.Hour, retention))
	threshold := retention + grace
	if threshold%(24*time.Hour) == 0 {
		days := int(threshold / (24 * time.Hour))
		if days == 1 {
			return threshold, "1 day"
		}
		return threshold, fmt.Sprintf("%d days", days)
	}
	return threshold, threshold.String()
}
