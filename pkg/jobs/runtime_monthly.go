package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

type MonthlyRuntimeTargetResolver struct {
	Service interface {
		Action(context.Context, monthlyruntime.ActionRequest) (*monthlyruntime.RuntimeResponse, error)
	}
	Leases interface {
		GetInventory(context.Context, string, vmlease.LeaseID) (*vmleases.LeaseInventoryRecord, error)
	}
	Servers interface {
		GetServerRuntime(context.Context, string, string) (*controlplane.ServerRuntime, error)
	}
	CredentialDecryptor func(string) (string, error)
}

func NewMonthlyRuntimeTargetResolver(service interface {
	Action(context.Context, monthlyruntime.ActionRequest) (*monthlyruntime.RuntimeResponse, error)
}, servers ...interface {
	GetServerRuntime(context.Context, string, string) (*controlplane.ServerRuntime, error)
}) *MonthlyRuntimeTargetResolver {
	resolver := &MonthlyRuntimeTargetResolver{Service: service, CredentialDecryptor: defaultManagedRuntimeCredentialDecryptor}
	if len(servers) > 0 {
		resolver.Servers = servers[0]
	}
	if svc, ok := service.(*monthlyruntime.Service); ok {
		if inventory, inventoryOK := svc.Leases.(interface {
			GetInventory(context.Context, string, vmlease.LeaseID) (*vmleases.LeaseInventoryRecord, error)
		}); inventoryOK {
			resolver.Leases = inventory
		}
	}
	return resolver
}

func (r *MonthlyRuntimeTargetResolver) ResolveManagedRuntimeTarget(ctx context.Context, req ManagedRuntimeTargetRequest) (*ManagedRuntimeTarget, error) {
	if r == nil || r.Service == nil {
		return nil, fmt.Errorf("monthly runtime target resolver is not configured")
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("tenant_id is required to resolve managed runtime target")
	}
	leaseID := strings.TrimSpace(req.LeaseID)
	if leaseID == "" {
		return nil, fmt.Errorf("lease_id is required to resolve managed runtime target")
	}
	ready, metadataFallback, err := r.resolvePersistedManagedRuntimeTarget(ctx, tenantID, leaseID, req.Provider)
	if err != nil || ready != nil {
		return ready, err
	}
	ready, metadataFallback, err = r.resolvePrimedManagedRuntimeTarget(
		ctx, tenantID, strings.TrimSpace(req.OwnerID), leaseID, req.Provider, metadataFallback,
	)
	if err != nil || ready != nil {
		return ready, err
	}
	return r.resolveManagedRuntimeSSHInfo(ctx, tenantID, leaseID, req, metadataFallback)
}

func (r *MonthlyRuntimeTargetResolver) resolvePersistedManagedRuntimeTarget(
	ctx context.Context,
	tenantID, leaseID string,
	provider string,
) (*ManagedRuntimeTarget, *ManagedRuntimeTarget, error) {
	metadata, pendingErr := r.leaseMetadataTargetOrPending(ctx, tenantID, leaseID)
	if metadata != nil {
		candidate, ready := r.prepareManagedRuntimeTargetCandidate(ctx, tenantID, leaseID, metadata, provider)
		if ready {
			return candidate, nil, nil
		}
		return nil, candidate, nil
	}
	canonical, err := r.canonicalServerTarget(ctx, tenantID, leaseID)
	if err != nil {
		return nil, nil, err
	}
	if canonical != nil {
		candidate, ready := r.prepareManagedRuntimeTargetCandidate(ctx, tenantID, leaseID, canonical, provider)
		if ready {
			return candidate, nil, nil
		}
		return nil, candidate, nil
	}
	if pendingErr != nil {
		return nil, nil, pendingErr
	}
	return nil, nil, nil
}

func (r *MonthlyRuntimeTargetResolver) resolvePrimedManagedRuntimeTarget(
	ctx context.Context,
	tenantID, ownerID, leaseID string,
	provider string,
	fallback *ManagedRuntimeTarget,
) (*ManagedRuntimeTarget, *ManagedRuntimeTarget, error) {
	if err := r.primeManagedRuntimeAddress(ctx, tenantID, ownerID, leaseID); err != nil {
		return nil, fallback, nil
	}
	target, pendingErr := r.leaseMetadataTargetOrPending(ctx, tenantID, leaseID)
	if target == nil && pendingErr == nil {
		return nil, fallback, nil
	}
	if target == nil {
		return nil, nil, pendingErr
	}
	candidate, ready := r.prepareManagedRuntimeTargetCandidate(ctx, tenantID, leaseID, target, provider)
	if ready {
		return candidate, nil, nil
	}
	return nil, candidate, nil
}

func (r *MonthlyRuntimeTargetResolver) prepareManagedRuntimeTargetCandidate(
	ctx context.Context,
	tenantID, leaseID string,
	target *ManagedRuntimeTarget,
	provider string,
) (*ManagedRuntimeTarget, bool) {
	target = attachManagedProviderCredential(target, provider)
	target = r.overlayObservedPublicIP(ctx, tenantID, leaseID, target)
	return target, managedRuntimeTargetHasRuntimeActionCredential(target)
}

func (r *MonthlyRuntimeTargetResolver) resolveManagedRuntimeSSHInfo(
	ctx context.Context,
	tenantID, leaseID string,
	req ManagedRuntimeTargetRequest,
	metadataFallback *ManagedRuntimeTarget,
) (*ManagedRuntimeTarget, error) {
	resp, err := r.Service.Action(ctx, monthlyruntime.ActionRequest{
		TenantID: tenantID,
		UserID:   strings.TrimSpace(req.OwnerID),
		LeaseID:  vmlease.LeaseID(leaseID),
		Action:   serverruntime.RuntimeActionSSHInfo,
		// Background rollout target resolution for an already-authorized lease:
		// entitlement was enforced at stack/lease creation and cannot be re-checked
		// here (no SaaS edge entitlement headers in the deploy job context).
		Internal: true,
	})
	if err != nil {
		if errors.Is(err, monthlyruntime.ErrEnrollmentPending) {
			if terminalErr := r.leaseEnrollmentFailure(ctx, tenantID, leaseID); terminalErr != nil {
				return nil, terminalErr
			}
			if pendingErr := r.leaseEnrollmentPendingCause(ctx, tenantID, leaseID, err); pendingErr != nil {
				return nil, pendingErr
			}
		}
		if metadataFallback != nil && managedRuntimeTargetCredentialLookupTimedOut(err) {
			return nil, managedRuntimeTargetCredentialUnavailableAfterRuntimeActionError(leaseID, metadataFallback, err)
		}
		return nil, err
	}
	target := ManagedRuntimeTargetFromRuntimeResponse(resp)
	if target != nil {
		target.Source = firstNonEmpty(target.Source, "monthly-runtime")
		target, ready := r.prepareManagedRuntimeTargetCandidate(ctx, tenantID, leaseID, target, req.Provider)
		if !ready {
			return nil, managedRuntimeTargetCredentialUnavailableError(leaseID, target)
		}
		return target, nil
	}
	if metadataFallback != nil {
		return nil, managedRuntimeTargetCredentialUnavailableError(leaseID, metadataFallback)
	}
	return nil, nil
}

func (r *MonthlyRuntimeTargetResolver) canonicalServerTarget(ctx context.Context, tenantID, leaseID string) (*ManagedRuntimeTarget, error) {
	if r == nil || r.Servers == nil {
		return nil, nil
	}
	server, err := r.Servers.GetServerRuntime(ctx, tenantID, runtimeidentity.LeaseServerID(leaseID))
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	target := ManagedRuntimeTargetFromMetadata(stringMapFromAny(server.Metadata))
	if target == nil {
		return nil, nil
	}
	lease, err := r.nativeActiveLease(ctx, tenantID, leaseID)
	if err != nil {
		return nil, err
	}
	target, err = r.enrichTargetFromLeaseMetadata(target, lease.Metadata)
	if err != nil {
		return nil, err
	}
	target.Source = "canonical-server"
	return target, nil
}

func (r *MonthlyRuntimeTargetResolver) overlayObservedPublicIP(ctx context.Context, tenantID, leaseID string, target *ManagedRuntimeTarget) *ManagedRuntimeTarget {
	return applyObservedPublicIP(target, r.observedGuardPublicIP(ctx, tenantID, leaseID))
}

func (r *MonthlyRuntimeTargetResolver) observedGuardPublicIP(ctx context.Context, tenantID, leaseID string) string {
	if r == nil || r.Servers == nil {
		return ""
	}
	server, err := r.Servers.GetServerRuntime(ctx, tenantID, runtimeidentity.LeaseServerID(leaseID))
	if err != nil || server == nil {
		return ""
	}
	return observedPublicIPFromServerMetadata(server.Metadata)
}

func observedPublicIPFromServerMetadata(metadata map[string]any) string {
	if len(metadata) == 0 {
		return ""
	}
	host := mapFromInterface(metadata["host"])
	return firstNonEmpty(stringFromMap(host, "public_ip"), stringFromMap(metadata, "public_ip"))
}

func applyObservedPublicIP(target *ManagedRuntimeTarget, observedIP string) *ManagedRuntimeTarget {
	target = cloneManagedRuntimeTarget(target)
	observedIP = strings.TrimSpace(observedIP)
	if target == nil || observedIP == "" {
		return target
	}
	if target.Host == observedIP && (target.PublicIP == "" || target.PublicIP == observedIP) {
		return target
	}
	target.Host = observedIP
	target.PublicIP = observedIP
	if !strings.Contains(target.Source, "guard-inventory") {
		target.Source = firstNonEmpty(target.Source, "lease-metadata") + "+guard-inventory"
	}
	return normalizeManagedRuntimeTarget(target)
}

func (r *MonthlyRuntimeTargetResolver) primeManagedRuntimeAddress(ctx context.Context, tenantID, ownerID, leaseID string) error {
	if r == nil || r.Service == nil {
		return nil
	}
	_, err := r.Service.Action(ctx, monthlyruntime.ActionRequest{
		TenantID: tenantID,
		UserID:   strings.TrimSpace(ownerID),
		LeaseID:  vmlease.LeaseID(strings.TrimSpace(leaseID)),
		Action:   serverruntime.RuntimeActionStatus,
		Internal: true,
	})
	return err
}
