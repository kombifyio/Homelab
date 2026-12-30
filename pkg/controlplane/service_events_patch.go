package controlplane

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func baseServiceHead(current *serviceAggregateHead, event ServiceEvent, now time.Time) serviceAggregateHead {
	if current != nil && current.Exists {
		next := *current
		next.Runtime = *cloneServiceRuntime(current.Runtime)
		next.Runtime.Placement = serviceregistry.NormalizePlacement(next.Runtime.ServerID, next.Runtime.Placement)
		return next
	}
	return serviceAggregateHead{
		Runtime: ServiceRuntime{
			ID: event.ServiceID, TenantID: event.TenantID,
			ServiceInstance: serviceInstanceDefault,
			DesiredState:    string(serviceregistry.DesiredRunning),
			ObservedState:   string(serviceregistry.ObservedUnknown),
			HealthState:     string(serviceregistry.HealthUnknown),
			// Fail-closed: an aggregate that has not stated its ownership yet
			// must not claim we manage it. applyServicePatch resolves the real
			// value from the asserted provenance before the head is validated.
			ManagementState: string(serviceregistry.ManagementObserved),
			MutationLock:    ServiceMutationLock{State: serviceregistry.MutationUnlocked},
			Source:          serviceSourceObserved,
			CreatedAt:       now.UTC(),
		},
		Revision: 0,
		Exists:   true,
	}
}

// resolveServiceManagementState is the single ownership rule of the aggregate.
//
//   - An explicit control-plane assertion wins. That is the adoption path: a
//     human decision to take a discovered service under contract.
//   - Otherwise ownership follows the inventory provenance, but only while the
//     aggregate is created or when the provenance actually changes. A stored
//     ownership value is sticky, so the 074 backfill (which also honors the
//     legacy status/type markers the source column cannot express) is not
//     silently re-derived away by the next routine observation.
//
// Guard never asserts ownership: a measured observation proves what is running,
// not who declared it.
// applyServiceMutationLock resolves the owner guardrail. An event that does not
// assert a lock state leaves the stored guardrail exactly as it is, so a routine
// Guard observation can never clear a lock by omission. Reason and actor are
// only meaningful while locked, so unlocking clears them together with the
// timestamp - a stale "locked by X" line on an unlocked service would be a lie.
func applyServiceMutationLock(next *serviceAggregateHead, event ServiceEvent, now time.Time) {
	assertion := strings.TrimSpace(string(event.Runtime.MutationLock.State))
	if assertion == "" {
		next.Runtime.MutationLock.State = serviceregistry.CanonicalMutationLockState(
			string(next.Runtime.MutationLock.State))
		return
	}
	state := serviceregistry.CanonicalMutationLockState(assertion)
	changed := next.Runtime.MutationLock.State != state
	next.Runtime.MutationLock.State = state
	if state == serviceregistry.MutationUnlocked {
		next.Runtime.MutationLock = ServiceMutationLock{State: state}
		return
	}
	next.Runtime.MutationLock.ReasonCode = strings.TrimSpace(event.Runtime.MutationLock.ReasonCode)
	next.Runtime.MutationLock.Actor = strings.TrimSpace(event.Runtime.MutationLock.Actor)
	if changed || next.Runtime.MutationLock.ChangedAt == nil {
		stamp := now.UTC()
		next.Runtime.MutationLock.ChangedAt = &stamp
	}
}

func resolveServiceManagementState(next *serviceAggregateHead, current *serviceAggregateHead, event ServiceEvent) {
	if current != nil && event.Authority == ServiceEventAuthorityGuard && current.Runtime.Metadata["application_adoption"] != nil {
		if !sameServiceContainer(current.Runtime, event.Runtime) {
			next.Runtime.ManagementState = string(serviceregistry.ManagementObserved)
			return
		}
	}
	if assertion := strings.TrimSpace(event.Runtime.ManagementState); assertion != "" &&
		event.Authority == ServiceEventAuthorityControlPlane {
		next.Runtime.ManagementState = string(serviceregistry.CanonicalManagementState(assertion))
		return
	}
	creating := current == nil || !current.Exists
	stored := ""
	if !creating {
		stored = strings.TrimSpace(current.Runtime.ManagementState)
	}
	// An empty stored value is "not resolved yet" (a row written before
	// migration 074), not a claim of ownership, so it is derived rather than
	// carried forward.
	if creating || stored == "" || !strings.EqualFold(current.Runtime.Source, next.Runtime.Source) {
		next.Runtime.ManagementState = string(serviceregistry.ManagementStateForSource(next.Runtime.Source))
		return
	}
	next.Runtime.ManagementState = string(serviceregistry.CanonicalManagementState(stored))
}

//nolint:gocyclo // The patch enumerates the independent columns of one physical row.
func applyServicePatch(next *serviceAggregateHead, current *serviceAggregateHead, event ServiceEvent) {
	patch := event.Runtime
	creating := current == nil || !current.Exists
	next.Runtime.ID = event.ServiceID
	next.Runtime.TenantID = event.TenantID
	next.Runtime.InstanceID = firstNonEmpty(strings.TrimSpace(patch.InstanceID), next.Runtime.InstanceID)
	next.Runtime.StackID = firstNonEmpty(strings.TrimSpace(patch.StackID), next.Runtime.StackID)
	applyServicePlacement(&next.Runtime, patch, event)
	next.Runtime.ServiceKey = firstNonEmpty(strings.TrimSpace(patch.ServiceKey), next.Runtime.ServiceKey)
	next.Runtime.ServiceInstance = firstNonEmpty(strings.TrimSpace(patch.ServiceInstance), next.Runtime.ServiceInstance, serviceInstanceDefault)
	next.Runtime.Name = firstNonEmpty(strings.TrimSpace(patch.Name), next.Runtime.Name, next.Runtime.ServiceKey, next.Runtime.ID)
	next.Runtime.Source = serviceregistry.CanonicalSource(
		firstNonEmpty(strings.TrimSpace(patch.Source), next.Runtime.Source, serviceSourceObserved))
	next.Runtime.StackKitVersion = firstNonEmpty(strings.TrimSpace(patch.StackKitVersion), next.Runtime.StackKitVersion)
	next.NodeID = firstNonEmpty(strings.TrimSpace(event.NodeID), next.NodeID)

	// Ownership is resolved before intent, because intent only exists for a
	// service we actually declared.
	resolveServiceManagementState(next, current, event)

	// Desired state is user intent. Guard may seed it while the aggregate is
	// created but can never overwrite a stored intent, which is exactly what
	// the previous projection expressed as "desired_state = services.desired_state".
	//
	// An observed service has no declared contract, so there is no intent to
	// carry: a Guard-carried seed is ignored here and an explicit control-plane
	// write is rejected in prepareServiceEvent with a reason code.
	if intent := strings.TrimSpace(patch.DesiredState); intent != "" &&
		(creating || event.Authority == ServiceEventAuthorityControlPlane) &&
		serviceregistry.DesiredStateApplicable(serviceregistry.ManagementState(next.Runtime.ManagementState)) {
		next.Runtime.DesiredState = string(serviceregistry.CanonicalDesiredState(intent))
	}
	if observed := strings.TrimSpace(patch.ObservedState); observed != "" {
		next.Runtime.ObservedState = string(serviceregistry.CanonicalObservedState(observed))
	}
	if health := strings.TrimSpace(patch.HealthState); health != "" {
		next.Runtime.HealthState = string(serviceregistry.CanonicalHealthState(health))
	}
	if patch.ObservedAt != nil {
		next.Runtime.ObservedAt = cloneTime(patch.ObservedAt)
	}
	if patch.Access != nil {
		next.Runtime.Access = cloneMap(patch.Access)
	}
	if patch.Capabilities != nil {
		next.Runtime.Capabilities = append([]string(nil), patch.Capabilities...)
	}

	// The legacy compatibility columns keep their control-plane workflow value
	// whenever one is held: an inventory sample must not turn an active
	// migration green or re-enable its link.
	if retained := serviceregistry.RetainedWorkflowState(next.MigrationStatus, next.Status); retained != "" {
		next.URL = ""
		next.Runtime.Access = guardServiceUnavailableAccess(retained)
		next.Runtime.Metadata = mergeMaps(next.Runtime.Metadata, patch.Metadata)
		retainApplicationAdoption(next, current, event)
		return
	}
	// Status describes what the runtime is doing and is derived from the
	// observed dimension. It is never the health value: a running service with
	// a failing probe stays `running` with health `unhealthy`.
	next.Status = serviceregistry.DeriveStatus(serviceregistry.ObservedState(next.Runtime.ObservedState))
	next.URL = strings.TrimSpace(event.URL)
	next.MigrationStatus = strings.TrimSpace(event.MigrationStatus)
	if patch.Metadata != nil {
		next.Runtime.Metadata = cloneMap(patch.Metadata)
	}
	retainApplicationAdoption(next, current, event)
}

// applyServicePlacement keeps service placement independent from management
// and measured runtime state. A control-plane move is explicit through
// target_kind; a routine Guard observation can only retain the server binding
// it is reporting from.
func applyServicePlacement(next *ServiceRuntime, patch ServiceRuntime, event ServiceEvent) {
	if next == nil {
		return
	}
	if !serviceregistry.PlacementIntentPresent(patch.Placement) {
		reportedServer := strings.TrimSpace(patch.ServerID)
		next.ServerID = firstNonEmpty(reportedServer, next.ServerID)
		// A Guard observing the service on its own server is the evidence that
		// binds it there. A row whose placement was cleared to `unknown` would
		// otherwise keep the explicit unknown kind next to the reported
		// ServerID, an invalid shape that rejected the server's whole inventory
		// on every heartbeat.
		if event.Authority == ServiceEventAuthorityGuard && reportedServer != "" &&
			serviceregistry.NormalizePlacement(next.ServerID, next.Placement).TargetKind == serviceregistry.TargetKindUnknown {
			next.Placement = serviceregistry.Placement{TargetKind: serviceregistry.TargetKindServer}
		}
		next.Placement = serviceregistry.NormalizePlacement(next.ServerID, next.Placement)
		return
	}

	placement := serviceregistry.NormalizePlacement(strings.TrimSpace(patch.ServerID), patch.Placement)
	switch placement.TargetKind {
	case serviceregistry.TargetKindServer:
		next.ServerID = firstNonEmpty(strings.TrimSpace(patch.ServerID), next.ServerID)
		placement = serviceregistry.NormalizePlacement(next.ServerID, placement)
	case serviceregistry.TargetKindManagedWorkload:
		next.ServerID = strings.TrimSpace(patch.ServerID)
		if placement.ObservedAt == nil {
			observedAt := event.ObservedAt.UTC()
			placement.ObservedAt = &observedAt
		}
	case serviceregistry.TargetKindUnknown:
		next.ServerID = ""
	}
	next.Placement = placement
}
