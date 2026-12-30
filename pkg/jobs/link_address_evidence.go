package jobs

import (
	"net/netip"
	"strings"
	"time"
)

// linkAddressEvidence produces fixed categories for the current observation.
// Neither a configured address nor a successful local lookup proves that a
// peer is reachable. These fields are never inputs to peer selection.
func linkAddressEvidence(metadata map[string]any, now time.Time) map[string]string {
	fields := map[string]string{
		"inventory_age": reportedInventoryAge(metadata, now),
		"local_address": "unknown", "interfaces": "unknown", "route": "unknown", "override": "unknown",
	}
	host, _ := metadata["host"].(map[string]any)
	if len(host) == 0 {
		return fields
	}
	fields["local_address"] = reportedLocalAddress(host)
	check, _ := host["address_check"].(map[string]any)
	listed, hasList := check["interfaces_listed"].(bool)
	failed, hasFailure := check["interface_read_failed"].(bool)
	if hasList && hasFailure {
		switch {
		case !listed:
			fields["interfaces"] = "unavailable"
		case failed:
			fields["interfaces"] = "partial"
		default:
			fields["interfaces"] = "complete"
		}
	}
	fields["route"] = reportedAddressRoute(check)
	present, hasPresent := check["override_present"].(bool)
	used, hasUsed := check["override_used"].(bool)
	if hasPresent && hasUsed {
		switch {
		case present && used:
			fields["override"] = "used"
		case present:
			fields["override"] = "ignored"
		case !used:
			fields["override"] = "absent"
		}
	}
	return fields
}

// A source on the internal federation tunnel is deliberately excluded from
// the server's own addresses. Distinguish it from a failed route lookup.
func reportedAddressRoute(check map[string]any) string {
	selected, ok := check["route_selected"].(bool)
	onLink, known := check["route_on_link"].(bool)
	switch {
	case !ok || !known || (!selected && onLink):
		return "unknown"
	case onLink:
		return "link_excluded"
	case selected:
		return "selected"
	default:
		return "unavailable"
	}
}

// inventory_observed_at is on the Guard's clock. Report coarse age bands,
// never infer freshness from the control plane's last heartbeat.
func reportedInventoryAge(metadata map[string]any, now time.Time) string {
	raw, _ := metadata["inventory_observed_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || at.IsZero() {
		return "unknown"
	}
	switch age := now.Sub(at); {
	case age < 0:
		return "ahead"
	case age < 5*time.Minute:
		return "under_5m"
	case age < 15*time.Minute:
		return "5m_to_15m"
	default:
		return "15m_or_older"
	}
}

func reportedLocalAddress(host map[string]any) string {
	result := "unknown"
	for _, field := range []string{"private_ip", "local_ip"} {
		raw, ok := host[field].(string)
		if !ok {
			continue
		}
		if result == "unknown" {
			result = "blank"
		}
		if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil && ip.Zone() == "" {
			if ip.Unmap().IsPrivate() {
				return "private"
			}
			result = "other"
		} else if strings.TrimSpace(raw) != "" && result != "other" {
			result = "invalid"
		}
	}
	return result
}
