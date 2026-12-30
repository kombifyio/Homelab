package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

var (
	ErrArchiveWriting = errors.New("a managed Home Assistant upload may still be in progress")
	ErrChangingStore  = errors.New("a store affected by a key change is no longer available")
)

// KeyChangeScope describes the stores a single decision would retire.
// A start or undo gives up the present store. Completion keeps it and
// instead retires the pending change's former store. When the Owner
// takes the key, all earlier stores kombify could open must also go.
type KeyChangeScope struct {
	Finish        bool
	OwnerTakesKey bool
}

type changingStore struct {
	id, generation, bucket, endpoint, access string
}

type KeyChangeInventory struct {
	tenant, stack string
	scope         KeyChangeScope
	stores        []changingStore
}

// ReadKeyChangeInventory captures the scope of one read-only inspection.
// A write reservation survives the gap between two generations, even
// while the current row has no bucket in use.
func ReadKeyChangeInventory(ctx context.Context, tx *sql.Tx, tenant, stack string, scope KeyChangeScope) (*KeyChangeInventory, error) {
	rows, err := tx.QueryContext(ctx, `
 SELECT '' AS id, generation::text, bucket, endpoint, token_id,
        copies_home_binding <> '' OR copies_erasure_request <> '' OR wipe_after IS NOT NULL,
        COALESCE(copies_write_until > clock_timestamp(),false), wiped_at IS NULL
 FROM stack_backup_stores
 WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=''
 UNION ALL
 SELECT r.id, r.store_ref, r.store_bucket, r.store_endpoint, r.store_token_id,
        r.copies_home_binding <> '' OR r.copies_erasure_request <> '', false, true
 FROM stack_home_restores r
 WHERE r.tenant_id=$1 AND r.stack_id=$2 AND r.node_ref='' AND r.store_wiped_at IS NULL
   AND r.state='restored' AND (($3 AND NOT r.store_owner_key) OR ($4 AND `+keyChangeRow+` AND r.restored_at IS NULL))
 ORDER BY 1`, tenant, stack, scope.OwnerTakesKey, scope.Finish)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inventory := &KeyChangeInventory{tenant: tenant, stack: stack, scope: scope}
	for rows.Next() {
		var store changingStore
		var ending, uploading, inUse bool
		if err := rows.Scan(&store.id, &store.generation, &store.bucket, &store.endpoint, &store.access, &ending, &uploading, &inUse); err != nil {
			return nil, err
		}
		if uploading {
			return nil, ErrArchiveWriting
		}
		if !inUse {
			continue
		}
		if ending || store.access == "" {
			return nil, ErrChangingStore
		}
		inventory.stores = append(inventory.stores, store)
	}
	return inventory, rows.Err()
}

// Inspect lists only the retiring buckets. Keep the successor identity in
// the comparison even though it remains in use. Never hold SQL locks here.
func (v *KeyChangeInventory) Inspect(ctx context.Context, check func(context.Context, string, string, string) error) error {
	for _, store := range v.stores {
		if v.scope.Finish && store.id == "" {
			continue
		}
		if check == nil {
			return ErrInvalidCustody
		}
		if err := check(ctx, v.stack, store.bucket, store.endpoint); err != nil {
			return err
		}
	}
	return nil
}

// Same compares the inspected stores with the ones locked for the write.
func (v *KeyChangeInventory) Same(now *KeyChangeInventory) bool {
	return v != nil && now != nil && v.tenant == now.tenant && v.stack == now.stack && v.scope == now.scope && slices.Equal(v.stores, now.stores)
}
