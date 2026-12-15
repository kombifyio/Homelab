package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

// SweepExpiredRuns admits native teardown after the owner's run deadline even
// if the client disappeared. Failed admissions retain custody for the next pass;
// provider reconciliation proves absence before releasing capacity.
func (s *Service) SweepExpiredRuns(ctx context.Context) error {
	if s == nil || s.BillingHoldTenants == nil || !s.ForceDecommissionReady() {
		return ErrReconciliationUnavailable
	}
	lister, ok := s.Leases.(LeaseLister)
	if !ok {
		return ErrReconciliationUnavailable
	}
	after := ""
	seen := map[string]bool{}
	var failures []error
	attempts := 0
	for page := 0; page < billingSweepMaxPages; page++ {
		tenants, err := s.BillingHoldTenants.ListBillingHoldTenants(ctx, after, billingSweepTenantPage)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, tenant := range tenants {
			if tenant == "" || seen[tenant] {
				return errors.Join(append(failures, fmt.Errorf("managed run directory did not advance"))...)
			}
			seen[tenant] = true
			after = tenant
			if !releasechannel.OwnsTenant(tenant) {
				continue
			}
			leases, err := lister.ListByTenant(ctx, tenant)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			for _, lease := range leases {
				if err := ctx.Err(); err != nil {
					return errors.Join(append(failures, err)...)
				}
				if strings.TrimSpace(lease.Metadata[vmlease.MetadataRunID]) == "" || lease.CustodyClass != "" ||
					!IsMonthlyRuntimeMetadata(lease.Metadata) || lease.ValidUntil.IsZero() || time.Now().Before(lease.ValidUntil) {
					continue
				}
				if readback, err := s.cleanupStatusForRecord(ctx, tenant, lease); err == nil && readback.RunEvidenceRetained && readback.Lease.ObservedTerminal && readback.ProviderOperation.CapacityReleased && readback.ProviderOperation.AbsenceEvidenceRef != "" {
					continue
				}
				if attempts == 20 {
					return errors.Join(append(failures, fmt.Errorf("managed run sweep teardown budget exhausted"))...)
				}
				attempts++
				if err := s.governedDecommission(ctx, governedDecommissionRequest{
					TenantID: tenant, LeaseID: lease.ID, OwnerSubjectID: lease.Subject.ID,
					Actor: "service:managed-run-expiry", Reason: GovernedReasonRunExpired, RunExpiresAt: lease.ValidUntil,
				}); err != nil {
					failures = append(failures, fmt.Errorf("managed run teardown: %w", err))
				}
			}
		}
		if len(tenants) < billingSweepTenantPage {
			return errors.Join(failures...)
		}
	}
	return errors.Join(append(failures, fmt.Errorf("managed run sweep directory truncated"))...)
}
