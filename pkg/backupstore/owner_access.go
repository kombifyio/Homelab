package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The read access an Owner has to the copies only they can open belongs to the
// store the home has now. Whatever takes that store out of use ends it in the
// same transaction and does not wait for the provider: Homelab stops showing it
// at once, and the next sweep has the provider revoke it.

// OwnerAccessEnded is the assignment on stack_backup_stores that ends it. The
// moved claim keeps one that is just being made from being recorded, so its maker
// revokes it.
const OwnerAccessEnded = `own_access_expires_at = LEAST(own_access_expires_at, now()), own_access_claimed_at = own_access_claimed_at - interval '1 microsecond'`

// ownerAccessLimit bounds one try at the provider. The access ends by itself too.
const ownerAccessLimit = 10 * time.Second

// OwnerAccess is an access that ended here and is still known to the provider.
type OwnerAccess struct{ TenantID, StackID, NodeRef, TokenID string }

// OwnerAccessRepository is the durable state of these accesses.
type OwnerAccessRepository interface {
	// EndedOwnerAccesses lists those of a tenant, or of one stack of it.
	EndedOwnerAccesses(ctx context.Context, tenantID, stackID string) ([]OwnerAccess, error)
	ForgetOwnerAccess(ctx context.Context, access OwnerAccess) error
}

func endOwnerAccess(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET `+OwnerAccessEnded+` WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID); err != nil {
		return fmt.Errorf("end the access of the Owner to the copies: %w", err)
	}
	return nil
}

func (s *PostgresCustodyStore) EndedOwnerAccesses(ctx context.Context, tenantID, stackID string) ([]OwnerAccess, error) {
	var ended []OwnerAccess
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT stack_id, node_ref, own_access_token_id FROM stack_backup_stores
			WHERE tenant_id = $1 AND ($2 = '' OR stack_id = $2) AND own_access_token_id <> '' AND own_access_expires_at <= now() ORDER BY stack_id, node_ref`, tenantID, stackID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			access := OwnerAccess{TenantID: tenantID}
			if err := rows.Scan(&access.StackID, &access.NodeRef, &access.TokenID); err != nil {
				return err
			}
			ended = append(ended, access)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list the ended accesses of Owners: %w", err)
	}
	return ended, nil
}

func (s *PostgresCustodyStore) ForgetOwnerAccess(ctx context.Context, access OwnerAccess) error {
	return s.withTenant(ctx, access.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET own_access_token_id = '', own_access_expires_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND own_access_token_id = $4`, access.TenantID, access.StackID, access.NodeRef, access.TokenID)
		return err
	})
}

// endOwnerAccesses has the provider revoke the accesses that ended here.
func (r *Retirer) endOwnerAccesses(ctx context.Context, tenantID, stackID string) error {
	ended, err := r.repo.EndedOwnerAccesses(ctx, tenantID, stackID)
	if err != nil {
		return err
	}
	var failures []error
	for _, access := range ended {
		if err := r.endOwnerAccess(ctx, access); err != nil {
			failures = append(failures, fmt.Errorf("stack %s: end the access of the Owner: %w", access.StackID, err))
		}
	}
	return errors.Join(failures...)
}

func (r *Retirer) endOwnerAccess(ctx context.Context, access OwnerAccess) error {
	revokeCtx, cancel := context.WithTimeout(ctx, ownerAccessLimit)
	defer cancel()
	if err := r.wiper.RevokeToken(revokeCtx, access.TokenID); err != nil {
		return err
	}
	return r.repo.ForgetOwnerAccess(ctx, access)
}

var _ OwnerAccessRepository = (*PostgresCustodyStore)(nil)
