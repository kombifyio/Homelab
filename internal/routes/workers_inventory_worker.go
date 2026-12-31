package routes

import (
	"errors"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"math"
	"net/http"
	"strings"
	"time"
)

func inventoryWorker(authCtx runtimeAgentAuthContext, req workerInventoryRequest, observedAt time.Time) *controlplane.Worker {
	capabilities := map[string]any{
		workerFieldServerID:              firstNonEmpty(runtimeidentity.LeaseServerID(authCtx.LeaseID), authCtx.ServerID),
		workerInventoryRuntimeAgentIDKey: authCtx.RuntimeAgentID,
		"agent_version":                  req.AgentVersion,
		workerInventoryChannelsKey:       inventoryChannels(req.Channels),
		"service_inventory":              serviceStackKits,
	}
	capabilities = mergeAnyMaps(capabilities, inventoryDeploymentMetadata(req))
	if req.RuntimeConvergence != nil {
		capabilities = mergeAnyMaps(capabilities, map[string]any{"runtime_convergence": runtimeconvergence.Map(*req.RuntimeConvergence)})
	}
	if authCtx.LeaseID != "" {
		capabilities[runtimeLeaseIDKey] = authCtx.LeaseID
	}
	if authCtx.IdentityBinding != "" {
		capabilities[workerCapabilityIdentityBinding] = authCtx.IdentityBinding
	}
	worker := &controlplane.Worker{
		ID:             authCtx.RuntimeAgentID,
		TenantID:       authCtx.TenantID,
		StackID:        authCtx.StackID,
		Hostname:       firstNonEmpty(req.Hostname, req.Hostname, req.ServerID),
		OS:             req.OS,
		Arch:           req.Arch,
		IP:             firstNonEmpty(req.Host.PublicIP, req.Host.PrivateIP, req.Host.LocalIP),
		Status:         monthlyRuntimeEnrollmentStatusPending,
		Approved:       false,
		LastSeenAt:     &observedAt,
		CPUCores:       req.Host.CPUCores,
		RAMMB:          req.Host.RAMMB,
		DiskGB:         req.Host.DiskGB,
		DockerVersion:  req.Host.DockerVersion,
		Type:           "runtime",
		OwnerSubjectID: authCtx.OwnerID,
		Capabilities:   capabilities,
		Resources: map[string]any{
			workerInventoryHostKey:      inventoryHostMap(req.Host),
			workerInventoryEndpointsKey: inventoryEndpoints(req.Endpoints),
			"deployment":                inventoryWorkerDeploymentMetadata(authCtx, req),
		},
	}
	if existing := authCtx.Worker; existing != nil {
		worker.InstanceID = existing.InstanceID
		worker.TokenHash = existing.TokenHash
		worker.IP = firstNonEmpty(worker.IP, existing.IP)
		worker.Provider = existing.Provider
		worker.Tags = existing.Tags
		worker.Status = existing.Status
		worker.Approved = existing.Approved
		worker.ApprovedAt = existing.ApprovedAt
		worker.Capabilities = mergeAnyMaps(existing.Capabilities, worker.Capabilities)
		worker.Resources = mergeAnyMaps(existing.Resources, worker.Resources)
		// A changed network fingerprint is recorded once; the same fingerprint on
		// the next inventory finds the new host facts already stored.
		if move := detectNetworkMove(previousHostFacts(existing), req.Host, observedAt); move != nil {
			worker.Resources = mergeAnyMaps(worker.Resources, map[string]any{workerNetworkMoveKey: move})
		}
	} else {
		// A valid stack-scoped signed token carries the owner's placement
		// approval. An unscoped token must remain pending until /approve.
		worker.Approved = strings.TrimSpace(authCtx.StackID) != ""
	}
	if req.RuntimeConvergence != nil {
		worker.Resources = mergeAnyMaps(worker.Resources, installedStackKitsResources(worker.Resources, *req.RuntimeConvergence))
	}
	if worker.Approved {
		worker.Status = workerRuntimeStatusConnected
		if worker.ApprovedAt == nil {
			worker.ApprovedAt = &observedAt
		}
	} else if !strings.EqualFold(worker.Status, "rejected") {
		worker.Status = monthlyRuntimeEnrollmentStatusPending
	}
	return worker
}

func (h workerRouteHandlers) saveInventoryWorker(e *httpx.Event, worker controlplane.Worker) (*controlplane.Worker, error) {
	if h.wst == nil {
		return nil, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Worker store is required for inventory", nil)
	}
	updated, err := h.wst.UpsertWorkerHeartbeat(e.Request.Context(), worker)
	if err != nil {
		return nil, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update worker inventory", nil)
	}
	return updated, nil
}

func (h workerRouteHandlers) writeInventoryMetrics(worker controlplane.Worker, serverID string, req workerInventoryRequest, now time.Time) error {
	if h.metricWriter == nil {
		return nil
	}
	cpuPercent := math.NaN() // no reading writes no sample
	if req.Host.CPUPercent != nil {
		cpuPercent = *req.Host.CPUPercent
	}
	heartbeat := workerHeartbeatRequest{
		CPUPercent:       cpuPercent,
		MemoryUsedBytes:  req.Host.MemoryUsedBytes,
		MemoryTotalBytes: req.Host.MemoryTotalBytes,
		DiskUsedBytes:    req.Host.DiskUsedBytes,
		DiskTotalBytes:   req.Host.DiskTotalBytes,
		UptimeSeconds:    req.Host.UptimeSeconds,
	}
	if heartbeat.MemoryTotalBytes == 0 && req.Host.RAMMB > 0 {
		heartbeat.MemoryTotalBytes = int64(req.Host.RAMMB) * 1024 * 1024
	}
	if heartbeat.DiskTotalBytes == 0 && req.Host.DiskGB > 0 {
		heartbeat.DiskTotalBytes = int64(req.Host.DiskGB) * 1024 * 1024 * 1024
	}
	samples := workerHeartbeatSamplesFromStore(worker, serverID, heartbeat, now)
	if len(samples) == 0 {
		return nil
	}
	return h.metricWriter.Write(samples)
}

func (h workerRouteHandlers) upsertInventoryRegistry(e *httpx.Event, worker controlplane.Worker, nodeID string, req workerInventoryRequest, inventoryRevision int64, now time.Time) error {
	if h.registryStore == nil {
		return nil
	}
	node, projectedServices := buildInventoryRegistryProjection(worker, nodeID, req, inventoryRevision, now)
	if _, err := h.registryStore.UpsertNode(e.Request.Context(), node); err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update runtime node inventory", nil)
	}
	// Prefetch existing services for the stack in one query instead of N
	// per-service GetService transactions inside the loop, and reuse the list
	// for post-upsert reconciliation.
	var prefetchedStackServices []controlplane.Service
	var existingByID map[string]controlplane.Service
	hasPrefetch := false
	if len(projectedServices) > 1 && strings.TrimSpace(worker.StackID) != "" {
		listed, listErr := h.registryStore.ListServicesByStack(e.Request.Context(), worker.TenantID, worker.StackID)
		if listErr != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to inspect service migration state", nil)
		}
		prefetchedStackServices = listed
		existingByID = make(map[string]controlplane.Service, len(listed))
		for _, svc := range listed {
			existingByID[svc.ID] = svc
		}
		hasPrefetch = true
	}
	observedServiceIDs := make(map[string]bool, len(projectedServices))
	for _, projected := range projectedServices {
		serviceRecord := projected.Legacy
		runtimeRecord := projected.Runtime
		observedServiceIDs[serviceRecord.ID] = true
		migrationState := ""
		var existing *controlplane.Service
		var getErr error
		if hasPrefetch {
			if found, ok := existingByID[serviceRecord.ID]; ok {
				existing = &found
			}
		} else {
			existing, getErr = h.registryStore.GetService(e.Request.Context(), worker.TenantID, serviceRecord.ID)
		}
		if getErr == nil && existing != nil {
			migrationState = registryServiceActiveMigrationState(*existing)
			if migrationState != "" {
				serviceRecord.Status = existing.Status
				serviceRecord.MigrationStatus = existing.MigrationStatus
				serviceRecord.URL = ""
				serviceRecord.Metadata = mergeAnyMaps(existing.Metadata, serviceRecord.Metadata)
				runtimeRecord.Access = serviceAccess(serviceAccessUnavailable, "", "", "migration_in_progress", "")
				runtimeRecord.Metadata = mergeAnyMaps(existing.Metadata, runtimeRecord.Metadata)
			}
		} else if getErr != nil && !errors.Is(getErr, controlplane.ErrNotFound) {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to inspect service migration state", nil)
		}
		savedService, err := h.registryStore.UpsertService(e.Request.Context(), serviceRecord)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update service inventory", nil)
		}
		if runtimeStore, ok := h.registryStore.(controlplane.ServiceRuntimeStore); ok {
			if _, err := runtimeStore.UpsertServiceRuntime(e.Request.Context(), runtimeRecord); err != nil {
				return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update canonical service runtime", nil)
			}
		}
		// ServiceRuntimeStore shares persistence with the legacy registry row in
		// both supported stores. Restore the control-plane workflow state after
		// recording measured health so an inventory sample cannot turn an active
		// migration green or re-enable its link.
		if migrationState != "" && savedService != nil {
			savedService.Status = serviceRecord.Status
			savedService.MigrationStatus = serviceRecord.MigrationStatus
			savedService.URL = ""
			savedService.Metadata = serviceRecord.Metadata
			if _, err := h.registryStore.UpsertService(e.Request.Context(), *savedService); err != nil {
				return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to preserve service migration state", nil)
			}
		}
	}
	// Absence of service evidence is not evidence of absence: a manifest that
	// exists but reports no services (e.g. after a failed or partial apply)
	// must not reconcile observed history away.
	if req.ManifestObserved && len(observedServiceIDs) > 0 {
		if err := h.reconcileInventoryRegistryServicesWithExisting(e, worker, nodeID, observedServiceIDs, prefetchedStackServices, hasPrefetch); err != nil {
			return err
		}
	}
	return nil
}

func buildInventoryRegistryProjection(worker controlplane.Worker, nodeID string, req workerInventoryRequest, inventoryRevision int64, observedAt time.Time) (controlplane.Node, []controlplane.GuardInventoryServiceProjection) {
	serviceStates := make([]runtimehealth.ServiceState, 0, len(req.Services))
	for _, svc := range req.Services {
		serviceStates = append(serviceStates, inventoryServiceHealthState(svc, runtimehealth.ServerHealthy))
	}
	observedHostState := ""
	for index, state := range serviceStates {
		if state == runtimehealth.ServiceUnhealthy && inventoryServiceDegradesHost(req.Services[index]) {
			observedHostState = runtimeHealthDegraded
			break
		}
	}
	serverState := runtimehealth.DeriveServerState(runtimehealth.ServerInput{
		Now:           observedAt,
		HeartbeatAt:   &observedAt,
		ObservedState: observedHostState,
	})
	nodeMetadata := mergeAnyMaps(map[string]any{
		workerInventoryRuntimeAgentIDKey: worker.ID,
		runtimeLeaseIDKey:                runtimeLeaseIDFromMetadata(worker.Capabilities),
		"agent_version":                  req.AgentVersion,
		"inventory_source":               workerInventorySourceGuard,
		"manifest_observed":              req.ManifestObserved,
		"manifest_service_count":         req.ManifestServiceCount,
		// Discovery evidence is projected next to manifest evidence so an empty
		// service list stays readable: it tells the reader whether the Guard's
		// unmanaged probes ran at all on this host.
		"discovery_observed":         req.DiscoveryObserved,
		"discovered_service_count":   req.DiscoveredServiceCount,
		"health_state":               string(serverState),
		workerInventoryObservedAtKey: observedAt.Format(time.RFC3339Nano),
		workerInventoryHostKey:       inventoryHostMap(req.Host),
		workerInventoryChannelsKey:   inventoryChannels(req.Channels),
		workerInventoryEndpointsKey:  inventoryEndpoints(req.Endpoints),
	}, inventoryDeploymentMetadata(req))
	if req.DiscoveryComplete {
		nodeMetadata["discovery_complete"] = true
	}
	if inventoryRevision > 0 {
		nodeMetadata["inventory_revision"] = inventoryRevision
	}
	node := controlplane.Node{
		ID:         nodeID,
		TenantID:   worker.TenantID,
		InstanceID: worker.InstanceID,
		StackID:    worker.StackID,
		WorkerID:   worker.ID,
		Name:       firstNonEmpty(req.Hostname, nodeID),
		Role:       workerRuntimeRole(worker),
		Status:     string(serverState),
		Address:    firstNonEmpty(req.Host.PublicIP, req.Host.PrivateIP, req.Host.LocalIP),
		Metadata:   nodeMetadata,
	}
	projectedServices := make([]controlplane.GuardInventoryServiceProjection, 0, len(req.Services))
	terminalByName := make(map[string]guardbinding.TerminalEligibility, len(req.TerminalEligibility))
	for _, entry := range req.TerminalEligibility {
		terminalByName[entry.Name] = entry
	}
	for index, svc := range req.Services {
		serviceKey := normalizeServiceKey(firstNonEmpty(svc.ServiceID, svc.Key, svc.Name))
		serviceID := runtimeidentity.ServiceID(worker.StackID, nodeID, serviceKey, svc.Instance)
		if serviceID == "" {
			continue
		}
		access := deriveInventoryServiceAccess(svc)
		serviceSource := inventoryServiceSource(svc)
		serviceMetadata := map[string]any{
			workerInventoryRuntimeAgentIDKey: worker.ID,
			runtimeLeaseIDKey:                runtimeLeaseIDFromMetadata(worker.Capabilities),
			workerInventoryObservedAtKey:     observedAt.Format(time.RFC3339Nano),
			"reported_status":                svc.Status,
			"target_server":                  nodeID,
			"container_id":                   svc.ContainerID,
			"platform_id":                    svc.PlatformID,
			"platform_type":                  svc.PlatformType,
			workerInventoryHealthKey:         svc.Health,
			workerInventoryEndpointsKey:      inventoryEndpoints(svc.Endpoints),
			"evidence_ref":                   svc.EvidenceRef,
			"application_key":                svc.ApplicationKey,
			"application_display_name":       svc.ApplicationDisplayName,
			"role":                           svc.Role,
			"lifecycle":                      svc.Lifecycle,
			"operational_impact":             svc.OperationalImpact,
			"internal_address":               svc.InternalAddress,
			"runtime_identity":               svc.RuntimeIdentity,
		}
		if svc.Image != "" {
			serviceMetadata["image"] = svc.Image
		}
		if svc.ImageVersion != "" {
			serviceMetadata["image_version"] = svc.ImageVersion
		}
		if svc.Description != "" {
			serviceMetadata["description"] = svc.Description
		}
		if len(svc.Labels) > 0 {
			serviceMetadata[serviceRecognitionLabelsKey] = svc.Labels
		}
		if fingerprint := boundedFingerprint(svc.Fingerprint); fingerprint != "" {
			serviceMetadata[serviceFingerprintKey] = fingerprint
		}
		if favicon := boundedFavicon(svc.Favicon); favicon != "" {
			serviceMetadata[serviceFaviconKey] = favicon
		}
		// Always written, so a report without relations (an older Guard, a
		// unit no probe reads) replaces what an earlier report stored.
		serviceMetadata[serviceObservedRelationsKey] = inventoryObservedRelations(svc.ObservedRelations)
		if inventoryRevision > 0 {
			serviceMetadata["inventory_revision"] = inventoryRevision
		}
		serviceRecord := controlplane.Service{
			ID:         serviceID,
			TenantID:   worker.TenantID,
			InstanceID: worker.InstanceID,
			StackID:    worker.StackID,
			NodeID:     nodeID,
			ServiceKey: firstNonEmpty(serviceKey, serviceID),
			Name:       firstNonEmpty(svc.Name, svc.Key, svc.ServiceID, serviceID),
			// The legacy status column describes what the runtime is doing, not
			// its health. Health stays on the canonical runtime projection.
			Status:   canonicalServiceObservedState(svc.Status),
			Source:   serviceSource,
			URL:      stringFromAnyMap(access, serviceAccessURLKey),
			Metadata: serviceMetadata,
		}
		runtimeMetadata := mergeAnyMaps(serviceMetadata, map[string]any{
			"reported_service_id": svc.ID, "container_id": svc.ContainerID,
			"platform_id": svc.PlatformID, "platform_type": svc.PlatformType,
		})
		if evidence := inventoryTerminalEligibility(svc, terminalByName); evidence != nil {
			runtimeMetadata[serviceTerminalEligibilityKey] = evidence
		}
		projectedServices = append(projectedServices, controlplane.GuardInventoryServiceProjection{
			Legacy: serviceRecord,
			Runtime: controlplane.ServiceRuntime{
				ID: serviceID, TenantID: worker.TenantID, InstanceID: worker.InstanceID,
				StackID: worker.StackID, ServerID: nodeID, ServiceKey: serviceKey,
				ServiceInstance: svc.Instance, Name: firstNonEmpty(svc.Name, serviceKey),
				DesiredState: inventoryServiceDesiredSeed(svc, serviceSource), ObservedState: canonicalServiceObservedState(svc.Status),
				HealthState: string(serviceStates[index]), ObservedAt: &observedAt,
				StackKitVersion: svc.StackKit, Access: access,
				Capabilities: svc.Actions, Source: serviceSource,
				Metadata: runtimeMetadata,
			},
		})
	}
	return node, projectedServices
}
