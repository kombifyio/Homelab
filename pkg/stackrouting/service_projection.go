package stackrouting

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
)

func recoverableUndispatchedReplay(state *DesiredState, ensureRollout bool) bool {
	return ensureRollout && state != nil && state.RolloutStatus == RolloutNotRequested && state.RolloutJobID == ""
}

func rolloutAlreadyAccepted(state *DesiredState) bool {
	if state == nil {
		return false
	}
	if state.RolloutStatus == RolloutCompleted {
		return true
	}
	return state.RolloutStatus == RolloutPending && state.RolloutJobID != ""
}

func (s Service) dispatchRoutingRollout(ctx context.Context, principal Principal, stackID string, input EnsureInput, idempotencyKey string, state *DesiredState) (*DesiredState, error) {
	if s.Dispatcher == nil {
		return nil, fmt.Errorf("%w: exact-target routing rollout dispatcher is not configured", ErrUnavailable)
	}
	dispatched, err := s.Dispatcher.DispatchRoutingRollout(ctx, RolloutRequest{
		TenantID: principal.TenantID, OwnerSubjectID: principal.OwnerSubjectID,
		StackID: stackID, ServerID: input.ServerID, LeaseID: input.LeaseID,
		RoutingRevision: state.Revision, IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		return nil, normalizeDispatchError(err)
	}
	if dispatched == nil || strings.TrimSpace(dispatched.JobID) == "" {
		return nil, fmt.Errorf("%w: routing rollout dispatcher returned no job", ErrUnavailable)
	}
	return s.requireStore().MarkRolloutDispatched(ctx, principal.TenantID, stackID, state.Revision, dispatched.JobID)
}

func normalizeDispatchError(err error) error {
	for _, contractErr := range []error{ErrNotFound, ErrForbidden, ErrInvalid, ErrRevisionConflict, ErrIdempotencyConflict, ErrChangeUnfinished, controlplane.ErrSettlementPending, controlplane.ErrHomeReachOpen, controlplane.ErrRolledBackSetupUndecided} {
		if errors.Is(err, contractErr) {
			return err
		}
	}
	return fmt.Errorf("%w: dispatch exact routing rollout: %v", ErrUnavailable, err)
}

func (s Service) ensureLeaseServerProjection(ctx context.Context, principal Principal, stack *controlplane.Stack, input EnsureInput, lease *vmlease.Lease) (*controlplane.ServerRuntime, error) {
	if stack == nil || lease == nil {
		return nil, fmt.Errorf("%w: exact managed routing target is incomplete", ErrInvalid)
	}
	expectedServerID := runtimeidentity.LeaseServerID(string(lease.ID))
	if expectedServerID == "" || input.ServerID != expectedServerID {
		return nil, fmt.Errorf("%w: server_id must equal the canonical identity of the exact lease", ErrInvalid)
	}
	projectionStore, ok := s.Servers.(controlplane.ServerRuntimeProjectionStore)
	if !ok {
		return nil, fmt.Errorf("%w: server projection store cannot create an authority-backed target", ErrUnavailable)
	}
	projection := leaseServerProjection(principal, stack, lease, expectedServerID)
	server, _, err := projectionStore.EnsureServerRuntimeProjection(ctx, projection)
	if err != nil {
		return nil, fmt.Errorf("%w: ensure canonical server projection: %v", ErrUnavailable, err)
	}
	return validateLeaseServerProjection(server, principal, stack.ID, string(lease.ID), expectedServerID)
}

func leaseServerProjection(principal Principal, stack *controlplane.Stack, lease *vmlease.Lease, serverID string) controlplane.ServerRuntime {
	lifecycleState := "planned"
	reasonCode := "awaiting_server_allocation"
	if firstNonEmpty(lease.Resource.EngineVMID, lease.Resource.VMID, lease.Resource.SimulationID) != "" {
		lifecycleState = "enrolling"
		reasonCode = "awaiting_agent_enrollment"
	}
	providerID := firstNonEmpty(lease.Resource.ProviderID, lease.Metadata["lease_provider"], lease.Metadata["simulate_provider_id"])
	providerResourceID := firstNonEmpty(lease.Resource.EngineVMID, lease.Resource.VMID, lease.Resource.SimulationID)
	providerRef := providerID
	if providerID != "" && providerResourceID != "" {
		providerRef = providerID + ":" + providerResourceID
	}
	name := strings.TrimSpace(stack.Name)
	if name == "" {
		name = "Managed runtime"
	} else {
		name += " primary"
	}
	return controlplane.ServerRuntime{
		ID: serverID, TenantID: principal.TenantID, StackID: stack.ID,
		OwnerSubjectID: principal.OwnerSubjectID, LeaseID: string(lease.ID), ProviderRef: providerRef,
		Name: name, LifecycleState: lifecycleState, DesiredState: "active",
		ConnectionState: "pending", HealthState: "unknown", ReasonCode: reasonCode,
		ConnectionChangedAt: time.Now().UTC(), Metadata: map[string]any{
			"authority": "runtime-lease", "projection_source": "routing-read-through",
			"projection_backfill": true, "stack_id": stack.ID, "lease_provider": providerID,
			"runtime_lane":              firstNonEmpty(lease.Metadata["runtime_lane"], "monthly-runtime"),
			"runtime_enrollment_status": strings.TrimSpace(lease.Metadata["runtime_enrollment_status"]),
		},
	}
}

func validateLeaseServerProjection(server *controlplane.ServerRuntime, principal Principal, stackID, leaseID, expectedServerID string) (*controlplane.ServerRuntime, error) {
	if server == nil || server.ID != expectedServerID || server.TenantID != principal.TenantID {
		return nil, fmt.Errorf("%w: canonical server projection conflict", ErrInvalid)
	}
	if server.OwnerSubjectID != principal.OwnerSubjectID {
		return nil, ErrForbidden
	}
	if server.StackID != stackID || server.LeaseID != leaseID {
		return nil, fmt.Errorf("%w: canonical server projection belongs to a different target", ErrInvalid)
	}
	return server, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func viewFor(state *DesiredState, replay bool) *View {
	if state == nil {
		return nil
	}
	observedStatus := "unknown"
	if state.RolloutStatus == RolloutPending || state.RolloutStatus == RolloutCompleted {
		// A completed rollout proves only that StackKits finished. DNS, TLS, and
		// service reachability remain pending until an independent observer records
		// convergence for this exact revision.
		observedStatus = "pending"
	}
	return &View{
		Desired:          *cloneDesiredState(state),
		Observed:         ObservedState{Status: observedStatus, Applied: false, AppliedRevision: 0},
		Rollout:          RolloutState{Status: state.RolloutStatus, JobID: state.RolloutJobID, ReasonCode: state.ReasonCode},
		IdempotentReplay: replay,
	}
}

func cloneDesiredState(in *DesiredState) *DesiredState {
	if in == nil {
		return nil
	}
	out := *in
	out.AdditionalDomains = cloneAdditionalDomains(in.AdditionalDomains)
	out.RemovedAdditionalDomains = append([]string(nil), in.RemovedAdditionalDomains...)
	out.Expectations = CloneExpectations(in.Expectations)
	return &out
}
