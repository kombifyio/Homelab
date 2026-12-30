package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// Home is one server's remote copy of a home with a finished setup and a
// server that is still there: a Modern Homelab has one Home per server (its
// two nodes), every other home one.
type Home struct {
	TenantID string
	StackID  string
	// NodeRef is the store's server within the stack ('' for its one server,
	// the kit node name beside it).
	NodeRef string
	OwnerID string
	Name    string
	// OwnHardware: kombify does not operate the server that holds the data, so
	// its copies are encrypted with a key kombify does not have.
	OwnHardware bool
}

// ErrScheduleNotYetAvailable: while the old (tenant, stack) key stands, a
// server of a Modern Homelab has no schedule yet. The reconciler skips it
// silently and tries again on its next pass.
var ErrScheduleNotYetAvailable = errors.New("the backup schedule of this server is not available yet")

// homesWithoutFreshTerms lists the tenant's per-server homes whose terms are
// older than before. A home counts once its first rollout finished, so a
// store never has a part in a setup. The server that holds the data decides
// who operates it: a leased server means kombify operates it, so the copies
// use the provider-held key; only an active leased server counts, and for a
// Modern Homelab only its Cloud server (a rented server replaced by an own
// one must never leave a kombify-held key for the person's own hardware).
// A Modern Homelab expands to its two servers: Home always keeps its own
// key, the Cloud server follows its (active) lease. The page limit
// counts homelabs with a server due, not rows, so a page never ends between
// two servers of one home and a page shorter than the limit is the last one.
// A home between its lost and its new server keeps following its plan, so the
// old copies go when the plan ends; kombify operated the lost one.
func (s *Store) homesWithoutFreshTerms(ctx context.Context, tenantID string, before time.Time, afterStack string, limit int) ([]Home, error) {
	homes := make([]Home, 0, limit)
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH base AS (
				SELECT s.id, s.tenant_id, s.owner_subject_id, s.name,
					COALESCE(s.config_json #>> ARRAY[$2, 'stackkit'], '') AS kit,
					EXISTS (
						SELECT 1 FROM servers v
						WHERE v.tenant_id = s.tenant_id AND v.stack_id = s.id AND COALESCE(v.lease_id, '') <> ''
							AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
							AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')) OR restoring.open AS leased,
					EXISTS (
						SELECT 1 FROM servers v
						JOIN workers w ON w.id = v.worker_id AND w.tenant_id = v.tenant_id
						WHERE v.tenant_id = s.tenant_id AND v.stack_id = s.id
							AND COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname) = 'cloud-edge'
							AND COALESCE(v.lease_id, '') <> ''
							AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
							AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')) AS cloud_leased
				FROM stacks s
				CROSS JOIN LATERAL (SELECT EXISTS (
					SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = s.tenant_id AND r.stack_id = s.id AND r.state = 'open') AS open) restoring
				WHERE s.tenant_id = $1 AND s.deleted_at IS NULL AND s.owner_subject_id <> '' AND s.id > $4
					AND COALESCE(s.config_json #>> ARRAY[$2, 'spec_path'], '') <> ''
					AND (restoring.open OR EXISTS (
						SELECT 1 FROM servers v WHERE v.tenant_id = s.tenant_id AND v.stack_id = s.id
							AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
							AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')))
			), due AS (
			SELECT b.id, b.owner_subject_id, b.name, n.node_ref, n.own_hardware
			FROM base b
			JOIN LATERAL (
				SELECT v.node_ref, v.own_hardware FROM (
					SELECT 'home-main' AS node_ref, true AS own_hardware WHERE b.kit = 'modern-homelab'
					UNION ALL
					SELECT 'cloud-edge', NOT b.cloud_leased WHERE b.kit = 'modern-homelab'
					UNION ALL
					SELECT '', NOT b.leased WHERE b.kit <> 'modern-homelab'
				) v
			) n ON true
			LEFT JOIN stack_backup_schedules sc
				ON sc.tenant_id = b.tenant_id AND sc.stack_id = b.id AND sc.node_ref = n.node_ref
			WHERE (sc.terms_checked_at IS NULL OR sc.terms_checked_at < $3 OR sc.owner_id <> b.owner_subject_id)
			)
			SELECT id, owner_subject_id, name, node_ref, own_hardware FROM due
			WHERE id IN (SELECT DISTINCT id FROM due ORDER BY id LIMIT $5)
			ORDER BY id, node_ref
		`, tenantID, jobs.StackKitRolloutBindingResultField, before.UTC(), afterStack, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			home := Home{TenantID: tenantID}
			if err := rows.Scan(&home.StackID, &home.OwnerID, &home.Name, &home.NodeRef, &home.OwnHardware); err != nil {
				return err
			}
			homes = append(homes, home)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list homes for the remote copy: %w", err)
	}
	return homes, nil
}

// tenantsWithHomes pages through the tenants that hold a stack.
func (s *Store) tenantsWithHomes(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := tenantcontext.Database(ctx, s.db).QueryContext(ctx,
		`SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list tenants for the remote copy: %w", err)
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

// MaxBytes reads the persisted fixed remote-copy byte cap for one stack
// (D-2026-12-25-02). 0 means uncapped (retention-limited).
func (s *Store) MaxBytes(ctx context.Context, tenantID, stackID, nodeRef string) (int64, error) {
	var maxBytes sql.NullInt64
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT remote_copy_max_bytes FROM stack_backup_schedules
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, tenantID, stackID, nodeRef).Scan(&maxBytes)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !maxBytes.Valid || maxBytes.Int64 <= 0 {
		return 0, nil
	}
	return maxBytes.Int64, nil
}
