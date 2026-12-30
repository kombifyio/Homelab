package routes

import (
	"math"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func serviceRegistryRecordFromStore(service controlplane.Service, stack controlplane.Stack, node controlplane.Node) registryService {
	return serviceRegistryRecordFromStoreWithHealth(service, stack, node, controlplane.Worker{}, time.Now().UTC())
}

func serviceRegistryRecordFromStoreWithHealth(service controlplane.Service, stack controlplane.Stack, node controlplane.Node, worker controlplane.Worker, now time.Time) registryService {
	name := normalizeServiceKey(firstNonEmptyString(service.ServiceKey, service.Name, service.ID))
	status := firstNonEmptyString(service.Status, registryUnknownStatus)
	healthState, observedAt, accessFresh := registryStoreServiceHealthState(service, node, worker, now)
	migrationState := registryServiceActiveMigrationState(service)
	if migrationState != "" {
		status = migrationState
	} else {
		switch service.Source {
		case stackKitsInventorySource:
			status = string(healthState)
		case stackKitOutputKey:
			status = registryUnknownStatus
		}
	}
	managementState := registryStoreManagementState(service)
	displayName := firstNonEmptyString(stringFromAnyMap(service.Metadata, "display_name"), canonicalServiceDisplayName(name), name)
	nodeName := firstNonEmptyString(node.Name, node.WorkerID, node.ID, service.NodeID)
	serviceURL := service.URL
	if migrationState != "" || (service.Source == stackKitsInventorySource && !accessFresh) {
		serviceURL = ""
	}
	return registryService{
		ID:              service.ID,
		Name:            name,
		DisplayName:     displayName,
		ApplicationKey:  name,
		ApplicationName: displayName,
		Type:            firstNonEmptyString(stringFromAnyMap(service.Metadata, "type"), canonicalServiceType(name)),
		Status:          status,
		HealthState:     string(healthState),
		ObservedAt:      observedAt,
		ManagementState: managementState,
		MigrationStatus: strings.TrimSpace(service.MigrationStatus),
		PlacementScope:  registryPlacementScopeStack,
		KitDeploymentID: stack.ID,
		StackName:       firstNonEmptyString(stack.Name, stack.ID),
		ServerID:        firstNonEmptyString(node.ID, service.NodeID),
		ServerName:      nodeName,
		Port:            intFromAnyMap(service.Metadata, "port"),
		URL:             serviceURL,
	}
}

func registryStoreServiceHealthState(service controlplane.Service, node controlplane.Node, worker controlplane.Worker, now time.Time) (runtimehealth.ServiceState, string, bool) {
	if service.Source != stackKitsInventorySource {
		return runtimehealth.ServiceUnknown, "", false
	}
	observedAtRaw := stringFromAnyMap(service.Metadata, "observed_at")
	observedAt, observedErr := time.Parse(time.RFC3339Nano, observedAtRaw)
	observationAge := now.Sub(observedAt.UTC())
	observationFresh := observedErr == nil && observationAge >= -30*time.Second && observationAge <= runtimehealth.FreshHeartbeatWindow
	if !observationFresh {
		return runtimehealth.ServiceUnknown, observedAtRaw, false
	}
	serverState := runtimehealth.DeriveServerState(runtimehealth.ServerInput{
		Now:           now,
		HeartbeatAt:   worker.LastSeenAt,
		ObservedState: firstNonEmptyString(stringFromAnyMap(node.Metadata, "health_state"), node.Status),
	})
	if serverState != runtimehealth.ServerHealthy && serverState != runtimehealth.ServerDegraded {
		return runtimehealth.ServiceUnknown, observedAtRaw, false
	}
	health, _ := service.Metadata["health"].(map[string]any)
	endpointHealths := []string{}
	for _, endpoint := range sliceOfMapsFromAny(service.Metadata["endpoints"]) {
		endpointHealths = append(endpointHealths, stringFromAnyMap(endpoint, "health"))
	}
	return runtimehealth.DeriveServiceState(serverState, firstNonEmptyString(stringFromAnyMap(service.Metadata, "reported_status"), service.Status), health, endpointHealths), observedAtRaw, true
}

func registryServicesFromStackKitOutputs(outputs map[string]any, stack controlplane.Stack, servers []registryServer) []registryService {
	items := stackKitServiceOutputItems(outputs)
	if len(items) == 0 {
		return []registryService{}
	}
	services := make([]registryService, 0, len(items))
	for _, item := range items {
		name := normalizeServiceKey(firstNonEmptyString(stringFromAnyMap(item, "name"), stringFromAnyMap(item, "service_key"), stringFromAnyMap(item, "key")))
		if name == "" {
			continue
		}
		server := registryServerForStackKitOutput(item, servers)
		displayName := firstNonEmptyString(stringFromAnyMap(item, "display_name"), canonicalServiceDisplayName(name), name)
		// Generic StackKits job output is never health. The only exception is
		// the explicit, fresh, versioned runtime observation normalized by
		// stackKitServiceOutputItems.
		now := time.Now().UTC()
		status := stackKitObservedServiceStatus(item, now)
		// StackKit job output is by construction a rollout of ours, so its
		// ownership comes from the same source rule the aggregate applies.
		services = append(services, registryService{
			ID:               firstNonEmptyString(stringFromAnyMap(item, "id"), stack.ID+":"+name),
			Name:             name,
			DisplayName:      displayName,
			ApplicationKey:   name,
			ApplicationName:  displayName,
			Type:             firstNonEmptyString(stringFromAnyMap(item, "type"), canonicalServiceType(name)),
			Status:           status,
			HealthState:      status,
			ObservedAt:       stringFromAnyMap(item, "observed_at"),
			ManagementState:  stackKitOutputManagementState,
			MigrationStatus:  strings.TrimSpace(stringFromAnyMap(item, "migration_status")),
			PlacementScope:   registryPlacementScopeStack,
			KitDeploymentID:  stack.ID,
			StackName:        firstNonEmptyString(stack.Name, stack.ID),
			ServerID:         server.ID,
			ServerName:       firstNonEmptyString(server.Name, server.Hostname),
			Port:             intFromAnyMap(item, "port"),
			URL:              stackKitObservedServiceURL(item, now),
			EnvironmentClass: server.EnvironmentClass,
		})
	}
	// A name alone cannot identify two placements. Keep old stack:name IDs
	// where unambiguous and use the existing server-bound identity otherwise.
	counts := make(map[string]int, len(services))
	for _, service := range services {
		counts[service.ID]++
	}
	for i := range services {
		if counts[services[i].ID] > 1 && services[i].ServerID != "" {
			services[i].ID = runtimeidentity.ServiceID(stack.ID, services[i].ServerID, services[i].Name, "default")
		}
	}
	return services
}

func registryServerForStackKitOutput(item map[string]any, servers []registryServer) registryServer {
	target := firstNonEmptyString(stringFromAnyMap(item, "target_server"), stringFromAnyMap(item, "target_server_id"), stringFromAnyMap(item, "server"), stringFromAnyMap(item, "node"), stringFromAnyMap(item, "node_id"))
	for _, server := range servers {
		if strings.EqualFold(target, server.ID) || strings.EqualFold(target, server.Name) || strings.EqualFold(target, server.Hostname) || strings.EqualFold(target, server.WorkerID) {
			return server
		}
	}
	if len(servers) == 1 && target == "" {
		return servers[0]
	}
	return registryServer{}
}

func stringFromAnyMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	switch value := values[key].(type) {
	case string:
		return strings.TrimSpace(value)
	case []byte:
		return strings.TrimSpace(string(value))
	default:
		return ""
	}
}

func intFromAnyMap(values map[string]any, key string) int {
	if values == nil {
		return 0
	}
	switch value := values[key].(type) {
	case int:
		return value
	case int8:
		return int(value)
	case int16:
		return int(value)
	case int32:
		return int(value)
	case int64:
		return int(value)
	case uint:
		return int(value)
	case uint8:
		return int(value)
	case uint16:
		return int(value)
	case uint32:
		return int(value)
	case uint64:
		if value > uint64(math.MaxInt) {
			return math.MaxInt
		}
		return int(value) // #nosec G115 -- value is clamped to the platform int range above.
	case float32:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func registryServiceCatalog() []registryCatalogService {
	catalog := []registryCatalogService{
		{ID: registryServicePocketID, DisplayName: "Pocket ID", Type: registryServiceTypeAuth, Description: "Identity head for StackKit login and owner activation.", Required: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceTraefik, DisplayName: "Traefik", Type: "reverse-proxy", Description: "Ingress and routing layer for StackKit services.", Required: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceMonitor, DisplayName: "Monitoring", Type: registryServiceMonitor, Description: "OTLP collector and service health baseline.", Recommended: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceVault, DisplayName: "Vaultwarden", Type: registryServiceTypeAuth, Description: "Password vault managed by the StackKit gateway.", Recommended: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceImmich, DisplayName: "Immich", Type: "media", Description: "Photo and video service with supporting database/cache services.", Recommended: true, Foundations: []string{registryBaseKit}},
		{ID: registryServiceFiles, DisplayName: "Files", Type: "storage", Description: "File storage service slot for the StackKit storage module.", Foundations: []string{registryBaseKit}},
	}
	for i := range catalog {
		catalog[i].IconURL = appcatalog.IconURL(catalog[i].ID)
	}
	return catalog
}

// registryStoreManagementState is the ONE read of the persisted management
// dimension for store-backed rows. It never recomputes ownership from `source`
// or `status`: the aggregate write boundary resolved that once and persisted it
// (migration 074). An empty value can only come from a row written before that
// migration, and it fails closed to `observed` rather than claiming a contract
// that was never declared.
func registryStoreManagementState(service controlplane.Service) string {
	if strings.TrimSpace(service.ManagementState) == "" {
		return registryObservedState
	}
	return string(serviceregistry.CanonicalManagementState(service.ManagementState))
}

func registryServiceActiveMigrationState(service controlplane.Service) string {
	for _, state := range []string{service.MigrationStatus, service.Status} {
		switch strings.ToLower(strings.TrimSpace(state)) {
		case registryStatusMigrating, registryStatusDeploying, registryStatusPendingVerification:
			return strings.ToLower(strings.TrimSpace(state))
		}
	}
	return ""
}
