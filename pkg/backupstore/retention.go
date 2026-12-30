package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

// Retirement is the durable decommission state of one managed backup store.
type Retirement struct {
	// StoreRef names the store at the provider (StoreRef). Empty is the stack's
	// first one.
	StoreRef  string
	TokenID   string
	WipeAfter time.Time
	Wiped     bool
}

// WipeDue names one store whose retention deadline has passed. StoreRef names
// the store at the provider.
type WipeDue struct {
	TenantID, StackID, NodeRef, TokenID, StoreRef string
	// TargetID is the enumeration target the sweep paged by, unsplit
	// (stack_id, or stack_id/node_ref beside it).
	TargetID string
}

// Retire records the retention deadline durably. An earlier deadline already
// on the row is kept, so a retried decommission never extends retention.
func (s *PostgresCustodyStore) Retire(ctx context.Context, tenantID, stackID, nodeRef string, wipeAfter time.Time) (Retirement, error) {
	return s.retireStore(ctx, tenantID, stackID, nodeRef, wipeAfter, "")
}

// PrepareHomeEnd stops normal backup access before teardown. Its deadline
// belongs to ordinary backups only. A copy can start its own 30 days only
// after the destroy job's final, owner-checked reconciliation. A handover
// can already have revoked the writer without retiring its store.
func (s *PostgresCustodyStore) PrepareHomeEnd(ctx context.Context, tenantID, stackID, nodeRef string, wipeAfter time.Time, ownerID string) (Retirement, error) {
	if strings.TrimSpace(ownerID) == "" {
		return Retirement{}, ErrInvalidCustody
	}
	return s.retireStore(ctx, tenantID, stackID, nodeRef, wipeAfter, ownerID)
}

func (s *PostgresCustodyStore) retireStore(ctx context.Context, tenantID, stackID, nodeRef string, wipeAfter time.Time, homeOwner string) (Retirement, error) {
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	if tenantID == "" || stackID == "" || wipeAfter.IsZero() {
		return Retirement{}, fmt.Errorf("%w: tenant id, stack id and wipe deadline are required", ErrInvalidCustody)
	}
	var out Retirement
	var wiped sql.NullTime
	var generation int
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {

		// A billing export has its own cutoff. Never leave a stale binding
		// masking it, even when the ordinary backup deadline already passed.
		current := `wipe_after = least(wipe_after, $4), ` + ClearHomeEnd + `, ` + OwnerAccessEnded
		former := `store_wipe_after = least(store_wipe_after, $4), ` + ClearHomeEnd
		args := []any{tenantID, stackID, nodeRef, wipeAfter.UTC()}
		if homeOwner != "" {
			var owner string
			var archived bool
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(owner_subject_id,''), deleted_at IS NOT NULL
                FROM stacks WHERE tenant_id=$1 AND id=$2 FOR NO KEY UPDATE`, tenantID, stackID).Scan(&owner, &archived); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrInvalidCustody
				}
				return err
			}
			if owner != homeOwner {
				return ErrInvalidCustody
			}
			if archived {
				return ErrCustodyNotFound
			}
			args = append(args, homeOwner)
			current = `copies_home_binding = CASE
                    WHEN wipe_after IS NULL AND wiped_at IS NULL AND token_id <> ''
                        AND copies_erasure_request = '' AND copies_home_binding = ''
                    THEN ` + activeHomeBinding("$5::text", "$4::timestamptz") + ` ELSE copies_home_binding END,
                wipe_after = COALESCE(wipe_after, $4), ` + ordinaryOwnerAccessEnded
			former = `copies_home_binding = CASE
                    WHEN NOT store_given_up AND store_token_id <> ''
                        AND (store_wipe_after IS NULL OR state = 'restored' AND store_wipe_after > clock_timestamp())
                        AND copies_home_binding = '' AND copies_erasure_request = ''
                    THEN ` + formerHomeBinding("$5::text", "least(store_wipe_after, $4::timestamptz)") + ` ELSE copies_home_binding END,
                ` + endOpenHomeRestore + `,
                store_wipe_after = CASE WHEN copies_home_binding <> '' THEN store_wipe_after
                    ELSE LEAST(store_wipe_after, $4) END`
		}
		err := tx.QueryRowContext(ctx, `
            UPDATE stack_backup_stores SET `+current+`
            WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
            RETURNING token_id, wipe_after, wiped_at, generation
        `, args...).Scan(&out.TokenID, &out.WipeAfter, &wiped, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCustodyNotFound
		}
		if err != nil {
			return err
		}
		// The stores of servers the home was restored from go with it.
		_, err = tx.ExecContext(ctx, `
            UPDATE stack_home_restores SET `+former+`, store_given_up = true
            WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND store_wiped_at IS NULL
        `, args...)
		return err
	})
	if err != nil {
		return Retirement{}, fmt.Errorf("retire managed backup custody: %w", err)
	}
	out.Wiped, out.StoreRef = wiped.Valid, StoreRef(stackID, generation)
	return out, nil
}

// MarkTokenRevoked records that the per-stack token is gone at the provider.
// From then on the custody row is no longer served to backup operations.
func (s *PostgresCustodyStore) MarkTokenRevoked(ctx context.Context, tenantID, stackID, nodeRef, tokenID string) error {
	return s.markRetirement(ctx, tenantID, stackID, nodeRef, tokenID, false, "token_revoked_at = COALESCE(token_revoked_at, now())")
}

// MarkWiped records that the bucket and token are gone at the provider.
func (s *PostgresCustodyStore) MarkWiped(ctx context.Context, tenantID, stackID, nodeRef, tokenID string) error {
	return s.markRetirement(ctx, tenantID, stackID, nodeRef, tokenID, true,
		OwnerAccessEnded+", wiped_at = COALESCE(wiped_at, now()), token_revoked_at = COALESCE(token_revoked_at, now())")
}

func (s *PostgresCustodyStore) markRetirement(ctx context.Context, tenantID, stackID, nodeRef, tokenID string, wiped bool, assignment string) error {
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	if tenantID == "" || stackID == "" {
		return fmt.Errorf("%w: tenant id and stack id are required", ErrInvalidCustody)
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET `+assignment+`
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND token_id = $4
            AND wipe_after IS NOT NULL AND (NOT $5 OR wipe_after <= now())`, tenantID, stackID, nodeRef, tokenID, wiped)
		return recordedStoreChange(result, err)
	})
}

// A delayed provider response may only settle the access that it named.
func recordedStoreChange(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("the backup store changed before the provider confirmed the operation")
	}
	return nil
}

// DueWipes lists stores past their retention deadline across tenants.
func (s *PostgresCustodyStore) DueWipes(ctx context.Context, now time.Time, afterTenant, afterTarget string, limit int) ([]WipeDue, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id, stack_id, token_id
		FROM techstack_list_due_backup_wipes($1, $2, $3, $4)
	`, now.UTC(), strings.TrimSpace(afterTenant), strings.TrimSpace(afterTarget), limit)
	if err != nil {
		return nil, fmt.Errorf("list due backup wipes: %w", err)
	}
	defer rows.Close()
	var due []WipeDue
	for rows.Next() {
		var item WipeDue
		if err := rows.Scan(&item.TenantID, &item.TargetID, &item.TokenID); err != nil {
			return nil, fmt.Errorf("scan due backup wipe: %w", err)
		}
		// The enumeration target is stack_id or stack_id/node_ref (migration
		// 254): split it back into the stack and its server's node.
		item.StackID, item.NodeRef = SplitStackTarget(item.TargetID)
		due = append(due, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range due {
		if due[i].StoreRef, err = s.CurrentStoreRef(ctx, due[i].TenantID, due[i].StackID, due[i].NodeRef); err != nil {
			return nil, fmt.Errorf("name the store of a due backup wipe: %w", err)
		}
	}
	return due, nil
}

// EndingStore is one managed store that ends together with others.
type EndingStore struct {
	// RestoreID is set for the store of a lost server.
	StackID, NodeRef, RestoreID, Bucket, TokenID string
	// Due: its deadline has passed, not only that of the others.
	Due, TokenRevoked bool
	// Quiet: its access ended long enough ago that nothing can arrive any more.
	Quiet bool
	// Released: its Home Assistant copies may go (copiesReleased).
	Released bool
}

// EndingStores checks every unwiped store during removal, even when a former
// store is due days earlier. Being included in the check never makes another
// store due. An independent former store of a live home still ends alone.
func (s *PostgresCustodyStore) EndingStores(ctx context.Context, tenantID, stackID, restoreID string, now time.Time, quiet time.Duration) ([]EndingStore, error) {
	var stores []EndingStore
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH target AS (
				SELECT $2::text AS stack_id, true AS together WHERE $2 <> '' AND $3 = ''
				UNION ALL
				SELECT stack_id, store_given_up FROM stack_home_restores
				WHERE tenant_id = $1 AND id = $3 AND $3 <> '' AND $2 = '' AND store_wiped_at IS NULL
			), stores AS (
				SELECT stack_id, node_ref, '' AS restore_id, bucket, token_id, token_revoked_at AS closed_at, wipe_after,
					`+copiesReleased+` AS released, false AS restore_read, true AS given_up,
					wipe_after IS NOT NULL OR copies_home_binding <> '' OR copies_erasure_request <> '' AS ending
				FROM stack_backup_stores
				WHERE tenant_id = $1 AND wiped_at IS NULL AND stack_id IN (SELECT stack_id FROM target)
				UNION ALL
				SELECT stack_id, node_ref, id, store_bucket, store_token_id, store_token_revoked_at, store_wipe_after,
					`+formerCopiesReleased+`, read_token_id <> '', store_given_up,
					copies_home_binding <> '' OR copies_erasure_request <> ''
				FROM stack_home_restores
				WHERE tenant_id = $1 AND store_wiped_at IS NULL AND stack_id IN (SELECT stack_id FROM target)
			), candidates AS (
				SELECT stores.*,
					(restore_id <> '' AND restore_id = $3) OR (given_up AND target.together) AS addressed,
					bool_or(ending) OVER (PARTITION BY stack_id) OR EXISTS (
						SELECT 1 FROM stacks s WHERE s.tenant_id = $1 AND s.id = stores.stack_id AND s.deleted_at IS NOT NULL
					) AS closing
				FROM stores JOIN target USING (stack_id)
			)
			SELECT stack_id, node_ref, restore_id, bucket, token_id,
				addressed AND COALESCE(wipe_after <= $4, false), closed_at IS NOT NULL,
				NOT restore_read AND wipe_after IS NOT NULL AND COALESCE(closed_at <= now() - make_interval(secs => $5), false),
				COALESCE(released, false)
			FROM candidates WHERE closing OR (addressed AND wipe_after <= $4 + interval '1 day')
			ORDER BY restore_id, stack_id, node_ref`,
			tenantID, stackID, restoreID, now.UTC(), quiet.Seconds())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var store EndingStore
			if err := rows.Scan(&store.StackID, &store.NodeRef, &store.RestoreID, &store.Bucket, &store.TokenID, &store.Due, &store.TokenRevoked, &store.Quiet, &store.Released); err != nil {
				return err
			}
			stores = append(stores, store)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list the stores of a home that end together: %w", err)
	}
	return stores, nil
}

// BackupStoreAbsent reports whether the stack's off-site bucket is provably
// gone: either it never had one, or the wipe completed. A store inside its
// retention window is present.
func (s *PostgresCustodyStore) BackupStoreAbsent(ctx context.Context, tenantID, stackID string) (bool, error) {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return false, fmt.Errorf("%w: tenant id and stack id are required", ErrInvalidCustody)
	}
	absent := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		// Absent once no store row of the stack is left unwiped: every
		// server's bucket is gone, however many servers the stack has. The store
		// of a server the home was restored from is a store of the home too.
		var remaining int
		err := tx.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND wiped_at IS NULL) +
			(SELECT count(*) FROM stack_home_restores WHERE tenant_id = $1 AND stack_id = $2 AND store_wiped_at IS NULL)`, tenantID, stackID).Scan(&remaining)
		absent = err == nil && remaining == 0
		return err
	})
	return absent, err
}

// RetentionRepository is the durable state the Retirer drives.
type RetentionRepository interface {
	// Billing retires a store with its own deadline, without confirming a home end.
	Retire(ctx context.Context, tenantID, stackID, nodeRef string, wipeAfter time.Time) (Retirement, error)
	PrepareHomeEnd(ctx context.Context, tenantID, stackID, nodeRef string, wipeAfter time.Time, ownerID string) (Retirement, error)
	MarkTokenRevoked(ctx context.Context, tenantID, stackID, nodeRef, tokenID string) error
	MarkWiped(ctx context.Context, tenantID, stackID, nodeRef, tokenID string) error
	DueWipes(ctx context.Context, now time.Time, afterTenant, afterTarget string, limit int) ([]WipeDue, error)
	StoreNodes(ctx context.Context, tenantID, stackID string) ([]string, error)
	// EndingStores lists the stores not emptied yet that end together with one
	// store: with a store of the stack, or with the former store restoreID.
	EndingStores(ctx context.Context, tenantID, stackID, restoreID string, now time.Time, quiet time.Duration) ([]EndingStore, error)
	FormerStoreRepository
}

// StoreWiper is the provider side of decommission.
type StoreWiper interface {
	RevokeToken(ctx context.Context, tokenID string) error
	Wipe(ctx context.Context, storeRef, nodeRef, tokenID string, purger ObjectPurger) error
}

const (
	wipeSweepBatch = 50
	wipeSweepLock  = "backupstore/wipe-sweep"

	// WriteQuiet is how long a store rests after its access ended before anything
	// in it is deleted. The provider may accept a revoked key for up to a minute,
	// and a request it accepted may still be sending a copy. No record of ours says
	// so reliably, so every store waits. It is less than the time between two
	// sweeps: one ends the access and the next one empties.
	WriteQuiet = 50 * time.Minute
	// maxQuietHere is how long a decommission itself waits; the sweep does the rest.
	maxQuietHere = 5 * time.Minute
)

// errStoreResting: a store that ends has not rested long enough. That is no
// failure; the store stays open and the next sweep looks again.
var errStoreResting = errors.New("the access to a store of this home ended too recently to empty it")

// Retirer decommissions a managed backup store: the token is revoked at once,
// the bucket is wiped when the stored retention deadline passes.
type Retirer struct {
	repo   RetentionRepository
	wiper  StoreWiper
	purger ObjectPurger
	// released deletes Home Assistant copies; nil keeps every one (DeleteReleasedCopies).
	released ReleasedCopyPurger
	now      func() time.Time
}

// NewRetirer needs a purger to ever wipe; with a nil purger a wipe fails
// closed rather than leaving objects behind a deleted bucket record.
func NewRetirer(repo RetentionRepository, wiper StoreWiper, purger ObjectPurger) (*Retirer, error) {
	if repo == nil || wiper == nil {
		return nil, errors.New("managed backup retirer requires a retention repository and a store wiper")
	}
	return &Retirer{repo: repo, wiper: wiper, purger: purger, now: func() time.Time { return time.Now().UTC() }}, nil
}

// DecommissionStack decommissions every server's store of one stack (the
// destroy path, separate from a confirmed account erasure), the
// stores of lost servers too. It is idempotent, and a stack that never had a
// store is a no-op. It ends every access. With retention <= 0 the stores are due
// at once: the sweep empties them after WriteQuiet. Only with a short quiet, which
// is for a tenant without anybody's data, it waits and empties them itself.
func (r *Retirer) DecommissionStack(ctx context.Context, tenantID, stackID, ownerID string, retention, quiet time.Duration) error {
	nodes, err := r.repo.StoreNodes(ctx, tenantID, stackID)
	if err != nil {
		return err
	}
	now := r.now()
	var (
		failures []error
		due      []WipeDue
		former   []FormerStore
	)
	for _, node := range nodes {
		stores, retireErr := r.retire(ctx, tenantID, stackID, node, ownerID, now.Add(max(retention, 0)), &due)
		former = append(former, stores...)
		if errors.Is(retireErr, ErrInvalidCustody) {
			// A stale destroy request cannot drive even pending revocations
			// of a different owner. Their own sweep still settles them.
			return retireErr
		}
		if retireErr != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", node, retireErr))
		}
	}
	if accessErr := r.endOwnerAccesses(ctx, tenantID, stackID); accessErr != nil {
		// It ends by itself at the latest, and the sweep tries again.
		slog.WarnContext(ctx, "owner_access_not_ended", "stack_id", stackID, "error", accessErr)
	}
	if len(failures) > 0 {
		// A store that could not be retired is unknown to the look for retained
		// copies, so none is emptied now.
		return errors.Join(failures...)
	}
	if retention > 0 || quiet > maxQuietHere || len(due)+len(former) == 0 {
		return nil
	}
	if err := sleepContext(ctx, quiet+time.Second); err != nil {
		return err
	}
	for _, item := range due {
		if err := r.wipe(ctx, item, quiet); err != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", item.NodeRef, err))
		}
	}
	for _, store := range former {
		if _, err := r.wipeFormer(ctx, store, now, quiet); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// retire records the deadline of one server's store and ends the access to it
// and to the stores of lost servers, which go the same way, also when the home
// has no store of its own yet: during a restore it is counted as wiped. It
// deletes no copy; a store that is due already is added to due.
func (r *Retirer) retire(ctx context.Context, tenantID, stackID, nodeRef, ownerID string, wipeAfter time.Time, due *[]WipeDue) ([]FormerStore, error) {
	retirement, err := r.repo.PrepareHomeEnd(ctx, tenantID, stackID, nodeRef, wipeAfter, ownerID)
	if errors.Is(err, ErrCustodyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var failures []error
	if !retirement.Wiped {
		if err := r.revoke(ctx, tenantID, stackID, nodeRef, retirement.TokenID); err != nil {
			failures = append(failures, err)
		}
		if !retirement.WipeAfter.After(r.now()) {
			*due = append(*due, WipeDue{TenantID: tenantID, StackID: stackID, NodeRef: nodeRef, TokenID: retirement.TokenID, StoreRef: retirement.StoreRef})
		}
	}
	former, err := r.repo.FormerStores(ctx, tenantID, stackID, nodeRef)
	if err != nil {
		return nil, errors.Join(append(failures, err)...)
	}
	for i := range former {
		if err := r.endFormerAccess(ctx, &former[i]); err != nil {
			failures = append(failures, err)
		}
	}
	return former, errors.Join(failures...)
}

func (r *Retirer) revoke(ctx context.Context, tenantID, stackID, nodeRef, tokenID string) error {
	if err := r.wiper.RevokeToken(ctx, tokenID); err != nil {
		return fmt.Errorf("revoke managed backup token: %w", err)
	}
	if err := r.repo.MarkTokenRevoked(ctx, tenantID, stackID, nodeRef, tokenID); err != nil {
		return fmt.Errorf("record managed backup token revocation: %w", err)
	}
	return nil
}

// wipe empties one store past its deadline.
func (r *Retirer) wipe(ctx context.Context, item WipeDue, quiet time.Duration) error {
	storeRef := item.StoreRef
	if storeRef == "" {
		storeRef = item.StackID
	}
	purger, err := r.mayEmpty(ctx, item.TenantID, item.StackID, "", BucketNameFor(storeRef, item.NodeRef), item.TokenID, quiet)
	if err != nil {
		return err
	}
	if err := r.empty(ctx, storeRef, item.NodeRef, item.TokenID, purger); err != nil {
		return err
	}
	return r.repo.MarkWiped(ctx, item.TenantID, item.StackID, item.NodeRef, item.TokenID)
}

// mayEmpty answers what may empty the store when nothing of this home has to stay. It first ends the
// access to every store that is due, so a store that cannot be emptied yet is at
// least closed. Then it looks into all stores that end together before the first
// one loses anything: one retained copy that was not released, one store that has not rested or one unclear
// answer keeps them all, and their rows keep saying so.
func (r *Retirer) mayEmpty(ctx context.Context, tenantID, stackID, restoreID, bucket, tokenID string, quiet time.Duration) (ObjectPurger, error) {
	stores, err := r.repo.EndingStores(ctx, tenantID, stackID, restoreID, r.now(), quiet)
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, store := range stores {
		if store.TokenRevoked || !store.Due {
			continue
		}
		if err := r.closeStore(ctx, tenantID, store); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	at := slices.IndexFunc(stores, func(store EndingStore) bool { return store.Bucket == bucket })
	if at < 0 || !stores[at].Due || stores[at].TokenID != tokenID {
		return nil, errors.New("wipe managed backup store: the store is not due under this name any more")
	}
	if r.purger == nil {
		return nil, errNoPurger
	}
	// Whoever still reads a copy of this home loses that access before anything goes.
	if err := r.endOwnerAccesses(ctx, tenantID, stores[0].StackID); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(stores, func(store EndingStore) bool { return !store.Quiet }) {
		return nil, errStoreResting
	}
	if r.released != nil {
		// Never start a partial account purge. All stores of this ending
		// home must have the same authority to discard protected copies.
		first := stores[0].Released
		if slices.ContainsFunc(stores, func(store EndingStore) bool { return store.Released != first }) {
			return nil, errors.New("the backup stores do not share a confirmed release")
		}
	}
	for _, store := range stores {
		if err := r.purgerOf(store).CheckRetained(ctx, store.Bucket); err != nil {
			return nil, fmt.Errorf("wipe managed backup store: %w", err)
		}
	}
	return r.purgerOf(stores[at]), nil
}

func (r *Retirer) closeStore(ctx context.Context, tenantID string, store EndingStore) error {
	if store.RestoreID == "" {
		return r.revoke(ctx, tenantID, store.StackID, store.NodeRef, store.TokenID)
	}
	return r.closeFormer(ctx, &FormerStore{TenantID: tenantID, RestoreID: store.RestoreID, TokenID: store.TokenID})
}

var errNoPurger = errors.New("wipe managed backup store: object purger is not configured")

func (r *Retirer) empty(ctx context.Context, storeRef, nodeRef, tokenID string, purger ObjectPurger) error {
	if purger == nil {
		return errNoPurger
	}
	if err := r.wiper.Wipe(ctx, storeRef, nodeRef, tokenID, purger); err != nil {
		return fmt.Errorf("wipe managed backup store: %w", err)
	}
	return nil
}

// SweepDue wipes every store past its deadline and settles what restores left
// behind. A failing store does not stop the others; the joined error reports
// each, and the next pass retries them.
func (r *Retirer) SweepDue(ctx context.Context) (int, error) {
	wiped, err := r.sweepStores(ctx)
	former, formerErr := r.sweepFormer(ctx)
	return wiped + former, errors.Join(err, formerErr)
}

func (r *Retirer) sweepStores(ctx context.Context) (int, error) {
	var (
		wiped                    int
		failures                 []error
		afterTenant, afterTarget string
	)
	now := r.now()
	for {
		due, err := r.repo.DueWipes(ctx, now, afterTenant, afterTarget, wipeSweepBatch)
		if err != nil {
			return wiped, errors.Join(append(failures, err)...)
		}
		for _, item := range due {
			afterTenant, afterTarget = item.TenantID, item.TargetID
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if !releasechannel.OwnsTenant(item.TenantID) {
				continue
			}
			err := r.wipe(ctx, item, WriteQuiet)
			if errors.Is(err, errStoreResting) {
				continue
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("stack %s: %w", item.StackID, err))
				continue
			}
			wiped++
		}
		if len(due) < wipeSweepBatch {
			return wiped, errors.Join(failures...)
		}
	}
}

// Run sweeps on an interval until the context ends. lock keeps the replicas of
// a rolling deploy from sweeping at once: a second sweep with an older list
// could empty the store a home got after the first one had wiped the former.
func (r *Retirer) Run(ctx context.Context, interval time.Duration, lock *backgroundlock.Locker, onError func(error)) {
	if r == nil {
		return
	}
	pass := func() {
		var sweepErr error
		_, err := lock.Run(ctx, wipeSweepLock, func(ctx context.Context) { _, sweepErr = r.SweepDue(ctx) })
		if err = errors.Join(err, sweepErr); err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
	}
	pass()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}

var _ RetentionRepository = (*PostgresCustodyStore)(nil)
var _ StoreWiper = (*Client)(nil)
