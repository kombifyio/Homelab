package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

func (s *PostgresStore) GetInventoryServer(ctx context.Context, scope InventoryReadScope, serverID string) (*ServerRuntime, error) {
	serverID = strings.TrimSpace(serverID)
	if !inventoryScopeAllowsServerRead(scope, serverID) {
		return nil, ErrInvalidInventoryReadScope
	}
	return queryOneInventoryRow(ctx, s, scope.tenantID, `
		SELECT `+s.serverColumns()+`
		FROM servers
		WHERE tenant_id = $1 AND ($2 = '' OR owner_subject_id = $2) AND id = $3
			AND (NULLIF(btrim(stack_id), '') IS NULL OR EXISTS (
				SELECT 1 FROM stacks owned_stack
				WHERE owned_stack.tenant_id = servers.tenant_id
					AND owned_stack.id = servers.stack_id
					AND owned_stack.owner_subject_id = servers.owner_subject_id
					AND ($2 = '' OR owned_stack.owner_subject_id = $2)
					AND owned_stack.deleted_at IS NULL
			))
	`, scanServerRuntime, scope.ownerSubjectID, serverID)
}

func (s *PostgresStore) GetInventoryStack(ctx context.Context, scope InventoryReadScope, stackID string) (*Stack, error) {
	stackID = strings.TrimSpace(stackID)
	if stackID == "" || !inventoryScopeAllowsStackRead(scope) {
		return nil, ErrInvalidInventoryReadScope
	}
	return queryOneInventoryRow(ctx, s, scope.tenantID, `
		SELECT id, tenant_id, instance_id, owner_subject_id, homelab_id, stackkit_instance_id, name, description,
			mode, status, config_json::text, services_json::text,
			runtime_summary_json::text, drift_status, drift_checked_at,
			created_at, updated_at, deleted_at
		FROM stacks
		WHERE tenant_id = $1 AND ($2 = '' OR owner_subject_id = $2) AND id = $3 AND deleted_at IS NULL
			AND ($4 = '' OR EXISTS (
				SELECT 1 FROM servers authorized_server
				WHERE authorized_server.tenant_id = stacks.tenant_id
					AND authorized_server.id = $4
					AND authorized_server.stack_id = stacks.id
					AND authorized_server.owner_subject_id = stacks.owner_subject_id
			))
	`, scanStack, scope.ownerSubjectID, stackID, inventoryScopeBoundServerID(scope))
}

func (s *PostgresStore) ListInventoryServers(ctx context.Context, scope InventoryReadScope, page InventoryPageRequest) (InventoryServerPage, error) {
	if s == nil || s.db == nil {
		return InventoryServerPage{}, fmt.Errorf("controlplane: database not configured")
	}
	if !inventoryScopeAllowsServerCollection(scope) {
		return InventoryServerPage{}, ErrInvalidInventoryReadScope
	}
	page = normalizeInventoryPageRequest(page)
	if page.FrozenEmpty {
		return InventoryServerPage{}, nil
	}
	result := InventoryServerPage{Watermark: page.Watermark}
	err := s.withTenantInventorySnapshot(ctx, scope.tenantID, func(tx *sql.Tx) error {
		const visible = `
			FROM servers
			WHERE tenant_id = $1 AND ($2 = '' OR owner_subject_id = $2)
				AND (NULLIF(btrim(stack_id), '') IS NULL OR EXISTS (
					SELECT 1 FROM stacks owned_stack
					WHERE owned_stack.tenant_id = servers.tenant_id
						AND owned_stack.id = servers.stack_id
						AND owned_stack.owner_subject_id = servers.owner_subject_id
						AND ($2 = '' OR owned_stack.owner_subject_id = $2)
						AND owned_stack.deleted_at IS NULL
				))`
		if result.Watermark.IsZero() {
			var key InventoryPageKey
			err := tx.QueryRowContext(ctx, `SELECT created_at, id `+visible+` ORDER BY created_at DESC, id DESC LIMIT 1`, scope.tenantID, scope.ownerSubjectID).Scan(&key.CreatedAt, &key.ID)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return nil
			case err != nil:
				return err
			default:
				result.Watermark = inventoryPageKey(key.CreatedAt, key.ID)
			}
		}
		query := `SELECT ` + s.serverColumns() + visible + `
			AND (created_at, id) <= ($3, $4)`
		args := []any{scope.tenantID, scope.ownerSubjectID, result.Watermark.CreatedAt, result.Watermark.ID}
		if !page.After.IsZero() {
			query += ` AND (created_at, id) > ($5, $6) ORDER BY created_at, id LIMIT $7`
			args = append(args, page.After.CreatedAt, page.After.ID, page.Limit+1)
		} else {
			query += ` ORDER BY created_at, id LIMIT $5`
			args = append(args, page.Limit+1)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			server, scanErr := scanServerRuntime(rows)
			if scanErr != nil {
				return scanErr
			}
			result.Servers = append(result.Servers, *server)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(result.Servers) > page.Limit {
			result.Servers = result.Servers[:page.Limit]
			next := inventoryPageKey(result.Servers[len(result.Servers)-1].CreatedAt, result.Servers[len(result.Servers)-1].ID)
			result.Next = &next
		}
		return nil
	})
	return result, err
}

// CountInventoryServers applies tenant RLS and owner visibility in SQL so the
// availability result cannot disclose a foreign server collection.
func (s *PostgresStore) CountInventoryServers(ctx context.Context, scope InventoryReadScope) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("controlplane: database not configured")
	}
	if !inventoryScopeAllowsServerCollection(scope) {
		return 0, ErrInvalidInventoryReadScope
	}
	var count int64
	err := s.withTenantInventorySnapshot(ctx, scope.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT count(*)
			FROM servers
			WHERE tenant_id = $1 AND ($2 = '' OR owner_subject_id = $2)
				AND (NULLIF(btrim(stack_id), '') IS NULL OR EXISTS (
					SELECT 1 FROM stacks owned_stack
					WHERE owned_stack.tenant_id = servers.tenant_id
						AND owned_stack.id = servers.stack_id
						AND owned_stack.owner_subject_id = servers.owner_subject_id
						AND ($2 = '' OR owned_stack.owner_subject_id = $2)
						AND owned_stack.deleted_at IS NULL
				))
		`, scope.tenantID, scope.ownerSubjectID).Scan(&count)
	})
	return count, err
}

// Filter stored metadata before deriving freshness: the revision is unchanged
// by that projection, and only the returned page needs its snapshot lookups.
var inventoryServiceReadCTE = `
	WITH inventory_services AS (
		SELECT measured.*
		FROM services measured
		JOIN servers owned_server
			ON owned_server.tenant_id = measured.tenant_id AND owned_server.id = measured.server_id
			AND ($2 = '' OR owned_server.owner_subject_id = $2)
			AND ($4 = '' OR owned_server.id = $4)
		JOIN stacks owned_stack
			ON owned_stack.tenant_id = measured.tenant_id AND owned_stack.id = measured.stack_id
			AND owned_stack.owner_subject_id = owned_server.owner_subject_id
			AND ($2 = '' OR owned_stack.owner_subject_id = $2) AND owned_stack.deleted_at IS NULL
		WHERE measured.tenant_id = $1 AND measured.server_id IS NOT NULL
			AND ($3 = '' OR measured.server_id = $3)
			AND (NULLIF(btrim(owned_server.stack_id), '') IS NULL OR owned_server.stack_id = measured.stack_id)
			AND (owned_server.inventory_revision = 0 OR (
				COALESCE((measured.metadata_json::jsonb)->>'inventory_revision', '') ~ '^[0-9]+$'
				AND ((measured.metadata_json::jsonb)->>'inventory_revision')::bigint = owned_server.inventory_revision
			))
			AND ` + serverInCurrentInventorySQL("owned_server") + `
			AND NOT (` + inventoryServerProjectionPendingSQL + `)
			AND NOT (
				lower(btrim(measured.source)) = 'observed'
				AND measured.observed_state = 'stopped'
				AND measured.access_json->>'reason_code' = 'discovery_service_absent'
				AND measured.metadata_json#>>'{runtime_identity,kind}' = 'docker_compose_service'
				AND COALESCE(measured.metadata_json#>>'{runtime_identity,project}', '') <> ''
				AND COALESCE(measured.metadata_json#>>'{runtime_identity,service}', '') <> ''
				AND COALESCE(measured.metadata_json#>>'{runtime_identity,file}', '') <> ''
				AND EXISTS (
					SELECT 1 FROM services declared
					WHERE declared.tenant_id = measured.tenant_id
						AND declared.stack_id = measured.stack_id
						AND declared.server_id = measured.server_id
						AND lower(btrim(declared.source)) = 'stackkits-inventory'
						AND declared.observed_at IS NOT NULL
						AND declared.metadata_json->>'inventory_revision' = measured.metadata_json->>'inventory_revision'
						AND COALESCE(declared.metadata_json#>>'{runtime_identity,container_name}', '') <> ''
						AND ltrim(measured.name, '/') = declared.metadata_json#>>'{runtime_identity,container_name}'
						AND declared.metadata_json#>>'{runtime_identity,kind}' = 'docker_compose_service'
						AND declared.metadata_json#>>'{runtime_identity,project}' = measured.metadata_json#>>'{runtime_identity,project}'
						AND declared.metadata_json#>>'{runtime_identity,service}' = measured.metadata_json#>>'{runtime_identity,service}'
						AND COALESCE(declared.metadata_json#>>'{runtime_identity,file}', '') <> ''
						AND (
							measured.metadata_json#>>'{runtime_identity,file}' = declared.metadata_json#>>'{runtime_identity,file}'
							OR right(measured.metadata_json#>>'{runtime_identity,file}', 1 + length(declared.metadata_json#>>'{runtime_identity,file}'))
								= '/' || (declared.metadata_json#>>'{runtime_identity,file}')
						)
				)
			)
	)
`

// inventoryServerProjectionPendingSQL holds for a current servers row aliased
// owned_server whose recorded Guard projection is not complete: the services
// projected at its inventory revision do not match the count the projection
// promised. Its parameters are the read's $2 (owner predicate).
var inventoryServerProjectionPendingSQL = `
	owned_server.inventory_revision > 0
	AND ` + serverInCurrentInventorySQL("owned_server") + `
	AND (
		COALESCE(owned_server.metadata_json->>'service_projection_expected', '') !~ '^[0-9]+$'
		OR (owned_server.metadata_json->>'service_projection_expected')::bigint <> (
			SELECT count(*) FROM services projected
			WHERE projected.tenant_id = owned_server.tenant_id
				AND projected.server_id = owned_server.id
				AND (NULLIF(btrim(owned_server.stack_id), '') IS NULL OR projected.stack_id = owned_server.stack_id)
				AND EXISTS (
					SELECT 1 FROM stacks projected_stack
					WHERE projected_stack.tenant_id = projected.tenant_id
						AND projected_stack.id = projected.stack_id
						AND projected_stack.owner_subject_id = owned_server.owner_subject_id
						AND ($2 = '' OR projected_stack.owner_subject_id = $2)
						AND projected_stack.deleted_at IS NULL
				)
				AND COALESCE(projected.metadata_json->>'inventory_revision', '') ~ '^[0-9]+$'
				AND (projected.metadata_json->>'inventory_revision')::bigint = owned_server.inventory_revision
		)
	)`

// inventoryProjectionPendingServerIDs lists the visible servers of the read
// whose current projection is pending, on the read's snapshot.
func inventoryProjectionPendingServerIDs(ctx context.Context, tx *sql.Tx, baseArgs []any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT owned_server.id
		FROM servers owned_server
		WHERE owned_server.tenant_id = $1 AND ($2 = '' OR owned_server.owner_subject_id = $2)
			AND ($3 = '' OR owned_server.id = $3)
			AND ($4 = '' OR owned_server.id = $4)
			AND (NULLIF(btrim(owned_server.stack_id), '') IS NULL OR EXISTS (
				SELECT 1 FROM stacks owned_stack
				WHERE owned_stack.tenant_id = owned_server.tenant_id
					AND owned_stack.id = owned_server.stack_id
					AND owned_stack.owner_subject_id = owned_server.owner_subject_id
					AND ($2 = '' OR owned_stack.owner_subject_id = $2)
					AND owned_stack.deleted_at IS NULL
			))
			AND `+inventoryServerProjectionPendingSQL+`
		ORDER BY owned_server.id
	`, baseArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var pending []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		pending = append(pending, id)
	}
	return pending, rows.Err()
}

func (s *PostgresStore) ListInventoryServices(ctx context.Context, scope InventoryReadScope, serverID string, page InventoryPageRequest) (InventoryServicePage, error) {
	if s == nil || s.db == nil {
		return InventoryServicePage{}, fmt.Errorf("controlplane: database not configured")
	}
	serverID = strings.TrimSpace(serverID)
	if !inventoryScopeAllowsServiceCollection(scope, serverID) {
		return InventoryServicePage{}, ErrInvalidInventoryReadScope
	}
	page = normalizeInventoryPageRequest(page)
	result := InventoryServicePage{Watermark: page.Watermark}
	err := s.withTenantInventorySnapshot(ctx, scope.tenantID, func(tx *sql.Tx) error {
		if page.FrozenEmpty {
			// A frozen empty collection stays empty, but still names the
			// servers it withholds, so a replay keeps the pending reason.
			return inventoryServicesPendingSnapshot(ctx, tx, scope, serverID, &result)
		}
		return listInventoryServicesSnapshot(ctx, tx, scope, serverID, page, &result)
	})
	return result, err
}

// inventoryServicesPendingSnapshot records the read's pending servers. An
// exact server read of a pending server fails; a collection read withholds
// only the pending servers' services (the CTE excludes them) and names those
// servers, so one server whose projection never completes cannot take every
// other server's services away from the owner.
func inventoryServicesPendingSnapshot(ctx context.Context, tx *sql.Tx, scope InventoryReadScope, serverID string, result *InventoryServicePage) error {
	pending, err := inventoryProjectionPendingServerIDs(ctx, tx, []any{scope.tenantID, scope.ownerSubjectID, serverID, inventoryScopeBoundServerID(scope)})
	if err != nil {
		return err
	}
	if len(pending) > 0 && (serverID != "" || inventoryScopeBoundServerID(scope) != "") {
		return ErrInventoryProjectionPending
	}
	result.ProjectionPendingServerIDs = pending
	return nil
}

func listInventoryServicesSnapshot(ctx context.Context, tx *sql.Tx, scope InventoryReadScope, serverID string, page InventoryPageRequest, result *InventoryServicePage) error {
	baseArgs := []any{scope.tenantID, scope.ownerSubjectID, serverID, inventoryScopeBoundServerID(scope)}
	if err := inventoryServicesPendingSnapshot(ctx, tx, scope, serverID, result); err != nil {
		return err
	}
	if result.Watermark.IsZero() {
		var key InventoryPageKey
		err := tx.QueryRowContext(ctx, inventoryServiceReadCTE+`
				SELECT created_at, id FROM inventory_services ORDER BY created_at DESC, id DESC LIMIT 1
			`, baseArgs...).Scan(&key.CreatedAt, &key.ID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		default:
			result.Watermark = inventoryPageKey(key.CreatedAt, key.ID)
		}
	}
	query := inventoryServiceReadCTE + `
			SELECT ` + serviceRuntimeReadColumns + `
			FROM inventory_services services
			WHERE (created_at, id) <= ($5, $6)`
	args := append(baseArgs, result.Watermark.CreatedAt, result.Watermark.ID)
	if !page.After.IsZero() {
		query += ` AND (` + inventoryServiceHostUnitSQL + `, created_at, id) > ($7::boolean, $8, $9)
			ORDER BY ` + inventoryServiceHostUnitSQL + `, created_at, id LIMIT $10`
		args = append(args, page.After.HostUnit, page.After.CreatedAt, page.After.ID, page.Limit+1)
	} else {
		query += ` ORDER BY ` + inventoryServiceHostUnitSQL + `, created_at, id LIMIT $7`
		args = append(args, page.Limit+1)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		service, scanErr := scanServiceRuntime(rows)
		if scanErr != nil {
			return scanErr
		}
		result.Services = append(result.Services, *service)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(result.Services) > page.Limit {
		result.Services = result.Services[:page.Limit]
		next := inventoryServicePageKey(result.Services[len(result.Services)-1])
		result.Next = &next
	}
	return nil
}

// withTenantInventorySnapshot keeps the revision gate, high watermark, and
// page rows on one MVCC snapshot. The general store intentionally uses READ
// COMMITTED for command paths, so inventory owns this read-only boundary.
func (s *PostgresStore) withTenantInventorySnapshot(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	tx, err := tenantcontext.Database(ctx, s.db).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := tenantcontext.ApplyInventoryRead(ctx, tx, tenantID); err != nil {
		return fmt.Errorf("set tenant guc: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

var _ InventoryReadStore = (*PostgresStore)(nil)

func queryOneInventoryRow[T any](ctx context.Context, s *PostgresStore, tenantID, query string, scan func(rowScanner) (*T, error), args ...any) (*T, error) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" {
		return nil, ErrInvalidInventoryReadScope
	}
	var result *T
	err := s.withTenantInventorySnapshot(ctx, tenantID, func(tx *sql.Tx) error {
		row, err := scan(tx.QueryRowContext(ctx, query, append([]any{tenantID}, args...)...))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		result = row
		return err
	})
	return result, err
}
