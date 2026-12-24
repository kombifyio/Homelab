package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// OwnerMonitorEventFilter narrows the owner events read to one server or one
// service. Empty means the whole owner scope.
type OwnerMonitorEventFilter struct {
	ServerID  string
	ServiceID string
}

// OwnerMonitorEventReader is the owner events projection of the Companion
// Monitoring page: the state changes of InventoryMonitoringReader plus backup
// runs, server maintenance timeline events and certificate renewals, newest
// first. Implementations apply the policy-issued scope in the query.
type OwnerMonitorEventReader interface {
	ListOwnerMonitorEvents(ctx context.Context, scope InventoryReadScope, filter OwnerMonitorEventFilter, since time.Time, limit int) ([]InventoryTransitionEvent, error)
}

var _ OwnerMonitorEventReader = (*PostgresStore)(nil)

// ListOwnerMonitorEvents implements OwnerMonitorEventReader. Kinds: "server"
// and "service" (health, connection, lifecycle), "backup" (field run, to
// succeeded or failed), "maintenance" (field timeline, to the timeline event
// such as reboot_observed) and "certificate" (field tls, to renewed).
func (s *PostgresStore) ListOwnerMonitorEvents(ctx context.Context, scope InventoryReadScope, filter OwnerMonitorEventFilter, since time.Time, limit int) ([]InventoryTransitionEvent, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerID, err := monitoringScopeTenantOwner(scope)
	if err != nil {
		return nil, err
	}
	limit = clampTransitionLimit(limit)
	serverID, serviceID := strings.TrimSpace(filter.ServerID), strings.TrimSpace(filter.ServiceID)
	var events []InventoryTransitionEvent
	err = s.withTenantInventorySnapshot(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			WITH visible AS (`+monitoringVisibleServers+`)
			SELECT kind, id, name, server_id, field, from_state, to_state, reason_code, occurred_at FROM (
				SELECT 'server' AS kind, t.server_id AS id, v.label AS name, t.server_id AS server_id,
					t.dimension AS field, t.from_state AS from_state, t.to_state AS to_state,
					COALESCE(t.reason_code, '') AS reason_code, t.observed_at AS occurred_at
				FROM server_state_transitions t
				JOIN visible v ON v.id = t.server_id
				WHERE t.tenant_id = $1 AND t.dimension IN ('lifecycle', 'connection', 'health')
					AND t.from_state IS NOT NULL AND t.observed_at >= $3
					AND ($4 = '' OR t.server_id = $4) AND $5 = ''
				UNION ALL
				SELECT 'service', svc.id, svc.name, svc.server_id,
					t.dimension, t.from_state, t.to_state,
					COALESCE(t.reason_code, ''), t.observed_at
				FROM service_state_transitions t
				JOIN services svc ON svc.tenant_id = t.tenant_id AND svc.id = t.service_id
				JOIN visible v ON v.id = svc.server_id
				WHERE t.tenant_id = $1 AND t.dimension IN ('observed', 'health')
					AND t.from_state IS NOT NULL AND t.observed_at >= $3
					AND ($4 = '' OR svc.server_id = $4) AND ($5 = '' OR svc.id = $5)
				UNION ALL
				SELECT 'maintenance', t.server_id, v.label, t.server_id,
					'timeline', t.from_state, COALESCE(NULLIF(t.reason_code, ''), t.to_state),
					'', t.observed_at
				FROM server_state_transitions t
				JOIN visible v ON v.id = t.server_id
				WHERE t.tenant_id = $1 AND t.dimension = 'outcome' AND t.source = 'server-maintenance'
					AND t.observed_at >= $3 AND ($4 = '' OR t.server_id = $4) AND $5 = ''
				UNION ALL
				SELECT 'backup', j.id, v.label, v.id,
					'run', 'running',
					CASE WHEN j.state = 'completed' THEN 'succeeded' ELSE 'failed' END,
					'', j.completed_at
				FROM jobs j
				JOIN visible v ON v.stack_id = j.stack_id
				WHERE j.tenant_id = $1
					AND (j.type = 'backup' OR (j.type = 'stackkit_lifecycle' AND j.payload_json->>'operation' = 'backup_run'))
					AND j.state IN ('completed', 'failed')
					AND j.completed_at IS NOT NULL AND j.completed_at >= $3
					AND ($4 = '' OR v.id = $4) AND $5 = ''
				UNION ALL
				SELECT 'certificate', m.id, m.domain, m.server_id,
					'tls', NULL, 'renewed', '',
					(m.snapshot_json->'tls'->>'renewed_at')::timestamptz
				FROM stack_domain_monitoring m
				JOIN visible v ON v.id = m.server_id
				WHERE m.tenant_id = $1 AND m.owner_subject_id = $2
					AND m.snapshot_json->'tls'->>'renewed_at' IS NOT NULL
					AND (m.snapshot_json->'tls'->>'renewed_at')::timestamptz >= $3
					AND ($4 = '' OR m.server_id = $4) AND $5 = ''
			) e
			ORDER BY occurred_at DESC, kind, id, field
			LIMIT $6
		`, tenantID, ownerID, since.UTC(), serverID, serviceID, limit)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var event InventoryTransitionEvent
			var from sql.NullString
			if scanErr := rows.Scan(&event.Kind, &event.ID, &event.Name, &event.ServerID, &event.Field,
				&from, &event.To, &event.ReasonCode, &event.At); scanErr != nil {
				return scanErr
			}
			if event.Kind == "server" || event.Kind == "service" {
				event.Field = monitoringTransitionField(event.Kind, event.Field)
				if event.Field == "" {
					continue
				}
			}
			event.From = from.String
			event.At = event.At.UTC()
			events = append(events, event)
		}
		return rows.Err()
	})
	return events, err
}

// OffsiteBackupServerReader tells which servers of a tenant hold a finished
// remote copy that can still be read. A stack has one remote copy; the
// holding server is its Cloud server for a Modern Homelab, its one server
// otherwise.
type OffsiteBackupServerReader interface {
	OffsiteBackupServerIDs(ctx context.Context, tenantID string) (map[string]bool, error)
}

var _ OffsiteBackupServerReader = (*PostgresStore)(nil)

// OffsiteBackupServerIDs implements OffsiteBackupServerReader.
func (s *PostgresStore) OffsiteBackupServerIDs(ctx context.Context, tenantID string) (map[string]bool, error) {
	servers, err := queryTenantRows(ctx, s, tenantID, `
		SELECT v.id FROM servers v
		LEFT JOIN workers w ON w.id = v.worker_id
		LEFT JOIN stacks st ON st.tenant_id = v.tenant_id AND st.id = v.stack_id
		JOIN stack_backup_schedules sch ON sch.tenant_id = v.tenant_id AND sch.stack_id = v.stack_id
			AND sch.node_ref = CASE WHEN COALESCE(st.config_json #>> ARRAY[$2, 'stackkit'], '') = 'modern-homelab'
				THEN COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname, '') ELSE '' END
		WHERE v.tenant_id = $1 AND v.stack_id IS NOT NULL AND `+remoteCopyExistsSQL+`
	`, func(row rowScanner) (*string, error) {
		var id string
		if err := row.Scan(&id); err != nil {
			return nil, err
		}
		return &id, nil
	}, StackKitRolloutBindingKey)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(servers))
	for _, id := range servers {
		out[id] = true
	}
	return out, nil
}
