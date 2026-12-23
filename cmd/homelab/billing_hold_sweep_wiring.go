package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Day-30 expiry of the terms 17.2 export window (D-2026-12-03-04, section
// 6.5). monthlyruntime.SweepExpiredBillingHolds does the cleanup inside each
// tenant's own scope; this file schedules it and gives it its tenant
// directory.
//
// Tenant discovery reads only the governed, secret-free stack tenant directory
// (migration 207, techstack_list_stack_tenant_ids): a bounded keyset page of
// tenant ids through a SECURITY DEFINER function the application and runtime
// system logins may execute, with no privilege on any tenant table. A managed
// server is only ever created for an existing stack (managed-runtime create
// resolves the stack first), so every tenant that can hold a billing hold is in
// that directory. The directory is a superset; the sweep reads leases and
// holds strictly inside each tenant's RLS scope and skips tenants with nothing
// due. No schema change is needed.
//
// One replica sweeps at a time (backgroundlock); the sweep itself stays safe
// to repeat: the governed decommission claims the exact resource generation,
// the backup retirement keeps an earlier deadline and the cleanup marker is a
// generation-bound compare-and-set.

const (
	billingHoldSweepLockName = "homelab/managed-billing-export-sweep"
	billingHoldSweepInterval = time.Hour
	managedRunSweepInterval  = 5 * time.Minute
	// billingHoldSweepTickTimeout bounds one pass, so a stuck store call can
	// never hold the lock (and the next pass) forever.
	billingHoldSweepTickTimeout = 15 * time.Minute
	// billingHoldSweepLoggedFailures caps the per-lease failure lines of one
	// pass; the summary line always carries the full count.
	billingHoldSweepLoggedFailures = 20
	billingHoldDirectoryMaxPage    = 100
)

// stackTenantBillingHoldDirectory serves monthlyruntime.BillingHoldTenantDirectory
// from the stack tenant directory (migration 207).
type stackTenantBillingHoldDirectory struct {
	db *sql.DB
}

func (d stackTenantBillingHoldDirectory) ListBillingHoldTenants(ctx context.Context, afterTenantID string, limit int) ([]string, error) {
	if d.db == nil {
		return nil, errors.New("billing hold tenant directory: database not configured")
	}
	if limit < 1 || limit > billingHoldDirectoryMaxPage {
		return nil, fmt.Errorf("billing hold tenant directory: page limit from 1 to %d is required", billingHoldDirectoryMaxPage)
	}
	// System work reads through the runtime system login; both it and the
	// application login hold EXECUTE on the function and nothing on the table.
	rows, err := tenantcontext.Database(ctx, d.db).QueryContext(ctx,
		`SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`,
		strings.TrimSpace(afterTenantID), limit)
	if err != nil {
		return nil, fmt.Errorf("billing hold tenant directory: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tenants := make([]string, 0, limit)
	for rows.Next() {
		var tenantID string
		if err := rows.Scan(&tenantID); err != nil {
			return nil, fmt.Errorf("billing hold tenant directory: %w", err)
		}
		tenants = append(tenants, tenantID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("billing hold tenant directory: %w", err)
	}
	return tenants, nil
}

var _ monthlyruntime.BillingHoldTenantDirectory = stackTenantBillingHoldDirectory{}

// billingHoldExpirySweep runs the day-30 sweep on an interval. It is created
// at boot, before the monthly-runtime service exists, and bound to it when the
// routes compose the service. Until it is bound a pass does nothing.
type billingHoldExpirySweep struct {
	directory  monthlyruntime.BillingHoldTenantDirectory
	homeAccess monthlyruntime.HomeAccessReader
	lock       *backgroundlock.Locker
	log        *logger.Logger
	interval   time.Duration
	timeout    time.Duration

	mu  sync.RWMutex
	svc *monthlyruntime.Service
}

// newBillingHoldExpirySweep returns nil outside the hosted edition or without
// the control-plane database: only the hosted service provisions managed
// servers, so nothing else can hold a billing hold.
func newBillingHoldExpirySweep(boot *v2Boot, log *logger.Logger) *billingHoldExpirySweep {
	if boot == nil || !boot.saasMode || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return &billingHoldExpirySweep{
		directory:  stackTenantBillingHoldDirectory{db: boot.db.DB},
		homeAccess: postgresHomeAccess{db: boot.db.DB, defaultTenant: boot.defaultTenant},
		lock:       boot.backgroundLock,
		log:        log,
		interval:   billingHoldSweepInterval,
		timeout:    billingHoldSweepTickTimeout,
	}
}

// bind gives the composed service its tenant directory and schedules its
// sweep. A nil sweep leaves the service without a directory, so
// SweepExpiredBillingHolds keeps failing closed.
func (s *billingHoldExpirySweep) bind(svc *monthlyruntime.Service) {
	if s == nil || svc == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	svc.BillingHoldTenants = s.directory
	svc.HomeAccess = s.homeAccess
	s.svc = svc
}

func (s *billingHoldExpirySweep) service() *monthlyruntime.Service {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.svc
}

// Run sweeps once at start and then every interval until ctx ends.
func (s *billingHoldExpirySweep) Run(ctx context.Context) {
	if s == nil {
		return
	}
	if s.service() == nil {
		s.warn("managed_billing_export_sweep_unbound")
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	runTicker := time.NewTicker(managedRunSweepInterval)
	defer runTicker.Stop()
	s.tickRuns(ctx)
	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		case <-runTicker.C:
			s.tickRuns(ctx)
		}
	}
}

// tick runs one pass under the cross-replica lock. A pass another replica
// holds is skipped: the next interval tries again.
func (s *billingHoldExpirySweep) tick(ctx context.Context) {
	if ctx.Err() != nil || s.service() == nil {
		return
	}
	_, err := s.lock.Run(ctx, billingHoldSweepLockName, func(lockedCtx context.Context) {
		s.pass(ctx, lockedCtx)
	})
	if err != nil && ctx.Err() == nil {
		s.warn("managed_billing_export_sweep_lock_failed", "error", err)
	}
}

// pass runs one bounded sweep and logs its outcome. A panic is contained to
// the pass, so the loop and the other background work keep running.
func (s *billingHoldExpirySweep) pass(loopCtx, lockedCtx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.fail("managed_billing_export_sweep_panic", "panic", fmt.Sprint(r))
		}
	}()
	svc := s.service()
	if svc == nil {
		return
	}
	passCtx, cancel := context.WithTimeout(lockedCtx, s.timeout)
	defer cancel()
	result, err := svc.SweepExpiredBillingHolds(passCtx, monthlyruntime.MaxBillingExportSweepLimit)
	shuttingDown := loopCtx.Err() != nil
	reportUnreachableHomes(s.log, result.Unreachable)
	partial := len(result.CleanedUp) > 0 || len(result.Failures) > 0 || result.Truncated
	if err != nil && shuttingDown && !partial {
		// Shutdown with no partial work to record: the leases not reached are
		// swept by the next boot.
		return
	}
	for i, failure := range result.Failures {
		if i == billingHoldSweepLoggedFailures {
			break
		}
		s.warn("managed_billing_export_sweep_lease_failed",
			"tenant_id", failure.TenantID, "lease_id", failure.LeaseID, "reason", failure.Reason)
	}
	summary := []any{
		"inspected", result.Inspected,
		"cleaned_up", len(result.CleanedUp),
		"decommissioned", len(result.Decommissioned),
		"backup_stores_retired", len(result.BackupStoresRetired),
		"failures", len(result.Failures),
		"unreachable_homes", len(result.Unreachable),
		"homes_unread", result.HomesUnread,
		"truncated", result.Truncated,
	}
	// Every completed pass logs one line, including an empty one, so the
	// hourly run itself is observable in production logs.
	if err != nil && !shuttingDown {
		s.warn("managed_billing_export_sweep_failed", append(summary, "error", err)...)
		return
	}
	s.info("managed_billing_export_sweep", summary...)
}

func (s *billingHoldExpirySweep) info(msg string, args ...any) {
	if s.log != nil {
		s.log.Info(msg, args...)
	}
}

func (s *billingHoldExpirySweep) warn(msg string, args ...any) {
	if s.log != nil {
		s.log.Warn(msg, args...)
	}
}

func (s *billingHoldExpirySweep) fail(msg string, args ...any) {
	if s.log != nil {
		s.log.Error(msg, args...)
	}
}

func (s *billingHoldExpirySweep) tickRuns(ctx context.Context) {
	if s.service() == nil || ctx.Err() != nil {
		return
	}
	_, err := s.lock.Run(ctx, "homelab/managed-run-expiry-sweep", func(locked context.Context) {
		pass, cancel := context.WithTimeout(locked, s.timeout)
		defer cancel()
		if err := s.service().SweepExpiredRuns(pass); err != nil {
			s.warn("managed_run_expiry_failed", "error", err)
		}
	})
	if err != nil {
		s.warn("managed_run_expiry_lock_failed", "error", err)
	}
}
