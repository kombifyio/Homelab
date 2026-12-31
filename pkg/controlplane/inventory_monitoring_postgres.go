package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// monitoringVisibleServers is the same owner and stack visibility the inventory
// server collection applies ($1 tenant, $2 owner or empty for a tenant scope),
// as a derived table so the monitoring reads cannot see a row the collection
// read would not return.
const monitoringVisibleServers = `
	SELECT servers.id, servers.created_at, servers.stack_id, servers.worker_id,
		COALESCE(NULLIF(btrim(servers.display_name), ''), servers.name) AS label,
		servers.metadata_json->>'spec_node_id' AS spec_node_id
	FROM servers
	WHERE servers.tenant_id = $1 AND ($2 = '' OR servers.owner_subject_id = $2)
		AND (NULLIF(btrim(servers.stack_id), '') IS NULL OR EXISTS (
			SELECT 1 FROM stacks owned_stack
			WHERE owned_stack.tenant_id = servers.tenant_id
				AND owned_stack.id = servers.stack_id
				AND owned_stack.owner_subject_id = servers.owner_subject_id
				AND ($2 = '' OR owned_stack.owner_subject_id = $2)
				AND owned_stack.deleted_at IS NULL
		))`

var (
	_ InventoryMonitoringReader = (*PostgresStore)(nil)
	_ ServerMetricRecorder      = (*PostgresStore)(nil)
)

// RecordServerMetricSample folds one Guard host report into the fine and coarse
// buckets of the server and prunes the server's expired buckets whenever a new
// fine bucket opens. It runs in its own tenant transaction.
func (s *PostgresStore) RecordServerMetricSample(ctx context.Context, tenantID, serverID string, at time.Time, sample MetricSample) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, serverID = strings.TrimSpace(tenantID), strings.TrimSpace(serverID)
	if tenantID == "" || serverID == "" {
		return fmt.Errorf("controlplane: metric sample requires tenant and server identity")
	}
	if sample.CPU == nil && sample.Memory == nil && sample.Disk == nil {
		return nil
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var bucket MetricBucket
		bucket.Add(sample)
		fineRes := int(MetricFineResolution / time.Second)
		coarseRes := int(MetricCoarseResolution / time.Second)
		fineStart := MetricBucketStart(at, MetricFineResolution)
		coarseStart := MetricBucketStart(at, MetricCoarseResolution)
		rows, err := tx.QueryContext(ctx, `
			INSERT INTO server_metric_samples AS m (
				tenant_id, server_id, resolution_seconds, bucket_start,
				cpu_sum, cpu_count, memory_sum, memory_count, disk_sum, disk_count
			) VALUES
				($1, $2, $3, $4, $5, $6, $7, $8, $9, $10),
				($1, $2, $11, $12, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (tenant_id, server_id, resolution_seconds, bucket_start) DO UPDATE SET
				cpu_sum = m.cpu_sum + EXCLUDED.cpu_sum,
				cpu_count = m.cpu_count + EXCLUDED.cpu_count,
				memory_sum = m.memory_sum + EXCLUDED.memory_sum,
				memory_count = m.memory_count + EXCLUDED.memory_count,
				disk_sum = m.disk_sum + EXCLUDED.disk_sum,
				disk_count = m.disk_count + EXCLUDED.disk_count,
				updated_at = now()
			RETURNING resolution_seconds, (xmax = 0)
		`, tenantID, serverID, fineRes, fineStart,
			bucket.CPUSum, bucket.CPUCount, bucket.MemorySum, bucket.MemoryCount,
			bucket.DiskSum, bucket.DiskCount, coarseRes, coarseStart)
		if err != nil {
			return err
		}
		fineOpened := false
		for rows.Next() {
			var resSec int
			var inserted bool
			if scanErr := rows.Scan(&resSec, &inserted); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			if resSec == fineRes && inserted {
				fineOpened = true
			}
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return rowsErr
		}
		if !fineOpened {
			return nil
		}
		fineCutoff, coarseCutoff := MetricRetentionCutoffs(at)
		_, err = tx.ExecContext(ctx, `
			DELETE FROM server_metric_samples
			WHERE tenant_id = $1 AND server_id = $2 AND (
				(resolution_seconds = $3 AND bucket_start < $4) OR
				(resolution_seconds = $5 AND bucket_start < $6)
			)
		`, tenantID, serverID,
			fineRes, fineCutoff,
			coarseRes, coarseCutoff)
		return err
	})
}

// recordGuardHostMetrics is the best-effort metrics tap of an accepted Guard
// inventory observation: a failure is logged and never fails the registry
// write that already committed.
func (s *PostgresStore) recordGuardHostMetrics(ctx context.Context, result *GuardInventoryProjectionResult, event ServerEvent) {
	if result == nil || result.ServerEvent == nil || !result.ServerEvent.Applied || result.ServerEvent.Server == nil {
		return
	}
	host, _ := event.Runtime.Metadata[serverEventHostKey].(map[string]any)
	sample, ok := HostMetricSample(host)
	if !ok {
		return
	}
	server := result.ServerEvent.Server
	if err := s.RecordServerMetricSample(ctx, server.TenantID, server.ID, server.UpdatedAt, sample); err != nil {
		slog.Warn("server_metric_sample_failed", "server_id", server.ID, "error", err.Error())
	}
}

func monitoringScopeTenantOwner(scope InventoryReadScope) (string, string, error) {
	if !inventoryScopeAllowsServerCollection(scope) {
		return "", "", ErrInvalidInventoryReadScope
	}
	return scope.tenantID, scope.ownerSubjectID, nil
}

// ListInventoryMetricHistory implements InventoryMonitoringReader.
func (s *PostgresStore) ListInventoryMetricHistory(ctx context.Context, scope InventoryReadScope, window MetricRange, now time.Time) ([]ServerMetricSeries, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerID, err := monitoringScopeTenantOwner(scope)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	from := MetricBucketStart(now.Add(-window.Window), window.Step)
	buckets := map[string][]MetricBucket{}
	order := []string{}
	err = s.withTenantInventorySnapshot(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			SELECT v.id, m.bucket_start, m.cpu_sum, m.cpu_count, m.memory_sum, m.memory_count, m.disk_sum, m.disk_count
			FROM (`+monitoringVisibleServers+` ORDER BY servers.created_at, servers.id LIMIT $5) v
			LEFT JOIN server_metric_samples m
				ON m.tenant_id = $1 AND m.server_id = v.id AND m.resolution_seconds = $3
				AND m.bucket_start >= $4 AND m.bucket_start <= $6
			ORDER BY v.created_at, v.id, m.bucket_start
		`, tenantID, ownerID, int(window.Resolution/time.Second), from, InventoryMonitoringServerLimit, now)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var serverID string
			var start sql.NullTime
			var cpuSum, memorySum, diskSum sql.NullFloat64
			var cpuCount, memoryCount, diskCount sql.NullInt64
			if scanErr := rows.Scan(&serverID, &start, &cpuSum, &cpuCount, &memorySum, &memoryCount, &diskSum, &diskCount); scanErr != nil {
				return scanErr
			}
			if _, seen := buckets[serverID]; !seen {
				buckets[serverID] = nil
				order = append(order, serverID)
			}
			if !start.Valid {
				continue
			}
			buckets[serverID] = append(buckets[serverID], MetricBucket{
				Start:  start.Time.UTC(),
				CPUSum: cpuSum.Float64, CPUCount: int(cpuCount.Int64),
				MemorySum: memorySum.Float64, MemoryCount: int(memoryCount.Int64),
				DiskSum: diskSum.Float64, DiskCount: int(diskCount.Int64),
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	series := make([]ServerMetricSeries, 0, len(order))
	for _, serverID := range order {
		series = append(series, ServerMetricSeries{ServerID: serverID, Points: DownsampleMetricBuckets(buckets[serverID], window.Step)})
	}
	return series, nil
}

// ListInventoryTransitions implements InventoryMonitoringReader. A first
// observation (no previous state) is a registration, not a change, and is not
// returned.
func (s *PostgresStore) ListInventoryTransitions(ctx context.Context, scope InventoryReadScope, since time.Time, limit int) ([]InventoryTransitionEvent, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerID, err := monitoringScopeTenantOwner(scope)
	if err != nil {
		return nil, err
	}
	limit = clampTransitionLimit(limit)
	var events []InventoryTransitionEvent
	err = s.withTenantInventorySnapshot(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			WITH visible AS (`+monitoringVisibleServers+`)
			SELECT kind, id, name, server_id, dimension, from_state, to_state, reason_code, occurred_at FROM (
				SELECT 'server' AS kind, t.server_id AS id, v.label AS name, t.server_id AS server_id,
					t.dimension AS dimension, t.from_state AS from_state, t.to_state AS to_state,
					COALESCE(t.reason_code, '') AS reason_code, t.observed_at AS occurred_at
				FROM server_state_transitions t
				JOIN visible v ON v.id = t.server_id
				WHERE t.tenant_id = $1 AND t.dimension IN ('lifecycle', 'connection', 'health')
					AND t.from_state IS NOT NULL AND t.observed_at >= $3
				UNION ALL
				SELECT 'service', svc.id, svc.name, svc.server_id,
					t.dimension, t.from_state, t.to_state,
					COALESCE(t.reason_code, ''), t.observed_at
				FROM service_state_transitions t
				JOIN services svc ON svc.tenant_id = t.tenant_id AND svc.id = t.service_id
				JOIN visible v ON v.id = svc.server_id
				WHERE t.tenant_id = $1 AND t.dimension IN ('observed', 'health')
					AND t.from_state IS NOT NULL AND t.observed_at >= $3
			) e
			ORDER BY occurred_at DESC, kind, id, dimension
			LIMIT $4
		`, tenantID, ownerID, since.UTC(), limit)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var event InventoryTransitionEvent
			var dimension string
			var from sql.NullString
			if scanErr := rows.Scan(&event.Kind, &event.ID, &event.Name, &event.ServerID, &dimension,
				&from, &event.To, &event.ReasonCode, &event.At); scanErr != nil {
				return scanErr
			}
			event.Field = monitoringTransitionField(event.Kind, dimension)
			if event.Field == "" {
				continue
			}
			event.From = from.String
			event.At = event.At.UTC()
			events = append(events, event)
		}
		return rows.Err()
	})
	return events, err
}

// ListInventoryBackupFacts implements InventoryMonitoringReader.
func (s *PostgresStore) ListInventoryBackupFacts(ctx context.Context, scope InventoryReadScope, serverID string, now time.Time) ([]InventoryBackupFacts, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerID, err := monitoringScopeTenantOwner(scope)
	if err != nil {
		return nil, err
	}
	serverID = strings.TrimSpace(serverID)
	var facts []InventoryBackupFacts
	var serverNodes []string
	err = s.withTenantInventorySnapshot(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			SELECT v.id, COALESCE(v.stack_id, ''), COALESCE(v.worker_id, ''),
				u.stored_bytes, u.measured_at,
				sch.cadence, sch.enabled, sch.last_run_at, sch.next_due_at,
				sch.remote_copy_denied_at, sch.remote_copy_denied_reason, sch.remote_copy_max_bytes,
				`+remoteCopyColumns+`,
				COALESCE(NULLIF(btrim(v.spec_node_id), ''), w.hostname, ''), COALESCE(st.config_json #>> ARRAY[$5, 'stackkit'], '')
			FROM (`+monitoringVisibleServers+` AND ($4 = '' OR servers.id = $4)
				ORDER BY servers.created_at, servers.id LIMIT $3) v
			LEFT JOIN workers w ON w.id = v.worker_id
			LEFT JOIN stacks st ON st.tenant_id = $1 AND st.id = v.stack_id
			LEFT JOIN stack_backup_usage u ON u.tenant_id = $1 AND u.stack_id = v.stack_id
				AND u.node_ref = CASE WHEN COALESCE(st.config_json #>> ARRAY[$5, 'stackkit'], '') = 'modern-homelab'
					THEN COALESCE(NULLIF(btrim(v.spec_node_id), ''), w.hostname, '') ELSE '' END
			LEFT JOIN stack_backup_schedules sch ON sch.tenant_id = $1 AND sch.stack_id = v.stack_id
				AND sch.node_ref = CASE WHEN COALESCE(st.config_json #>> ARRAY[$5, 'stackkit'], '') = 'modern-homelab'
					THEN COALESCE(NULLIF(btrim(v.spec_node_id), ''), w.hostname, '') ELSE '' END
			ORDER BY v.created_at, v.id
		`, tenantID, ownerID, InventoryMonitoringServerLimit, serverID, StackKitRolloutBindingKey)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var fact InventoryBackupFacts
			var storedBytes, maxBytes sql.NullInt64
			var measuredAt, lastRunAt, nextDueAt, deniedAt sql.NullTime
			var cadence, deniedReason sql.NullString
			var enabled sql.NullBool
			var remote remoteCopyRow
			var nodeRef, kit string
			if scanErr := rows.Scan(append([]any{&fact.ServerID, &fact.StackID, &fact.WorkerID,
				&storedBytes, &measuredAt, &cadence, &enabled, &lastRunAt, &nextDueAt,
				&deniedAt, &deniedReason, &maxBytes}, append(remote.columns(), &nodeRef, &kit)...)...); scanErr != nil {
				return scanErr
			}
			// The joins above already matched this server's own store node:
			// each server reports only its own copy, schedule and bytes.
			serverNodes = append(serverNodes, serverStoreNodeRef(kit, nodeRef))
			fact.OffsiteConfigured = remote.hasCopy
			if fact.RemoteCopy, queryErr = remote.fact(cadence.String, nextDueAt); queryErr != nil {
				return queryErr
			}
			if storedBytes.Valid {
				value := storedBytes.Int64
				fact.StoredBytes = &value
			}
			if measuredAt.Valid {
				value := measuredAt.Time.UTC()
				fact.UsageMeasuredAt = &value
			}
			if maxBytes.Valid && maxBytes.Int64 > 0 {
				value := maxBytes.Int64
				fact.RemoteCopyMaxBytes = &value
			}
			if enabled.Bool {
				schedule := BackupScheduleFact{Cadence: cadence.String, Enabled: enabled.Bool}
				if lastRunAt.Valid {
					value := lastRunAt.Time.UTC()
					schedule.LastRunAt = &value
				}
				if nextDueAt.Valid {
					value := nextDueAt.Time.UTC()
					schedule.NextRunAt = &value
				}
				// A run after the refusal ends it, also one a worker of the
				// previous release recorded without clearing it.
				if deniedAt.Valid && !(lastRunAt.Valid && lastRunAt.Time.After(deniedAt.Time)) {
					value := deniedAt.Time.UTC()
					schedule.RemoteCopyDeniedAt, schedule.RemoteCopyDeniedReason = &value, deniedReason.String
				}
				fact.Schedule = &schedule
			}
			facts = append(facts, fact)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return rowsErr
		}
		_ = rows.Close()
		runs, runsErr := backupRunsByStackTx(ctx, tx, tenantID, ownerID, serverID, now)
		if runsErr != nil {
			return runsErr
		}
		for i := range facts {
			facts[i].Runs = runs[facts[i].StackID+"\x00"+serverNodes[i]]
		}
		return nil
	})
	return facts, err
}

// backupRunsByStackTx reads the finished backup jobs of the visible servers'
// stacks inside the window of the day summary: scheduled backups (`backup`
// jobs) and owner-started ones (the service `backup` action, a StackKits
// lifecycle `backup_run` job). The stack set is the same
// scope-bound derived table as the facts query, so no stack outside the policy
// scope can contribute a run.
func backupRunsByStackTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID, serverID string, now time.Time) (map[string][]BackupRunFact, error) {
	runs := map[string][]BackupRunFact{}
	rows, err := tx.QueryContext(ctx, `
		SELECT j.stack_id, CASE WHEN j.type = 'backup' THEN j.result_json #>> '{remote_copy,backup}' ELSE j.state END, j.completed_at, j.id, COALESCE(j.step, ''), COALESCE(j.error, ''), COALESCE(j.payload_json->>'node_ref', ''), COALESCE(j.payload_json->>'stackkit', ''), j.type
		FROM jobs j
		WHERE j.tenant_id = $1
			AND (j.type = 'backup' OR (j.type = 'stackkit_lifecycle' AND j.payload_json->>'operation' = 'backup_run'))
			AND j.state IN ('completed', 'failed')
			-- A backup job brings the remote copy. It counts as a backup only when
			-- the server took one for it: a copy that failed is not a failed backup.
			AND (j.type <> 'backup' OR j.result_json #>> '{remote_copy,backup}' IN ('completed', 'failed'))
			AND j.completed_at IS NOT NULL AND j.completed_at >= $4
			AND j.stack_id IN (
				SELECT v.stack_id FROM (`+monitoringVisibleServers+` AND ($5 = '' OR servers.id = $5)
					ORDER BY servers.created_at, servers.id LIMIT $3) v
				WHERE v.stack_id IS NOT NULL
			)
		ORDER BY j.completed_at DESC
		LIMIT 2000
	`, tenantID, ownerID, InventoryMonitoringServerLimit, now.UTC().AddDate(0, 0, -(BackupRunWindow+1)), serverID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var stackID, state, jobID, step, jobError, nodeRef, kit, jobType string
		var completedAt time.Time
		if scanErr := rows.Scan(&stackID, &state, &completedAt, &jobID, &step, &jobError, &nodeRef, &kit, &jobType); scanErr != nil {
			return nil, scanErr
		}
		// Key the run with the same rule as the servers: a scheduled backup
		// job's payload node_ref is already the store node; an owner-started
		// lifecycle job carries its agent's host name, which serverStoreNodeRef
		// maps by kit ('' for a one-server home, its node for a Modern one).
		storeNode := nodeRef
		if jobType != "backup" {
			storeNode = serverStoreNodeRef(kit, nodeRef)
		}
		runs[stackID+"\x00"+storeNode] = append(runs[stackID+"\x00"+storeNode], BackupRunFact{At: completedAt.UTC(), State: state, JobID: jobID, Step: step, Error: jobError})
	}
	return runs, rows.Err()
}
