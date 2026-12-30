package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

// FormerStore is the store of a lost server whose home came back on another one,
// or is on its way there (stack_home_restores, migration 255).
type FormerStore struct {
	TenantID, RestoreID, StoreRef, TokenID string
	TokenRevoked, Wiped                    bool
	// WipeAfter is zero while the store is kept without an end.
	WipeAfter time.Time
	// Needed: the home has no complete copy anywhere else, so the store stays
	// past WipeAfter.
	Needed bool
	// ReadTokenID is a read access nobody uses any more: the job it was made for
	// does not run, its time is over, or the home is gone.
	ReadTokenID string
}

// FormerStoreRepository is the durable state of the former stores.
type FormerStoreRepository interface {
	// FormerStores lists what is left of the former stores of one server of a
	// stack. The end of the home also ends the read access of a restore that still runs.
	FormerStores(ctx context.Context, tenantID, stackID, nodeRef string) ([]FormerStore, error)
	// UnsettledFormerStores lists those of a tenant that are due to be wiped or
	// hold a read access nobody uses any more.
	UnsettledFormerStores(ctx context.Context, tenantID string, now time.Time) ([]FormerStore, error)
	// TenantsWithStacks pages through the tenants that hold a stack.
	TenantsWithStacks(ctx context.Context, after string, limit int) ([]string, error)
	MarkFormerStore(ctx context.Context, store FormerStore, wiped bool) error
	// ForgetReadAccess records that a revoked read access is gone.
	ForgetReadAccess(ctx context.Context, store FormerStore) error
	OwnerAccessRepository
}

func (s *PostgresCustodyStore) formerStores(ctx context.Context, tenantID, unusedAccess, where string, args ...any) ([]FormerStore, error) {
	var stores []FormerStore
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT f.id, f.store_ref, f.store_token_id, f.store_token_revoked_at IS NOT NULL, f.store_wiped_at IS NOT NULL, f.store_wipe_after,
				CASE WHEN f.unused THEN f.read_token_id ELSE '' END, f.needed
			FROM (SELECT r.*, r.read_token_id <> '' AND (`+unusedAccess+`) AS unused, `+storeStillNeeded+` AS needed FROM stack_home_restores r WHERE r.tenant_id = $1) f
			WHERE `+where+` ORDER BY f.id`, append([]any{tenantID}, args...)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			store := FormerStore{TenantID: tenantID}
			var wipeAfter sql.NullTime
			if err := rows.Scan(&store.RestoreID, &store.StoreRef, &store.TokenID, &store.TokenRevoked, &store.Wiped, &wipeAfter, &store.ReadTokenID, &store.Needed); err != nil {
				return err
			}
			store.WipeAfter = wipeAfter.Time
			stores = append(stores, store)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list the former backup stores of a home: %w", err)
	}
	return stores, nil
}

func (s *PostgresCustodyStore) FormerStores(ctx context.Context, tenantID, stackID, nodeRef string) ([]FormerStore, error) {
	return s.formerStores(ctx, strings.TrimSpace(tenantID), `true`, `f.stack_id = $2 AND f.node_ref = $3 AND (f.store_wiped_at IS NULL OR f.unused)`, strings.TrimSpace(stackID), strings.TrimSpace(nodeRef))
}

func (s *PostgresCustodyStore) UnsettledFormerStores(ctx context.Context, tenantID string, now time.Time) ([]FormerStore, error) {
	return s.formerStores(ctx, tenantID, `r.read_token_expires_at <= $2 OR NOT EXISTS (SELECT 1 FROM jobs j
			WHERE j.tenant_id = r.tenant_id AND j.id = r.job_id AND j.state NOT IN ('completed', 'failed', 'cancelled'))`,
		`f.unused OR (f.store_wiped_at IS NULL AND f.store_wipe_after <= $2 AND (NOT f.needed OR f.store_token_revoked_at IS NULL))`, now.UTC())
}

func (s *PostgresCustodyStore) TenantsWithStacks(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := tenantcontext.Database(ctx, s.db).QueryContext(ctx, `SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list tenants for the former backup stores: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tenants []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return nil, err
		}
		tenants = append(tenants, tenant)
	}
	return tenants, rows.Err()
}

func (s *PostgresCustodyStore) MarkFormerStore(ctx context.Context, store FormerStore, wiped bool) error {
	return s.withTenant(ctx, store.TenantID, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_token_revoked_at = COALESCE(store_token_revoked_at, now()),
			store_wiped_at = CASE WHEN $3 THEN COALESCE(store_wiped_at, now()) ELSE store_wiped_at END,
			state = CASE WHEN $3 AND state = 'open' THEN 'ended' ELSE state END
			WHERE tenant_id = $1 AND id = $2 AND store_token_id = $4 AND store_wipe_after IS NOT NULL
              AND (NOT $3 OR store_wipe_after <= now())`, store.TenantID, store.RestoreID, wiped, store.TokenID)
		return recordedStoreChange(result, err)
	})
}

func (s *PostgresCustodyStore) ForgetReadAccess(ctx context.Context, store FormerStore) error {
	return s.withTenant(ctx, store.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET read_token_id = '', read_token_expires_at = NULL
			WHERE tenant_id = $1 AND id = $2 AND read_token_id = $3`, store.TenantID, store.RestoreID, store.ReadTokenID)
		return err
	})
}

// An open restore may still complete or start a new attempt. End it in
// the transaction giving up the store, before revoking its access outside
// PostgreSQL. Otherwise an old worker could rewrite the download deadline.
const endOpenHomeRestore = `read_token_expires_at = CASE WHEN read_token_id <> '' THEN LEAST(read_token_expires_at, now()) ELSE read_token_expires_at END,
    state = CASE WHEN state = 'open' THEN 'ended' ELSE state END`

// RetireStoresOfOwner makes every off-site store of a person's homes due now,
// the stores of lost servers too, and ends the restores that need one. Erasing
// an account keeps no copies for later and orders no server. The sweep empties
// the stores; until then their rows are all that names the buckets.
// Only confirmed account erasure comes here. Authorizing the deletion of a
// protected copy is a separate step in ReleaseCopiesOfErased.
func (s *PostgresCustodyStore) RetireStoresOfOwner(ctx context.Context, tenantID, ownerID string) error {
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET `+OwnerAccessEnded+`, `+ClearHomeEnd+`,
				wipe_after = CASE WHEN wiped_at IS NULL THEN LEAST(wipe_after, now()) ELSE wipe_after END
			WHERE tenant_id = $1
			AND stack_id IN (SELECT s.id FROM stacks s WHERE s.tenant_id = $1 AND s.owner_subject_id = $2)`, tenantID, ownerID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores r SET `+ClearHomeEnd+`, store_wipe_after = LEAST(r.store_wipe_after, now()), store_given_up = true,
                `+endOpenHomeRestore+`
			FROM stacks s WHERE r.tenant_id = $1 AND r.store_wiped_at IS NULL
				AND s.tenant_id = r.tenant_id AND s.id = r.stack_id AND s.owner_subject_id = $2`, tenantID, ownerID)
		return err
	})
	if err != nil {
		return fmt.Errorf("retire the backup stores of an erased person: %w", err)
	}
	return nil
}

// settleFormer ends every access nobody needs any more and wipes the store once
// its deadline has passed. The only complete copy of a home is never wiped: every
// end of a plan, a home or an account gives its stores up first.
func (r *Retirer) settleFormer(ctx context.Context, store FormerStore, now time.Time) (wiped bool, err error) {
	if err := r.endFormerAccess(ctx, &store); err != nil {
		return false, err
	}
	wiped, err = r.wipeFormer(ctx, store, now, WriteQuiet)
	if errors.Is(err, errStoreResting) {
		return false, nil
	}
	return wiped, err
}

func (r *Retirer) endFormerAccess(ctx context.Context, store *FormerStore) error {
	if store.ReadTokenID != "" {
		if err := r.wiper.RevokeToken(ctx, store.ReadTokenID); err != nil {
			return fmt.Errorf("restore %s: revoke read access: %w", store.RestoreID, err)
		}
		if err := r.repo.ForgetReadAccess(ctx, *store); err != nil {
			return fmt.Errorf("restore %s: record the revoked read access: %w", store.RestoreID, err)
		}
	}
	if store.Wiped || store.WipeAfter.IsZero() || store.TokenRevoked {
		return nil
	}
	return r.closeFormer(ctx, store)
}

func (r *Retirer) closeFormer(ctx context.Context, store *FormerStore) error {
	if err := r.wiper.RevokeToken(ctx, store.TokenID); err != nil {
		return fmt.Errorf("restore %s: revoke managed backup token: %w", store.RestoreID, err)
	}
	if err := r.repo.MarkFormerStore(ctx, *store, false); err != nil {
		return fmt.Errorf("restore %s: record managed backup token revocation: %w", store.RestoreID, err)
	}
	store.TokenRevoked = true
	return nil
}

func (r *Retirer) wipeFormer(ctx context.Context, store FormerStore, now time.Time, quiet time.Duration) (wiped bool, err error) {
	if store.Wiped || store.WipeAfter.IsZero() || store.WipeAfter.After(now) || store.Needed {
		return false, nil
	}
	// StoreRef names the whole store; only the one server of a stack has formers.
	purger, err := r.mayEmpty(ctx, store.TenantID, "", store.RestoreID, BucketNameFor(store.StoreRef, ""), store.TokenID, quiet)
	if err != nil {
		return false, fmt.Errorf("restore %s: %w", store.RestoreID, err)
	}
	if err := r.empty(ctx, store.StoreRef, "", store.TokenID, purger); err != nil {
		return false, fmt.Errorf("restore %s: %w", store.RestoreID, err)
	}
	return true, r.repo.MarkFormerStore(ctx, store, true)
}

func (r *Retirer) sweepFormer(ctx context.Context) (int, error) {
	var (
		wiped    int
		failures []error
		after    string
	)
	now := r.now()
	for {
		tenants, err := r.repo.TenantsWithStacks(ctx, after, wipeSweepBatch)
		if err != nil {
			return wiped, errors.Join(append(failures, err)...)
		}
		for _, tenant := range tenants {
			after = tenant
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if !releasechannel.OwnsTenant(tenant) {
				continue
			}
			if err := r.endOwnerAccesses(ctx, tenant, ""); err != nil {
				failures = append(failures, err)
			}
			stores, err := r.repo.UnsettledFormerStores(ctx, tenant, now)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			for _, store := range stores {
				done, err := r.settleFormer(ctx, store, now)
				if err != nil {
					failures = append(failures, err)
				}
				if done {
					wiped++
				}
			}
		}
		if ctx.Err() != nil || len(tenants) < wipeSweepBatch {
			return wiped, errors.Join(failures...)
		}
	}
}

var _ FormerStoreRepository = (*PostgresCustodyStore)(nil)
