package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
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
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	if tenantID == "" || stackID == "" || wipeAfter.IsZero() {
		return Retirement{}, fmt.Errorf("%w: tenant id, stack id and wipe deadline are required", ErrInvalidCustody)
	}
	var out Retirement
	var wiped sql.NullTime
	var generation int
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			UPDATE stack_backup_stores
			SET wipe_after = COALESCE(wipe_after, $4), `+OwnerAccessEnded+`
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
			RETURNING token_id, wipe_after, wiped_at, generation
		`, tenantID, stackID, nodeRef, wipeAfter.UTC()).Scan(&out.TokenID, &out.WipeAfter, &wiped, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCustodyNotFound
		}
		if err != nil {
			return err
		}
		// The stores of servers the home was restored from go with it.
		_, err = tx.ExecContext(ctx, `
			UPDATE stack_home_restores SET store_wipe_after = LEAST(store_wipe_after, $4), store_given_up = true
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND store_wiped_at IS NULL
		`, tenantID, stackID, nodeRef, wipeAfter.UTC())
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
func (s *PostgresCustodyStore) MarkTokenRevoked(ctx context.Context, tenantID, stackID, nodeRef string) error {
	return s.markRetirement(ctx, tenantID, stackID, nodeRef, "token_revoked_at = COALESCE(token_revoked_at, now())")
}

// MarkWiped records that the bucket and token are gone at the provider.
func (s *PostgresCustodyStore) MarkWiped(ctx context.Context, tenantID, stackID, nodeRef string) error {
	return s.markRetirement(ctx, tenantID, stackID, nodeRef,
		OwnerAccessEnded+", wiped_at = COALESCE(wiped_at, now()), token_revoked_at = COALESCE(token_revoked_at, now())")
}

func (s *PostgresCustodyStore) markRetirement(ctx context.Context, tenantID, stackID, nodeRef, assignment string) error {
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	if tenantID == "" || stackID == "" {
		return fmt.Errorf("%w: tenant id and stack id are required", ErrInvalidCustody)
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET `+assignment+`
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, tenantID, stackID, nodeRef)
		return err
	})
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
	Retire(ctx context.Context, tenantID, stackID, nodeRef string, wipeAfter time.Time) (Retirement, error)
	MarkTokenRevoked(ctx context.Context, tenantID, stackID, nodeRef string) error
	MarkWiped(ctx context.Context, tenantID, stackID, nodeRef string) error
	DueWipes(ctx context.Context, now time.Time, afterTenant, afterTarget string, limit int) ([]WipeDue, error)
	StoreNodes(ctx context.Context, tenantID, stackID string) ([]string, error)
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
)

// Retirer decommissions a managed backup store: the token is revoked at once,
// the bucket is wiped when the stored retention deadline passes.
type Retirer struct {
	repo   RetentionRepository
	wiper  StoreWiper
	purger ObjectPurger
	now    func() time.Time
}

// NewRetirer needs a purger to ever wipe; with a nil purger a wipe fails
// closed rather than leaving objects behind a deleted bucket record.
func NewRetirer(repo RetentionRepository, wiper StoreWiper, purger ObjectPurger) (*Retirer, error) {
	if repo == nil || wiper == nil {
		return nil, errors.New("managed backup retirer requires a retention repository and a store wiper")
	}
	return &Retirer{repo: repo, wiper: wiper, purger: purger, now: func() time.Time { return time.Now().UTC() }}, nil
}

// Decommission is idempotent. A stack that never had an off-site store is a
// no-op. With retention <= 0 the bucket is wiped before it returns.
func (r *Retirer) Decommission(ctx context.Context, tenantID, stackID, nodeRef string, retention time.Duration) error {
	if retention < 0 {
		retention = 0
	}
	now := r.now()
	retirement, err := r.repo.Retire(ctx, tenantID, stackID, nodeRef, now.Add(retention))
	if errors.Is(err, ErrCustodyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// The stores of lost servers go the same way, also when the home has no
	// store of its own yet: during a restore it is counted as wiped.
	err = errors.Join(r.decommissionCurrent(ctx, tenantID, stackID, nodeRef, retirement, now), r.decommissionFormer(ctx, tenantID, stackID, nodeRef, now))
	if accessErr := r.endOwnerAccesses(ctx, tenantID, stackID); accessErr != nil {
		// It ends by itself at the latest, and the sweep tries again.
		slog.WarnContext(ctx, "owner_access_not_ended", "stack_id", stackID, "error", accessErr)
	}
	return err
}

func (r *Retirer) decommissionCurrent(ctx context.Context, tenantID, stackID, nodeRef string, retirement Retirement, now time.Time) error {
	if retirement.Wiped {
		return nil
	}
	if !retirement.WipeAfter.After(now) {
		return r.wipe(ctx, WipeDue{TenantID: tenantID, StackID: stackID, NodeRef: nodeRef, TokenID: retirement.TokenID, StoreRef: retirement.StoreRef})
	}
	return r.revoke(ctx, tenantID, stackID, nodeRef, retirement.TokenID)
}

// DecommissionStack decommissions every server's store of one stack (the
// destroy and account-end path: no server's copies outlive the stack). A
// stack that never had a store is a no-op.
func (r *Retirer) DecommissionStack(ctx context.Context, tenantID, stackID string, retention time.Duration) error {
	nodes, err := r.repo.StoreNodes(ctx, tenantID, stackID)
	if err != nil {
		return err
	}
	var failures []error
	for _, node := range nodes {
		if err := r.Decommission(ctx, tenantID, stackID, node, retention); err != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", node, err))
		}
	}
	return errors.Join(failures...)
}

func (r *Retirer) revoke(ctx context.Context, tenantID, stackID, nodeRef, tokenID string) error {
	if err := r.wiper.RevokeToken(ctx, tokenID); err != nil {
		return fmt.Errorf("revoke managed backup token: %w", err)
	}
	if err := r.repo.MarkTokenRevoked(ctx, tenantID, stackID, nodeRef); err != nil {
		return fmt.Errorf("record managed backup token revocation: %w", err)
	}
	return nil
}

// wipe takes the server's access away before anything else, so a store that
// cannot be emptied yet is at least closed.
func (r *Retirer) wipe(ctx context.Context, item WipeDue) error {
	if err := r.revoke(ctx, item.TenantID, item.StackID, item.NodeRef, item.TokenID); err != nil {
		return err
	}
	storeRef := item.StoreRef
	if storeRef == "" {
		storeRef = item.StackID
	}
	if err := r.empty(ctx, storeRef, item.NodeRef, item.TokenID); err != nil {
		return err
	}
	return r.repo.MarkWiped(ctx, item.TenantID, item.StackID, item.NodeRef)
}

func (r *Retirer) empty(ctx context.Context, storeRef, nodeRef, tokenID string) error {
	if r.purger == nil {
		return errors.New("wipe managed backup store: object purger is not configured")
	}
	if err := r.wiper.Wipe(ctx, storeRef, nodeRef, tokenID, r.purger); err != nil {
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
			if err := r.wipe(ctx, item); err != nil {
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
