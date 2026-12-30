package routes

import (
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardlayout"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
)

func (h workerRouteHandlers) refreshUnchangedInventoryPorts(
	e *httpx.Event,
	authCtx runtimeAgentAuthContext,
	runtimeAgentID string,
	position guardEventPosition,
	touchRes *controlplane.GuardInventoryFreshnessResult,
	nodeID string,
) (bool, error) {
	if h.portObservations == nil || touchRes.InventoryRevision <= 0 {
		return true, nil
	}
	refresher, canRefresh := h.portObservations.(portinventory.ObservationExpiryRefresher)
	if !canRefresh {
		return false, httpx.Success(e, http.StatusOK, map[string]any{
			workerFieldServerID:     nodeID,
			"applied":               false,
			"full_refresh_required": true,
		})
	}
	refreshed, portErr := refresher.RefreshGuardPortsExpiry(e.Request.Context(), portinventory.GuardPortExpiryRefresh{
		TenantID:          authCtx.TenantID,
		RuntimeAgentID:    runtimeAgentID,
		SourceEpoch:       position.Epoch,
		SourceSequence:    position.Sequence,
		InventoryRevision: touchRes.InventoryRevision,
		ObservedAt:        touchRes.ObservedAt,
	})
	if portErr != nil {
		httpx.RecordDependencyFailure(e, "workers.inventory.refresh_ports", portErr)
		return false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to refresh runtime listener evidence", nil)
	}
	if !refreshed {
		return false, httpx.Success(e, http.StatusOK, map[string]any{
			workerFieldServerID:     nodeID,
			"applied":               false,
			"full_refresh_required": true,
		})
	}
	return true, nil
}

func (h workerRouteHandlers) commitWorkerInventory(
	e *httpx.Event,
	authCtx runtimeAgentAuthContext,
	nodeID string,
	req workerInventoryRequest,
	worker *controlplane.Worker,
	observedAt time.Time,
	now time.Time,
) (committedWorkerInventory, bool, error) {
	projection, projectionErr := h.projectServerInventory(e.Request.Context(), *worker, nodeID, authCtx.LeaseID, req, now)
	if projectionErr != nil {
		if errors.Is(projectionErr, controlplane.ErrConflict) {
			// Every distinct admission conflict used to collapse into one opaque
			// message, so a permanently rejected agent looked identical to a
			// benign race. The bounded reason names the failing invariant.
			slog.Warn("guard_inventory_refused", "runtime_agent_id", authCtx.RuntimeAgentID, "stage", "projection", "reason_code", guardInventoryConflictReason(projectionErr))
			return committedWorkerInventory{}, false, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Guard inventory conflicts with the accepted source position", map[string]any{
				walletAuditReasonKey: guardInventoryConflictReason(projectionErr),
			})
		}
		httpx.RecordDependencyFailure(e, "workers.inventory.project_server", projectionErr)
		return committedWorkerInventory{}, false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist canonical server inventory", nil)
	}
	if projection == nil {
		saved, saveErr := h.saveInventoryWorker(e, *worker)
		return committedWorkerInventory{worker: saved, observedAt: observedAt}, saveErr == nil, saveErr
	}
	if projection.ServerEvent == nil || projection.ServerEvent.Server == nil {
		return committedWorkerInventory{}, false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Canonical Guard inventory result is unavailable", nil)
	}
	if !projection.ServerEvent.Applied && !projection.Replayed {
		return committedWorkerInventory{}, false, httpx.Success(e, http.StatusAccepted, map[string]any{
			workerFieldServerID: nodeID, "applied": false,
		})
	}
	inventoryRevision := projection.ServerEvent.Server.InventoryRevision
	if projection.ServerEvent.Inventory != nil {
		inventoryRevision = projection.ServerEvent.Inventory.Revision
	}
	if inventoryRevision <= 0 {
		return committedWorkerInventory{}, false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Canonical server inventory revision is unavailable", nil)
	}
	satelliteStore, ok := h.serverStore.(controlplane.GuardInventorySatelliteStore)
	if !ok {
		return committedWorkerInventory{}, false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Canonical server store does not support fenced inventory satellites", nil)
	}
	canonical := projection.ServerEvent.Server
	if canonical.SourceObservedAt == nil {
		return committedWorkerInventory{}, false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Canonical Guard source timestamp is unavailable", nil)
	}
	satellite, satelliteErr := satelliteStore.ApplyGuardInventorySatellites(e.Request.Context(), controlplane.GuardInventorySatelliteProjection{
		TenantID: canonical.TenantID, ServerID: canonical.ID, Generation: canonical.Generation,
		SourceID: canonical.SourceID, SourceEpoch: canonical.SourceEpoch, SourceSequence: canonical.SourceSequence,
		SourceObservedAt: *canonical.SourceObservedAt, InventoryRevision: inventoryRevision,
		Worker: *worker, RILServer: inventoryRILServer(*worker, nodeID, req, *canonical.SourceObservedAt),
		Identity: inventoryIdentityObservation(authCtx, req),
	})
	if satelliteErr != nil {
		httpx.RecordDependencyFailure(e, "workers.inventory.apply_satellites", satelliteErr)
		return committedWorkerInventory{}, false, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update fenced inventory satellites", nil)
	}
	if satellite == nil || !satellite.Applied {
		return committedWorkerInventory{}, false, httpx.Success(e, http.StatusAccepted, map[string]any{workerFieldServerID: nodeID, "applied": false})
	}
	return committedWorkerInventory{worker: satellite.Worker, observedAt: canonical.SourceObservedAt.UTC(), revision: inventoryRevision}, true, nil
}

func (h workerRouteHandlers) persistInventoryCompatibilityViews(e *httpx.Event, worker controlplane.Worker, nodeID string, req workerInventoryRequest, observedAt time.Time) error {
	if metricErr := h.writeInventoryMetrics(worker, nodeID, req, observedAt); metricErr != nil {
		return metricErr
	}
	if registryErr := h.upsertInventoryRegistry(e, worker, nodeID, req, 0, observedAt); registryErr != nil {
		return registryErr
	}
	return h.upsertInventoryRIL(e, worker, nodeID, req, observedAt)
}

func (h workerRouteHandlers) recordInventoryPorts(
	e *httpx.Event,
	authCtx runtimeAgentAuthContext,
	runtimeAgentID string,
	req workerInventoryRequest,
	position guardEventPosition,
	committed committedWorkerInventory,
) error {
	if h.portObservations == nil || committed.revision <= 0 {
		return nil
	}
	if err := h.portObservations.RecordGuardPorts(e.Request.Context(), portinventory.GuardObservation{
		TenantID: authCtx.TenantID, RuntimeAgentID: runtimeAgentID,
		SourceEpoch: position.Epoch, SourceSequence: position.Sequence,
		InventoryRevision: committed.revision, ObservedAt: committed.observedAt,
		ListenersComplete: req.PortsObserved, OpenPorts: append([]string(nil), req.OpenPorts...),
	}); err != nil {
		httpx.RecordDependencyFailure(e, "workers.inventory.record_ports", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist runtime listener evidence", nil)
	}
	return nil
}

func (req *workerInventoryRequest) normalize(runtimeAgentID string) error {
	req.SourceEpoch = strings.TrimSpace(req.SourceEpoch)
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.StackID = strings.TrimSpace(req.StackID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	req.ServerID = strings.TrimSpace(req.ServerID)
	req.RuntimeAgentID = firstNonEmpty(req.RuntimeAgentID, runtimeAgentID)
	req.Hostname = firstNonEmpty(req.Hostname, req.Host.Hostname)
	req.OS = firstNonEmpty(req.OS, req.Host.OS)
	req.Arch = firstNonEmpty(req.Arch, req.Host.Arch)
	req.AgentVersion = strings.TrimSpace(req.AgentVersion)
	req.StackKit = strings.TrimSpace(req.StackKit)
	req.StackKitVersion = strings.TrimSpace(req.StackKitVersion)
	req.StackKitMode = strings.TrimSpace(req.StackKitMode)
	req.Domain = strings.TrimSpace(req.Domain)
	req.InventoryMaterialDigest = strings.ToLower(strings.TrimSpace(req.InventoryMaterialDigest))
	if !controlplane.IsValidInventoryMaterialDigest(req.InventoryMaterialDigest) {
		req.InventoryMaterialDigest = ""
	}
	if err := normalizeRuntimeConvergence(&req.RuntimeConvergence); err != nil {
		return err
	}
	req.Host.Hostname = firstNonEmpty(req.Host.Hostname, req.Hostname)
	req.Host.OS = firstNonEmpty(req.Host.OS, req.OS)
	req.Host.OSVersion = strings.TrimSpace(req.Host.OSVersion)
	req.Host.Arch = firstNonEmpty(req.Host.Arch, req.Arch)
	req.Host.DockerVersion = strings.TrimSpace(req.Host.DockerVersion)
	if req.Host.Network != nil {
		req.Host.Network.normalize()
	}
	req.Host.Hardware = req.Host.Hardware.Sanitized()
	services := req.Services[:0]
	for i := range req.Services {
		req.Services[i].normalize()
		// Older Guards report their own per-command executor units and the
		// containers of one backup copy; each lives for one command, so keeping
		// them as services grew one row per command on every long-lived server.
		if (req.Services[i].PlatformType == "systemd" && guardlayout.IsExecutorInstance(req.Services[i].Name)) ||
			(req.Services[i].PlatformType == "docker" && serviceregistry.IsHelperContainer(req.Services[i].Name)) {
			if req.Services[i].Source == serviceregistry.SourceObserved && req.DiscoveredServiceCount > 0 {
				req.DiscoveredServiceCount--
			}
			continue
		}
		services = append(services, req.Services[i])
	}
	req.Services = services
	// A malformed terminal fact is dropped whole, never partly kept: the rows
	// then carry no eligibility evidence, which nothing reads as eligible.
	if guardbinding.ValidateTerminalEligibility(req.TerminalEligibility) != nil {
		req.TerminalEligibility = nil
	}
	if len(req.MeasuredAfterCommands) > httpguard.MaxMeasuredAfterCommands ||
		slices.ContainsFunc(req.MeasuredAfterCommands, func(id string) bool { return len(id) > 128 }) {
		req.MeasuredAfterCommands = nil
	}
	for i := range req.Endpoints {
		req.Endpoints[i].normalize()
	}
	for i := range req.Channels {
		req.Channels[i].normalize()
	}
	return nil
}

func (svc *workerInventoryService) normalize() {
	svc.ID = strings.TrimSpace(svc.ID)
	svc.ServiceID = strings.TrimSpace(svc.ServiceID)
	svc.Key = strings.TrimSpace(svc.Key)
	svc.Name = strings.TrimSpace(svc.Name)
	svc.Status = strings.TrimSpace(svc.Status)
	svc.URL = strings.TrimSpace(svc.URL)
	svc.OwnerStack = strings.TrimSpace(svc.OwnerStack)
	svc.TargetServer = strings.TrimSpace(svc.TargetServer)
	svc.Source = strings.ToLower(strings.TrimSpace(svc.Source))
	svc.ContainerID = strings.TrimSpace(svc.ContainerID)
	svc.PlatformID = strings.TrimSpace(svc.PlatformID)
	svc.PlatformType = strings.TrimSpace(svc.PlatformType)
	svc.Image = strings.TrimSpace(svc.Image)
	svc.ImageVersion = strings.TrimSpace(svc.ImageVersion)
	svc.Description = strings.TrimSpace(svc.Description)
	svc.Instance = firstNonEmpty(strings.TrimSpace(svc.Instance), "default")
	svc.StackKit = strings.TrimSpace(svc.StackKit)
	svc.ApplicationKey = strings.ToLower(strings.TrimSpace(svc.ApplicationKey))
	svc.ApplicationDisplayName = strings.TrimSpace(svc.ApplicationDisplayName)
	svc.Role = strings.ToLower(strings.TrimSpace(svc.Role))
	svc.Lifecycle = strings.ToLower(strings.TrimSpace(svc.Lifecycle))
	svc.OperationalImpact = strings.ToLower(strings.TrimSpace(svc.OperationalImpact))
	if bounded := boundedInternalServiceAddress(svc.InternalAddress); bounded == "" && strings.TrimSpace(svc.InternalAddress) != "" {
		// An internal address this read drops names a port nobody can check.
		if relation, ok := svc.ObservedRelations[observedRelationExposesPort]; ok {
			relation.ObservedComplete = false
			svc.ObservedRelations[observedRelationExposesPort] = relation
		}
		svc.InternalAddress = ""
	} else {
		svc.InternalAddress = bounded
	}
	svc.RuntimeIdentity = boundedStringMap(svc.RuntimeIdentity, 16, 128, 1024)
	svc.omitUnstorable()
	svc.Actions = canonicalServiceActions(svc.Actions)
	for i := range svc.Endpoints {
		svc.Endpoints[i].normalize()
	}
}

// omitUnstorable leaves out what a container's own labels supplied and the
// store refuses, so one such text never costs the server its whole report.
func (svc *workerInventoryService) omitUnstorable() {
	texts, omitted := controlplane.SecretFreeLabels(map[string]string{
		"application_display_name": svc.ApplicationDisplayName, "image_version": svc.ImageVersion, "description": svc.Description,
	})
	svc.ApplicationDisplayName, svc.ImageVersion, svc.Description = texts["application_display_name"], texts["image_version"], texts["description"]
	svc.omitted = omitted
	svc.RuntimeIdentity, omitted = controlplane.SecretFreeLabels(svc.RuntimeIdentity)
	svc.omitted = append(svc.omitted, omitted...)
	svc.Labels, omitted = controlplane.SecretFreeLabels(appcatalog.RecognitionLabels(svc.Labels))
	svc.omitted = append(svc.omitted, omitted...)
}

// logOmittedInventoryTexts names what an accepted report left out. Names only:
// a value may hold what the rule keeps out.
func logOmittedInventoryTexts(agentID string, services []workerInventoryService) {
	for _, svc := range services {
		if len(svc.omitted) > 0 {
			slog.Info("guard_inventory_labels_omitted", "runtime_agent_id", agentID, "service", fmt.Sprintf("%.128s", svc.Name), "labels", svc.omitted)
		}
	}
}

func (endpoint *workerInventoryEndpoint) normalize() {
	endpoint.URL = firstNonEmpty(endpoint.URL, endpoint.Address)
	endpoint.Address = firstNonEmpty(endpoint.Address, endpoint.URL)
	endpoint.Visibility = strings.TrimSpace(endpoint.Visibility)
	endpoint.Provenance = strings.TrimSpace(endpoint.Provenance)
	endpoint.Kind = strings.TrimSpace(endpoint.Kind)
	endpoint.Health = strings.TrimSpace(endpoint.Health)
	endpoint.TargetType = strings.TrimSpace(endpoint.TargetType)
	endpoint.RouteID = strings.TrimSpace(endpoint.RouteID)
	endpoint.AccessProfileRef = strings.TrimSpace(endpoint.AccessProfileRef)
}

func (channel *workerInventoryChannel) normalize() {
	channel.Kind = strings.TrimSpace(channel.Kind)
	channel.URL = strings.TrimSpace(channel.URL)
	channel.Status = strings.TrimSpace(channel.Status)
	channel.Provenance = strings.TrimSpace(channel.Provenance)
}
