package stackrouting

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

func (s Service) resolveRoutingServer(ctx context.Context, principal Principal, stack *controlplane.Stack, input EnsureInput) (*controlplane.ServerRuntime, error) {
	if s.Servers == nil {
		return nil, fmt.Errorf("%w: server runtime store is not configured", ErrUnavailable)
	}
	server, err := s.Servers.GetServerRuntime(ctx, principal.TenantID, input.ServerID)
	if err == nil {
		return s.validateRoutingServer(ctx, principal, stack, input, server, false)
	}
	if !errors.Is(err, controlplane.ErrNotFound) {
		return nil, fmt.Errorf("%w: load target server: %v", ErrUnavailable, err)
	}
	if input.LeaseID == "" {
		return nil, ErrNotFound
	}
	lease, err := s.requireManagedLease(ctx, principal, stack.ID, input.LeaseID)
	if err != nil {
		return nil, err
	}
	server, err = s.ensureLeaseServerProjection(ctx, principal, stack, input, lease)
	if err != nil {
		return nil, err
	}
	return s.validateRoutingServer(ctx, principal, stack, input, server, true)
}

func (s Service) validateRoutingServer(ctx context.Context, principal Principal, stack *controlplane.Stack, input EnsureInput, server *controlplane.ServerRuntime, managedLeaseValidated bool) (*controlplane.ServerRuntime, error) {
	if server == nil {
		return nil, fmt.Errorf("%w: target server was not returned", ErrUnavailable)
	}
	if server.OwnerSubjectID != principal.OwnerSubjectID {
		return nil, ErrForbidden
	}
	if server.StackID != stack.ID {
		return nil, fmt.Errorf("%w: server and lease must belong to the exact stack target", ErrInvalid)
	}
	if input.RequireLease || managedServerRequiresLease(*server) {
		if err := s.validateManagedRoutingTarget(ctx, principal, stack.ID, input, server, managedLeaseValidated); err != nil {
			return nil, err
		}
		return server, nil
	}
	if input.LeaseID != strings.TrimSpace(server.LeaseID) {
		return nil, fmt.Errorf("%w: lease_id must match the exact server target", ErrInvalid)
	}
	return server, nil
}

func (s Service) validateManagedRoutingTarget(ctx context.Context, principal Principal, stackID string, input EnsureInput, server *controlplane.ServerRuntime, leaseValidated bool) error {
	serverLeaseID := strings.TrimSpace(server.LeaseID)
	if serverLeaseID == "" || input.LeaseID == "" || serverLeaseID != input.LeaseID {
		return fmt.Errorf("%w: managed routing requires the exact server lease", ErrInvalid)
	}
	expectedServerID := runtimeidentity.LeaseServerID(input.LeaseID)
	if expectedServerID == "" || input.ServerID != expectedServerID {
		return fmt.Errorf("%w: server_id must equal the canonical identity of the exact lease", ErrInvalid)
	}
	if leaseValidated {
		return nil
	}
	_, err := s.requireManagedLease(ctx, principal, stackID, input.LeaseID)
	return err
}

func (s Service) requireManagedLease(ctx context.Context, principal Principal, stackID, leaseID string) (*vmlease.Lease, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return nil, fmt.Errorf("%w: lease_id is required for managed routing", ErrInvalid)
	}
	leases, err := s.listManagedLeases(ctx, principal)
	if err != nil {
		return nil, err
	}
	for i := range leases {
		lease := leases[i]
		if strings.TrimSpace(string(lease.ID)) != leaseID {
			continue
		}
		if err := validateManagedLease(principal, stackID, lease); err != nil {
			return nil, err
		}
		copy := lease
		return &copy, nil
	}
	return nil, ErrNotFound
}

func (s Service) listManagedLeases(ctx context.Context, principal Principal) ([]vmlease.Lease, error) {
	if s.Leases == nil {
		return nil, fmt.Errorf("%w: managed lease authority is not configured", ErrUnavailable)
	}
	leases, err := s.Leases.ListByTenant(ctx, principal.TenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: load managed lease authority: %v", ErrUnavailable, err)
	}
	return leases, nil
}

// managedTargets returns the active managed main servers of one stack.
func (s Service) managedTargets(ctx context.Context, principal Principal, stackID string, leases []vmlease.Lease) []Target {
	targets := make([]Target, 0, len(leases))
	for i := range leases {
		lease := leases[i]
		if !managedLeaseVisibleToPrincipal(lease, principal) || strings.TrimSpace(lease.Metadata["stack_id"]) != stackID {
			continue
		}
		if !monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) || !lease.ActiveAt(time.Now().UTC()) || !isPrimaryRoutingRole(lease.Metadata["role"]) {
			continue
		}
		targets = append(targets, targetFromManagedLease(stackID, s.readExactServerProjection(ctx, principal, stackID, lease), lease))
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Role != targets[j].Role {
			return targets[i].Role < targets[j].Role
		}
		return targets[i].LeaseID < targets[j].LeaseID
	})
	return targets
}

func (s Service) readExactServerProjection(ctx context.Context, principal Principal, stackID string, lease vmlease.Lease) *controlplane.ServerRuntime {
	if s.Servers == nil {
		return nil
	}
	serverID := runtimeidentity.LeaseServerID(string(lease.ID))
	server, err := s.Servers.GetServerRuntime(ctx, principal.TenantID, serverID)
	if err != nil || server == nil || server.ID != serverID || server.OwnerSubjectID != principal.OwnerSubjectID || server.StackID != stackID || server.LeaseID != string(lease.ID) {
		return nil
	}
	return server
}

func validateManagedLease(principal Principal, stackID string, lease vmlease.Lease) error {
	if !managedLeaseVisibleToPrincipal(lease, principal) {
		return ErrForbidden
	}
	if strings.TrimSpace(lease.Metadata["stack_id"]) != strings.TrimSpace(stackID) {
		return fmt.Errorf("%w: managed lease belongs to a different stack", ErrInvalid)
	}
	if !monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) || !lease.ActiveAt(time.Now().UTC()) {
		return fmt.Errorf("%w: managed lease is not active monthly-runtime authority", ErrInvalid)
	}
	if !isPrimaryRoutingRole(lease.Metadata["role"]) {
		return fmt.Errorf("%w: managed lease is not a primary routing target", ErrInvalid)
	}
	return nil
}

func managedLeaseVisibleToPrincipal(lease vmlease.Lease, principal Principal) bool {
	if strings.TrimSpace(lease.Subject.OrgID) != strings.TrimSpace(principal.TenantID) {
		return false
	}
	if strings.TrimSpace(lease.Subject.ID) == strings.TrimSpace(principal.OwnerSubjectID) {
		return true
	}
	return lease.Subject.Kind == vmlease.SubjectOrg
}

func isPrimaryRoutingRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "", "foundation", "control-plane", "primary", "main":
		return true
	default:
		return false
	}
}

func targetFromManagedLease(stackID string, server *controlplane.ServerRuntime, lease vmlease.Lease) Target {
	role := strings.ToLower(strings.TrimSpace(lease.Metadata["role"]))
	if role == "" {
		role = "foundation"
	}
	target := Target{
		StackID: stackID, ServerID: runtimeidentity.LeaseServerID(string(lease.ID)), LeaseID: string(lease.ID),
		Role: role, Provider: firstNonEmpty(lease.Resource.ProviderID, lease.Metadata["lease_provider"], lease.Metadata["simulate_provider_id"]),
		Address: firstNonEmpty(lease.Metadata["runtime_public_ip"], lease.Metadata["node_public_ip"], lease.Metadata["public_ip"], lease.Metadata["runtime_ssh_host"]),
	}
	if server != nil {
		target.LifecycleState = server.LifecycleState
		target.ConnectionState = server.ConnectionState
		derivedConnection, _ := serverregistry.DeriveObservedState(time.Now().UTC(), server.LastHeartbeatAt, anyString(server.Metadata["observed_host_state"]))
		observationFresh := derivedConnection == serverregistry.ConnectionConnected || derivedConnection == serverregistry.ConnectionDegraded
		observedAddress := firstNonEmpty(nestedString(server.Metadata, "host", "public_ip"), anyString(server.Metadata["runtime_public_ip"]), anyString(server.Metadata["node_public_ip"]), anyString(server.Metadata["public_ip"]))
		if observationFresh && observedAddress != "" {
			target.Address = observedAddress
		}
	}
	return target
}

func nestedString(values map[string]any, parent, key string) string {
	if values == nil {
		return ""
	}
	switch nested := values[parent].(type) {
	case map[string]any:
		return anyString(nested[key])
	case map[string]string:
		return strings.TrimSpace(nested[key])
	default:
		return ""
	}
}

func anyString(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}
