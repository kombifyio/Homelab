package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Home Assistant copies in a store kombify keeps go only on a release that is
// recorded on that store (owner decision D-2026-12-29-03, ADR-041). The one release
// there is so far is a confirmed order that erases the person's account. A passed
// deadline releases nothing: a setting, a reset or an ended plan can make one at
// once. The release after the 30 days is not built; ADR-041 says what it has to prove.

// ClearCopyRelease is part of the same UPDATE that reopens or replaces a store.
// The old order never applies to a new period of custody, even if an access ID
// is reused by the provider.
const ClearCopyRelease = ClearHomeEnd + `, copies_release_token = '', copies_release_owner_hash = '', copies_erasure_request = ''`

// A release counts for the access the store had then and for the owner it was made
// for, of whom only a hash is kept. A store that is set up again has another
// access. Time is the database's.
const (
	copiesReleased = `(token_id <> '' AND copies_release_token = token_id AND copies_erasure_request <> '' AND wipe_after <= LEAST($4, now())
		AND EXISTS (SELECT 1 FROM stacks o WHERE o.tenant_id = $1 AND o.id = stack_id AND o.owner_subject_id <> ''
			AND copies_release_owner_hash = encode(sha256(convert_to(o.id || chr(10) || o.owner_subject_id, 'UTF8')), 'hex')))`
	formerCopiesReleased = `(store_given_up AND store_token_id <> '' AND copies_release_token = store_token_id AND copies_erasure_request <> '' AND store_wipe_after <= LEAST($4, now())
		AND EXISTS (SELECT 1 FROM stacks o WHERE o.tenant_id = $1 AND o.id = stack_id AND o.owner_subject_id <> ''
			AND copies_release_owner_hash = encode(sha256(convert_to(o.id || chr(10) || o.owner_subject_id, 'UTF8')), 'hex')))`
)

// ReleasedCopyPurger empties a store together with its Home Assistant copies.
// *S3Purger is it.
type ReleasedCopyPurger interface {
	CheckUnfinished(ctx context.Context, bucket string) error
	PurgeReleased(ctx context.Context, bucket string) error
}

// DeleteReleasedCopies lets the Retirer delete Home Assistant copies that were
// released. Without it every copy keeps the stores of its home, whatever is
// recorded. The running service does not call it, and nothing switches it on: that is
// a decision of its own, after the personal download, the warning before the end and
// the 30 days after it were shown to work.
func (r *Retirer) DeleteReleasedCopies(purger ReleasedCopyPurger) { r.released = purger }

// purgerOf answers what may look into and empty this store.
func (r *Retirer) purgerOf(store EndingStore) ObjectPurger {
	if r.released == nil || !store.Released {
		return r.purger
	}
	return releasedStore{r.released}
}

type releasedStore struct{ purger ReleasedCopyPurger }

func (s releasedStore) CheckRetained(ctx context.Context, bucket string) error {
	return s.purger.CheckUnfinished(ctx, bucket)
}

func (s releasedStore) PurgeBucket(ctx context.Context, bucket string) error {
	return s.purger.PurgeReleased(ctx, bucket)
}

// ReleaseCopiesOfErased records the confirmed order that erases a person's account
// on every store of their homes that is due (RetireStoresOfOwner). Nothing else may
// call it: a reset of the homelabs, a replaced server or an unclear cause is no
// such order, and the copies then stay.
func (s *PostgresCustodyStore) ReleaseCopiesOfErased(ctx context.Context, tenantID, ownerID, order string) error {
	tenantID, ownerID, order = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), strings.TrimSpace(order)
	if tenantID == "" || ownerID == "" || order == "" {
		return errors.New("release the copies of an erased person: tenant, owner and erasure order are required")
	}
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET copies_release_token = token_id, copies_erasure_request = $3,
				copies_release_owner_hash = encode(sha256(convert_to(stack_id || chr(10) || $2::text, 'UTF8')), 'hex')
			WHERE tenant_id = $1 AND wiped_at IS NULL AND wipe_after <= now()
				AND stack_id IN (SELECT s.id FROM stacks s WHERE s.tenant_id = $1 AND s.owner_subject_id = $2)`, tenantID, ownerID, order); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET copies_release_token = store_token_id, copies_erasure_request = $3,
				copies_release_owner_hash = encode(sha256(convert_to(stack_id || chr(10) || $2::text, 'UTF8')), 'hex')
			WHERE tenant_id = $1 AND store_wiped_at IS NULL AND store_given_up AND store_wipe_after <= now()
				AND stack_id IN (SELECT s.id FROM stacks s WHERE s.tenant_id = $1 AND s.owner_subject_id = $2)`, tenantID, ownerID, order)
		return err
	})
	if err != nil {
		return fmt.Errorf("release the copies of an erased person: %w", err)
	}
	return nil
}

// CloseStoresOfOwner revokes outstanding write, restore and personal download
// access for the erased owner only. Provider calls run outside the transaction.
// On a failure the exact outstanding access remains available to the next sweep.
func (s *PostgresCustodyStore) CloseStoresOfOwner(ctx context.Context, provider TokenRevoker, tenantID, ownerID string) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerID) == "" {
		return errors.New("end access to backup stores: tenant and owner are required")
	}
	type access struct{ stackID, nodeRef, restoreID, tokenID, kind string }
	var accesses []access
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
            SELECT a.stack_id, a.node_ref, a.restore_id, a.access_id, a.kind FROM (
                SELECT stack_id, node_ref, '' AS restore_id, token_id AS access_id, 'write' AS kind FROM stack_backup_stores
                WHERE tenant_id=$1 AND wiped_at IS NULL AND token_revoked_at IS NULL AND wipe_after <= now()
                UNION ALL
                SELECT stack_id, node_ref, id, store_token_id, 'former' FROM stack_home_restores
                WHERE tenant_id=$1 AND store_wiped_at IS NULL AND store_token_revoked_at IS NULL AND store_given_up AND store_wipe_after <= now()
                UNION ALL
                SELECT stack_id, node_ref, id, read_token_id, 'restore' FROM stack_home_restores
                WHERE tenant_id=$1 AND read_token_id <> '' AND (read_token_expires_at IS NULL OR read_token_expires_at <= now())
                UNION ALL
                SELECT stack_id, node_ref, '', own_access_token_id, 'owner' FROM stack_backup_stores
                WHERE tenant_id=$1 AND own_access_token_id <> '' AND (own_access_expires_at IS NULL OR own_access_expires_at <= now())
                UNION ALL
                SELECT o.stack_id, o.node_ref, '', o.retained_read_token_id, 'retained_read' FROM stack_backup_stores o
                WHERE o.tenant_id=$1 AND o.retained_read_token_id <> '' AND NOT `+retainedReadActive+`
            ) a JOIN stacks s ON s.tenant_id=$1 AND s.id=a.stack_id AND s.owner_subject_id=$2
            ORDER BY 1, 2, 3, 5`, tenantID, ownerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a access
			if err = rows.Scan(&a.stackID, &a.nodeRef, &a.restoreID, &a.tokenID, &a.kind); err != nil {
				return err
			}
			accesses = append(accesses, a)
		}
		return rows.Err()
	})
	if err != nil {
		return fmt.Errorf("list access to the stores of an erased person: %w", err)
	}
	if len(accesses) != 0 && provider == nil {
		return errors.New("access to erased account stores still needs to be revoked by the storage provider")
	}
	var failures []error
	for _, a := range accesses {
		revokeCtx, cancel := context.WithTimeout(ctx, ownerAccessLimit)
		err = provider.RevokeToken(revokeCtx, a.tokenID)
		cancel()
		if err == nil {
			switch a.kind {
			case "write":
				err = s.MarkTokenRevoked(ctx, tenantID, a.stackID, a.nodeRef, a.tokenID)
			case "former":
				err = s.MarkFormerStore(ctx, FormerStore{TenantID: tenantID, RestoreID: a.restoreID, TokenID: a.tokenID}, false)
			case "restore":
				err = s.ForgetReadAccess(ctx, FormerStore{TenantID: tenantID, RestoreID: a.restoreID, ReadTokenID: a.tokenID})
			case "owner":
				err = s.ForgetOwnerAccess(ctx, OwnerAccess{TenantID: tenantID, StackID: a.stackID, NodeRef: a.nodeRef, TokenID: a.tokenID})
			case "retained_read":
				err = s.ForgetOwnerAccess(ctx, OwnerAccess{TenantID: tenantID, StackID: a.stackID, NodeRef: a.nodeRef, TokenID: a.tokenID, RetainedRead: true})
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("end %s access to an erased account's store: %w", a.kind, err))
		}
	}
	return errors.Join(failures...)
}

var _ ReleasedCopyPurger = (*S3Purger)(nil)
