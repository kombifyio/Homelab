package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/backupstore"
)

func (s *PostgresStore) CreateStack(ctx context.Context, req CreateStackRequest) (*Stack, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}

	var out *Stack
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		config, err := retainCommittedStackSpecs(Stack{ID: req.ID, TenantID: tenantID, OwnerSubjectID: req.OwnerSubjectID}, req.Config, nil, nil, req.ManagedWikiCommit)
		if err != nil {
			return err
		}
		configJSON, err := marshalObject(config)
		if err != nil {
			return err
		}
		servicesJSON, err := marshalArray(req.Services)
		if err != nil {
			return err
		}
		stack, err := scanStack(tx.QueryRowContext(ctx, `
			INSERT INTO stacks (
				id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
				mode, status, config_json, services_json
			) VALUES (
				$1, $2, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''), $7, NULLIF($8, ''),
				$9, $10, $11::jsonb, $12::jsonb
			)
			RETURNING id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
				mode, status, config_json::text, services_json::text,
				runtime_summary_json::text, drift_status, drift_checked_at,
				created_at, updated_at, deleted_at
		`,
			req.ID,
			tenantID,
			req.InstanceID,
			req.OwnerSubjectID,
			req.HomelabID,
			req.StackKitInstanceID,
			req.Name,
			req.Description,
			firstNonEmpty(req.Mode, "easy"),
			firstNonEmpty(req.Status, "draft"),
			configJSON,
			servicesJSON,
		))
		if isUniqueViolationOn(err, "idx_stacks_homelab_stackkit_instance_active") {
			return ErrStackKitInstanceConflict
		}
		if isUniqueViolation(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		out = stack
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) GetStack(ctx context.Context, tenantID, stackID string) (*Stack, error) {
	return s.getStack(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
			mode, status, config_json::text, services_json::text,
			runtime_summary_json::text, drift_status, drift_checked_at,
			created_at, updated_at, deleted_at
		FROM stacks
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
	`, tenantID, stackID)
}

// GetStackIncludingDeleted is restricted to exact tenant/id receipt
// authorization. Active product inventory intentionally uses GetStack.
func (s *PostgresStore) GetStackIncludingDeleted(ctx context.Context, tenantID, stackID string) (*Stack, error) {
	return s.getStack(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
			mode, status, config_json::text, services_json::text,
			runtime_summary_json::text, drift_status, drift_checked_at,
			created_at, updated_at, deleted_at
		FROM stacks
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, stackID)
}

func (s *PostgresStore) GetActiveStackByName(ctx context.Context, tenantID, ownerSubjectID, name string) (*Stack, error) {
	return s.getStack(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
			mode, status, config_json::text, services_json::text,
			runtime_summary_json::text, drift_status, drift_checked_at,
			created_at, updated_at, deleted_at
		FROM stacks
		WHERE tenant_id = $1
			AND owner_subject_id = NULLIF($2, '')
			AND lower(name) = lower($3)
			AND deleted_at IS NULL
	`, tenantID, ownerSubjectID, strings.TrimSpace(name))
}

const stacksByTenantSQL = `
	SELECT id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
		mode, status, config_json::text, services_json::text,
		runtime_summary_json::text, drift_status, drift_checked_at,
		created_at, updated_at, deleted_at
	FROM stacks
	WHERE tenant_id = $1 AND deleted_at IS NULL
	ORDER BY created_at DESC
`

func (s *PostgresStore) ListStacksByTenant(ctx context.Context, tenantID string) ([]Stack, error) {
	return queryTenantRows(ctx, s, tenantID, stacksByTenantSQL, scanStack)
}

func (s *PostgresStore) ListOwnerHomelabSpecs(ctx context.Context, tenantID, ownerSubjectID, homelabID string) ([]OwnerStackSpec, error) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerSubjectID) == "" || strings.TrimSpace(homelabID) == "" {
		return nil, fmt.Errorf("controlplane: owner Homelab scope required")
	}
	var out []OwnerStackSpec
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT COALESCE(homelab_id, ''), config_json->'stack_spec_v2'
			FROM stacks
			WHERE tenant_id = $1 AND owner_subject_id = $2 AND deleted_at IS NULL
				AND (homelab_id = $3 OR homelab_id IS NULL)
		`, tenantID, ownerSubjectID, homelabID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var homelab string
			var raw []byte
			if err := rows.Scan(&homelab, &raw); err != nil {
				return err
			}
			var spec any
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &spec); err != nil {
					return err
				}
			}
			out = append(out, OwnerStackSpec{HomelabID: homelab, Spec: spec})
		}
		return rows.Err()
	})
	return out, err
}

func (s *PostgresStore) OwnerHomelabRemoved(ctx context.Context, tenantID, ownerSubjectID, homelabID string) (bool, error) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerSubjectID) == "" || strings.TrimSpace(homelabID) == "" {
		return false, fmt.Errorf("controlplane: owner Homelab scope required")
	}
	removed := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COALESCE(bool_and(deleted_at IS NOT NULL) AND bool_or(homelab_id = $3), FALSE)
			FROM stacks
			WHERE tenant_id = $1 AND owner_subject_id = $2 AND (homelab_id = $3 OR homelab_id IS NULL)
		`, tenantID, ownerSubjectID, homelabID).Scan(&removed)
	})
	return removed, err
}

func (s *PostgresStore) SoftDeleteStack(ctx context.Context, tenantID, stackID string) error {
	return s.archiveStack(ctx, tenantID, stackID, nil)
}

// ConfirmDestroyedStack is reserved for a completed teardown. A reset,
// orphan cleanup or other soft delete is never proof of a home end.
func (s *PostgresStore) ConfirmDestroyedStack(ctx context.Context, tenantID, stackID string, end backupstore.HomeEnd) error {
	if strings.TrimSpace(end.OwnerID) == "" || strings.TrimSpace(end.JobID) == "" {
		return ErrConflict
	}
	return s.archiveStack(ctx, tenantID, stackID, &end)
}

func (s *PostgresStore) archiveStack(ctx context.Context, tenantID, stackID string, end *backupstore.HomeEnd) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("controlplane: tenant id required")
	}

	var ended []*ServerEventResult
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		// Check the owner again under the same lock as the archive. A new
		// owner must not lose the home between the lease check and this write.
		// Allow a job holding the shared content lock to finish its foreign
		// key check before we acquire the exclusive content lock below.
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT coalesce(owner_subject_id,'') FROM stacks
            WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL FOR NO KEY UPDATE`, tenantID, stackID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if end != nil && end.OwnerID != owner {
			return ErrConflict
		}
		if err := purgeDeletedStackContentTx(ctx, tx, tenantID, stackID); err != nil {
			return err
		}
		if err := refuseWithOrderedServerTx(ctx, tx, tenantID, stackID); err != nil {
			return err
		}
		ended, err = releaseDeletedStackBindingsTx(ctx, tx, tenantID, stackID, s.serverEventProjector)
		if err != nil {
			return err
		}
		if end != nil {
			if err := backupstore.LockHomeEndTx(ctx, tx, tenantID, stackID); err != nil {
				return err
			}
		}
		// Take the clock after waits for the row and outstanding content
		// writers. The archive and each store get the very same instant.
		var at time.Time
		if err = tx.QueryRowContext(ctx, `UPDATE stacks
            SET deleted_at=clock_timestamp(),status='stopped',updated_at=clock_timestamp()
            WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL RETURNING deleted_at`, tenantID, stackID).Scan(&at); err != nil {
			return err
		}
		if end != nil {
			return backupstore.ConfirmHomeEndTx(ctx, tx, tenantID, stackID, *end, at)
		}
		return nil
	})
	if err == nil {
		s.announceServerEvents(ended...)
	}
	return err
}

// stackContentLockKey names the transaction-scoped advisory lock that
// serializes stack content writes with the stack deletion purge. The enqueue
// and payload writers take it in shared mode, the purge in exclusive mode; no
// row lock and therefore no table write privilege is involved. Read it from
// here on both sides only.
func stackContentLockKey(tenantID, stackID string) string {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	return fmt.Sprintf("stack-content:%d:%s:%s", len(tenantID), tenantID, stackID)
}

// LockStackJobsTx holds back every new job of a stack until the transaction
// ends and waits for the ones being written: the exclusive side of the stack
// content lock. It locks no row, so other transactions may work on the stack.
func LockStackJobsTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, stackContentLockKey(tenantID, stackID))
	return err
}

// purgeDeletedStackContentTx removes retained secrets while the stack row is locked.
func purgeDeletedStackContentTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	// The exclusive stack content lock waits for every in-flight job payload
	// write of this stack, so the jobs statement below sees the rows it must
	// strip; a writer that arrives after the deletion commits is refused by
	// LockLiveStackTx instead.
	if err := LockStackJobsTx(ctx, tx, tenantID, stackID); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM stack_spec_files WHERE tenant_id = $1 AND stack_id = $2`,
		`DELETE FROM stack_disk_archive WHERE tenant_id = $1 AND stack_id = $2`,
		`UPDATE stacks SET runtime_summary_json = '{}'::jsonb, config_json = config_json - 'user_config' - 'user_config_raw' - 'stack_spec_v2' - 'import_candidate_inventory' - 'import_candidate_validation' - 'import_candidate_successor_sha256' - 'privileged_route_settlement_pending' - 'home_reach_change' - 'rolled_back_setup' WHERE tenant_id = $1 AND id = $2`,
		`UPDATE jobs SET payload_json = payload_json - 'spec' - 'stack_spec_v2' - 'import_candidate_validation' WHERE tenant_id = $1 AND stack_id = $2`,
	} {
		if _, err := tx.ExecContext(ctx, statement, tenantID, stackID); err != nil {
			return err
		}
	}
	return clearHomeAssistantAttachmentsTx(ctx, tx, tenantID, stackID)
}

// retainedHomeAssistantAttachment holds for a row b that keeps anything a person
// attached, or an attachment still being verified.
const retainedHomeAssistantAttachment = `(b.token_enc IS NOT NULL OR b.endpoint IS NOT NULL OR b.lease_id IS NOT NULL OR b.configure_granted OR b.settings_json <> '{}'::jsonb)`

// clearHomeAssistantAttachmentsTx removes token, address, lease, settings and
// grants of a deleted stack's stored attachments, managed ones too: nothing can
// use them without the stack. The caller holds LockStackJobsTx, which excludes
// attaching and detaching, so the row order does not matter. The keys and
// addresses of local reads of the stack go with them.
func clearHomeAssistantAttachmentsTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE home_assistant_owner_bindings b
		SET endpoint = NULL, token_enc = NULL, lease_id = NULL, settings_json = '{}'::jsonb, configure_granted = false
		WHERE b.tenant_id = $1 AND b.stack_id = $2 AND `+retainedHomeAssistantAttachment, tenantID, stackID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM home_assistant_local_reads r USING services v
		WHERE r.tenant_id = $1 AND v.tenant_id = r.tenant_id AND v.id = r.service_id AND v.stack_id = $2`, tenantID, stackID)
	return err
}

// EndHomeAssistantLocalReadTx ends the local read of one application, by its owner or with
// their approval of the application: key, address, grant and mark go, so it occupies no Home
// Assistant any more and an attempt still under way finds nothing to connect. What stays of
// one that was connected is only that no stored access token takes its place.
func EndHomeAssistantLocalReadTx(ctx context.Context, tx *sql.Tx, tenantID, serviceID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM home_assistant_local_reads WHERE tenant_id = $1 AND service_id = $2 AND narrow_since IS NULL`, tenantID, serviceID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE home_assistant_local_reads SET key_enc = '', endpoint = NULL, installation = NULL, grant_json = NULL, mark = '' WHERE tenant_id = $1 AND service_id = $2`, tenantID, serviceID)
	return err
}

// refuseWithOrderedServerTx keeps a home that still has a server its restore
// ordered. The content lock is held here, so an order that was under way when
// the removal began is in by now. The removal of the home by its Owner gives the
// server back first; whoever removes only the record tries again.
func refuseWithOrderedServerTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	var ordered bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM servers v
		JOIN techstack_vm_leases l ON l.tenant_id = v.tenant_id AND l.id = v.lease_id
		WHERE v.tenant_id = $1 AND v.stack_id = $2 AND l.cancelled_at IS NULL AND l.desired_state <> 'absent'
			AND COALESCE(l.lease_json #>> ARRAY['metadata', $3::text], '') <> '')
	`, tenantID, stackID, vmlease.MetadataHomeRestoreID).Scan(&ordered); err != nil {
		return fmt.Errorf("controlplane: read the servers of a removed home: %w", err)
	}
	if ordered {
		return fmt.Errorf("%w: the home has a server that its restore ordered", ErrConflict)
	}
	return nil
}

// releaseDeletedStackBindingsTx leaves the servers and workers of a destroyed
// stack owned and stackless (not detached): tenant, owner and worker stay. The
// stack's routing and domain-monitoring rows reference the server by its stack
// id and go first. Guard enrollment and host custody remain intact. A server
// that was only planned for the stack ends with it.
func releaseDeletedStackBindingsTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string, projector ServerEventProjector) ([]*ServerEventResult, error) {
	ended, err := endNeverConnectedServersTx(ctx, tx, tenantID, stackID, projector)
	if err != nil {
		return nil, err
	}
	for _, statement := range []string{
		`DELETE FROM stack_routing_desired WHERE tenant_id = $1 AND stack_id = $2`,
		`DELETE FROM stack_domain_monitoring WHERE tenant_id = $1 AND stack_id = $2`,
		`UPDATE servers SET stack_id = NULL, revision = revision + 1, metadata_json = metadata_json - 'spec_node_id', updated_at = now()
			WHERE tenant_id = $1 AND stack_id = $2`,
		`UPDATE workers SET stack_id = NULL WHERE tenant_id = $1 AND stack_id = $2`,
		`UPDATE nodes SET stack_id = NULL, updated_at = now() WHERE tenant_id = $1 AND stack_id = $2`,
	} {
		if _, err := tx.ExecContext(ctx, statement, tenantID, stackID); err != nil {
			return nil, err
		}
	}
	return ended, nil
}

func (s *PostgresStore) UpdateStackRuntime(ctx context.Context, tenantID, stackID string, runtime RuntimeUpdate) (*Stack, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}

	var out *Stack
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		runtimeJSON, err := marshalObject(runtimeSummaryForStorage(tenantID, stackID, runtime.RuntimeSummary))
		if err != nil {
			return err
		}
		stack, err := scanStack(tx.QueryRowContext(ctx, `
			UPDATE stacks
			SET status = COALESCE(NULLIF($3, ''), status),
				runtime_summary_json = $4::jsonb,
				drift_status = NULLIF($5, ''),
				drift_checked_at = $6,
				updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
			RETURNING id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
				mode, status, config_json::text, services_json::text,
				runtime_summary_json::text, drift_status, drift_checked_at,
				created_at, updated_at, deleted_at
		`, tenantID, stackID, runtime.Status, runtimeJSON, runtime.DriftStatus, nullableTime(runtime.DriftCheckedAt)))
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = stack
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) CompareAndSwapStackConfig(ctx context.Context, command StackConfigCAS) (*Stack, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	prepared, err := normalizeStackConfigCAS(command)
	if err != nil {
		return nil, err
	}

	var out *Stack
	err = s.withTenant(ctx, prepared.TenantID, func(tx *sql.Tx) error {
		var err error
		out, err = compareAndSwapStackConfigTx(ctx, tx, prepared)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func compareAndSwapStackConfigTx(ctx context.Context, tx *sql.Tx, prepared StackConfigCAS) (*Stack, error) {
	current, err := scanStack(tx.QueryRowContext(ctx, `SELECT id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
 mode, status, config_json::text, services_json::text, runtime_summary_json::text, drift_status, drift_checked_at,
 created_at, updated_at, deleted_at FROM stacks WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL AND updated_at=$3 FOR NO KEY UPDATE`, prepared.TenantID, prepared.StackID, prepared.ExpectedUpdatedAt))
	if err == sql.ErrNoRows {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	// Match deletion's row-before-advisory order. A non-key row lock
	// lets an in-flight job finish its foreign-key check before this fence.

	if prepared.RequireNoJobs {
		if err := LockStackJobsTx(ctx, tx, prepared.TenantID, prepared.StackID); err != nil {
			return nil, err
		}
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE tenant_id=$1 AND stack_id=$2)`,
			prepared.TenantID, prepared.StackID).Scan(&exists)
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, ErrConflict
		}
	}
	config, err := settlePendingStackSpec(current.Config, prepared)
	if err != nil {
		return nil, err
	}
	config, err = keepHomeReachChange(current.Config, config, prepared.HomeReach)
	if err != nil {
		return nil, err
	}
	config, err = keepRolledBackSetup(current.Config, config, prepared.RolledBackSetup)
	if err != nil {
		return nil, err
	}
	config, err = retainCommittedStackSpecs(*current, config, prepared.CommittedSpecTarget, prepared.CommittedSpecCanonical, prepared.ManagedWikiCommit)
	if err != nil {
		return nil, err
	}
	configJSON, marshalErr := marshalObject(config)
	if marshalErr != nil {
		return nil, marshalErr
	}
	stack, queryErr := scanStack(tx.QueryRowContext(ctx, `
		UPDATE stacks
		SET config_json = $3::jsonb,
			updated_at = GREATEST(clock_timestamp(), updated_at + interval '1 microsecond')
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
			AND updated_at = $4
		RETURNING id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
			mode, status, config_json::text, services_json::text,
			runtime_summary_json::text, drift_status, drift_checked_at,
			created_at, updated_at, deleted_at
	`, prepared.TenantID, prepared.StackID, configJSON, prepared.ExpectedUpdatedAt))
	if queryErr == sql.ErrNoRows {
		return nil, ErrConflict
	}
	if queryErr != nil {
		return nil, queryErr
	}
	return stack, nil
}

func (s *PostgresStore) SetStackHomelab(ctx context.Context, tenantID, stackID, homelabID string) (*Stack, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}
	homelabID = strings.TrimSpace(homelabID)
	if homelabID == "" {
		return nil, fmt.Errorf("controlplane: homelab id required")
	}

	var out *Stack
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		stack, err := scanStack(tx.QueryRowContext(ctx, `
			UPDATE stacks
			SET homelab_id = $3,
				updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
			RETURNING id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
				mode, status, config_json::text, services_json::text,
				runtime_summary_json::text, drift_status, drift_checked_at,
				created_at, updated_at, deleted_at
		`, tenantID, stackID, homelabID))
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = stack
		return nil
	})
	if isUniqueViolationOn(err, "idx_stacks_homelab_stackkit_instance_active") {
		return nil, ErrStackKitInstanceConflict
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) getStack(ctx context.Context, tenantID, query string, args ...any) (*Stack, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}

	var out *Stack
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		stack, err := scanStack(tx.QueryRowContext(ctx, query, args...))
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = stack
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func scanStack(row rowScanner) (*Stack, error) {
	var stack Stack
	var instanceID, ownerSubjectID, homelabID, stackKitInstanceID, description, driftStatus sql.NullString
	var driftCheckedAt, deletedAt sql.NullTime
	var configJSON, servicesJSON, runtimeJSON []byte
	if err := row.Scan(
		&stack.ID,
		&stack.TenantID,
		&instanceID,
		&ownerSubjectID,
		&homelabID,
		&stackKitInstanceID,
		&stack.Name,
		&description,
		&stack.Mode,
		&stack.Status,
		&configJSON,
		&servicesJSON,
		&runtimeJSON,
		&driftStatus,
		&driftCheckedAt,
		&stack.CreatedAt,
		&stack.UpdatedAt,
		&deletedAt,
	); err != nil {
		return nil, err
	}
	stack.InstanceID = instanceID.String
	stack.OwnerSubjectID = ownerSubjectID.String
	stack.HomelabID = homelabID.String
	stack.StackKitInstanceID = stackKitInstanceID.String
	stack.Description = description.String
	stack.DriftStatus = driftStatus.String
	if driftCheckedAt.Valid {
		stack.DriftCheckedAt = &driftCheckedAt.Time
	}
	if deletedAt.Valid {
		stack.DeletedAt = &deletedAt.Time
	}
	if err := decodeObject(configJSON, &stack.Config); err != nil {
		return nil, err
	}
	if err := decodeArray(servicesJSON, &stack.Services); err != nil {
		return nil, err
	}
	if err := decodeObject(runtimeJSON, &stack.RuntimeSummary); err != nil {
		return nil, err
	}
	stack.RuntimeSummary = runtimeSummaryForRead(stack.RuntimeSummary)
	stack.StackKitInstanceID = boundStackKitInstanceID(stack.StackKitInstanceID, stack.Config)
	return &stack, nil
}

var _ StackStore = (*PostgresStore)(nil)

func isUniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}
