package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

const (
	automaticRecoveryTenantsPerPass  = 50
	automaticRecoveryClaimsPerTenant = 10
	automaticRecoveryClaimsPerPass   = 200
	automaticRecoveryCursorLimit     = 1024
	automaticRecoveryTimeLimit       = 5 * time.Second
)

// automaticUpdateRecoveryStore discovers candidate identities across tenants.
// RecoverAutomaticUpdate is the transaction authority for every candidate.
// Only an unchanged, pending job with a claimed authorization is returned.
type automaticUpdateRecoveryStore interface {
	ListAutomaticUpdateTenants(context.Context, string, int) ([]string, error)
	ListAutomaticUpdateClaims(context.Context, string, string, int) ([]string, error)
	RecoverAutomaticUpdate(context.Context, string, string) (*controlplane.Job, error)
}

// The cursor is only a scheduling hint. Authority remains in the store and
// the normal StartJob and dispatch checks. At most one page per tenant is
// processed in a pass, so a busy tenant cannot prevent others from advancing.
type automaticUpdateRecoveryCursor struct {
	afterTenant string
	afterClaim  map[string]string
}

func (r *JobExecutionReclaimer) recoverAutomaticUpdates(parent context.Context) error {
	store, ok := r.store.(automaticUpdateRecoveryStore)
	if !ok || r.orch == nil || r.orch.queue == nil || !r.orch.ownsJobType(jobs.JobTypeStackKitLifecycle) {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, automaticRecoveryTimeLimit)
	defer cancel()
	cursor := &r.automaticUpdates
	if cursor.afterClaim == nil {
		cursor.afterClaim = make(map[string]string)
	}

	var failures []error
	examined := 0
	for visited := 0; visited < automaticRecoveryTenantsPerPass && examined < automaticRecoveryClaimsPerPass; visited++ {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		tenants, err := store.ListAutomaticUpdateTenants(ctx, cursor.afterTenant, 1)
		if err != nil {
			return errors.Join(append(failures, fmt.Errorf("list automatic update tenants: %w", err))...)
		}
		if len(tenants) == 0 {
			cursor.afterTenant = ""
			return errors.Join(failures...)
		}
		tenant := tenants[0]
		cursor.afterTenant = tenant
		if !releasechannel.OwnsTenant(tenant) {
			delete(cursor.afterClaim, tenant)
			continue
		}

		limit := min(automaticRecoveryClaimsPerTenant, automaticRecoveryClaimsPerPass-examined)
		ids, err := store.ListAutomaticUpdateClaims(ctx, tenant, cursor.afterClaim[tenant], limit)
		if err != nil {
			failures = append(failures, fmt.Errorf("list automatic update claims: %w", err))
			continue
		}
		for _, id := range ids {
			// A pass timeout must not advance past work it never inspected.
			if err := ctx.Err(); err != nil {
				return errors.Join(append(failures, err)...)
			}
			examined++
			// A failed candidate is reconsidered when the cursor wraps.
			cursor.afterClaim[tenant] = id
			row, err := store.RecoverAutomaticUpdate(ctx, tenant, id)
			if err != nil {
				failures = append(failures, fmt.Errorf("recover automatic update: %w", err))
				continue
			}
			if row == nil || row.ID != id || row.TenantID != tenant ||
				row.State != persistentStatePending || jobs.JobType(row.Type) != jobs.JobTypeStackKitLifecycle {
				continue
			}
			r.orch.requeuePendingJobRows(ctx, tenant, time.Now().UTC(), []controlplane.Job{*row}, false)
		}
		if len(ids) < limit {
			delete(cursor.afterClaim, tenant)
		}
		// Limit process-local memory even for a directory with many busy
		// tenants. Evicted cursors restart at the beginning on a later pass.
		if len(cursor.afterClaim) > automaticRecoveryCursorLimit {
			for key := range cursor.afterClaim {
				if key != tenant {
					delete(cursor.afterClaim, key)
					break
				}
			}
		}
	}
	return errors.Join(failures...)
}
