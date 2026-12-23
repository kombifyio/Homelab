package monthlyruntime

import (
	"context"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// A managed server keeps running and costing money until the provider has
// deleted it. If nobody can open its homelab any more, nobody sees it and nobody
// can end it: on 2026-11-10 a tenant move left one behind, and its lease was
// renewed for weeks; on 2026-12-21 a provider failed the deletion of another.
// The hourly billing sweep already visits every lease of every tenant that ever
// held a homelab, so it reports these servers too. It changes nothing on them.

// Reasons why a managed server runs without a homelab anybody can open.
const (
	UnreachableHomeDeleted         = "homelab_deleted"
	UnreachableHomeOwnerOutside    = "owner_not_in_tenant"
	UnreachableHomeDeletionPending = "deletion_unfinished"
)

// deletionReportedAfter is how long a deletion may take before it is reported.
// It covers a provider that still builds the server and all bounded attempts.
const deletionReportedAfter = 2 * time.Hour

// HomeAccessReader answers, inside one tenant, whether the homelab of a
// managed server still exists and whether its owner can open the tenant.
type HomeAccessReader interface {
	ReadHomeAccess(ctx context.Context, tenantID, stackID string, owner vmlease.Subject) (HomeAccess, error)
}

// HomeAccess is the answer of a HomeAccessReader.
type HomeAccess struct {
	HomeExists    bool
	OwnerAdmitted bool
}

// UnreachableHome names one managed server whose homelab nobody can open.
type UnreachableHome struct {
	TenantID   string `json:"tenant_id"`
	LeaseID    string `json:"lease_id"`
	ProviderID string `json:"provider_id"`
	Reason     string `json:"reason"`
}

// unreachableHome returns the finding for one lease, or nil. Only a lease under
// native provider control can hold a server at a provider.
func (s *Service) unreachableHome(ctx context.Context, tenantID string, lease vmlease.Lease, now time.Time) (*UnreachableHome, error) {
	if s.HomeAccess == nil {
		return nil, nil
	}
	if !LeaseActive(lease) && (lease.CancelledAt == nil || now.Before(lease.CancelledAt.Add(deletionReportedAfter))) {
		return nil, nil
	}
	inventory, ok := s.Leases.(LeaseInventoryReader)
	if !ok {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	record, err := inventory.GetInventory(ctx, tenantID, lease.ID)
	if err != nil {
		return nil, err
	}
	if !vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) {
		return nil, nil
	}
	finding := &UnreachableHome{TenantID: tenantID, LeaseID: string(lease.ID), ProviderID: lease.Resource.ProviderID}
	if !LeaseActive(lease) {
		if s.CleanupReadback == nil {
			return nil, ErrCleanupReadbackUnavailable
		}
		facts, err := s.CleanupReadback.ReadManagedRuntimeCleanup(ctx, tenantID, lease.ID)
		if err != nil {
			return nil, err
		}
		if !facts.ServerBound || facts.ServerTerminal || facts.CapacityReleased {
			return nil, nil
		}
		finding.Reason = UnreachableHomeDeletionPending
		return finding, nil
	}
	access, err := s.HomeAccess.ReadHomeAccess(ctx, tenantID, strings.TrimSpace(lease.Metadata["stack_id"]), lease.Subject)
	if err != nil {
		return nil, err
	}
	// The product shows a lease only inside its own tenant and to its subject.
	visible := LeaseVisibleToOwner(lease, tenantID, lease.Subject.ID) &&
		(lease.Subject.Kind != vmlease.SubjectOrg || strings.TrimSpace(lease.Subject.ID) == tenantID)
	switch {
	case !access.HomeExists:
		finding.Reason = UnreachableHomeDeleted
	case !access.OwnerAdmitted, !visible:
		finding.Reason = UnreachableHomeOwnerOutside
	default:
		return nil, nil
	}
	return finding, nil
}
