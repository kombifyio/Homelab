package controlplane

import (
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// validateServiceEventHead rejects any head that would violate the database
// state-machine constraints before a single row is written.
func validateServiceEventHead(head serviceAggregateHead) error {
	if strings.TrimSpace(head.Runtime.StackID) == "" {
		return fmt.Errorf("%w: service stack binding is required", ErrConflict)
	}
	if strings.TrimSpace(head.Runtime.ServiceKey) == "" {
		return fmt.Errorf("%w: service key is required", ErrConflict)
	}
	if err := serviceregistry.ValidateDesiredState(head.Runtime.DesiredState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serviceregistry.ValidateObservedState(head.Runtime.ObservedState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serviceregistry.ValidateHealthState(head.Runtime.HealthState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serviceregistry.ValidateManagementState(head.Runtime.ManagementState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serviceregistry.ValidateSource(head.Runtime.Source); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serviceregistry.ValidatePlacement(head.Runtime.ServerID, head.Runtime.Placement); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if strings.TrimSpace(head.Status) == "" {
		return fmt.Errorf("%w: service status projection is required", ErrConflict)
	}
	return nil
}

// serviceEventTransitions emits at most one row per dimension and only for a
// dimension whose state actually changed. A no-op observation writes nothing.
func serviceEventTransitions(current *serviceAggregateHead, next serviceAggregateHead, event ServiceEvent) []ServiceStateTransition {
	type dimension struct{ name, from, to string }
	dimensions := []dimension{
		{name: serviceDimensionDesired, to: next.Runtime.DesiredState},
		{name: serviceDimensionObserved, to: next.Runtime.ObservedState},
		{name: serviceDimensionHealth, to: next.Runtime.HealthState},
		{name: serviceDimensionManagement, to: next.Runtime.ManagementState},
		// Unlocked is the absence of a guardrail, so a newly created aggregate
		// starts there rather than transitioning into it: a mutation_lock row
		// always means an owner changed the guardrail.
		{
			name: serviceDimensionLock,
			from: string(serviceregistry.MutationUnlocked),
			to: string(
				serviceregistry.CanonicalMutationLockState(string(next.Runtime.MutationLock.State))),
		},
	}
	if current != nil && current.Exists {
		dimensions[0].from = current.Runtime.DesiredState
		dimensions[1].from = current.Runtime.ObservedState
		dimensions[2].from = current.Runtime.HealthState
		dimensions[3].from = current.Runtime.ManagementState
		// An aggregate stored before the guardrail existed carries no lock
		// value. That is the unlocked default, not a transition into it.
		dimensions[4].from = string(
			serviceregistry.CanonicalMutationLockState(string(current.Runtime.MutationLock.State)))
	}
	// An observed service has no declared target, so its stored desired_state is
	// not a contract and must never enter the timeline as if it were one.
	if !serviceregistry.DesiredStateApplicable(serviceregistry.ManagementState(next.Runtime.ManagementState)) {
		dimensions[0].to = dimensions[0].from
	}
	evidence := mergeMaps(event.Evidence, map[string]any{
		"service_revision":    next.Revision + 1,
		"source_authority":    event.Authority,
		serviceEvidenceSource: event.Source,
	})
	out := make([]ServiceStateTransition, 0, len(dimensions))
	for _, item := range dimensions {
		if item.to == "" || item.from == item.to {
			continue
		}
		out = append(out, ServiceStateTransition{
			TenantID: next.Runtime.TenantID, ServiceID: next.Runtime.ID,
			Dimension: item.name, FromState: item.from, ToState: item.to,
			ReasonCode: event.ReasonCode, Source: event.Source,
			ObservedAt: event.ObservedAt, Evidence: cloneMap(evidence),
		})
	}
	return out
}

// serviceHeadUnchanged reports whether an accepted command would rewrite the
// stored row with exactly the same durable content. Such a replay keeps its
// revision so idempotent inventory retries do not inflate the CAS fence.
//
//nolint:gocyclo // The replay guard compares every durable column of the row.
func serviceHeadUnchanged(current serviceAggregateHead, next serviceAggregateHead) bool {
	if current.Status != next.Status || current.MigrationStatus != next.MigrationStatus ||
		current.NodeID != next.NodeID || current.URL != next.URL {
		return false
	}
	left, right := current.Runtime, next.Runtime
	if left.InstanceID != right.InstanceID || left.StackID != right.StackID ||
		left.ServerID != right.ServerID || left.ServiceKey != right.ServiceKey ||
		left.ServiceInstance != right.ServiceInstance || left.Name != right.Name ||
		left.Source != right.Source || left.StackKitVersion != right.StackKitVersion ||
		left.DesiredState != right.DesiredState || left.ObservedState != right.ObservedState ||
		left.HealthState != right.HealthState || left.ManagementState != right.ManagementState {
		return false
	}
	// Canonicalized: an aggregate stored before the guardrail existed carries an
	// empty value, which is the unlocked default rather than a change.
	if serviceregistry.CanonicalMutationLockState(string(left.MutationLock.State)) !=
		serviceregistry.CanonicalMutationLockState(string(right.MutationLock.State)) ||
		left.MutationLock.ReasonCode != right.MutationLock.ReasonCode ||
		left.MutationLock.Actor != right.MutationLock.Actor {
		return false
	}
	if !serviceregistry.PlacementEqual(left.ServerID, left.Placement, right.Placement) {
		return false
	}
	if !equalTimePointers(left.ObservedAt, right.ObservedAt) {
		return false
	}
	if !equalStringSlices(left.Capabilities, right.Capabilities) {
		return false
	}
	return equalJSONObjects(left.Access, right.Access) && equalJSONObjects(left.Metadata, right.Metadata)
}

// serviceHeadUnchangedButFreshness is serviceHeadUnchanged for an observation
// that may only move forward in time and refresh freshness fields.
func serviceHeadUnchangedButFreshness(current serviceAggregateHead, next serviceAggregateHead) bool {
	if current.Runtime.ObservedAt == nil || next.Runtime.ObservedAt == nil ||
		next.Runtime.ObservedAt.Before(*current.Runtime.ObservedAt) {
		return false
	}
	material := func(head serviceAggregateHead) serviceAggregateHead {
		head.Runtime.ObservedAt = current.Runtime.ObservedAt
		head.Runtime.Access, _ = inventoryMaterialValue(head.Runtime.Access).(map[string]any)
		head.Runtime.Metadata, _ = inventoryMaterialValue(head.Runtime.Metadata).(map[string]any)
		return head
	}
	return serviceHeadUnchanged(material(current), material(next))
}

// serviceHeadMechanicalInventoryRestamp reports whether next differs from
// current solely by advancing a live Guard observation to a strictly newer
// inventory revision (ObservedAt, top-level metadata["observed_at"], and
// top-level metadata["inventory_revision"]) while inventory_observed stays
// true and every other column, access field, capability, and metadata entry
// remains identical.
func serviceHeadMechanicalInventoryRestamp(current serviceAggregateHead, next serviceAggregateHead) bool {
	if serviceregistry.RetainedWorkflowState(current.MigrationStatus, current.Status) != "" {
		return false
	}
	if current.Runtime.ObservedAt == nil || next.Runtime.ObservedAt == nil ||
		next.Runtime.ObservedAt.Before(*current.Runtime.ObservedAt) {
		return false
	}
	curObserved, curObsOK := current.Runtime.Metadata[guardInventoryObservedKey].(bool)
	nextObserved, nextObsOK := next.Runtime.Metadata[guardInventoryObservedKey].(bool)
	if !curObsOK || !curObserved || !nextObsOK || !nextObserved {
		return false
	}
	curInvRev, curRevOK := inventoryMetadataInt64(current.Runtime.Metadata, guardInventoryRevisionKey)
	nextInvRev, nextRevOK := inventoryMetadataInt64(next.Runtime.Metadata, guardInventoryRevisionKey)
	if !curRevOK || !nextRevOK || curInvRev <= 0 || nextInvRev <= curInvRev {
		return false
	}
	_, curHasObservedAt := current.Runtime.Metadata["observed_at"]
	rawObservedAt, nextHasObservedAt := next.Runtime.Metadata["observed_at"]
	if curHasObservedAt != nextHasObservedAt {
		return false
	}
	if nextHasObservedAt {
		text, ok := rawObservedAt.(string)
		if !ok {
			return false
		}
		parsed, err := time.Parse(time.RFC3339Nano, text)
		if err != nil || !parsed.Equal(*next.Runtime.ObservedAt) {
			return false
		}
	}
	strip := func(head serviceAggregateHead) serviceAggregateHead {
		head.Runtime.ObservedAt = current.Runtime.ObservedAt
		meta := cloneMap(head.Runtime.Metadata)
		delete(meta, guardInventoryRevisionKey)
		delete(meta, "observed_at")
		head.Runtime.Metadata = meta
		return head
	}
	return serviceHeadUnchanged(strip(current), strip(next))
}

func normalizeServiceState(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// canonicalServiceRuntimeStates projects the three service dimensions onto the
// canonical vocabulary the database CHECK constraints enforce.
func canonicalServiceRuntimeStates(service ServiceRuntime) ServiceRuntime {
	service.DesiredState = string(serviceregistry.CanonicalDesiredState(service.DesiredState))
	service.ObservedState = string(serviceregistry.CanonicalObservedState(service.ObservedState))
	service.HealthState = string(serviceregistry.CanonicalHealthState(service.HealthState))
	service.Source = serviceregistry.CanonicalSource(service.Source)
	if strings.TrimSpace(service.ManagementState) == "" {
		service.ManagementState = string(serviceregistry.ManagementStateForSource(service.Source))
	} else {
		service.ManagementState = string(serviceregistry.CanonicalManagementState(service.ManagementState))
	}
	service.MutationLock.State = serviceregistry.CanonicalMutationLockState(string(service.MutationLock.State))
	service.ServerID = strings.TrimSpace(service.ServerID)
	service.Placement = serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	return service
}

// derivedServiceStatus returns the legacy status projection for one observed
// state, letting a retained control-plane workflow state win.
func derivedServiceStatus(legacy Service, observedState string) string {
	if retained := serviceregistry.RetainedWorkflowState(legacy.MigrationStatus, legacy.Status); retained != "" {
		return legacy.Status
	}
	return serviceregistry.DeriveStatus(serviceregistry.ObservedState(observedState))
}

func equalTimePointers(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.UTC().Equal(right.UTC())
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// equalJSONObjects compares two observation payloads by their canonical JSON
// encoding. A decoded database row and a freshly built patch use different Go
// number types for the same value, so a structural comparison would report a
// difference that the database never sees.
func equalJSONObjects(left, right map[string]any) bool {
	leftJSON, leftErr := marshalObject(left)
	rightJSON, rightErr := marshalObject(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return string(leftJSON) == string(rightJSON)
}

func connectorServiceImage(service ServiceRuntime) string {
	image, _ := service.Metadata["image"].(string)
	if _, digest, ok := strings.Cut(image, "@"); ok {
		return digest
	}
	if strings.HasPrefix(image, "sha256:") {
		return image
	}
	return ""
}
