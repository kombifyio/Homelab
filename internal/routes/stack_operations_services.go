//nolint:goconst
package routes

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// The catalog ID chooses the application's entry page; the logo draws its card.
type stackOperationCatalog struct {
	ID   string           `json:"id"`
	Logo *appcatalog.Logo `json:"logo,omitempty"`
}

type stackOperationService struct {
	ID             string         `json:"id,omitempty"`
	Name           string         `json:"name"`
	DisplayName    string         `json:"display_name"`
	Type           string         `json:"type"`
	Status         string         `json:"status"`
	URL            string         `json:"url,omitempty"`
	Port           int            `json:"port,omitempty"`
	TargetServer   string         `json:"target_server,omitempty"`
	TargetServerID string         `json:"target_server_id,omitempty"`
	DesiredState   string         `json:"desired_state,omitempty"`
	ObservedState  string         `json:"observed_state,omitempty"`
	Access         map[string]any `json:"access,omitempty"`
	AllowedActions []string       `json:"allowed_actions,omitempty"`
	// Ownership and catalog identity are only available from the runtime projection.
	ManagementState string                 `json:"management_state,omitempty"`
	Catalog         *stackOperationCatalog `json:"catalog,omitempty"`
	// HostUnit marks a unit of the server's operating system (apparmor.service)
	// that is no app of the homelab. The server's Services tab keeps it out of
	// the person's list and shows it only in the technical block.
	HostUnit bool `json:"host_unit,omitempty"`
}

// serviceIsHostUnit is true for a systemd unit of the server itself: one that
// belongs to no application, observed or declared.
func serviceIsHostUnit(row controlplane.ServiceRuntime) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(row.ServiceKey)), "systemd/") &&
		resolveServiceApplication(row).Key == appcatalog.SystemKey
}

func (h stackOperationsRouteHandlers) operationServicesFromStoreWithReads(ctx context.Context, tenantID string, stack *controlplane.Stack, servers []stackOperationServer, reads *stackOperationReads) []stackOperationService {
	if stack == nil {
		return []stackOperationService{}
	}
	services := h.operationServicesFromRuntimeRegistryWithReads(ctx, tenantID, stack.ID, servers, reads)
	if len(servers) == 0 {
		return dedupeServices(services)
	}
	if len(services) == 0 {
		services, _ = h.operationServicesFromRegistryWithReads(ctx, tenantID, stack.ID, servers, reads)
	}
	if len(services) == 0 {
		services = operationServicesFromRuntimeSummary(stack, servers)
	}
	if len(services) == 0 {
		var outputs map[string]any
		if reads != nil && reads.tenantID == tenantID {
			outputs = stackKitOutputsFromJobs(reads.jobs(ctx, h, stack.ID))
		} else {
			outputs = stackKitOutputsFromLatestDeployJob(ctx, h.jobStore, tenantID, stack.ID)
		}
		services = operationServicesFromStackKitOutputs(outputs, servers)
	}
	return dedupeServices(services)
}

func (h stackOperationsRouteHandlers) operationServicesFromRuntimeRegistryWithReads(ctx context.Context, tenantID, stackID string, servers []stackOperationServer, reads *stackOperationReads) []stackOperationService {
	if h.serviceStore == nil {
		return nil
	}
	rows, err := reads.listServiceRuntimes(ctx, h, tenantID, stackID)
	if err != nil || len(rows) == 0 {
		return nil
	}
	serverRows := map[string]*controlplane.ServerRuntime{}
	if h.serverStore != nil {
		if runtimes, listErr := reads.listServerRuntimes(ctx, h, tenantID, stackID); listErr == nil {
			for i := range runtimes {
				serverRows[runtimes[i].ID] = &runtimes[i]
				if runtimes[i].NodeID != "" {
					serverRows[runtimes[i].NodeID] = &runtimes[i]
				}
			}
		}
	}
	serverNames := make(map[string]string, len(servers))
	for _, server := range servers {
		if _, exists := serverNames[server.ID]; !exists {
			serverNames[server.ID] = firstNonEmptyString(server.Hostname, server.ID)
		}
	}
	rows = projectDeclaredServiceControls(rows, serverRows)
	projector := serviceRuntimeHandlers{now: func() time.Time { return time.Now().UTC() }, commandChannelUnsupported: h.commandChannelUnsupported}
	result := make([]stackOperationService, 0, len(rows))
	for _, row := range rows {
		if serviceLeftOutOfLists(row) {
			continue
		}
		server := serverRows[row.ServerID]
		if serviceregistry.NormalizePlacement(row.ServerID, row.Placement).TargetKind == serviceregistry.TargetKindServer &&
			(server == nil || controlplane.ServerHiddenFromCurrentInventory(*server)) {
			continue
		}
		projected := projector.response(row, server)
		var catalog *stackOperationCatalog
		if projected.Catalog != nil && projected.Catalog.ID != "" {
			catalog = &stackOperationCatalog{ID: projected.Catalog.ID, Logo: projected.Catalog.Logo}
		}
		targetName := row.ServerID
		if name, ok := serverNames[row.ServerID]; ok {
			targetName = name
		}
		result = append(result, stackOperationService{
			ID: row.ID, Name: normalizeServiceKey(row.ServiceKey), DisplayName: row.Name,
			Type:   firstNonEmptyString(stringFromAnyMap(row.Metadata, "type"), canonicalServiceType(row.ServiceKey)),
			Status: projected.Health.State, URL: stringFromAnyMap(projected.Access, serviceAccessURLKey),
			Port: intFromAnyMap(row.Metadata, "port"), TargetServer: targetName, TargetServerID: row.ServerID,
			DesiredState: projected.DesiredState, ObservedState: projected.ObservedState,
			ManagementState: projected.ManagementState, Catalog: catalog,
			Access: projected.Access, AllowedActions: projected.AllowedActions,
			HostUnit: serviceIsHostUnit(row),
		})
	}
	return result
}

// operationServicesFromRegistryWithReads is the source adapter shared by the Store and
// legacy projections. Source precedence, sorting, deduplication and fallback
// remain caller-specific because their public contracts intentionally differ.
func (h stackOperationsRouteHandlers) operationServicesFromRegistryWithReads(ctx context.Context, tenantID, stackID string, servers []stackOperationServer, reads *stackOperationReads) ([]stackOperationService, bool) {
	if h.registryStore == nil {
		return nil, false
	}
	rows, err := reads.listRegistryServices(ctx, h, tenantID, stackID)
	if err != nil || len(rows) == 0 {
		return nil, false
	}
	nodesByID := map[string]controlplane.Node{}
	if nodes, nodeErr := h.registryStore.ListNodesByStack(ctx, tenantID, stackID); nodeErr == nil {
		for _, node := range nodes {
			nodesByID[node.ID] = node
		}
	}
	services := make([]stackOperationService, 0, len(rows))
	for _, row := range rows {
		services = append(services, operationServiceFromControlPlane(row, nodesByID[row.NodeID], servers))
	}
	return services, true
}

func operationServiceFromControlPlane(service controlplane.Service, node controlplane.Node, servers []stackOperationServer) stackOperationService {
	name := normalizeServiceKey(firstNonEmptyString(service.ServiceKey, service.Name, service.ID))
	targetServer := firstNonEmptyString(node.Name, node.WorkerID, node.ID, service.NodeID)
	targetServerID := firstNonEmptyString(matchingServerID(targetServer, servers), node.ID, node.WorkerID, service.NodeID)
	status := firstNonEmptyString(service.Status, registryUnknownStatus)
	serviceURL := service.URL
	if service.Source == stackKitOutputKey {
		// Persisted action output is useful provenance, but it is not a live
		// observation and must not become a green dashboard service.
		status = registryUnknownStatus
		serviceURL = ""
	}
	if service.Source == stackKitsInventorySource {
		serverFresh := operationServerHasCurrentHeartbeat(servers, targetServerID)
		observationFresh := operationServiceObservationFresh(service, time.Now().UTC())
		if !serverFresh || !observationFresh {
			// The inventory is historical once either its own observation or the
			// agent heartbeat expires. Keep metadata visible, but remove access.
			status = registryUnknownStatus
			serviceURL = ""
		}
	}
	return stackOperationService{
		ID:             service.ID,
		Name:           name,
		DisplayName:    firstNonEmptyString(stringFromAnyMap(service.Metadata, "display_name"), canonicalServiceDisplayName(name), name),
		Type:           firstNonEmptyString(stringFromAnyMap(service.Metadata, "type"), canonicalServiceType(name)),
		Status:         status,
		URL:            serviceURL,
		Port:           intFromAnyMap(service.Metadata, "port"),
		TargetServer:   targetServer,
		TargetServerID: targetServerID,
	}
}

func operationServiceObservationFresh(service controlplane.Service, now time.Time) bool {
	observedAt, err := time.Parse(time.RFC3339Nano, stringFromAnyMap(service.Metadata, "observed_at"))
	if err != nil {
		return false
	}
	age := now.Sub(observedAt.UTC())
	return age >= -30*time.Second && age <= runtimehealth.FreshHeartbeatWindow
}

func operationServerHasCurrentHeartbeat(servers []stackOperationServer, serverID string) bool {
	for _, server := range servers {
		if server.ID != serverID && server.AgentID != serverID {
			continue
		}
		switch server.Health.State {
		case string(runtimehealth.ServerHealthy), string(runtimehealth.ServerDegraded):
			return true
		default:
			return false
		}
	}
	return false
}

func operationServicesFromRuntimeSummary(stack *controlplane.Stack, servers []stackOperationServer) []stackOperationService {
	if stack == nil {
		return []stackOperationService{}
	}
	outputs, ok := mapFromJSONAny(stack.RuntimeSummary["stackkit_outputs"])
	if !ok {
		outputs, ok = mapFromJSONAny(stack.RuntimeSummary["outputs"])
	}
	if !ok {
		return []stackOperationService{}
	}
	return operationServicesFromStackKitOutputs(outputs, servers)
}

func operationServicesFromStackKitOutputs(outputs map[string]any, servers []stackOperationServer) []stackOperationService {
	items := stackKitServiceOutputItems(outputs)
	if len(items) == 0 {
		return []stackOperationService{}
	}
	services := make([]stackOperationService, 0, len(items))
	for _, item := range items {
		name := normalizeServiceKey(firstNonEmptyString(stringFromAnyMap(item, "name"), stringFromAnyMap(item, "service_key"), stringFromAnyMap(item, "key")))
		if name == "" {
			continue
		}
		target := firstNonEmptyString(stringFromAnyMap(item, "target_server"), stringFromAnyMap(item, "server"), stringFromAnyMap(item, "node"), stringFromAnyMap(item, "node_id"))
		targetServerID := firstNonEmptyString(stringFromAnyMap(item, "target_server_id"), matchingServerID(target, servers))
		if target == "" && targetServerID == "" && len(servers) == 1 {
			target = servers[0].Hostname
			targetServerID = servers[0].ID
		}
		now := time.Now().UTC()
		services = append(services, stackOperationService{
			ID:          firstNonEmptyString(stringFromAnyMap(item, "id"), name),
			Name:        name,
			DisplayName: firstNonEmptyString(stringFromAnyMap(item, "display_name"), canonicalServiceDisplayName(name), name),
			Type:        firstNonEmptyString(stringFromAnyMap(item, "type"), canonicalServiceType(name)),
			// Ordinary StackKits action output remains unknown. A versioned
			// runtime observation is explicitly measured evidence and is only
			// accepted while fresh.
			Status:         stackKitObservedServiceStatus(item, now),
			URL:            stackKitObservedServiceURL(item, now),
			Port:           intFromAnyMap(item, "port"),
			TargetServer:   target,
			TargetServerID: targetServerID,
		})
	}
	return services
}

func stackKitServiceOutputItems(outputs map[string]any) []map[string]any {
	if len(outputs) == 0 {
		return nil
	}
	items := make([]map[string]any, 0)
	for _, key := range []string{"services", "service_links", "serviceLinks"} {
		items = append(items, stackKitServiceOutputItemsFromAny(outputs[key])...)
	}
	items = mergeStackKitObservationServiceItems(items, stackKitObservationServiceItems(outputs))
	sort.SliceStable(items, func(i, j int) bool {
		return strings.ToLower(firstNonEmptyString(stringFromAnyMap(items[i], "name"), stringFromAnyMap(items[i], "service_key"), stringFromAnyMap(items[i], "key"))) <
			strings.ToLower(firstNonEmptyString(stringFromAnyMap(items[j], "name"), stringFromAnyMap(items[j], "service_key"), stringFromAnyMap(items[j], "key")))
	})
	return items
}

const (
	stackKitRuntimeObservationV1 = "stackkit.runtime-observation/v1"
	stackKitRuntimeObservationV2 = "stackkit.runtime-observation/v2"
)

// stackKitObservationServiceItems turns the versioned StackKits observation
// into the existing service-output shape. This is intentionally separate from
// generic job output: only the known observation version can affect health.
func stackKitObservationServiceItems(outputs map[string]any) []map[string]any {
	observation, ok := mapFromJSONAny(outputs["observation"])
	version := stringFromAnyMap(observation, "version")
	if !ok || (version != stackKitRuntimeObservationV1 && version != stackKitRuntimeObservationV2) {
		return nil
	}
	observedAt := stringFromAnyMap(observation, "observed_at")
	host, _ := mapFromJSONAny(observation["host"])
	platform, _ := mapFromJSONAny(observation["platform"])
	services := sliceOfMapsFromAny(observation["services"])
	items := make([]map[string]any, 0, len(services))
	for _, service := range services {
		name := firstNonEmptyString(stringFromAnyMap(service, "name"), stringFromAnyMap(service, "service_key"), stringFromAnyMap(service, "key"))
		if name == "" {
			continue
		}
		item := make(map[string]any, len(service)+12)
		for key, value := range service {
			item[key] = value
		}
		item["name"] = name
		item["runtime_observation"] = true
		item["observation_version"] = version
		item["observed_at"] = observedAt
		if reachable, ok := boolValueFromAny(host["reachable"]); ok {
			item["observation_host_reachable"] = reachable
		}
		if dockerReachable, ok := boolValueFromAny(host["docker_reachable"]); ok {
			item["observation_docker_reachable"] = dockerReachable
		}
		if serverID := stringFromAnyMap(platform, "server_id"); serverID != "" {
			item["target_server_id"] = serverID
		}
		if platformAppID := stringFromAnyMap(item, "platform_app_id"); platformAppID != "" {
			item["platform_id"] = platformAppID
		}
		if probe, ok := mapFromJSONAny(item["probe"]); ok {
			if stringFromAnyMap(item, "url") == "" {
				item["url"] = stringFromAnyMap(probe, "url")
			}
			health, _ := mapFromJSONAny(item["health"])
			if health == nil {
				health = map[string]any{}
			}
			if reached, ok := boolValueFromAny(probe["reached"]); ok {
				health["probe_reached"] = reached
			}
			health["probe_status_code"] = probe["status_code"]
			if failureClass := stringFromAnyMap(probe, "failure_class"); failureClass != "" {
				health["probe_failure_class"] = failureClass
			}
			item["health"] = health
		}
		items = append(items, item)
	}
	return items
}

func mergeStackKitObservationServiceItems(items, observations []map[string]any) []map[string]any {
	if len(observations) == 0 {
		return items
	}
	indices := make(map[string]int, len(items))
	for index, item := range items {
		name := normalizeServiceKey(firstNonEmptyString(stringFromAnyMap(item, "name"), stringFromAnyMap(item, "service_key"), stringFromAnyMap(item, "key")))
		if name != "" {
			indices[name] = index
		}
	}
	for _, observation := range observations {
		name := normalizeServiceKey(firstNonEmptyString(stringFromAnyMap(observation, "name"), stringFromAnyMap(observation, "service_key"), stringFromAnyMap(observation, "key")))
		if index, exists := indices[name]; exists {
			merged := make(map[string]any, len(items[index])+len(observation))
			for key, value := range items[index] {
				merged[key] = value
			}
			for key, value := range observation {
				merged[key] = value
			}
			items[index] = merged
			continue
		}
		indices[name] = len(items)
		items = append(items, observation)
	}
	return items
}

func stackKitObservedServiceStatus(item map[string]any, now time.Time) string {
	serverState := stackKitObservationServerState(item, now)
	if serverState != runtimehealth.ServerHealthy && serverState != runtimehealth.ServerDegraded {
		return registryUnknownStatus
	}
	status := strings.ToLower(strings.TrimSpace(stringFromAnyMap(item, "status")))
	switch status {
	case string(runtimehealth.ServiceStarting), string(runtimehealth.ServiceHealthy), string(runtimehealth.ServiceReachable), string(runtimehealth.ServiceUnhealthy), string(runtimehealth.ServiceUnknown):
		if serverState == runtimehealth.ServerDegraded && status == string(runtimehealth.ServiceHealthy) {
			return registryUnknownStatus
		}
		return status
	default:
		return registryUnknownStatus
	}
}

func stackKitObservationServerState(item map[string]any, now time.Time) runtimehealth.ServerState {
	observed, isObservation := boolValueFromAny(item["runtime_observation"])
	version := stringFromAnyMap(item, "observation_version")
	if !isObservation || !observed || (version != stackKitRuntimeObservationV1 && version != stackKitRuntimeObservationV2) {
		return runtimehealth.ServerProvisioned
	}
	observedAt, err := time.Parse(time.RFC3339Nano, stringFromAnyMap(item, "observed_at"))
	if err != nil || observedAt.After(now.Add(time.Minute)) {
		return runtimehealth.ServerProvisioned
	}
	observedState := ""
	if stackKitObservationReachabilityDegraded(item) {
		observedState = string(runtimehealth.ServerDegraded)
	}
	return runtimehealth.DeriveServerState(runtimehealth.ServerInput{Now: now, HeartbeatAt: &observedAt, ObservedState: observedState})
}

func stackKitObservationReachabilityDegraded(item map[string]any) bool {
	for _, key := range []string{"observation_host_reachable", "observation_docker_reachable"} {
		if reachable, ok := boolValueFromAny(item[key]); ok && !reachable {
			return true
		}
	}
	return false
}

func stackKitServiceOutputItemsFromAny(value any) []map[string]any {
	if items := sliceOfMapsFromAny(value); len(items) > 0 {
		return items
	}
	mapped, ok := mapFromJSONAny(value)
	if !ok {
		return nil
	}
	if looksLikeStackKitOutputServiceItem(mapped) {
		return []map[string]any{mapped}
	}
	items := make([]map[string]any, 0, len(mapped))
	for key, value := range mapped {
		name := normalizeServiceKey(key)
		switch typed := value.(type) {
		case string:
			items = append(items, map[string]any{"name": name, "url": typed})
		case bool:
			if typed {
				items = append(items, map[string]any{"name": name})
			}
		default:
			item, ok := mapFromJSONAny(typed)
			if !ok {
				continue
			}
			if firstNonEmptyString(stringFromAnyMap(item, "name"), stringFromAnyMap(item, "service_key"), stringFromAnyMap(item, "key")) == "" {
				item["name"] = name
			}
			items = append(items, item)
		}
	}
	return items
}

func looksLikeStackKitOutputServiceItem(item map[string]any) bool {
	for _, key := range []string{"name", "service_key", "key", "service", "url", "service_url", "public_url", "href", "endpoint"} {
		if _, ok := item[key]; ok {
			return true
		}
	}
	return false
}

func serviceURLFromStackKitOutput(item map[string]any) string {
	return firstNonEmptyString(
		stringFromAnyMap(item, "url"),
		stringFromAnyMap(item, "service_url"),
		stringFromAnyMap(item, "public_url"),
		stringFromAnyMap(item, "href"),
		stringFromAnyMap(item, "endpoint"),
	)
}

func stackKitObservedServiceURL(item map[string]any, now time.Time) string {
	serverState := stackKitObservationServerState(item, now)
	if serverState != runtimehealth.ServerHealthy && serverState != runtimehealth.ServerDegraded {
		return ""
	}
	return serviceURLFromStackKitOutput(item)
}

func stackKitOutputsFromLatestDeployJob(ctx context.Context, store controlplane.JobStore, tenantID, stackID string) map[string]any {
	if store == nil {
		return nil
	}
	jobs, err := store.ListJobsByStack(ctx, tenantID, stackID, controlplane.RegistryPageJobLimit)
	if err != nil {
		return nil
	}
	return stackKitOutputsFromJobs(jobs)
}

func stackKitOutputsFromJobs(jobs []controlplane.Job) map[string]any {
	for _, job := range jobs {
		if job.Type != "deploy" || job.State != "completed" {
			continue
		}
		outputs, ok := mapFromJSONAny(job.Result["stackkit_outputs"])
		if ok {
			return outputs
		}
	}
	return nil
}

func sliceOfMapsFromAny(value any) []map[string]any {
	switch raw := value.(type) {
	case []map[string]any:
		return raw
	case []any:
		out := make([]map[string]any, 0, len(raw))
		for _, item := range raw {
			if mapped, ok := mapFromJSONAny(item); ok {
				out = append(out, mapped)
			}
		}
		return out
	default:
		return []map[string]any{}
	}
}

// fallbackStackServices and the hardcoded demo list were removed: when no
// services are registered for a stack, the operations endpoint now returns an
// empty list so the UI shows an honest empty state instead of five "unknown"
// services that look like a half-broken deployment. See the stack creation
// honesty fix in 2026-05-20.

func normalizeServiceKey(value string) string {
	key := strings.ToLower(strings.TrimSpace(value))
	key = strings.ReplaceAll(key, "-", "_")
	switch key {
	case "pocketid", "pocket_id", "pocketbase_identity", "identity":
		return "pocket_id"
	default:
		return key
	}
}

func canonicalServiceDisplayName(key string) string {
	switch normalizeServiceKey(key) {
	case "pocket_id":
		return "Pocket ID"
	case "pocketbase":
		return "PocketBase"
	case "traefik":
		return "Traefik"
	case "monitoring":
		return "Monitoring"
	case "vaultwarden":
		return "Vaultwarden"
	case "immich":
		return "Immich"
	default:
		if strings.TrimSpace(key) == "" {
			return "Service"
		}
		return titleWords(strings.ReplaceAll(key, "_", " "))
	}
}

func titleWords(value string) string {
	words := strings.Fields(value)
	for i, word := range words {
		if word == "" {
			continue
		}
		if len(word) == 1 {
			words[i] = strings.ToUpper(word)
			continue
		}
		words[i] = strings.ToUpper(word[:1]) + strings.ToLower(word[1:])
	}
	if len(words) == 0 {
		return "Service"
	}
	return strings.Join(words, " ")
}

func canonicalServiceType(key string) string {
	switch normalizeServiceKey(key) {
	case "pocket_id":
		return "identity"
	case "tinyauth":
		return "auth"
	case "traefik":
		return "ingress"
	case "monitoring", "uptime", "uptime_kuma":
		return "monitoring"
	case "coolify":
		return "paas"
	case "vaultwarden":
		return "secrets"
	case "immich":
		return "media"
	default:
		return "custom"
	}
}

func dedupeServices(services []stackOperationService) []stackOperationService {
	seen := map[string]bool{}
	out := make([]stackOperationService, 0, len(services))
	for _, service := range services {
		key := normalizeServiceKey(service.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, service)
	}
	return out
}

func servicesForServer(services []stackOperationService, server stackOperationServer) []stackOperationService {
	out := []stackOperationService{}
	for _, service := range services {
		if service.TargetServerID == server.ID || strings.EqualFold(service.TargetServer, server.Hostname) {
			out = append(out, service)
		}
	}
	return out
}

func matchingServerID(nodeName string, servers []stackOperationServer) string {
	for _, server := range servers {
		if strings.EqualFold(nodeName, server.Hostname) || strings.EqualFold(nodeName, server.ID) {
			return server.ID
		}
	}
	return ""
}
