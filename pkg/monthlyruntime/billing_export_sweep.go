package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// Day-30 cleanup of the terms 17.2 export window (D-2026-12-03-04, section
// 6.5). Once the export window of a billing-suspended server has ended, the
// sweep
//
//  1. journals the expiry strictly before any change;
//  2. hands the stopped server to provider control through the governed
//     decommission (the same generation claim, address removal and native
//     teardown as an owner decommission), so disk and provider billing stop;
//  3. records the retention deadline of the stack's managed backup store at
//     the window end, so the backup wipe sweeper purges the bucket. A store
//     shared with another still-active lease of the same stack is kept: only
//     the last lease of the stack to leave active inventory retires it;
//  4. marks the lease, so a repeated sweep is a no-op.
//
// It only ever acts on a hold that parses cleanly, is suspended, belongs to
// the lease's current resource generation and whose window has ended. A
// reinstated hold, an open window, a payment dispute without a confirmed
// contract end, a lease that holds only an operator egress
// quarantine and a corrupt hold are never touched; a corrupt hold is
// reported.

const (
	// BillingExportSweepActor is the journal actor of the sweep.
	BillingExportSweepActor = "service:homelab-billing-export-sweep"

	DefaultBillingExportSweepLimit = 25
	MaxBillingExportSweepLimit     = 100
	billingSweepTenantPage         = 100
	// billingSweepMaxPages caps directory pagination per pass so a faulty
	// directory cannot loop unboundedly even if every tenant is distinct.
	billingSweepMaxPages = 1000

	OperationStatusBillingExportWindowExpired = "billing_export_window_expired"
	OperationStatusBillingExportCleanedUp     = "billing_export_cleanup_completed"
	OperationStatusBillingExportCleanupFailed = "billing_export_cleanup_failed"

	// Lease metadata written when the cleanup of an ended window completed.
	MetadataKeyBillingExportCleanedUpAt   = "billing_export_cleanup_completed_at"
	MetadataKeyBillingExportWindowEndedAt = "billing_export_window_ended_at"
	MetadataKeyBillingExportBackupStore   = "billing_export_backup_store"

	// Stable sweep reason codes shared with the suspension results.
	sweepReasonHoldUnreadable   = "hold_unreadable"
	sweepReasonAuditUnavailable = "audit_unavailable"
	// A dispute hold from before ContractEnded was recorded whose old date has
	// passed: kept and reported until Cloud confirms an end or lifts the hold.
	sweepReasonDisputeEndUnconfirmed = "dispute_contract_end_unconfirmed"

	// Backup store outcomes recorded on the lease.
	BillingExportBackupStoreRetired        = "retired"
	BillingExportBackupStoreNone           = "none"
	BillingExportBackupStoreRetainedShared = "retained_shared"
)

// BillingHoldTenantDirectory pages through the tenants the sweep visits, in
// ascending tenant id order after afterTenantID.
type BillingHoldTenantDirectory interface {
	ListBillingHoldTenants(ctx context.Context, afterTenantID string, limit int) ([]string, error)
}

// BackupStoreRetirer records the retention deadline of one stack's managed
// backup store. It must be idempotent, keep an earlier deadline, and report
// retired false with a nil error when the stack has no store.
type BackupStoreRetirer interface {
	RetireBackupStore(ctx context.Context, tenantID, stackID string, wipeAfter time.Time) (bool, error)
}

// BillingHoldSweepFailure names one lease the sweep could not finish. Reason
// is a stable code; no store, provider or node text.
type BillingHoldSweepFailure struct {
	TenantID string `json:"tenant_id"`
	LeaseID  string `json:"lease_id"`
	Reason   string `json:"reason"`
}

// BillingHoldSweepResult is the outcome of one bounded sweep.
type BillingHoldSweepResult struct {
	// Inspected counts leases whose hold was read.
	Inspected int `json:"inspected"`
	// CleanedUp lists the leases whose ended window was cleaned up now.
	CleanedUp []string `json:"cleaned_up"`
	// Decommissioned lists the leases handed to provider teardown now.
	Decommissioned []string `json:"decommissioned"`
	// BackupStoresRetired lists the stacks whose store was retired now.
	BackupStoresRetired []string `json:"backup_stores_retired"`
	// Failures lists every lease left for the next sweep.
	Failures []BillingHoldSweepFailure `json:"failures"`
	// Unreachable lists the managed servers whose homelab nobody can open.
	Unreachable []UnreachableHome `json:"unreachable"`
	// HomesUnread counts servers for which that could not be read. It is no
	// failure of the billing work.
	HomesUnread int `json:"homes_unread"`
	// Truncated reports that the limit stopped the sweep early.
	Truncated bool `json:"truncated"`
}

// OK reports a sweep without failures.
func (r BillingHoldSweepResult) OK() bool { return len(r.Failures) == 0 }

func (s *Service) billingSweepReady() (LeaseLister, error) {
	if err := s.billingHoldReady(); err != nil {
		return nil, err
	}
	if s.BillingHoldTenants == nil {
		return nil, fmt.Errorf("%w: tenant directory unavailable", ErrBillingHoldUnavailable)
	}
	lister, ok := s.Leases.(LeaseLister)
	if !ok {
		return nil, fmt.Errorf("%w: lease listing unavailable", ErrBillingHoldUnavailable)
	}
	return lister, nil
}

// SweepExpiredBillingHolds cleans up at most limit servers whose export window
// has ended (default DefaultBillingExportSweepLimit, at most
// MaxBillingExportSweepLimit). It returns an error only when it could not run
// or could not enumerate; per-lease failures are in the result.
func (s *Service) SweepExpiredBillingHolds(ctx context.Context, limit int) (BillingHoldSweepResult, error) {
	result := BillingHoldSweepResult{CleanedUp: []string{}, Decommissioned: []string{}, BackupStoresRetired: []string{}, Failures: []BillingHoldSweepFailure{}, Unreachable: []UnreachableHome{}}
	lister, err := s.billingSweepReady()
	if err != nil {
		return result, err
	}
	if limit <= 0 {
		limit = DefaultBillingExportSweepLimit
	}
	if limit > MaxBillingExportSweepLimit {
		limit = MaxBillingExportSweepLimit
	}
	budget := limit
	after := ""
	seen := make(map[string]struct{}, billingSweepTenantPage)
	for pages := 0; pages < billingSweepMaxPages; pages++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		tenants, err := s.BillingHoldTenants.ListBillingHoldTenants(ctx, after, billingSweepTenantPage)
		if err != nil {
			return result, fmt.Errorf("%w: tenant directory listing failed: %w", ErrBillingHoldUnavailable, err)
		}
		for _, tenantID := range tenants {
			tenantID = strings.TrimSpace(tenantID)
			if tenantID == "" {
				return result, fmt.Errorf("%w: tenant directory returned empty tenant", ErrBillingHoldUnavailable)
			}
			if _, dup := seen[tenantID]; dup {
				// PostgreSQL collations (e.g. en_US.UTF-8) differ from Go UTF-8
				// byte order on mixed-case IDs, so track seen IDs rather than
				// asserting tenantID > after while still guaranteeing progress.
				return result, fmt.Errorf("%w: tenant directory repeated tenant", ErrBillingHoldUnavailable)
			}
			seen[tenantID] = struct{}{}
			after = tenantID
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if !releasechannel.OwnsTenant(tenantID) {
				continue
			}
			if budget <= 0 {
				result.Truncated = true
				return result, nil
			}
			if budget, err = s.sweepTenantBillingHolds(ctx, lister, tenantID, budget, &result); err != nil {
				return result, err
			}
		}
		if len(tenants) < billingSweepTenantPage {
			return result, nil
		}
	}
	result.Truncated = true
	return result, nil
}

// sweepTenantBillingHolds handles one tenant and returns the remaining budget.
// It returns the context error as soon as the sweep is cancelled, so a
// cancellation is never recorded as a per-lease failure.
func (s *Service) sweepTenantBillingHolds(ctx context.Context, lister LeaseLister, tenantID string, budget int, result *BillingHoldSweepResult) (int, error) {
	leases, err := lister.ListByTenant(ctx, tenantID)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return budget, ctxErr
		}
		result.Failures = append(result.Failures, BillingHoldSweepFailure{TenantID: tenantID, Reason: "lease_listing_failed"})
		return budget, nil
	}
	now := time.Now().UTC()
	for _, lease := range leases {
		if err := ctx.Err(); err != nil {
			return budget, err
		}
		if lease.CustodyClass == vmlease.CustodyCustomerSubstrate || !IsMonthlyRuntimeMetadata(lease.Metadata) {
			continue
		}
		if home, err := s.unreachableHome(ctx, tenantID, lease, now); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return budget, ctxErr
			}
			result.HomesUnread++
			slog.Warn("managed_home_access_unreadable", "lease_id", lease.ID, "error", err)
		} else if home != nil {
			result.Unreachable = append(result.Unreachable, *home)
		}
		if strings.TrimSpace(lease.Metadata[MetadataKeyBillingExportCleanedUpAt]) != "" {
			continue
		}
		record, err := s.BillingHolds.ReadBillingHold(ctx, tenantID, string(lease.ID))
		result.Inspected++
		if err != nil {
			result.Failures = append(result.Failures, BillingHoldSweepFailure{TenantID: tenantID, LeaseID: string(lease.ID), Reason: sweepReasonHoldUnreadable})
			continue
		}
		if !record.Held() {
			continue
		}
		windowEnd, ok := record.windowEnd()
		if record.awaitsContractEnd() {
			if ok && !now.Before(windowEnd) {
				result.Failures = append(result.Failures, BillingHoldSweepFailure{TenantID: tenantID, LeaseID: string(lease.ID), Reason: sweepReasonDisputeEndUnconfirmed})
			}
			continue
		}
		if !ok {
			// A hold without a readable window end is corrupt: it keeps the
			// server and its backups and is reported.
			result.Failures = append(result.Failures, BillingHoldSweepFailure{TenantID: tenantID, LeaseID: string(lease.ID), Reason: "hold_corrupt"})
			continue
		}
		if now.Before(windowEnd) {
			continue
		}
		if budget <= 0 {
			result.Truncated = true
			return 0, nil
		}
		budget--
		if reason := s.expireBillingHold(ctx, lister, tenantID, lease, record, windowEnd, result); reason != "" {
			result.Failures = append(result.Failures, BillingHoldSweepFailure{TenantID: tenantID, LeaseID: string(lease.ID), Reason: reason})
		}
	}
	return budget, nil
}

// expireBillingHold cleans up one lease whose window ended. It returns the
// stable reason of the first failed step, or "" when the cleanup completed.
func (s *Service) expireBillingHold(ctx context.Context, lister LeaseLister, tenantID string, lease vmlease.Lease, record BillingHoldRecord, windowEnd time.Time, result *BillingHoldSweepResult) string {
	genID := vmleases.ResourceGenerationID(lease)
	if genID == "" || strings.TrimSpace(record.ResourceGenerationID) != genID {
		// The hold names another server generation than the lease now has, or
		// the lease names none: never tear down a generation the hold does not
		// provably cover.
		return "hold_generation_mismatch"
	}
	journal := s.billingJournal(ctx, tenantID, lease.ID, BillingExportSweepActor)
	if err := journal(OperationStatusBillingExportWindowExpired, record.ExportWindowEndsAt); err != nil {
		return sweepReasonAuditUnavailable
	}
	fail := func(reason string) string {
		_ = journal(OperationStatusBillingExportCleanupFailed, reason)
		slog.Warn("managed_billing_export_cleanup_failed", "tenant_id", tenantID, "lease_id", lease.ID, "reason", reason)
		return reason
	}
	// 1. Server teardown. A lease that is already cancelled or archived is
	// with provider control (or gone) and is not decommissioned again.
	if LeaseActive(lease) {
		err := s.governedDecommission(ctx, governedDecommissionRequest{
			TenantID: tenantID, LeaseID: lease.ID, OwnerSubjectID: strings.TrimSpace(lease.Subject.ID),
			Actor: BillingExportSweepActor, Reason: GovernedReasonBillingExportWindowExpired,
			ExportWindowEndsAt: windowEnd,
		})
		if err != nil {
			return fail(billingSweepDecommissionReason(err))
		}
		result.Decommissioned = append(result.Decommissioned, string(lease.ID))
	}
	current, tenantLeases, reason := s.verifiedCleanupLease(ctx, lister, tenantID, lease.ID, genID)
	if reason != "" {
		return fail(reason)
	}
	// 2. Backup store retirement at the window end.
	backupOutcome, reason := s.retireBillingBackupStore(ctx, tenantID, current, tenantLeases, windowEnd, result)
	if reason != "" {
		return fail(reason)
	}
	// 3. Idempotency marker on the lease, bound to the exact generation. A
	// lease without a provable digest is never patched with an empty CAS.
	digest, err := vmleases.ResourceGenerationDigest(tenantID, current)
	if err != nil || strings.TrimSpace(digest) == "" {
		return fail("generation_digest_unavailable")
	}
	if _, err := s.Leases.Patch(ctx, tenantID, lease.ID, vmleases.PatchRequest{
		ExpectedResourceGenerationDigest: digest,
		Metadata: map[string]string{
			MetadataKeyBillingExportCleanedUpAt:   time.Now().UTC().Format(time.RFC3339),
			MetadataKeyBillingExportWindowEndedAt: windowEnd.UTC().Format(time.RFC3339),
			MetadataKeyBillingExportBackupStore:   backupOutcome,
		},
	}); err != nil {
		return fail("cleanup_not_recorded")
	}
	result.CleanedUp = append(result.CleanedUp, string(lease.ID))
	if err := journal(OperationStatusBillingExportCleanedUp, "backup_store="+backupOutcome); err != nil {
		slog.Warn("managed_billing_export_cleanup_journal_failed", "tenant_id", tenantID, "lease_id", lease.ID)
	}
	slog.Info("managed_billing_export_cleanup", "tenant_id", tenantID, "lease_id", lease.ID, "backup_store", backupOutcome)
	return ""
}

// verifiedCleanupLease re-reads the tenant after the teardown: the
// shared-store decision and the marker must see this lease's verified
// transition out of active inventory and every other lease's current state,
// never the snapshot the sweep started from. It returns the current lease, the
// tenant's leases and "" or the stable reason the cleanup cannot go on.
func (s *Service) verifiedCleanupLease(ctx context.Context, lister LeaseLister, tenantID string, leaseID vmlease.LeaseID, genID string) (vmlease.Lease, []vmlease.Lease, string) {
	tenantLeases, err := lister.ListByTenant(ctx, tenantID)
	if err != nil {
		return vmlease.Lease{}, nil, "lease_listing_failed"
	}
	current, found := findLease(tenantLeases, leaseID)
	switch {
	case !found:
		return vmlease.Lease{}, nil, "lease_not_found"
	case LeaseActive(current):
		// The teardown is not verified: nothing is retired on doubt.
		return vmlease.Lease{}, nil, "decommission_unverified"
	case vmleases.ResourceGenerationID(current) != genID:
		return vmlease.Lease{}, nil, "generation_superseded"
	}
	return current, tenantLeases, ""
}

// retireBillingBackupStore records the retention deadline of the lease's
// stack store at the window end, unless another lease of the stack is still
// active. It returns the backup outcome and "" or the stable failure reason.
func (s *Service) retireBillingBackupStore(ctx context.Context, tenantID string, lease vmlease.Lease, tenantLeases []vmlease.Lease, windowEnd time.Time, result *BillingHoldSweepResult) (string, string) {
	stackID := strings.TrimSpace(lease.Metadata["stack_id"])
	switch {
	case stackID == "":
		return BillingExportBackupStoreNone, ""
	case stackServedByAnotherRuntime(lease, tenantLeases, stackID):
		// Another server of the same stack is still in active inventory: the
		// shared store stays until the last of them leaves.
		return BillingExportBackupStoreRetainedShared, ""
	case s.BackupRetirer == nil:
		return "", "backup_retire_unavailable"
	}
	retired, err := s.BackupRetirer.RetireBackupStore(ctx, tenantID, stackID, windowEnd)
	if err != nil {
		return "", "backup_retire_failed"
	}
	if !retired {
		return BillingExportBackupStoreNone, ""
	}
	result.BackupStoresRetired = append(result.BackupStoresRetired, stackID)
	return BillingExportBackupStoreRetired, ""
}

// stackServedByAnotherRuntime reports whether any other lease of the same
// stack is still in active inventory. Its hold, generation, fence or place in
// the sweep budget do not matter: as long as another lease of the stack is
// active, the stack's shared backup store stays, so only the last lease of a
// stack to leave active inventory retires it.
func stackServedByAnotherRuntime(lease vmlease.Lease, tenantLeases []vmlease.Lease, stackID string) bool {
	for _, other := range tenantLeases {
		if other.ID != lease.ID && LeaseActive(other) && strings.TrimSpace(other.Metadata["stack_id"]) == stackID {
			return true
		}
	}
	return false
}

func findLease(leases []vmlease.Lease, id vmlease.LeaseID) (vmlease.Lease, bool) {
	for _, lease := range leases {
		if lease.ID == id {
			return lease, true
		}
	}
	return vmlease.Lease{}, false
}

func billingSweepDecommissionReason(err error) string {
	switch {
	case errors.Is(err, ErrReconciliationUnavailable):
		return "decommission_unavailable"
	case errors.Is(err, ErrDecommissionBlockedProtected):
		return "decommission_protected"
	case errors.Is(err, ErrGovernedOwnerMismatch), errors.Is(err, ErrGovernedRequestInvalid):
		return "decommission_refused"
	case errors.Is(err, ErrDecommissionJournalUnavailable):
		return sweepReasonAuditUnavailable
	case errors.Is(err, vmleases.ErrResourceGenerationSuperseded):
		return "generation_superseded"
	default:
		return "decommission_failed"
	}
}
