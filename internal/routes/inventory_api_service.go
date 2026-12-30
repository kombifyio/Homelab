package routes

import (
	"context"
	"errors"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/stackkits/contracts/runtimeinventory"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
)

func (a *inventoryApplication) projectService(ctx context.Context, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, now time.Time) inventoryService {
	projector := serviceRuntimeHandlers{now: func() time.Time { return now }, commandChannelUnsupported: a.commandChannelUnsupported}
	base := projector.responseWithAdmission(ctx, service, server, projector.readAdmission())
	freshness := inventoryFreshnessAt(now, service.ObservedAt)
	if strings.HasPrefix(base.Health.ReasonCode, "server_connection_") {
		freshness.State, freshness.ReasonCode = inventoryUnavailable, safeReasonToken(base.Health.ReasonCode)
	}
	// Access links are an operate surface, not a read model: they stay
	// fail-closed on stale service evidence even though the persisted service
	// state itself is returned honestly (the inventory Freshness projection
	// labels the evidence age explicitly).
	links := make([]inventoryServiceLink, 0, 1)
	if freshness.State == inventoryFresh {
		if rawURL := stringFromAnyMap(base.Access, serviceAccessURLKey); rawURL != "" {
			if sanitized, ok := sanitizedInventoryServiceURL(rawURL); ok {
				links = append(links, inventoryServiceLink{URL: sanitized, Mode: safeState(stringFromAnyMap(base.Access, serviceAccessModeKey), serviceAccessUnavailable)})
			}
		}
	}
	revision := int64(0)
	if server != nil {
		revision = maxInt64(server.InventoryRevision, 0)
	}
	reason := safeReasonToken(base.Health.ReasonCode)
	if freshness.State != inventoryFresh && freshness.ReasonCode != "" && base.Health.State == monitoringStatusUnknown {
		reason = freshness.ReasonCode
	} else if reason == "" && base.Health.State == monitoringStatusUnknown {
		reason = firstNonEmptyString(freshness.ReasonCode, "health_unknown")
	}
	return inventoryService{Service: runtimeinventory.Service{
		ID: safeLabel(service.ID, 256), StackID: safeLabel(service.StackID, 256), ServerID: safeLabel(service.ServerID, 256), Key: safeLabel(service.ServiceKey, 128), Name: safeLabel(firstNonEmptyString(service.Name, service.ServiceKey, service.ID), 256),
		DesiredState:  safeState(base.DesiredState, monitoringStatusUnknown),
		ObservedState: safeState(base.ObservedState, monitoringStatusUnknown), ObservedAt: service.ObservedAt, Freshness: freshness, InventoryRevision: revision,
		Health:   inventoryObservedState{State: safeState(base.Health.State, monitoringStatusUnknown), ReasonCode: reason, ObservedAt: service.ObservedAt},
		StackKit: inventoryStackKit{Version: safeLabel(service.StackKitVersion, 96)}, Links: links,
		AllowedActions: append([]string(nil), base.AllowedActions...), EvidenceRef: safeEvidenceRef(base.EvidenceRef), Source: safeLabel(service.Source, 96),
		// Read straight from the persisted aggregate dimension. Nothing here
		// re-derives ownership from source, status, or service type.
		ManagementState: base.ManagementState,
	}, AddressServiceID: safeLabel(stringFromAnyMap(service.Metadata, serviceAddressID), 256)}
}

func safeEvidenceRef(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 512 || (!strings.HasPrefix(value, "stackkit-evidence://") && value != "") {
		return ""
	}
	return value
}

func sanitizedInventoryServiceURL(raw string) (string, bool) {
	parsed, ok := parseServiceURL(raw)
	if !ok {
		return "", false
	}
	// Access URLs are read projections, not bearer-token transport. Query and
	// fragment material can contain signed tokens or one-time secrets.
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String(), true
}

func inventoryFreshnessAt(now time.Time, observedAt *time.Time) inventoryFreshness {
	staleAfter := int64(runtimehealth.FreshHeartbeatWindow.Seconds())
	if observedAt == nil {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "observation_unavailable"}
	}
	age := now.Sub(observedAt.UTC())
	if age < -30*time.Second {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "observation_time_invalid"}
	}
	if age < 0 {
		age = 0
	}
	ageSeconds := int64(age.Seconds())
	if age > runtimehealth.FreshHeartbeatWindow {
		return inventoryFreshness{State: inventoryStale, AgeSeconds: &ageSeconds, StaleAfterSeconds: staleAfter, ReasonCode: "observation_stale"}
	}
	return inventoryFreshness{State: inventoryFresh, AgeSeconds: &ageSeconds, StaleAfterSeconds: staleAfter}
}

func aggregateServerFreshness(items []inventoryServer) (inventoryFreshness, int64) {
	states := make([]inventoryFreshness, 0, len(items))
	revision := int64(0)
	for _, item := range items {
		states = append(states, item.Freshness)
		revision = maxInt64(revision, item.InventoryRevision)
	}
	return aggregateFreshness(states), revision
}

func aggregateServiceFreshness(items []inventoryService) (inventoryFreshness, int64) {
	states := make([]inventoryFreshness, 0, len(items))
	revision := int64(0)
	for _, item := range items {
		states = append(states, item.Freshness)
		revision = maxInt64(revision, item.InventoryRevision)
	}
	return aggregateFreshness(states), revision
}

// withheldServiceFreshness marks a service collection from which the services
// of a server with an incomplete projection were withheld: the list is never
// reported fresh, and service_projection_pending names the cause. The other
// servers' services stay readable; a read filtered to that server answers
// 503 inventory_projection_pending.
func withheldServiceFreshness(freshness inventoryFreshness, withheld []string) inventoryFreshness {
	if len(withheld) == 0 {
		return freshness
	}
	if freshness.State == inventoryFresh {
		freshness.State = inventoryStale
	}
	freshness.ReasonCode = "service_projection_pending"
	return freshness
}

// aggregateFreshness is what a list says about itself. Nothing observed is
// unavailable. One row nobody observed next to observed ones leaves the others
// readable: the list is then partial, never fresh, and each row keeps its own
// state.
func aggregateFreshness(states []inventoryFreshness) inventoryFreshness {
	staleAfter := int64(runtimehealth.FreshHeartbeatWindow.Seconds())
	if len(states) == 0 {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "no_inventory"}
	}
	result := inventoryFreshness{State: inventoryFresh, StaleAfterSeconds: staleAfter}
	unavailable := 0
	for _, state := range states {
		switch state.State {
		case inventoryUnavailable:
			unavailable++
		case inventoryStale:
			result.State, result.ReasonCode = inventoryStale, "inventory_observation_stale"
		}
	}
	if unavailable == len(states) {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "inventory_observation_unavailable"}
	}
	if unavailable > 0 {
		result.State, result.ReasonCode = inventoryStale, "inventory_observation_partial"
	}
	return result
}

func inventoryAddressesFromMetadata(metadata, host map[string]any) inventoryAddresses {
	result := inventoryAddresses{PublicIPs: []string{}, PrivateIPs: []string{}, LocalIPs: []string{}, Domains: []string{}}
	result.PublicIPs = appendSafeIP(result.PublicIPs, firstNonEmptyString(stringFromAnyMap(host, "public_ip"), stringFromAnyMap(metadata, "public_ip")), false)
	result.PrivateIPs = appendSafeIP(result.PrivateIPs, firstNonEmptyString(stringFromAnyMap(host, "private_ip"), stringFromAnyMap(metadata, "private_ip")), true)
	result.LocalIPs = appendSafeIP(result.LocalIPs, firstNonEmptyString(stringFromAnyMap(host, "local_ip"), stringFromAnyMap(metadata, "local_ip")), true)
	for _, raw := range []string{stringFromAnyMap(metadata, "domain"), stringFromAnyMap(host, "domain")} {
		result.Domains = appendSafeDomain(result.Domains, raw)
	}
	for _, endpoint := range safeMapSlice(metadata["endpoints"]) {
		result.Domains = appendSafeDomain(result.Domains, firstNonEmptyString(stringFromAnyMap(endpoint, "url"), stringFromAnyMap(endpoint, "address")))
	}
	sort.Strings(result.PublicIPs)
	sort.Strings(result.PrivateIPs)
	sort.Strings(result.LocalIPs)
	sort.Strings(result.Domains)
	return result
}

func appendSafeIP(values []string, raw string, allowPrivate bool) []string {
	if isFederationLinkAddress(raw) {
		return values
	}
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalMulticast() || (!allowPrivate && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast())) {
		return values
	}
	value := ip.String()
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func appendSafeDomain(values []string, raw string) []string {
	value := normalizeInventoryDomain(raw)
	if !validInventoryDomain(value) {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func normalizeInventoryDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if parsed, err := url.Parse(raw); err == nil && parsed.Hostname() != "" {
		raw = parsed.Hostname()
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
}

func validInventoryDomain(value string) bool {
	if net.ParseIP(value) != nil || len(value) == 0 || len(value) > 253 || strings.ContainsAny(value, "@/\\ ") {
		return false
	}
	for _, label := range strings.Split(value, ".") {
		if !validInventoryDomainLabel(label) {
			return false
		}
	}
	return true
}

func validInventoryDomainLabel(label string) bool {
	if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return false
	}
	for _, r := range label {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func sanitizedInventoryChannels(channels []controlplane.ServerChannel) []inventoryChannel {
	result := make([]inventoryChannel, 0, len(channels))
	for _, channel := range channels {
		kind := safeLabel(channel.Type, 64)
		if kind == "" {
			continue
		}
		result = append(result, inventoryChannel{Type: kind, Role: safeLabel(channel.Role, 32), State: safeState(channel.State, monitoringStatusUnknown), ObservedAt: channel.ObservedAt})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Type+result[i].Role < result[j].Type+result[j].Role })
	return result
}

func hasInventoryAddress(addresses inventoryAddresses) bool {
	return len(addresses.PublicIPs)+len(addresses.PrivateIPs)+len(addresses.LocalIPs)+len(addresses.Domains) > 0
}

func safeAnyMap(value any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	if result, ok := value.(map[string]any); ok {
		return result
	}
	if result, ok := mapFromJSONAny(value); ok {
		return result
	}
	return map[string]any{}
}

func safeMapSlice(value any) []map[string]any {
	switch typed := value.(type) {
	case []map[string]any:
		return typed
	case []any:
		result := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if row := safeAnyMap(item); len(row) > 0 {
				result = append(result, row)
			}
		}
		return result
	default:
		return nil
	}
}

func stackString(stack *controlplane.Stack, key string) string {
	if stack == nil {
		return ""
	}
	return firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, key), stringFromAnyMap(stack.Config, key))
}

func safeProviderLabel(value string) string {
	value = strings.ToLower(safeLabel(value, 64))
	if strings.Contains(value, "secret") || strings.Contains(value, "token") || strings.Contains(value, "credential") {
		return ""
	}
	for _, r := range value {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._:-", r) {
			return ""
		}
	}
	return value
}

func safeReasonToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) > 96 {
		value = value[:96]
	}
	for _, r := range value {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return ""
		}
	}
	return value
}

func safeState(value, fallback string) string {
	if value = safeReasonToken(value); value != "" {
		return value
	}
	return fallback
}

func safeLabel(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

func inventoryNotFound(reason, message string) *inventoryError {
	return &inventoryError{status: http.StatusNotFound, reasonCode: reason, message: message}
}

func inventoryStoreError(err error) *inventoryError {
	if errors.Is(err, tenantdb.ErrContextMismatch) {
		// The Edge-signed database context names another subject or
		// organization than the tenant this read asks for: a refusal of the
		// caller's reach, never a 5xx store outage.
		return &inventoryError{
			status:     http.StatusForbidden,
			reasonCode: "tenant_context_mismatch",
			message:    "This request cannot reach the named tenant",
			cause:      err,
		}
	}
	if errors.Is(err, controlplane.ErrInventoryProjectionPending) {
		return &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_projection_pending", message: "Inventory projection is still reconciling", cause: err}
	}
	return &inventoryError{status: http.StatusInternalServerError, reasonCode: "inventory_store_unavailable", message: "Inventory unavailable", cause: err}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
