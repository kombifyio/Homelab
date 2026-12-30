package controlplane

import (
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

const (
	// ServerEventAuthorityControlPlane owns identity bindings, desired state,
	// lifecycle, and decommissioning decisions.
	ServerEventAuthorityControlPlane = serverregistry.AuthorityControlPlane
	// ServerEventAuthorityGuard owns authenticated runtime observations only.
	ServerEventAuthorityGuard = serverregistry.AuthorityGuard

	serverEventHealthDimension = "health"
	serverEventGenerationKey   = "generation"
	serverEventNameBinding     = "name"
	serverEventHostKey         = "host"
)

type ServerInventoryEvent = serverregistry.InventoryObservation
type ServerEvent = serverregistry.Command
type ServerEventResult = serverregistry.Result

type preparedServerEvent struct {
	server      ServerRuntime
	transitions []ServerStateTransition
	inventory   *ServerInventorySnapshot
	// replaceInventory refreshes the snapshot of the unchanged inventory
	// revision instead of adding one: the observation changed nothing
	// material.
	replaceInventory bool
	outbox           *ServerRegistryOutboxItem
	applied          bool
}

//nolint:gocyclo // Admission validates the complete command envelope before authority dispatch.
func prepareServerEvent(current *ServerRuntime, event ServerEvent, now time.Time, sourceEpochSeen bool) (*preparedServerEvent, error) {
	event.TenantID = strings.TrimSpace(event.TenantID)
	event.ServerID = strings.TrimSpace(event.ServerID)
	event.Authority = strings.TrimSpace(event.Authority)
	event.Source = strings.TrimSpace(event.Source)
	event.SourceID = strings.TrimSpace(event.SourceID)
	event.SourceEpoch = strings.TrimSpace(event.SourceEpoch)
	if event.Source == "" {
		event.Source = event.Authority
	}
	if event.ObservedAt.IsZero() {
		event.ObservedAt = now.UTC()
	} else {
		event.ObservedAt = event.ObservedAt.UTC()
	}
	if event.TenantID == "" || event.ServerID == "" {
		return nil, fmt.Errorf("controlplane: server event tenant and server id required")
	}
	if event.Runtime.TenantID != "" && strings.TrimSpace(event.Runtime.TenantID) != event.TenantID {
		return nil, fmt.Errorf("%w: server event tenant does not match runtime patch", ErrConflict)
	}
	if event.Runtime.ID != "" && strings.TrimSpace(event.Runtime.ID) != event.ServerID {
		return nil, fmt.Errorf("%w: server event id does not match runtime patch", ErrConflict)
	}
	if event.Authority != ServerEventAuthorityControlPlane && event.Authority != ServerEventAuthorityGuard {
		return nil, fmt.Errorf("%w: unsupported server event authority %q", ErrConflict, event.Authority)
	}
	if strings.TrimSpace(event.Runtime.ReasonCode) != "" {
		return nil, fmt.Errorf("%w: unscoped server reason is not an authority command", ErrConflict)
	}
	if event.SourceID == "" {
		return nil, fmt.Errorf("%w: server event source id required", ErrConflict)
	}
	if len(event.Source) > 128 || len(event.SourceID) > 256 || len(event.SourceEpoch) > 128 {
		return nil, fmt.Errorf("%w: server event source checkpoint exceeds its bounded length", ErrConflict)
	}
	event.OutcomeResetReason = strings.TrimSpace(event.OutcomeResetReason)
	if event.Outcome != nil && event.ClearOutcome {
		return nil, fmt.Errorf("%w: server event cannot set and clear an outcome together", ErrConflict)
	}
	if event.ClearOutcome && (event.OutcomeResetReason == "" || len(event.OutcomeResetReason) > 128) {
		return nil, fmt.Errorf("%w: server outcome reset requires a bounded reason", ErrConflict)
	}
	if event.Outcome != nil {
		candidate := *event.Outcome
		candidate.OccurredAt = event.ObservedAt
		normalized, err := outcome.Normalize(candidate, event.ObservedAt)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid server outcome: %v", ErrConflict, err)
		}
		event.Outcome = &normalized
	}

	if current == nil {
		if event.ExpectedRevision != 0 {
			return nil, fmt.Errorf("%w: expected server revision %d for creation", ErrConflict, event.ExpectedRevision)
		}
	} else {
		if current.TenantID != event.TenantID || current.ID != event.ServerID {
			return nil, fmt.Errorf("%w: server event aggregate identity mismatch", ErrConflict)
		}
		if event.ExpectedRevision != current.Revision {
			return nil, fmt.Errorf("%w: server revision is %d, expected %d", ErrConflict, current.Revision, event.ExpectedRevision)
		}
	}

	if event.Authority == ServerEventAuthorityGuard {
		return prepareGuardServerEvent(current, event, now, sourceEpochSeen)
	}
	return prepareControlPlaneServerEvent(current, event, now)
}

func normalizeServerRuntimeOutcome(server *ServerRuntime, fallback time.Time) error {
	if server.LastOutcome == nil {
		if server.OutcomeChangedAt != nil {
			return fmt.Errorf("controlplane: server outcome timestamp requires a persisted outcome")
		}
		return nil
	}
	decision, err := outcome.Normalize(*server.LastOutcome, fallback)
	if err != nil {
		return fmt.Errorf("controlplane: invalid server outcome: %w", err)
	}
	changedAt := decision.OccurredAt
	if server.OutcomeChangedAt != nil {
		changedAt = server.OutcomeChangedAt.UTC()
	}
	server.LastOutcome = outcome.Clone(&decision)
	server.OutcomeChangedAt = &changedAt
	return nil
}

//nolint:gocyclo // Guard admission keeps generation, custody, staleness, and observation checks together.
func prepareGuardServerEvent(current *ServerRuntime, event ServerEvent, now time.Time, sourceEpochSeen bool) (*preparedServerEvent, error) {
	if event.SourceEpoch == "" || event.SourceSequence <= 0 {
		return nil, fmt.Errorf("%w: Guard source epoch and positive sequence required", ErrConflict)
	}
	if current == nil {
		return nil, fmt.Errorf("%w: Guard cannot create a runtime-server identity", ErrConflict)
	}
	patch := event.Runtime
	if patch.LifecycleState != "" || patch.DesiredState != "" || patch.DecommissionedAt != nil ||
		patch.LifecycleReasonCode != "" || patch.DesiredReasonCode != "" ||
		event.ClearLifecycleReason || event.ClearDesiredReason {
		return nil, fmt.Errorf("%w: Guard cannot mutate lifecycle, desired state, their reasons, or decommissioning", ErrConflict)
	}
	if serverregistry.RuntimeTargetIntentPresent(patch.RuntimeTarget) {
		return nil, fmt.Errorf("%w: Guard cannot mutate runtime target classification", ErrConflict)
	}

	if event.Generation != current.Generation {
		return nil, fmt.Errorf("%w: Guard generation is %d, current generation is %d", ErrConflict, event.Generation, current.Generation)
	}
	if current.WorkerID == "" || current.WorkerID != event.SourceID {
		return nil, fmt.Errorf("%w: Guard source does not own this server generation", ErrConflict)
	}
	if current.LifecycleState == string(serverregistry.LifecycleDecommissioning) ||
		current.LifecycleState == string(serverregistry.LifecycleDecommissioned) {
		return unchangedServerEvent(current), nil
	}
	if event.SourceEpoch != current.SourceEpoch && sourceEpochSeen {
		return unchangedServerEvent(current), nil
	}
	if guardEventIsStale(*current, event) {
		return unchangedServerEvent(current), nil
	}
	if err := validateGuardBindings(*current, patch); err != nil {
		return nil, err
	}
	if err := validateSecretFreeObservation(event.Evidence, "evidence"); err != nil {
		return nil, err
	}
	if err := validateGuardObservationPayload(patch, event.Inventory); err != nil {
		return nil, err
	}

	next := baseServerRuntime(current, event, now)
	applyObservedServerPatch(&next, patch, event)
	// A fresh authenticated heartbeat proves that this bootstrap reached the
	// Guard. Clear its old terminal report atomically with that observation;
	// subsequent lifecycle and application-readiness fences remain independent.
	if patch.LastHeartbeatAt != nil {
		delete(next.Metadata, "guard_bootstrap_failure")
	}
	applyServerOutcomePatch(&next, event)
	next.SourceAuthority = ServerEventAuthorityGuard
	next.SourceID = event.SourceID
	next.SourceEpoch = event.SourceEpoch
	next.SourceSequence = event.SourceSequence
	next.SourceObservedAt = cloneTime(&event.ObservedAt)
	if err := validateServerEventHead(next); err != nil {
		return nil, err
	}
	return finalizePreparedServerEvent(current, next, event, now), nil
}

//nolint:gocyclo // Control-plane admission keeps generation and lifecycle CAS validation atomic.
func prepareControlPlaneServerEvent(current *ServerRuntime, event ServerEvent, now time.Time) (*preparedServerEvent, error) {
	patch := event.Runtime
	if err := validateSecretFreeObservation(event.Evidence, "evidence"); err != nil {
		return nil, err
	}
	if err := validateSecretFreeObservation(patch.Metadata, "metadata"); err != nil {
		return nil, err
	}
	if err := validateControlPlaneObservationPatch(current, patch, event); err != nil {
		return nil, err
	}
	next := baseServerRuntime(current, event, now)
	bindingsChanged := current != nil && runtimeBindingsChanged(*current, patch)
	targetGeneration := event.Generation
	if targetGeneration == 0 {
		targetGeneration = next.Generation
	}
	if current == nil {
		if targetGeneration != 1 {
			return nil, fmt.Errorf("%w: first server generation must be 1", ErrConflict)
		}
	} else if bindingsChanged {
		if targetGeneration != current.Generation+1 {
			return nil, fmt.Errorf("%w: binding changes require the next server generation", ErrConflict)
		}
	} else if targetGeneration != current.Generation {
		return nil, fmt.Errorf("%w: server generation cannot change without a binding change", ErrConflict)
	}
	if current != nil && patch.LifecycleState != "" && patch.LifecycleState != current.LifecycleState {
		if err := serverregistry.ValidateLifecycleTransition(current.LifecycleState, patch.LifecycleState); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrConflict, err)
		}
	}
	applyControlPlaneServerPatch(&next, patch, event)
	applyServerOutcomePatch(&next, event)
	next.Generation = targetGeneration
	if bindingsChanged {
		// A new binding generation fences every observation emitted by the old
		// Guard, even when a delayed HTTP request arrives later. Resetting the
		// projection is registry-owned invalidation, not a new control-plane
		// observation about the replacement Guard.
		next.SourceAuthority = ""
		next.SourceID = ""
		next.SourceEpoch = ""
		next.SourceSequence = 0
		next.SourceObservedAt = nil
		next.ConnectionState = string(serverregistry.ConnectionPending)
		next.HealthState = string(serverregistry.HealthUnknown)
		next.ConnectionReasonCode = ""
		next.HealthReasonCode = ""
		next.ConnectionChangedAt = event.ObservedAt
		next.HealthChangedAt = event.ObservedAt
		next.LastHeartbeatAt = nil
		next.Channels = nil
		// Host facts are authenticated Guard inventory observations. Carrying
		// them into a new binding generation could let the replacement Guard's
		// first heartbeat re-authorize the prior generation's SSH host key.
		delete(next.Metadata, serverEventHostKey)
		delete(next.Metadata, guardInventoryMaterialDigestKey)
		delete(next.Metadata, "inventory_observed_at")
	}
	if err := validateServerEventHead(next); err != nil {
		return nil, err
	}
	return finalizePreparedServerEvent(current, next, event, now), nil
}

func baseServerRuntime(current *ServerRuntime, event ServerEvent, now time.Time) ServerRuntime {
	var next ServerRuntime
	if current != nil {
		next = *cloneServerRuntime(*current)
	} else {
		next = ServerRuntime{ID: event.ServerID, TenantID: event.TenantID, Revision: 0, Generation: 1}
		serverRuntimeDefaults(&next, now)
		// Defaults are shared with legacy projection writes, where a new row is
		// revision 1. Event creation increments below, so its pre-event head is
		// deliberately revision 0.
		next.Revision = 0
		next.CreatedAt = now
	}
	next.ID = event.ServerID
	next.TenantID = event.TenantID
	return next
}

func applyObservedServerPatch(next *ServerRuntime, patch ServerRuntime, event ServerEvent) {
	// Identity and lifecycle fields remain exactly as projected by the control
	// plane. Guard observations own only connection, health, heartbeat,
	// channels, metadata, and the optional inventory snapshot.
	connectionChanged := false
	healthChanged := false
	if patch.ConnectionState != "" {
		connectionChanged = next.ConnectionState != patch.ConnectionState
		next.ConnectionState = patch.ConnectionState
	}
	if patch.HealthState != "" {
		healthChanged = next.HealthState != patch.HealthState
		next.HealthState = patch.HealthState
	}
	connectionReason, healthReason := patch.ConnectionReasonCode, patch.HealthReasonCode
	connectionChanged = setDimensionReason(&next.ConnectionReasonCode, connectionReason, event.ClearConnectionReason) || connectionChanged
	healthChanged = setDimensionReason(&next.HealthReasonCode, healthReason, event.ClearHealthReason) || healthChanged
	if connectionChanged {
		next.ConnectionChangedAt = event.ObservedAt
	}
	if healthChanged {
		next.HealthChangedAt = event.ObservedAt
	}
	if patch.LastHeartbeatAt != nil {
		next.LastHeartbeatAt = cloneTime(patch.LastHeartbeatAt)
	}
	if len(patch.Channels) > 0 {
		next.Channels = cloneServerChannels(patch.Channels)
	}
	if len(patch.Metadata) > 0 {
		next.Metadata = mergeMaps(next.Metadata, patch.Metadata)
	}
	// A full observation supersedes the previous change detector even
	// when this Guard could not compute one. A heartbeat carries none.
	if event.Inventory != nil && !IsValidInventoryMaterialDigest(stringFromMap(patch.Metadata, guardInventoryMaterialDigestKey)) {
		delete(next.Metadata, guardInventoryMaterialDigestKey)
	}
}

func applyControlPlaneServerPatch(next *ServerRuntime, patch ServerRuntime, event ServerEvent) {
	next.InstanceID = firstNonEmpty(patch.InstanceID, next.InstanceID)
	next.StackID = firstNonEmpty(patch.StackID, next.StackID)
	next.OwnerSubjectID = firstNonEmpty(patch.OwnerSubjectID, next.OwnerSubjectID)
	next.WorkerID = firstNonEmpty(patch.WorkerID, next.WorkerID)
	next.NodeID = firstNonEmpty(patch.NodeID, next.NodeID)
	next.LeaseID = firstNonEmpty(patch.LeaseID, next.LeaseID)
	next.ProviderRef = firstNonEmpty(patch.ProviderRef, next.ProviderRef)
	if serverregistry.RuntimeTargetIntentPresent(patch.RuntimeTarget) {
		target := serverregistry.NormalizeRuntimeTarget(patch.RuntimeTarget)
		if target.EnvironmentClass != serverregistry.EnvironmentUnknown && target.ObservedAt == nil {
			observedAt := event.ObservedAt.UTC()
			target.ObservedAt = &observedAt
		}
		next.RuntimeTarget = target
	} else if next.RuntimeTarget.EnvironmentClass == serverregistry.EnvironmentUnknown {
		if target, ok := serverregistry.HostingerExternalVPSTarget(next.ProviderRef, event.ObservedAt); ok {
			next.RuntimeTarget = target
		}
	}
	next.Name = firstNonEmpty(patch.Name, next.Name, next.ID)
	lifecycleChanged := false
	desiredChanged := false
	if patch.LifecycleState != "" {
		lifecycleChanged = next.LifecycleState != patch.LifecycleState
		next.LifecycleState = patch.LifecycleState
	}
	if patch.DesiredState != "" {
		desiredChanged = next.DesiredState != patch.DesiredState
		next.DesiredState = patch.DesiredState
	}
	lifecycleReason, desiredReason := patch.LifecycleReasonCode, patch.DesiredReasonCode
	lifecycleChanged = setDimensionReason(&next.LifecycleReasonCode, lifecycleReason, event.ClearLifecycleReason) || lifecycleChanged
	desiredChanged = setDimensionReason(&next.DesiredReasonCode, desiredReason, event.ClearDesiredReason) || desiredChanged
	if lifecycleChanged {
		next.LifecycleChangedAt = event.ObservedAt
	}
	if desiredChanged {
		next.DesiredChangedAt = event.ObservedAt
	}
	if patch.LastHeartbeatAt != nil {
		next.LastHeartbeatAt = cloneTime(patch.LastHeartbeatAt)
	}
	if len(patch.Channels) > 0 {
		next.Channels = cloneServerChannels(patch.Channels)
	}
	if len(patch.Metadata) > 0 {
		next.Metadata = mergeMaps(next.Metadata, patch.Metadata)
	}
	if patch.DecommissionedAt != nil {
		next.DecommissionedAt = cloneTime(patch.DecommissionedAt)
	}
	if registrySweeperDemotionPatch(event, patch) {
		applyObservedServerPatch(next, ServerRuntime{
			ConnectionState:      patch.ConnectionState,
			HealthState:          patch.HealthState,
			ConnectionReasonCode: patch.ConnectionReasonCode,
			HealthReasonCode:     patch.HealthReasonCode,
		}, event)
	}
}

func applyServerOutcomePatch(next *ServerRuntime, event ServerEvent) {
	switch {
	case event.Outcome != nil:
		next.LastOutcome = outcome.Clone(event.Outcome)
		changedAt := event.ObservedAt.UTC()
		next.OutcomeChangedAt = &changedAt
	case event.ClearOutcome:
		next.LastOutcome = nil
		next.OutcomeChangedAt = nil
	}
}

func setDimensionReason(current *string, incoming string, clear bool) bool {
	before := *current
	switch {
	case clear:
		*current = ""
	case incoming != "":
		*current = incoming
	}
	return before != *current
}

func finalizePreparedServerEvent(current *ServerRuntime, next ServerRuntime, event ServerEvent, now time.Time) *preparedServerEvent {
	next.Revision++
	next.UpdatedAt = now
	serverRuntimeDefaults(&next, now)
	transitions := serverEventTransitions(current, next, event)
	var inventory *ServerInventorySnapshot
	replaceInventory := false
	if event.Inventory != nil {
		// The inventory revision is what owner approvals bind to, so it moves
		// only when the reported inventory materially changes. Freshness
		// (resource usage, uptime, timestamps, the Guard source position) is
		// carried by the heartbeat fields and the refreshed snapshot.
		digest := inventoryMaterialDigest(event.Inventory.Inventory)
		replaceInventory = current != nil && current.InventoryRevision > 0 && digest != "" &&
			stringFromMap(current.Metadata, inventoryMaterialDigestKey) == digest
		if !replaceInventory {
			next.InventoryRevision++
		}
		if digest != "" {
			next.Metadata = mergeMaps(next.Metadata, map[string]any{inventoryMaterialDigestKey: digest})
		}
		inventory = &ServerInventorySnapshot{
			TenantID: event.TenantID, ServerID: event.ServerID,
			Revision:   next.InventoryRevision,
			Source:     firstNonEmpty(strings.TrimSpace(event.Inventory.Source), event.Source),
			ObservedAt: event.ObservedAt, Inventory: cloneMap(event.Inventory.Inventory),
		}
	}
	outbox := &ServerRegistryOutboxItem{
		TenantID:          next.TenantID,
		ServerID:          next.ID,
		AggregateRevision: next.Revision,
		Generation:        next.Generation,
		Authority:         event.Authority,
		Source:            event.Source,
		EventType:         "server.aggregate.updated",
		OccurredAt:        event.ObservedAt,
		Payload: map[string]any{
			jobServerIDKey:           next.ID,
			"aggregate_revision":     next.Revision,
			serverEventGenerationKey: next.Generation,
			"lifecycle_state":        next.LifecycleState,
			"desired_state":          next.DesiredState,
			"connection_state":       next.ConnectionState,
			"health_state":           next.HealthState,
			"inventory_revision":     next.InventoryRevision,
			"source_authority":       event.Authority,
		},
	}
	return &preparedServerEvent{
		server: next, transitions: transitions, inventory: inventory, replaceInventory: replaceInventory,
		outbox: outbox, applied: true,
	}
}

func unchangedServerEvent(current *ServerRuntime) *preparedServerEvent {
	return &preparedServerEvent{server: *cloneServerRuntime(*current), applied: false}
}

func serverEventTransitions(previous *ServerRuntime, current ServerRuntime, event ServerEvent) []ServerStateTransition {
	type dimension struct {
		name, from, to, fromReason, toReason string
	}
	dimensions := []dimension{
		{name: "lifecycle", to: current.LifecycleState, toReason: current.LifecycleReasonCode},
		{name: "desired", to: current.DesiredState, toReason: current.DesiredReasonCode},
		{name: "connection", to: current.ConnectionState, toReason: current.ConnectionReasonCode},
		{name: serverEventHealthDimension, to: current.HealthState, toReason: current.HealthReasonCode},
	}
	if previous != nil {
		dimensions[0].from = previous.LifecycleState
		dimensions[0].fromReason = previous.LifecycleReasonCode
		dimensions[1].from = previous.DesiredState
		dimensions[1].fromReason = previous.DesiredReasonCode
		dimensions[2].from = previous.ConnectionState
		dimensions[2].fromReason = previous.ConnectionReasonCode
		dimensions[3].from = previous.HealthState
		dimensions[3].fromReason = previous.HealthReasonCode
	}
	evidence := mergeMaps(event.Evidence, map[string]any{
		"server_revision":        current.Revision,
		serverEventGenerationKey: current.Generation,
		"source_authority":       event.Authority,
		"source_id":              event.SourceID,
	})
	if event.SourceEpoch != "" {
		evidence["source_epoch"] = event.SourceEpoch
		evidence["source_sequence"] = event.SourceSequence
	}
	out := make([]ServerStateTransition, 0, len(dimensions))
	for _, item := range dimensions {
		if item.to == "" || (item.from == item.to && item.fromReason == item.toReason) {
			continue
		}
		transitionEvidence := cloneMap(evidence)
		if item.fromReason != item.toReason {
			transitionEvidence["reason_changed"] = true
			if item.fromReason != "" {
				transitionEvidence["previous_reason_code"] = item.fromReason
			}
		}
		out = append(out, ServerStateTransition{
			TenantID: current.TenantID, ServerID: current.ID,
			Dimension: item.name, FromState: item.from, ToState: item.to,
			ReasonCode: item.toReason, Source: event.Source,
			ObservedAt: event.ObservedAt, Evidence: transitionEvidence,
		})
	}
	if event.Outcome != nil || (event.ClearOutcome && previous != nil && previous.LastOutcome != nil) {
		fromState, fromReason := string(outcome.StatusAvailable), ""
		if previous != nil && previous.LastOutcome != nil {
			fromState = string(previous.LastOutcome.Status)
			fromReason = previous.LastOutcome.ReasonCode
		}
		toState, toReason := string(outcome.StatusAvailable), event.OutcomeResetReason
		if current.LastOutcome != nil {
			toState = string(current.LastOutcome.Status)
			toReason = current.LastOutcome.ReasonCode
		}
		outcomeEvidence := cloneMap(evidence)
		if event.ClearOutcome {
			outcomeEvidence["outcome_reset"] = true
			outcomeEvidence["outcome_reset_reason"] = event.OutcomeResetReason
		}
		if current.LastOutcome != nil {
			outcomeEvidence["error_code"] = current.LastOutcome.ErrorCode
			outcomeEvidence["capability"] = current.LastOutcome.Capability
			outcomeEvidence["provider_id"] = current.LastOutcome.ProviderID
			outcomeEvidence["request_id"] = current.LastOutcome.RequestID
			outcomeEvidence["retryable"] = current.LastOutcome.Retryable
		}
		if fromReason != "" && fromReason != toReason {
			outcomeEvidence["previous_reason_code"] = fromReason
		}
		out = append(out, ServerStateTransition{
			TenantID: current.TenantID, ServerID: current.ID,
			Dimension: "outcome", FromState: fromState, ToState: toState,
			ReasonCode: toReason, Source: event.Source,
			ObservedAt: event.ObservedAt, Evidence: outcomeEvidence,
		})
	}
	return out
}
