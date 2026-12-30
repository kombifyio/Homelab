package routes

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func (h *serviceRuntimeHandlers) responseWithAdmission(ctx context.Context, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, admission func() (*agentpb.StackKitReleasePin, error)) serviceRuntimeResponse {
	if server != nil {
		service.ServerID = server.ID
	}
	placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	observedState, healthState := service.ObservedState, service.HealthState
	reasonCode := ""
	access := sanitizedServiceAccess(service.Access)
	locked := service.MutationLock.Locked()
	allowedActions := serviceRuntimeAllowedActions(service.Capabilities, locked)
	switch placement.TargetKind {
	case serviceregistry.TargetKindServer:
		connection := string(serverregistry.ConnectionOffline)
		if server != nil {
			connection = server.ConnectionState
		}
		if connection != string(serverregistry.ConnectionConnected) && connection != string(serverregistry.ConnectionDegraded) {
			observedState, healthState, reasonCode = monitoringStatusUnknown, monitoringStatusUnknown, "server_connection_"+connection
		}
	case serviceregistry.TargetKindUnknown:
		observedState, healthState, reasonCode = monitoringStatusUnknown, monitoringStatusUnknown, "service_placement_unknown"
		allowedActions = []string{}
	case serviceregistry.TargetKindManagedWorkload:
		// Provider-native controls are not implemented by this release. Preserve
		// measured state but do not advertise server/StackKit actions.
		allowedActions = []string{}
	}
	// What always fails is not offered; action_guard says why.
	withheldByChannel := false
	offerCard := func(allowed bool) bool {
		withheldByChannel = withheldByChannel || (allowed && h.channelUnsupported())
		return allowed && !h.channelUnsupported()
	}
	allowedActions = slices.DeleteFunc(allowedActions, func(action string) bool {
		return serviceActionUsesCard(action) && !offerCard(true)
	})
	// A placement that supports no action at all must still be able to clear an
	// owner guardrail it acquired earlier, otherwise the lock is a trap.
	if locked && !containsString(allowedActions, serviceActionUnfreeze) {
		allowedActions = append(allowedActions, serviceActionUnfreeze)
	}
	adoption := h.adoptionAvailability(ctx, service, server, admission)
	managementState := string(serviceregistry.CanonicalManagementState(service.ManagementState))
	ownApplication := h.ownApplicationProjection(ctx, service, server, observedState)
	versionService := service
	if ownApplication != nil {
		// StackKits runs this container as an own application: it is managed
		// by construction even though the Guard discovered it as a container.
		// Promote before serviceVersionFor so stacked apps are never stamped
		// UpdateMode: "adopt_required" and evaluate update/CVE metadata properly.
		managementState = string(serviceregistry.ManagementManaged)
		versionService.ManagementState = managementState
	}
	version := h.serviceVersionFor(ctx, versionService, server, false)
	// Serve the key and name the application read model actually groups by: an
	// observed row persisted before recognition carries the agent's `system`
	// placeholder, and a row stamped with its StackKit platform project would
	// otherwise name every service of the kit after the kit.
	grouping := resolveServiceApplication(service)
	applicationKey, applicationName := grouping.Key, applicationDisplayName(service, grouping.Key)
	if ownApplication != nil && ownApplication.Name != "" && applicationName == ownApplicationNameOf(service) {
		// Nothing names it but its Compose project, which ends with the node.
		applicationName = ownApplication.Name
	}
	if placement.TargetKind == serviceregistry.TargetKindServer {
		// Advertised from the same rules the endpoints enforce: update runs the
		// stack upgrade, adopt starts the adoption plan of an observed service.
		if offerCard(updateAllowed(service, version, server)) || applicationUpdateAllowed(service, version, server, func() bool {
			return h.catalogDispatches(ctx, service.TenantID, service.StackID, applicationUpdateCatalogOperation)
		}) || h.databaseMoveAllowed(ctx, service, version, server) {
			allowedActions = append(allowedActions, serviceActionUpdate)
		}
		if offerCard(backupAllowed(service, server)) {
			allowedActions = append(allowedActions, serviceActionBackup)
		}
		if (adoption.PreviewAvailable || (adoption.StackIt != nil && adoption.StackIt.Available)) && !locked && serviceregistry.CanonicalManagementState(service.ManagementState) == serviceregistry.ManagementObserved {
			allowedActions = append(allowedActions, serviceActionAdopt)
		}
		allowedActions = slices.DeleteFunc(allowedActions, func(action string) bool {
			return slices.Contains(adoption.WithheldRights, action)
		})
		sort.Strings(allowedActions)
	}
	if reasonCode != "" {
		access = serviceAccess(serviceAccessUnavailable, "", "", reasonCode, "")
	} else if observedState == string(serviceregistry.ObservedRunning) && healthState == string(serviceregistry.HealthUnknown) {
		// Says something about the health only: an app behind the sign-in answers
		// with its sign-in page, so its health stays unmeasured and its address
		// can still be opened.
		reasonCode = "health_not_measured"
	} else if healthState == string(serviceregistry.HealthUnhealthy) {
		reasonCode = addressFailureReason(service)
	}
	placementFreshness := h.placementFreshness(placement, service.ObservedAt)
	provenance := map[string]interface{}{
		"definition_authority": serviceStackKits, "runtime_authority": serviceRuntimeAuthority, "observation_source": service.Source,
	}
	if control := stringFromAnyMap(service.Metadata, serviceControlKey); control != "" {
		provenance[serviceControlKey] = control
		provenance[serviceControlID] = stringFromAnyMap(service.Metadata, serviceControlID)
		provenance["control_scope"] = "application"
		provenance["control_application_key"] = applicationKey
	}
	for _, key := range []string{serviceAddressID, servicePartOf} {
		if other := stringFromAnyMap(service.Metadata, key); other != "" {
			provenance[key] = other
		}
	}
	var actionGuard map[string]any
	if sources := serviceGroupLockSources(service); len(sources) != 0 {
		actionGuard = map[string]any{"reason_code": "application_control_locked", "unlock_required_action": serviceActionUnfreeze, "unlock_service_ids": sources}
	}
	if actionGuard == nil && withheldByChannel {
		actionGuard = map[string]any{inventoryReasonCodeField: reasonCommandChannelUnsupported}
	}
	if counterpart := stringFromAnyMap(service.Metadata, serviceSupersededBy); counterpart != "" {
		provenance[serviceSupersededBy] = counterpart
		allowedActions = []string{}
		if locked {
			allowedActions = append(allowedActions, serviceActionUnfreeze)
		}
	}
	if backfill, _ := service.Metadata["backfill"].(bool); backfill {
		provenance["migration_mode"] = "read_through_backfill"
	}
	return serviceRuntimeResponse{
		ID: service.ID, KitDeploymentID: service.StackID, ServerID: service.ServerID,
		TargetKind: string(placement.TargetKind),
		Placement: serviceRuntimePlacement{
			ProviderID: placement.ProviderID, ManagedTargetRef: placement.ManagedTargetRef,
			ProviderReceiptRef: placement.ProviderReceiptRef, SLAPolicyRef: placement.SLAPolicyRef,
			BackupPolicyRef: placement.BackupPolicyRef, EvidenceRef: placement.EvidenceRef,
			ObservedAt: placement.ObservedAt, Freshness: placementFreshness,
		},
		ServiceKey: service.ServiceKey, ServiceInstance: service.ServiceInstance,
		Name:                   service.Name,
		ApplicationKey:         applicationKey,
		ApplicationDisplayName: applicationName,
		Catalog:                serviceCatalogEntry(service),
		Version:                version,
		PlacementClass:         servicePlacementClass(placement, server),
		Role:                   stringFromAnyMap(service.Metadata, "role"),
		Lifecycle:              stringFromAnyMap(service.Metadata, "lifecycle"),
		OperationalImpact:      stringFromAnyMap(service.Metadata, "operational_impact"),
		InternalAddress:        personServiceAddress(stringFromAnyMap(service.Metadata, "internal_address")),
		RuntimeIdentity:        stringMapFromAny(service.Metadata["runtime_identity"]),
		Adoption:               adoption,
		OwnApplication:         ownApplication,
		ManagementState:        managementState,
		MutationLock:           serviceMutationLockResponse(service.MutationLock),
		DesiredState:           service.DesiredState, ObservedState: observedState,
		Health:          serviceRuntimeHealth{State: healthState, ObservedAt: service.ObservedAt, ReasonCode: reasonCode},
		StackKitVersion: service.StackKitVersion, Access: access,
		AllowedActions: allowedActions, Source: service.Source,
		InventoryRevision: metadataInt64(service.Metadata, "inventory_revision"),
		EvidenceRef:       stringFromAnyMap(service.Metadata, "evidence_ref"),
		Provenance:        provenance,
		ActionGuard:       actionGuard,
		CreatedAt:         service.CreatedAt, UpdatedAt: service.UpdatedAt,
	}
}

// addressFailureReason tells an application whose address does not answer from
// one with a broken or stopped container, for which it is empty: after a start
// the first may only not be ready yet.
func addressFailureReason(service controlplane.ServiceRuntime) string {
	const notAnswering = "address_not_answering"
	health, _ := mapFromJSONAny(service.Metadata["health"])
	if stringFromAnyMap(health, "source") == "http-probe" {
		return notAnswering
	}
	container := stringFromAnyMap(service.Metadata, "reported_status")
	switch state := runtimehealth.DeriveServiceState(runtimehealth.ServerHealthy, container, health, nil); {
	case stringFromAnyMap(service.Metadata, "container_id") == "" || state == runtimehealth.ServiceUnhealthy:
		return ""
	case state == runtimehealth.ServiceStarting:
		return "container_starting"
	case container == string(serviceregistry.ObservedRunning):
		return notAnswering
	}
	return ""
}

// placementFreshness reports how old the evidence behind a placement is. The
// placement shapes are disjoint (migration 076): a server placement carries no
// placement evidence of its own, because the server binding is the placement
// and the service's runtime observation on that server is its evidence. A
// managed workload carries its own evidence reference and observation time.
// Anything else stays unknown.
func (h *serviceRuntimeHandlers) placementFreshness(placement serviceregistry.Placement, serviceObservedAt *time.Time) serverRuntimeTargetFreshness {
	var observedAt *time.Time
	switch placement.TargetKind {
	case serviceregistry.TargetKindServer:
		observedAt = serviceObservedAt
	case serviceregistry.TargetKindManagedWorkload:
		if placement.EvidenceRef != "" {
			observedAt = placement.ObservedAt
		}
	}
	if observedAt == nil || observedAt.IsZero() {
		return serverRuntimeTargetFreshness{State: "unknown"}
	}
	seconds := max(int64(h.now().UTC().Sub(observedAt.UTC()).Seconds()), 0)
	return serverRuntimeTargetFreshness{State: "recorded", AgeSeconds: &seconds}
}

func stringMapFromAny(value any) map[string]string {
	result := map[string]string{}
	values, _ := value.(map[string]any)
	if direct, ok := value.(map[string]string); ok {
		return boundedStringMap(direct, 16, 128, 1024)
	}
	for key, item := range values {
		if text, ok := item.(string); ok {
			result[key] = text
		}
	}
	return boundedStringMap(result, 16, 128, 1024)
}

func sanitizedServiceAccess(access map[string]any) map[string]any {
	mode := stringFromAnyMap(access, serviceAccessModeKey)
	switch mode {
	case serviceAccessDirect:
		if address := safePublicServiceURL(stringFromAnyMap(access, serviceAccessURLKey)); address != "" {
			return serviceAccess(mode, address, boundedAccessValue(access, serviceAccessProfileRefKey), "", "")
		}
		observed, _ := boolValueFromAny(access[serviceAccessObservedKey])
		if observed && stringFromAnyMap(access, serviceAccessSourceKey) == serviceStackKitManifest {
			if address := safeObservedDirectServiceURL(stringFromAnyMap(access, serviceAccessURLKey)); address != "" {
				return serviceAccess(mode, address, boundedAccessValue(access, serviceAccessProfileRefKey), "", "")
			}
		}
	case serviceAccessRelay:
		address := safeKombifyRelayURL(stringFromAnyMap(access, serviceAccessURLKey))
		routeID := boundedAccessValue(access, "route_id")
		if address != "" && routeID != "" {
			return serviceAccess(mode, address, boundedAccessValue(access, serviceAccessProfileRefKey), "", routeID)
		}
	}
	return serviceAccess(serviceAccessUnavailable, "", "", firstNonEmptyString(boundedAccessValue(access, "reason_code"), "invalid_access_contract"), "")
}

func boundedAccessValue(access map[string]any, key string) string {
	value := strings.TrimSpace(stringFromAnyMap(access, key))
	if len(value) > 256 {
		return value[:256]
	}
	return value
}
