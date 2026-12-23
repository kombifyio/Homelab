package monitoring

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db"
)

// The durable rule_name identifies the rule instance within a tenant/server.
// Bound its size independently of telemetry. The public rule name and the
// measured label remain separate in the API, notifications and RIL.
func (key AlertStateKey) storedRuleName() string {
	if key.RuleName == containerDownRule && key.ContainerName != "" {
		return fmt.Sprintf("%s/%x", containerDownRule, sha256.Sum256([]byte(key.ContainerName)))
	}
	return key.RuleName
}

// PostgresAlertStateStore persists AlertEngine states in monitoring_alert_states
// under forced tenant RLS. Every read and write executes inside
// db.BeginTenantTransaction so no cross-tenant access is possible.
type PostgresAlertStateStore struct {
	pool *sql.DB
}

// NewPostgresAlertStateStore constructs a Postgres-backed AlertStateStore.
// Passing a nil pool returns nil so callers can wire it optionally.
func NewPostgresAlertStateStore(pool *sql.DB) *PostgresAlertStateStore {
	if pool == nil {
		return nil
	}
	return &PostgresAlertStateStore{pool: pool}
}

// ListKnownTenants returns known tenant IDs for initial startup hydration using
// the governed SECURITY DEFINER stack tenant directory (migration 207) so
// forced RLS on techstack_tenants never causes an empty startup load. Falls
// back to the drift-schedule tenant directory if migration 207 is not present.
func (s *PostgresAlertStateStore) ListKnownTenants(ctx context.Context) ([]string, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	tenants, err := s.pageTenantDirectory(ctx, `SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`)
	if err == nil {
		return tenants, nil
	}
	fallback, fallbackErr := s.pageTenantDirectory(ctx, `SELECT tenant_id FROM public.techstack_list_drift_schedule_tenants($1, $2)`)
	if fallbackErr == nil {
		return fallback, nil
	}
	return nil, fmt.Errorf("list known tenants: %w (fallback: %v)", err, fallbackErr)
}

func (s *PostgresAlertStateStore) pageTenantDirectory(ctx context.Context, query string) ([]string, error) {
	const pageSize = 100
	var (
		tenants []string
		after   string
	)
	for {
		rows, err := s.pool.QueryContext(ctx, query, after, pageSize)
		if err != nil {
			return nil, err
		}
		var page []string
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				page = append(page, trimmed)
			}
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(page) == 0 {
			break
		}
		tenants = append(tenants, page...)
		if len(page) < pageSize {
			break
		}
		after = page[len(page)-1]
	}
	return tenants, nil
}

// LoadActiveStatesForTenant also restores inactive states awaiting an outbox
// acknowledgement. A restart must not discard an undelivered resolution.
func (s *PostgresAlertStateStore) LoadActiveStatesForTenant(ctx context.Context, tenantID string) ([]AlertState, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, nil
	}

	tx, err := db.BeginTenantTransaction(ctx, s.pool, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Retire legacy server-wide container timers and old inactive rows on
	// hydration after the default 15-day metrics window. Never prune a queue.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM monitoring_alert_states
		WHERE tenant_id=$1 AND pending_deliveries='{}'::jsonb
		  AND ((NOT active AND (rule_name='ContainerDown' OR rule_name LIKE 'ContainerDown/%'))
		       OR (rule_name='ContainerDown' AND labels->>'container_name' ~ '^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$'))
		  AND updated_at < now() - interval '15 days'`, tenantID); err != nil {
		return nil, fmt.Errorf("retire historical container alerts: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT tenant_id, server_id, rule_name, severity, message,
		       active, value, labels, active_since, fired_at, last_eval,
		       pending_deliveries, delivery_revision
		FROM monitoring_alert_states
		WHERE tenant_id = $1 AND (active OR pending_deliveries <> '{}'::jsonb)
		ORDER BY server_id, rule_name
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("load monitoring alert states: %w", err)
	}
	defer rows.Close()

	var states []AlertState
	for rows.Next() {
		var (
			state       AlertState
			ruleName    string
			severity    string
			message     string
			rawLabels   []byte
			pending     []byte
			activeSince sql.NullTime
			firedAt     sql.NullTime
		)
		if err := rows.Scan(
			&state.TenantID,
			&state.ServerID,
			&ruleName,
			&severity,
			&message,
			&state.Active,
			&state.Value,
			&rawLabels,
			&activeSince,
			&firedAt,
			&state.LastEval,
			&pending,
			&state.revision,
		); err != nil {
			return nil, fmt.Errorf("scan monitoring alert state: %w", err)
		}
		state.Rule = AlertRule{
			Name:     ruleName,
			Severity: severity,
			Message:  message,
		}
		if len(rawLabels) > 0 {
			var parsed map[string]string
			if err := json.Unmarshal(rawLabels, &parsed); err != nil {
				return nil, fmt.Errorf("unmarshal monitoring alert labels for %s/%s/%s: %w", state.TenantID, state.ServerID, ruleName, err)
			}
			if len(parsed) > 0 {
				state.Labels = parsed
			}
		}
		if strings.HasPrefix(ruleName, containerDownRule+"/") {
			state.Rule.Name = containerDownRule
		}
		// An old server-wide timer may belong to another container. Never
		// hydrate it into a named incident or trust a mismatched label.
		if state.Key().storedRuleName() != ruleName {
			continue
		}
		if err := json.Unmarshal(pending, &state.pending); err != nil {
			return nil, fmt.Errorf("read pending alert deliveries: %w", err)
		}
		if activeSince.Valid {
			t := activeSince.Time.UTC()
			state.ActiveSince = &t
		}
		if firedAt.Valid {
			t := firedAt.Time.UTC()
			state.FiredAt = &t
		}
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return states, nil
}

// UpsertState persists one alert instance
// state inside an RLS-bound transaction. States without a tenant_id are skipped
// because forced RLS requires a valid tenant scope.
func (s *PostgresAlertStateStore) UpsertState(ctx context.Context, state AlertState) error {
	if s == nil || s.pool == nil {
		return nil
	}
	tenantID := strings.TrimSpace(state.TenantID)
	ruleName := state.Key().storedRuleName()
	if tenantID == "" || ruleName == "" {
		return nil
	}
	severity := strings.TrimSpace(state.Rule.Severity)
	if severity == "" {
		severity = "warning"
	}
	labels := state.EffectiveLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	rawLabels, err := json.Marshal(labels)
	if err != nil {
		return fmt.Errorf("marshal alert labels: %w", err)
	}

	lastEval := state.LastEval.UTC()
	if lastEval.IsZero() {
		lastEval = time.Now().UTC()
	}

	tx, err := db.BeginTenantTransaction(ctx, s.pool, tenantID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if state.pending == nil {
		state.pending = map[string][]Alert{}
	}
	pending, err := json.Marshal(state.pending)
	if err != nil {
		return fmt.Errorf("marshal pending alert deliveries: %w", err)
	}
	// A stale process cannot clear another writer's pending deliveries.
	result, err := tx.ExecContext(ctx, `
		INSERT INTO monitoring_alert_states (
			tenant_id, server_id, rule_name, severity, message,
			active, value, labels, active_since, fired_at, last_eval, updated_at,
			pending_deliveries, delivery_revision
		) SELECT $1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, now(), $12::jsonb, $14
		WHERE $13::bigint=0 OR EXISTS (
			SELECT 1 FROM monitoring_alert_states
			WHERE tenant_id=$1 AND server_id=$2 AND rule_name=$3 AND delivery_revision=$13 FOR UPDATE
		)
		ON CONFLICT (tenant_id, server_id, rule_name) DO UPDATE SET
			severity     = EXCLUDED.severity,
			message      = EXCLUDED.message,
			active       = EXCLUDED.active,
			value        = EXCLUDED.value,
			labels       = EXCLUDED.labels,
			active_since = EXCLUDED.active_since,
			fired_at     = EXCLUDED.fired_at,
			last_eval    = EXCLUDED.last_eval,
			updated_at   = now(),
			pending_deliveries = EXCLUDED.pending_deliveries,
			delivery_revision = EXCLUDED.delivery_revision
		WHERE monitoring_alert_states.delivery_revision=$13
		   OR ($13=0 AND NOT monitoring_alert_states.active AND monitoring_alert_states.pending_deliveries='{}'::jsonb)
	`,
		tenantID,
		strings.TrimSpace(state.ServerID),
		ruleName,
		severity,
		state.Rule.Message,
		state.Active,
		state.Value,
		string(rawLabels),
		nullableTime(state.ActiveSince),
		nullableTime(state.FiredAt),
		lastEval,
		string(pending),
		state.revision,
		state.nextRevision(),
	)
	if err != nil {
		return fmt.Errorf("upsert monitoring alert state: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("monitoring alert state changed concurrently")
	}
	// These are timers, not an incident archive. After the last delivery
	// there is no reason to retain a row for every past container name.
	if state.Rule.Name == containerDownRule && !state.Active && len(state.pending) == 0 {
		retired, err := tx.ExecContext(ctx, `DELETE FROM monitoring_alert_states
			WHERE tenant_id=$1 AND server_id=$2 AND rule_name=$3`, tenantID, state.ServerID, ruleName)
		if err != nil {
			return fmt.Errorf("retire resolved container timer: %w", err)
		}
		if n, err := retired.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("resolved container timer was not retired")
		}
	}
	return tx.Commit()
}

func nullableTime(ts *time.Time) sql.NullTime {
	if ts == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: ts.UTC(), Valid: true}
}
