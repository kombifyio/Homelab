//nolint:goconst
package routes

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
)

func applyServerInventoryMetadata(server *stackOperationServer, metadata map[string]any, fallbackProvenance string) {
	if server == nil || len(metadata) == 0 {
		return
	}
	host, _ := mapFromJSONAny(metadata["host"])
	deployment, _ := mapFromJSONAny(metadata["deployment"])
	provenance := firstNonEmptyString(
		stringFromAnyMap(metadata, "inventory_source"),
		stringFromAnyMap(metadata, "source"),
		fallbackProvenance,
	)
	server.LeaseID = firstNonEmptyString(server.LeaseID, stringFromAnyMap(metadata, "lease_id"), stringFromAnyMap(metadata, "runtime_lease_id"))
	server.ServerID = firstNonEmptyString(server.ServerID, stringFromAnyMap(metadata, "server_id"))
	if server.ServerID == "" && server.LeaseID != "" {
		server.ServerID = runtimeidentity.LeaseServerID(server.LeaseID)
	}
	server.Hostname = firstNonEmptyString(stringFromAnyMap(host, "hostname"), server.Hostname)
	server.IP = firstServerAddress(
		server.IP,
		stringFromAnyMap(host, "public_ip"),
		stringFromAnyMap(host, "private_ip"),
		stringFromAnyMap(host, "local_ip"),
	)
	server.OS = firstNonEmptyString(stringFromAnyMap(host, "os"), server.OS)
	server.OSVersion = firstNonEmptyString(stringFromAnyMap(host, "os_version"), stringFromAnyMap(metadata, "os_version"), server.OSVersion)
	server.Arch = firstNonEmptyString(stringFromAnyMap(host, "arch"), server.Arch)
	server.HostAddresses = mergeServerAddresses(server.HostAddresses, inventoryServerAddresses(host, server.IP, provenance))

	if server.Capabilities == nil {
		server.Capabilities = map[string]any{}
	}
	// Agent identity and manifest provenance are what make an empty service
	// list explainable. Without them "0 services" on a healthy, connected
	// server is indistinguishable from a broken projection, and the operator
	// has nothing to act on.
	if agentVersion := strings.TrimSpace(stringFromAnyMap(metadata, "agent_version")); agentVersion != "" {
		server.Capabilities["agent_version"] = agentVersion
	}
	for _, key := range []string{"stackkit_manifest_observed", "service_discovery_observed"} {
		if observed, ok := metadata[key].(bool); ok {
			server.Capabilities[key] = observed
		}
	}
	for _, key := range []string{"cpu_cores", "ram_mb", "disk_gb", "memory_total_bytes", "disk_total_bytes"} {
		if value, ok := float64FromAny(host[key]); ok && value > 0 {
			server.Capabilities[key] = value
		}
	}
	if metric := metricFromAnyMaps("%", []string{"cpu_percent"}, host); metric.Status == "ok" {
		server.Health.CPUPercent = metric
	}
	if metric := metricPercentFromInventory(host, nil, []string{"memory_percent"}, "memory_used_bytes", "memory_total_bytes"); metric.Status == "ok" {
		server.Health.MemoryPercent = metric
	}
	if metric := metricPercentFromInventory(host, nil, []string{"disk_percent"}, "disk_used_bytes", "disk_total_bytes"); metric.Status == "ok" {
		server.Health.DiskPercent = metric
	}
	if metric := metricFromAnyMaps("s", []string{"uptime_seconds"}, host); metric.Status == "ok" {
		server.Health.UptimeSeconds = metric
	}

	server.ServiceEndpoints = mergeServerEndpoints(server.ServiceEndpoints, serverEndpointsFromAny(metadata["endpoints"], stackServerEndpoint{
		Source:     provenance,
		ObservedAt: firstNonEmptyString(stringFromAnyMap(metadata, "observed_at"), stringFromAnyMap(metadata, "inventory_observed_at")),
	}))
	server.Domains = mergeUniqueStrings(server.Domains, []string{observedDomain(firstNonEmptyString(
		stringFromAnyMap(metadata, "domain"),
		stringFromAnyMap(deployment, "domain"),
	))})
	server.Domains = mergeUniqueStrings(server.Domains, endpointDomains(server.ServiceEndpoints))

	stackKit := &stackServerStackKit{
		Name:    firstNonEmptyString(stringFromAnyMap(metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit")),
		Version: firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_version"), stringFromAnyMap(deployment, "stackkit_version")),
		Mode:    firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_mode"), stringFromAnyMap(deployment, "stackkit_mode")),
		State:   "observed",
		Sources: []string{provenance},
	}
	if stackKit.Name != "" || stackKit.Version != "" || stackKit.Mode != "" {
		server.StackKit = mergeServerStackKit(stackKit, server.StackKit)
	}
}

// federationLinkAddressPrefix is the internal WireGuard link range (RFC 2544)
// between Home and Cloud servers; it must never surface as a server's address.
var federationLinkAddressPrefix = netip.MustParsePrefix("198.18.0.0/15")

func isFederationLinkAddress(raw string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	return err == nil && federationLinkAddressPrefix.Contains(addr.Unmap())
}

func firstServerAddress(candidates ...string) string {
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && !isFederationLinkAddress(candidate) {
			return candidate
		}
	}
	return ""
}

func inventoryServerAddresses(host map[string]any, primary, provenance string) []stackServerAddress {
	addresses := make([]stackServerAddress, 0, 4)
	for _, item := range []struct{ scope, key string }{
		{scope: "public", key: "public_ip"},
		{scope: "private", key: "private_ip"},
		{scope: "local", key: "local_ip"},
	} {
		if address := stringFromAnyMap(host, item.key); address != "" && !isFederationLinkAddress(address) {
			addresses = append(addresses, stackServerAddress{Address: address, Scope: item.scope, Provenance: provenance})
		}
	}
	if primary = strings.TrimSpace(primary); primary != "" && !isFederationLinkAddress(primary) {
		addresses = append(addresses, stackServerAddress{Address: primary, Scope: "primary", Provenance: provenance})
	}
	return addresses
}

func mergeServerAddresses(primary, fallback []stackServerAddress) []stackServerAddress {
	result := make([]stackServerAddress, 0, len(primary)+len(fallback))
	for _, item := range primary {
		item.Address = strings.TrimSpace(item.Address)
		if item.Address == "" || isFederationLinkAddress(item.Address) {
			continue
		}
		result = append(result, item)
	}
	for _, candidate := range fallback {
		candidate.Address = strings.TrimSpace(candidate.Address)
		if candidate.Address == "" || isFederationLinkAddress(candidate.Address) {
			continue
		}
		matched := false
		for index := range result {
			if !strings.EqualFold(result[index].Address, candidate.Address) {
				continue
			}
			matched = true
			if result[index].Scope == "primary" && candidate.Scope != "" && candidate.Scope != "primary" {
				result[index].Scope = candidate.Scope
			}
			if result[index].Provenance == "" {
				result[index].Provenance = candidate.Provenance
			}
			break
		}
		if !matched {
			result = append(result, candidate)
		}
	}
	return result
}

func serverEndpointsFromAny(value any, defaults stackServerEndpoint) []stackServerEndpoint {
	items := []map[string]any{}
	switch typed := value.(type) {
	case []map[string]any:
		items = typed
	case []any:
		for _, item := range typed {
			if values, ok := mapFromJSONAny(item); ok {
				items = append(items, values)
			}
		}
	case json.RawMessage:
		var decoded any
		if err := json.Unmarshal(typed, &decoded); err == nil {
			return serverEndpointsFromAny(decoded, defaults)
		}
	case []byte:
		var decoded any
		if err := json.Unmarshal(typed, &decoded); err == nil {
			return serverEndpointsFromAny(decoded, defaults)
		}
	}
	result := make([]stackServerEndpoint, 0, len(items))
	for _, item := range items {
		address := firstNonEmptyString(stringFromAnyMap(item, serviceAccessURLKey), stringFromAnyMap(item, "address"))
		parsed, ok := parseServiceURL(address)
		if !ok {
			continue
		}
		endpoint := defaults
		endpoint.URL = parsed.String()
		endpoint.Domain = observedDomain(parsed.Hostname())
		endpoint.Visibility = stringFromAnyMap(item, "visibility")
		endpoint.Health = stringFromAnyMap(item, "health")
		endpoint.Provenance = firstNonEmptyString(stringFromAnyMap(item, "provenance"), endpoint.Provenance)
		result = append(result, endpoint)
	}
	return result
}

func mergeServerEndpoints(primary, fallback []stackServerEndpoint) []stackServerEndpoint {
	result := append([]stackServerEndpoint{}, primary...)
	for _, candidate := range fallback {
		candidate.URL = strings.TrimSpace(candidate.URL)
		if candidate.URL == "" {
			continue
		}
		matched := -1
		for index := range result {
			if strings.EqualFold(result[index].URL, candidate.URL) {
				matched = index
				break
			}
		}
		if matched < 0 {
			result = append(result, candidate)
			continue
		}
		existing := &result[matched]
		existing.ServiceID = firstNonEmptyString(existing.ServiceID, candidate.ServiceID)
		existing.ServiceKey = firstNonEmptyString(existing.ServiceKey, candidate.ServiceKey)
		existing.Name = firstNonEmptyString(existing.Name, candidate.Name)
		existing.Domain = firstNonEmptyString(existing.Domain, candidate.Domain)
		existing.Visibility = firstNonEmptyString(existing.Visibility, candidate.Visibility)
		existing.Health = firstNonEmptyString(existing.Health, candidate.Health)
		existing.Provenance = firstNonEmptyString(existing.Provenance, candidate.Provenance)
		existing.Source = firstNonEmptyString(existing.Source, candidate.Source)
		existing.ObservedAt = firstNonEmptyString(existing.ObservedAt, candidate.ObservedAt)
	}
	return result
}

func endpointDomains(endpoints []stackServerEndpoint) []string {
	result := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		result = append(result, endpoint.Domain)
	}
	return result
}

// withoutBareDomain leaves out a name that only stands above the names that
// answer: nothing answers at the name of a home itself, only at the names of its
// parts, such as base.<home>.
func withoutBareDomain(domains, answering []string) []string {
	return slices.DeleteFunc(slices.Clone(domains), func(domain string) bool {
		return !slices.Contains(answering, domain) && slices.ContainsFunc(answering, func(name string) bool {
			return strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(domain))
		})
	})
}

func observedDomain(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if parsed, ok := parseServiceURL(value); ok {
		value = parsed.Hostname()
	} else if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	value = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	if value == "" || net.ParseIP(value) != nil || strings.ContainsAny(value, `/\\@`) {
		return ""
	}
	return value
}

func mergeUniqueStrings(primary, fallback []string) []string {
	result := make([]string, 0, len(primary)+len(fallback))
	seen := map[string]bool{}
	for _, values := range [][]string{primary, fallback} {
		for _, value := range values {
			value = strings.TrimSpace(value)
			key := strings.ToLower(value)
			if value == "" || seen[key] {
				continue
			}
			seen[key] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func mergeServerStackKit(primary, fallback *stackServerStackKit) *stackServerStackKit {
	if primary == nil && fallback == nil {
		return nil
	}
	if primary == nil {
		copy := *fallback
		copy.Sources = mergeUniqueStrings(nil, fallback.Sources)
		return &copy
	}
	copy := *primary
	copy.Sources = mergeUniqueStrings(nil, primary.Sources)
	if fallback == nil {
		return &copy
	}
	copy.Name = firstNonEmptyString(copy.Name, fallback.Name)
	copy.CatalogRef = firstNonEmptyString(copy.CatalogRef, fallback.CatalogRef)
	copy.Version = firstNonEmptyString(copy.Version, fallback.Version)
	copy.Mode = firstNonEmptyString(copy.Mode, fallback.Mode)
	copy.Context = firstNonEmptyString(copy.Context, fallback.Context)
	copy.PaaS = firstNonEmptyString(copy.PaaS, fallback.PaaS)
	copy.ComputeTier = firstNonEmptyString(copy.ComputeTier, fallback.ComputeTier)
	if copy.State == "" || fallback.State == "observed" {
		copy.State = fallback.State
	}
	copy.Sources = mergeUniqueStrings(copy.Sources, fallback.Sources)
	return &copy
}

func metricPercentFromInventory(primary, fallback map[string]any, directKeys []string, usedKey, totalKey string) stackMetricValue {
	if metric := metricFromAnyMaps("%", directKeys, primary, fallback); metric.Status == "ok" {
		return metric
	}
	for _, values := range []map[string]any{primary, fallback} {
		used, usedOK := float64FromAny(values[usedKey])
		total, totalOK := float64FromAny(values[totalKey])
		if usedOK && totalOK && used >= 0 && total > 0 {
			return metricKnown(math.Round((used/total)*1000)/10, "%")
		}
	}
	return metricUnknown("%")
}

func (h stackOperationsRouteHandlers) enrichOperationServersWithReads(ctx context.Context, tenantID, stackID string, servers []stackOperationServer, reads *stackOperationReads) []stackOperationServer {
	if len(servers) == 0 {
		return servers
	}
	configured := h.configuredStackKitWithReads(ctx, tenantID, stackID, reads)
	for index := range servers {
		servers[index].StackKit = mergeServerStackKit(servers[index].StackKit, configured)
	}
	if h.serviceStore != nil {
		services, err := reads.listServiceRuntimes(ctx, h, tenantID, stackID)
		if err == nil {
			for _, service := range services {
				index := operationServerIndex(servers, service.ServerID)
				if index < 0 {
					continue
				}
				if address := stringFromAnyMap(service.Access, serviceAccessURLKey); address != "" {
					servers[index].ServiceEndpoints = mergeServerEndpoints(servers[index].ServiceEndpoints, serverEndpointsFromAny([]any{map[string]any{
						serviceAccessURLKey: address,
						"visibility":        serviceVisibilityFromAccess(service.Access),
						"health":            service.HealthState,
						"provenance":        service.Source,
					}}, stackServerEndpoint{
						ServiceID: service.ID, ServiceKey: service.ServiceKey, Name: service.Name,
						Source: "service-runtime", ObservedAt: formatOptionalTime(service.ObservedAt),
					}))
				}
				if version := strings.TrimSpace(service.StackKitVersion); version != "" {
					servers[index].StackKit = mergeServerStackKit(&stackServerStackKit{
						Version: version, State: "observed", Sources: []string{"service-runtime"},
					}, servers[index].StackKit)
				}
			}
		}
	}
	if h.registryStore != nil {
		services, err := reads.listRegistryServices(ctx, h, tenantID, stackID)
		if err == nil {
			for _, service := range services {
				index := operationServerIndex(servers, service.NodeID)
				if index < 0 {
					continue
				}
				defaults := stackServerEndpoint{
					ServiceID: service.ID, ServiceKey: service.ServiceKey, Name: service.Name,
					Health: service.Status, Provenance: service.Source, Source: "registry-store",
					ObservedAt: firstNonEmptyString(stringFromAnyMap(service.Metadata, "observed_at"), formatTime(service.UpdatedAt)),
				}
				endpoints := serverEndpointsFromAny(service.Metadata["endpoints"], defaults)
				if service.URL != "" {
					endpoints = mergeServerEndpoints(endpoints, serverEndpointsFromAny([]any{map[string]any{
						serviceAccessURLKey: service.URL,
						"health":            service.Status,
						"provenance":        service.Source,
					}}, defaults))
				}
				servers[index].ServiceEndpoints = mergeServerEndpoints(servers[index].ServiceEndpoints, endpoints)
			}
		}
	}
	for index := range servers {
		answering := endpointDomains(servers[index].ServiceEndpoints)
		servers[index].Domains = mergeUniqueStrings(withoutBareDomain(servers[index].Domains, answering), answering)
		applyServerEndpointFreshness(&servers[index], time.Now().UTC())
	}
	return servers
}

func applyServerEndpointFreshness(server *stackOperationServer, now time.Time) {
	if server == nil {
		return
	}
	serverState := runtimehealth.ServerState(strings.ToLower(strings.TrimSpace(server.Health.State)))
	serverFresh := serverState == runtimehealth.ServerHealthy || serverState == runtimehealth.ServerDegraded
	for index := range server.ServiceEndpoints {
		endpoint := &server.ServiceEndpoints[index]
		if strings.TrimSpace(endpoint.Health) == "" {
			continue
		}
		observedRaw := strings.TrimSpace(endpoint.ObservedAt)
		observedAt, err := time.Parse(time.RFC3339Nano, observedRaw)
		age := now.Sub(observedAt)
		observationFresh := err == nil && age >= -time.Minute && age <= runtimehealth.FreshHeartbeatWindow
		if !serverFresh || !observationFresh {
			endpoint.Health = monitoringStatusUnknown
		}
	}
}

func (h stackOperationsRouteHandlers) configuredStackKitWithReads(ctx context.Context, tenantID, stackID string, reads *stackOperationReads) *stackServerStackKit {
	var stack *controlplane.Stack
	if reads != nil && reads.tenantID == tenantID {
		stack = reads.stack(ctx, h, stackID)
	} else {
		if h.stackStore == nil {
			return nil
		}
		var err error
		stack, err = h.stackStore.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return nil
		}
	}
	if stack == nil {
		return nil
	}
	runtime, config := stack.RuntimeSummary, stack.Config
	runtimeMetadata, _ := mapFromJSONAny(runtime["metadata"])
	configMetadata, _ := mapFromJSONAny(config["metadata"])
	compute, _ := mapFromJSONAny(config["compute"])
	catalogRef := firstNonEmptyString(
		stringFromAnyMap(runtime, "stackkit_catalog_ref"),
		stringFromAnyMap(runtime, "stackkit_foundation"),
		stringFromAnyMap(runtime, "stackkit"),
		stringFromAnyMap(config, "stackkit_catalog_ref"),
		stringFromAnyMap(config, "stackkit_foundation"),
		stringFromAnyMap(config, "stackkit"),
		stringFromAnyMap(config, "kit"),
	)
	if catalogRef != "" {
		catalogRef = normalizeRegistryStackKitFoundation(catalogRef)
	}
	deployment := &stackServerStackKit{
		Name:       catalogRef,
		CatalogRef: catalogRef,
		Mode: firstNonEmptyString(
			stringFromAnyMap(runtime, "stackkit_mode"), stringFromAnyMap(runtimeMetadata, "stackkit_mode"),
			stringFromAnyMap(config, "stackkit_mode"), stringFromAnyMap(configMetadata, "stackkit_mode"),
		),
		Context: firstNonEmptyString(
			stringFromAnyMap(runtime, "context"), stringFromAnyMap(runtimeMetadata, "context"),
			stringFromAnyMap(config, "context"), stringFromAnyMap(configMetadata, "context"),
		),
		PaaS: firstNonEmptyString(
			stringFromAnyMap(runtime, "paas"), stringFromAnyMap(runtimeMetadata, "paas"),
			stringFromAnyMap(config, "paas"), stringFromAnyMap(configMetadata, "paas"),
		),
		ComputeTier: firstNonEmptyString(
			stringFromAnyMap(runtime, "compute_tier"), stringFromAnyMap(runtimeMetadata, "compute_tier"),
			stringFromAnyMap(config, "compute_tier"), stringFromAnyMap(configMetadata, "compute_tier"), stringFromAnyMap(compute, "tier"),
		),
		State:   "configured",
		Sources: []string{"stack-config"},
	}
	if deployment.Name == "" && deployment.Mode == "" && deployment.Context == "" && deployment.PaaS == "" && deployment.ComputeTier == "" {
		return nil
	}
	return deployment
}

func operationServerIndex(servers []stackOperationServer, serverID string) int {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return -1
	}
	for index := range servers {
		if servers[index].ID == serverID || servers[index].AgentID == serverID || stringFromAnyMap(servers[index].Capabilities, "worker_id") == serverID {
			return index
		}
	}
	return -1
}

func serviceVisibilityFromAccess(access map[string]any) string {
	switch stringFromAnyMap(access, serviceAccessModeKey) {
	case serviceAccessDirect, serviceAccessRelay:
		return "public"
	default:
		return ""
	}
}
