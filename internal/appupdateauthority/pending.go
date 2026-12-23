package appupdateauthority

import (
	"context"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// StackTenants returns only identifiers from the governed stack directory
// (migration 207). The directory is a superset and confers no authority.
func (store PostgresStore) StackTenants(ctx context.Context, after string, limit int) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db := tenantcontext.Database(ctx, store.DB)
	if db == nil {
		return nil, tenantcontext.ErrNoDatabase
	}
	rows, err := db.QueryContext(ctx, `SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1,$2)`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return nil, err
		}
		ids = append(ids, tenant)
	}
	return ids, rows.Err()
}

// Pending reads only never-started automatic jobs. An expired job still
// occupies its service reservation, even when the owner has since stopped
// the application and it no longer appears in Candidates. Close that pair
// together, under both row locks. Skip work racing StartJob or dispatch.
// The deadline is never extended and no replacement claim is minted here.
func (store PostgresStore) Pending(ctx context.Context, tenant, after string) (controlplane.PendingUpdatePage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := store.begin(ctx, tenant)
	if err != nil {
		return controlplane.PendingUpdatePage{}, err
	}
	defer tx.Rollback()
	page, err := controlplane.ReadPendingUpdatesTx(ctx, tx, tenant, after)
	if err != nil {
		return controlplane.PendingUpdatePage{}, err
	}
	if err := tx.Commit(); err != nil {
		return controlplane.PendingUpdatePage{}, err
	}
	return page, nil
}
