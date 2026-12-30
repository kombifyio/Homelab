package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The read access an Owner has to the copies only they can open belongs to the
// store the home has now. Whatever takes that store out of use ends both it and
// any retained Home Assistant copy download access in the same transaction and
// does not wait for the provider: Homelab stops showing it at once, and the next
// sweep has the provider revoke both.

// OwnerAccessEnded is the assignment on stack_backup_stores that ends both the
// Owner's copy-key access and any retained Home Assistant copy download access.
// The moved claims keep an access that is just being made from being recorded,
// so its maker revokes it.
const OwnerAccessEnded = ordinaryOwnerAccessEnded + `, retained_read_expires_at = LEAST(retained_read_expires_at, now()), retained_read_claimed_at = retained_read_claimed_at - interval '1 microsecond'`

// A pending home removal or key change ends ordinary backup access only.
// A personal Home Assistant download still depends on its own store, owner
// and deadline, including between decommission attempts.
const ordinaryOwnerAccessEnded = `own_access_expires_at = LEAST(own_access_expires_at, now()), own_access_claimed_at = own_access_claimed_at - interval '1 microsecond'`

// ownerAccessLimit bounds one try at the provider. The access ends by itself too.
const ownerAccessLimit = 10 * time.Second

// OwnerAccess is an access that ended here and is still known to the provider.
type OwnerAccess struct {
	TenantID, StackID, NodeRef, TokenID string
	// RetainedRead identifies the dedicated retained Home Assistant copy
	// download slot rather than the Owner's 7-day copy-key access slot.
	RetainedRead bool
}

// OwnerAccessRepository is the durable state of these accesses.
type OwnerAccessRepository interface {
	// EndedOwnerAccesses lists those of a tenant, or of one stack of it.
	EndedOwnerAccesses(ctx context.Context, tenantID, stackID string) ([]OwnerAccess, error)
	ForgetOwnerAccess(ctx context.Context, access OwnerAccess) error
}

func endOwnerAccess(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET `+ordinaryOwnerAccessEnded+` WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID); err != nil {
		return fmt.Errorf("end the access of the Owner to the copies: %w", err)
	}
	return nil
}

func (s *PostgresCustodyStore) EndedOwnerAccesses(ctx context.Context, tenantID, stackID string) ([]OwnerAccess, error) {
	var ended []OwnerAccess
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT stack_id, node_ref, token_id, retained_read FROM (
				SELECT o.stack_id, o.node_ref, o.own_access_token_id AS token_id, false AS retained_read
				FROM stack_backup_stores o
				WHERE o.tenant_id = $1 AND ($2 = '' OR o.stack_id = $2)
					AND o.own_access_token_id <> ''
					AND (o.own_access_expires_at IS NULL OR o.own_access_expires_at <= now())
				UNION ALL
				SELECT o.stack_id, o.node_ref, o.retained_read_token_id AS token_id, true AS retained_read
				FROM stack_backup_stores o
				WHERE o.tenant_id = $1 AND ($2 = '' OR o.stack_id = $2)
					AND o.retained_read_token_id <> ''
					AND NOT `+retainedReadActive+`
			) ended
			ORDER BY stack_id, node_ref, retained_read`, tenantID, stackID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			access := OwnerAccess{TenantID: tenantID}
			if err := rows.Scan(&access.StackID, &access.NodeRef, &access.TokenID, &access.RetainedRead); err != nil {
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
	if strings.TrimSpace(access.TokenID) == "" {
		return nil
	}
	query := `UPDATE stack_backup_stores SET own_access_token_id = '', own_access_expires_at = NULL
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND own_access_token_id = $4`
	if access.RetainedRead {
		query = `UPDATE stack_backup_stores SET retained_read_token_id = '', retained_read_expires_at = NULL, retained_read_binding = ''
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND retained_read_token_id = $4`
	}
	return s.withTenant(ctx, access.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, query, access.TenantID, access.StackID, access.NodeRef, access.TokenID)
		return err
	})
}

// EndOwnerAccesses has the provider revoke the accesses that ended here, of a
// tenant or of one stack of it.
func EndOwnerAccesses(ctx context.Context, repo OwnerAccessRepository, provider TokenRevoker, tenantID, stackID string) error {
	ended, err := repo.EndedOwnerAccesses(ctx, tenantID, stackID)
	if err != nil {
		return err
	}
	var failures []error
	for _, access := range ended {
		if err := revokeOwnerAccess(ctx, repo, provider, access); err != nil {
			failures = append(failures, fmt.Errorf("stack %s: end the access of the Owner: %w", access.StackID, err))
		}
	}
	return errors.Join(failures...)
}

// TokenRevoker ends an access at the provider.
type TokenRevoker interface {
	RevokeToken(ctx context.Context, tokenID string) error
}

func (r *Retirer) endOwnerAccesses(ctx context.Context, tenantID, stackID string) error {
	return EndOwnerAccesses(ctx, r.repo, r.wiper, tenantID, stackID)
}

func revokeOwnerAccess(ctx context.Context, repo OwnerAccessRepository, provider TokenRevoker, access OwnerAccess) error {
	if strings.TrimSpace(access.TokenID) == "" {
		return nil
	}
	revokeCtx, cancel := context.WithTimeout(ctx, ownerAccessLimit)
	defer cancel()
	if err := provider.RevokeToken(revokeCtx, access.TokenID); err != nil {
		return err
	}
	return repo.ForgetOwnerAccess(ctx, access)
}

var _ OwnerAccessRepository = (*PostgresCustodyStore)(nil)
