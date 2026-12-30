package routes

import (
	"errors"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"net/http"
	"strings"
	"time"
)

// serviceTerminalEligibilityKey holds a service runtime row's terminal
// eligibility evidence (design 9.5).
const serviceTerminalEligibilityKey = "terminal_eligibility"

// inventoryTerminalEligibility is the terminal evidence of one reported
// service: the executor's verdict for the container the row names, matched by
// the container name a terminal opens by. It is as fresh as the row's own
// inventory observation, which it is part of: the Guard's material digest
// covers it, so an unchanged inventory that is only touched keeps it current.
// A row whose measured container ID differs from the verdict's names another
// container and gets none, and so does a row without a container.
func inventoryTerminalEligibility(svc workerInventoryService, byName map[string]guardbinding.TerminalEligibility) map[string]any {
	name := strings.TrimPrefix(svc.RuntimeIdentity["container_name"], "/")
	entry, ok := byName[name]
	if name == "" || !ok || (svc.ContainerID != "" && svc.ContainerID != entry.ID) {
		return nil
	}
	evidence := map[string]any{"eligible": entry.Eligible}
	if entry.Reason != "" {
		evidence["reason"] = entry.Reason
	}
	return evidence
}

// inventoryServiceSource resolves the provenance of one Guard-reported
// service onto the closed pkg/serviceregistry vocabulary.
//
// An absent provenance stays `stackkits-inventory`. That is not an optimistic
// default: before unmanaged discovery existed, the Guard could only ever report
// services read from a StackKit access manifest, so an agent that says nothing
// is reporting exactly those. Only an agent that explicitly says `observed`
// gets the observed, contract-free projection, and any value outside the
// vocabulary falls closed to `observed` in CanonicalSource rather than claiming
// a contract we cannot prove.
func inventoryServiceSource(svc workerInventoryService) string {
	if strings.TrimSpace(svc.Source) == "" {
		return stackKitsInventorySource
	}
	return serviceregistry.CanonicalSource(svc.Source)
}

// inventoryIdentityObservation reads the identity facts of the reporting
// server from its inventory (homelab authority pointer, ADR-036): the applied
// StackKit's access manifest declares the managed Pocket ID, and the manifest's
// domain is the homelab name its identity origin id.<name> derives from
// (#IdentityOriginV1). A manifest that declares services without Pocket ID is
// the evidence that the server no longer runs it; no manifest, or one that
// declares nothing, is no evidence either way. Discovered containers never
// count, and only a host-key-bound Guard reports identity facts; the store
// takes the server, deployment and homelab bindings from Homelab's own
// records.
func inventoryIdentityObservation(authCtx runtimeAgentAuthContext, req workerInventoryRequest) *controlplane.HomelabIdentityObservation {
	if authCtx.IdentityBinding != controlplane.IdentityBindingHostKey || !req.ManifestObserved {
		return nil
	}
	declared := false
	for _, svc := range req.Services {
		if inventoryServiceSource(svc) != stackKitsInventorySource {
			continue
		}
		declared = true
		if controlplane.IsPocketIDServiceName(svc.Key) || controlplane.IsPocketIDServiceName(svc.Name) {
			origin, ok := controlplane.HomelabIdentityOriginOf(req.Domain)
			if !ok {
				return nil
			}
			return &controlplane.HomelabIdentityObservation{RunsPocketID: true, Origin: origin}
		}
	}
	if declared && req.ManifestServiceCount > 0 {
		return &controlplane.HomelabIdentityObservation{}
	}
	return nil
}

// inventoryServiceDesiredSeed returns the desired state a Guard observation may
// seed while a service aggregate is created. An observed service has no
// declared contract, so it carries no intent at all: seeding `running` for it
// would make drift comparison report against a target nobody ever declared.
func inventoryServiceDesiredSeed(svc workerInventoryService, source string) string {
	if !serviceregistry.DesiredStateApplicable(serviceregistry.ManagementStateForSource(source)) {
		return ""
	}
	return firstNonEmpty(svc.DesiredState, registryStatusRunning)
}

func (h workerRouteHandlers) reconcileInventoryRegistryServicesWithExisting(
	e *httpx.Event,
	worker controlplane.Worker,
	nodeID string,
	observed map[string]bool,
	existing []controlplane.Service,
	hasExisting bool,
) error {
	if h.registryStore == nil || strings.TrimSpace(worker.StackID) == "" || strings.TrimSpace(nodeID) == "" {
		return nil
	}
	if !hasExisting {
		var err error
		existing, err = h.registryStore.ListServicesByStack(e.Request.Context(), worker.TenantID, worker.StackID)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to reconcile service inventory", nil)
		}
	}
	for _, service := range existing {
		if service.Source != stackKitsInventorySource || observed[service.ID] || registryServiceActiveMigrationState(service) != "" {
			continue
		}
		belongsToServer := service.NodeID == nodeID ||
			stringFromAnyMap(service.Metadata, "target_server") == nodeID ||
			stringFromAnyMap(service.Metadata, workerInventoryRuntimeAgentIDKey) == worker.ID
		if !belongsToServer {
			continue
		}
		if err := h.registryStore.DeleteService(e.Request.Context(), worker.TenantID, service.ID); err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to remove missing service inventory", nil)
		}
	}
	return nil
}

func (h workerRouteHandlers) upsertInventoryRIL(e *httpx.Event, worker controlplane.Worker, nodeID string, req workerInventoryRequest, now time.Time) error {
	if h.rilStore == nil {
		return nil
	}
	_, err := h.rilStore.UpsertRILServer(e.Request.Context(), inventoryRILServer(worker, nodeID, req, now))
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update RIL server inventory", nil)
	}
	return nil
}

func inventoryRILServer(worker controlplane.Worker, nodeID string, req workerInventoryRequest, now time.Time) controlplane.RILServer {
	observedState := ""
	for _, svc := range req.Services {
		if inventoryServiceHealthState(svc, runtimehealth.ServerHealthy) == runtimehealth.ServiceUnhealthy && inventoryServiceDegradesHost(svc) {
			observedState = runtimeHealthDegraded
			break
		}
	}
	serverState := runtimehealth.DeriveServerState(runtimehealth.ServerInput{Now: now, HeartbeatAt: &now, ObservedState: observedState})
	runtimeConvergence := runtimeConvergenceMetadata(worker)
	health := map[string]any{
		preCheckStatusField:              string(serverState),
		workerInventoryRuntimeAgentIDKey: worker.ID,
		runtimeLeaseIDKey:                runtimeLeaseIDFromMetadata(worker.Capabilities),
		workerInventoryUptimeSecondsKey:  req.Host.UptimeSeconds,
	}
	if req.Host.CPUPercent != nil {
		health[workerInventoryCPUPercentKey] = *req.Host.CPUPercent
	}
	inventory := map[string]any{
		workerInventoryHostKey:      inventoryHostMap(req.Host),
		registryCollectionServices:  inventoryServices(req.Services),
		workerInventoryChannelsKey:  inventoryChannels(req.Channels),
		workerInventoryEndpointsKey: inventoryEndpoints(req.Endpoints),
		"deployment":                inventoryDeploymentMetadata(req),
	}
	if runtimeConvergence != nil {
		health["runtime_convergence"] = runtimeConvergence
		inventory["runtime_convergence"] = runtimeConvergence
	}
	return controlplane.RILServer{
		ID:         nodeID,
		TenantID:   worker.TenantID,
		InstanceID: worker.InstanceID,
		StackID:    worker.StackID,
		NodeID:     nodeID,
		Name:       firstNonEmpty(req.Hostname, nodeID),
		Status:     string(serverState),
		LastSeenAt: &now,
		Health:     health,
		Inventory:  inventory,
	}
}

// Only a declared, continuously running critical component may turn a
// reachable host yellow. Optional, one-shot and merely observed rows remain
// visible service evidence without redefining host reachability.
func inventoryServiceDegradesHost(svc workerInventoryService) bool {
	return svc.Lifecycle == "daemon" && svc.OperationalImpact == "critical"
}

func inventoryServiceHealthState(svc workerInventoryService, serverState runtimehealth.ServerState) runtimehealth.ServiceState {
	// A proxy can answer for a missing or stopped daemon. Keep its endpoint
	// diagnostics, but only combine them with a measured running container.
	if svc.Lifecycle == "daemon" && inventoryServiceSource(svc) == stackKitsInventorySource &&
		strings.EqualFold(strings.TrimSpace(svc.RuntimeIdentity["kind"]), "docker_compose_service") {
		if svc.ContainerID == "" || svc.PlatformType != "docker" || svc.PlatformID != svc.ContainerID {
			return runtimehealth.ServiceUnknown
		}
		if svc.Status != string(serviceregistry.ObservedRunning) {
			return runtimehealth.DeriveServiceState(serverState, canonicalServiceObservedState(svc.Status), nil, nil)
		}
	}
	endpointHealths := make([]string, 0, len(svc.Endpoints))
	for _, endpoint := range svc.Endpoints {
		endpointHealths = append(endpointHealths, endpoint.Health)
	}
	return runtimehealth.DeriveServiceState(serverState, svc.Status, svc.Health, endpointHealths)
}

func inventoryEndpointCount(req workerInventoryRequest) int {
	count := len(req.Endpoints)
	for _, service := range req.Services {
		count += len(service.Endpoints)
	}
	return count
}
