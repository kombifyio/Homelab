package orchestrator

import (
	"context"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

const (
	applicationUpdateLock = "homelab/automatic-application-updates"
	updateTenantPage      = 8
	// The next page of an unfinished sweep follows soon. A finished sweep
	// rests: a new version starts within a minute, and every pass reads the
	// database.
	updateSweepPause = 5 * time.Second
	updateIdlePause  = time.Minute
)

type updateTenantCursor struct {
	service, pending string
}

type applicationSweep struct {
	afterTenant string
	// Keep progress only for tenants with unfinished pages. These are
	// scan hints. On restart a fresh scan recovers the same durable jobs.
	remaining map[string]updateTenantCursor
	// Tenants this sweep is done with. They wait for the unfinished ones, so
	// every tenant starts the next sweep together and the sweep can end. A
	// failed tenant is done too and resumes at its cursor in the next sweep.
	finished map[string]bool
	// Tenants listed since the directory was last read from its start.
	listed map[string]bool
}

type applicationTick struct {
	tenants, committed, held, pendingWake, recovered, expired, failed int
}

type automaticJobReader interface {
	GetJobForRecovery(context.Context, string, string) (*controlplane.Job, error)
}

// RunAutomaticApplicationUpdates is the background entry point. Its caller
// owns the system context and lifecycle. It admits nothing on its own: each
// reservation and dispatch requires the owner's Automatic setting, the owner's
// hours when they chose some, and a fresh signed feed with a newer version.
func (o *Orchestrator) RunAutomaticApplicationUpdates(ctx context.Context, lock *backgroundlock.Locker) error {
	if o == nil || lock == nil || o.cfg.AutomaticUpdates == nil || o.cfg.AdvancedIssuer == nil ||
		o.queue == nil || !o.ownsJobType(jobs.JobTypeStackKitLifecycle) || !o.queue.HasHandler(jobs.JobTypeStackKitLifecycle) {
		return ErrStackKitLifecycleUnavailable
	}
	reader, ok := o.jobStore.(automaticJobReader)
	if !ok {
		return ErrStackKitLifecycleUnavailable
	}
	if _, ok := o.jobStore.(transactionalServiceJobs); !ok {
		return ErrStackKitLifecycleUnavailable
	}
	scan := applicationSweep{remaining: make(map[string]updateTenantCursor)}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			tick, cancel := context.WithTimeout(ctx, 30*time.Second)
			var result applicationTick
			ran, err := lock.Run(tick, applicationUpdateLock, func(held context.Context) {
				result = scan.run(held, o, reader)
			})
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				result.failed++
				o.log.Warn("automatic_application_lock_failed")
			} else if ran && (result.failed+result.pendingWake+result.committed+result.expired+result.recovered > 0) {
				o.log.Info("automatic_application_pass", "tenants", result.tenants, "committed", result.committed,
					"held", result.held, "pending_wake", result.pendingWake, "recovered", result.recovered,
					"expired", result.expired, "failed", result.failed)
			}
			timer.Reset(scan.pause(result))
		}
	}
}

// pause is short while tenants or pages of this sweep remain. A pass with
// failures rests as well, so a broken read is not repeated every few seconds.
func (s *applicationSweep) pause(last applicationTick) time.Duration {
	if last.failed == 0 && (s.afterTenant != "" || s.unfinished()) {
		return updateSweepPause
	}
	return updateIdlePause
}

func (s *applicationSweep) unfinished() bool {
	for tenant := range s.remaining {
		if !s.finished[tenant] {
			return true
		}
	}
	return false
}

func (s *applicationSweep) finish(tenant string) {
	if s.finished == nil {
		s.finished = make(map[string]bool)
	}
	s.finished[tenant] = true
}

func (s *applicationSweep) run(ctx context.Context, o *Orchestrator, reader automaticJobReader) (result applicationTick) {
	store := o.cfg.AutomaticUpdates
	tenants, err := store.StackTenants(ctx, s.afterTenant, updateTenantPage)
	if err != nil {
		result.failed++
		return
	}
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			return
		}
		s.afterTenant = tenant
		if s.listed == nil {
			s.listed = make(map[string]bool)
		}
		s.listed[tenant] = true
		if !releasechannel.OwnsTenant(tenant) {
			delete(s.remaining, tenant)
			continue
		}
		if s.finished[tenant] {
			continue
		}
		result.tenants++
		failedBefore := result.failed
		cur := s.remaining[tenant]
		// A stopped service is no longer a discovery candidate, but its
		// earlier reservation still needs to finish or expire.
		page, err := store.Pending(ctx, tenant, cur.pending)
		if err != nil {
			result.failed++
			s.finish(tenant)
			continue
		}
		result.expired += page.Expired
		// Share ten seconds across the tenant page. A slow wake in each
		// tenant must not consume the entire thirty-second pass.
		wakeCtx, cancel := context.WithTimeout(ctx, 10*time.Second/time.Duration(len(tenants)))
		cur.pending = o.wakePendingApplications(wakeCtx, reader, tenant, cur.pending, page, &result)
		cancel()
		if ctx.Err() == nil {
			pass, scanErr := o.ScheduleAutomaticApplicationUpdates(ctx, tenant, cur.service)
			if scanErr != nil && pass.PendingWake+pass.Failed == 0 {
				result.failed++
			}
			cur.service = pass.NextServiceID
			result.committed += pass.Committed
			result.pendingWake += pass.PendingWake
			result.held += pass.Held
			result.failed += pass.Failed
		}
		s.remember(tenant, cur)
		if result.failed > failedBefore {
			s.finish(tenant)
		}
	}
	if len(tenants) < updateTenantPage {
		s.afterTenant = ""
		for tenant := range s.remaining {
			if !s.listed[tenant] { // its last stack is gone
				delete(s.remaining, tenant)
			}
		}
		s.listed = nil
		if !s.unfinished() {
			s.finished = nil
		}
	}
	return
}

func (s *applicationSweep) remember(tenant string, cur updateTenantCursor) {
	if cur == (updateTenantCursor{}) {
		delete(s.remaining, tenant)
		s.finish(tenant)
		return
	}
	if s.remaining == nil {
		s.remaining = make(map[string]updateTenantCursor)
	}
	s.remaining[tenant] = cur
	if len(s.remaining) > automaticRecoveryCursorLimit {
		for key := range s.remaining {
			if key != tenant {
				delete(s.remaining, key)
				break
			}
		}
	}
}

// Bound this tenant's wake attempts within the shared pass deadline.
// An interrupted page resumes after the last attempt. Earlier failures
// remain eligible under the same claim until it expires. The scan can
// reach them again once the pending cursor wraps.
func (o *Orchestrator) wakePendingApplications(ctx context.Context, reader automaticJobReader, tenant, after string, page controlplane.PendingUpdatePage, result *applicationTick) string {
	for _, id := range page.Jobs {
		if ctx.Err() != nil {
			return after
		}
		woke, err := o.wakeAutomaticApplication(ctx, reader, tenant, id)
		after = id
		if err != nil {
			result.failed++
		}
		if woke {
			result.recovered++
		}
	}
	return page.NextID
}

// Only wake a committed job. Do not call enqueueWithSync, which can create
// a missing row or persist a recovery payload. StartJob and the handler's
// locked dispatch check remain mandatory even after a successful wake.
func (o *Orchestrator) wakeAutomaticApplication(ctx context.Context, reader automaticJobReader, tenant, id string) (bool, error) {
	if existing, present := o.queue.Get(id); present && !existing.Snapshot().PersistenceSuppressed {
		return false, nil
	}
	row, err := reader.GetJobForRecovery(ctx, tenant, id)
	if err != nil {
		return false, err
	}
	if row == nil || row.ID != id || row.TenantID != tenant || row.StackID == "" ||
		row.Type != string(jobs.JobTypeStackKitLifecycle) || row.State != persistentStatePending ||
		row.StartedAt != nil || row.CompletedAt != nil {
		return false, nil
	}
	p := row.Payload
	if _, dispatched := p["automatic_update_dispatch"]; dispatched ||
		p["tenant_id"] != tenant || p["operation"] != jobs.StackKitLifecycleApplicationUpdate ||
		p["owner_approved"] != false || p["automatic_policy_authorized"] != true ||
		p["durable_job_id"] != id || p["automatic_policy_claim_id"] != id || len(jobRecoveryRedactedKeys(p)) != 0 {
		return false, ErrStackKitLifecycleUnavailable
	}
	deadline, err := time.Parse(time.RFC3339, stringFromAny(p["automatic_execute_before"]))
	if err != nil {
		return false, err
	}
	replaced, err := o.pendingJobIsSuperseded(ctx, tenant, *row)
	if err != nil || replaced {
		return false, err
	}
	if !deadline.After(time.Now()) || ctx.Err() != nil {
		return false, ctx.Err()
	}
	job := &jobs.Job{ID: id, Type: jobs.JobTypeStackKitLifecycle, TargetType: targetTypeStack,
		TargetID: row.StackID, Payload: p, Result: row.Result, MaxAttempts: 1}
	if err := job.BindTenantID(tenant); err != nil {
		return false, err
	}
	if err := o.enqueueReservedJob(job, tenant); err != nil {
		return false, err
	}
	return true, nil
}
