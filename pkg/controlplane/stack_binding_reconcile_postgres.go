package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ListStackTenants pages the tenants that own or owned a stack. A tenant stays
// listed after its last stack and server are gone, unlike in the directory of
// ListServerProjectionTenants.
func (s *PostgresStore) ListStackTenants(ctx context.Context, afterTenantID string, limit int) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("controlplane: stack tenant limit from 1 to 100 is required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`, strings.TrimSpace(afterTenantID), limit)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list stack tenants: %w", err)
	}
	return scanTenantIDPage(rows, limit)
}

// ReconcileDeletedStackBindings releases one bounded batch of historical
// soft-deleted stacks in a tenant. Inventory readers remain read-only and
// never need a wizard request to make these servers visible again.
func (s *PostgresStore) ReconcileDeletedStackBindings(ctx context.Context, tenantID string, limit int) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" || limit < 1 || limit > 100 {
		return fmt.Errorf("controlplane: tenant and binding reconciliation limit from 1 to 100 required")
	}
	var ended []*ServerEventResult
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
            SELECT s.id FROM stacks s
            WHERE s.tenant_id = $1 AND s.deleted_at IS NOT NULL
              AND (EXISTS (SELECT 1 FROM servers v WHERE v.tenant_id = $1 AND v.stack_id = s.id)
                OR EXISTS (SELECT 1 FROM workers w WHERE w.tenant_id = $1 AND w.stack_id = s.id)
                OR EXISTS (SELECT 1 FROM nodes n WHERE n.tenant_id = $1 AND n.stack_id = s.id)
                OR EXISTS (SELECT 1 FROM home_assistant_owner_bindings b WHERE b.tenant_id = $1 AND b.stack_id = s.id AND `+retainedHomeAssistantAttachment+`)
                OR EXISTS (SELECT 1 FROM home_assistant_local_reads r JOIN services v ON v.tenant_id = r.tenant_id AND v.id = r.service_id WHERE r.tenant_id = $1 AND v.stack_id = s.id))
            ORDER BY s.id LIMIT $2 FOR UPDATE OF s SKIP LOCKED
        `, tenantID, limit)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, id := range ids {
			if err := LockStackJobsTx(ctx, tx, tenantID, id); err != nil {
				return err
			}
			if err := clearHomeAssistantAttachmentsTx(ctx, tx, tenantID, id); err != nil {
				return err
			}
			events, err := releaseDeletedStackBindingsTx(ctx, tx, tenantID, id, s.serverEventProjector)
			if err != nil {
				return err
			}
			ended = append(ended, events...)
		}
		return nil
	})
	if err == nil {
		s.announceServerEvents(ended...)
	}
	return err
}

// ServerBindingReleaser returns one server a founding run bound to a stack to
// its owner as a bare server. Every implementation scopes the release to the
// tenant, the owner, the stack and the server; anything else is left alone.
type ServerBindingReleaser interface {
	ReleaseStackServerBinding(ctx context.Context, tenantID, ownerID, stackID, serverID string) error
}

// ReleaseStackServerBinding undoes one canonical assignment of a server to a
// stack that has not rolled out: the server binding and its spec node, and the
// worker projection of the same binding. A server bound to another stack, or
// to none, is left untouched. Tenant, owner, Guard enrollment and host custody
// stay, exactly as when a stack is deleted.
func (s *PostgresStore) ReleaseStackServerBinding(ctx context.Context, tenantID, ownerID, stackID, serverID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerID, stackID, serverID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), strings.TrimSpace(stackID), strings.TrimSpace(serverID)
	if tenantID == "" || ownerID == "" || stackID == "" || serverID == "" {
		return fmt.Errorf("controlplane: tenant, owner, stack and server required to release a binding")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var workerID sql.NullString
		err := tx.QueryRowContext(ctx, `UPDATE servers SET stack_id = NULL, revision = revision + 1, metadata_json = metadata_json - 'spec_node_id', updated_at = now()
			WHERE tenant_id = $1 AND stack_id = $2 AND id = $3 AND owner_subject_id = $4 RETURNING worker_id`, tenantID, stackID, serverID, ownerID).Scan(&workerID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if !workerID.Valid || strings.TrimSpace(workerID.String) == "" {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE workers SET stack_id = NULL WHERE tenant_id = $1 AND stack_id = $2 AND id = $3 AND owner_subject_id = $4`, tenantID, stackID, workerID.String, ownerID)
		return err
	})
}
