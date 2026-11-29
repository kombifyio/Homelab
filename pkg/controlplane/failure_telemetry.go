package controlplane

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/failureknowledge"
)

func WithFailureTelemetry(telemetry *failureknowledge.Telemetry) PostgresStoreOption {
	return func(store *PostgresStore) { store.failureTelemetry = telemetry }
}

func (s *PostgresStore) FailureTelemetryEnabled(ctx context.Context, tenant, subject string) (bool, error) {
	var enabled bool
	err := s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(p.enabled, true)
			FROM techstack_memberships m
			LEFT JOIN failure_telemetry_preferences p ON p.tenant_id = m.tenant_id AND p.subject_id = m.subject_id
			WHERE m.tenant_id = $1 AND m.subject_id = $2 AND m.provider_key = 'cloud' AND m.status = 'active'`,
			tenant, subject).Scan(&enabled)
	})
	return enabled, err
}

func (s *PostgresStore) SetFailureTelemetryEnabled(ctx context.Context, tenant, subject string, enabled bool) error {
	return s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `INSERT INTO failure_telemetry_preferences (tenant_id, subject_id, enabled)
			SELECT tenant_id, subject_id, $3 FROM techstack_memberships
			WHERE tenant_id = $1 AND subject_id = $2 AND provider_key = 'cloud' AND status = 'active'
			ON CONFLICT (tenant_id, subject_id) DO UPDATE SET enabled = EXCLUDED.enabled RETURNING enabled`,
			tenant, subject, enabled).Scan(&enabled)
	})
}

func (s *PostgresStore) emitFailureTelemetry(ctx context.Context, tenant, stack, code, version, playbook string, succeeded bool, duration time.Duration) {
	if s.failureTelemetry == nil || stack == "" || !tenantcontext.IsSystem(ctx) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var subject string
	err := s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT owner_subject_id FROM stacks WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL`, tenant, stack).Scan(&subject)
	})
	if err != nil || !strings.HasPrefix(subject, "auth0|") {
		return
	}
	enabled := func() bool {
		ok, err := s.FailureTelemetryEnabled(ctx, tenant, subject)
		return err == nil && ok
	}
	if enabled() {
		s.failureTelemetry.Emit(ctx, subject, code, version, playbook, succeeded, duration, enabled)
	}
}
