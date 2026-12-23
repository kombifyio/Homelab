package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// bootDriveHealth uses the control-plane database for identity-bound snapshots
// and durable condition episodes, independently of filesystem capacity gauges.
func bootDriveHealth(deps routeDeps) *monitoring.DriveHealthService {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil || deps.monitor == nil {
		return nil
	}
	store, err := monitoring.NewPostgresDriveHealthStore(deps.v2.db.DB)
	if err != nil {
		deps.log.Warn("guard_drive_health_unavailable", "error", err)
		return nil
	}
	return &monitoring.DriveHealthService{
		Store: store, Notifier: deps.monitor.alertNotifier, ServerContact: serverContactReader(deps.v2.db.DB),
		OnError: func(err error) { deps.log.Warn("guard_drive_health_pass_failed", "error", err) },
	}
}

// serverContactReader reads when a server last went offline or came back. An
// offline server counts as unreachable only when its owner really has the
// node.unreachable notice: planned maintenance raises none, and neither does a
// server without a homelab.
func serverContactReader(db *sql.DB) func(context.Context, string, string) (monitoring.ServerContact, error) {
	return func(ctx context.Context, tenantID, serverID string) (monitoring.ServerContact, error) {
		tx, err := tenantcontext.Database(ctx, db).BeginTx(ctx, nil)
		if err != nil {
			return monitoring.ServerContact{}, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
			return monitoring.ServerContact{}, err
		}
		var transitionID int64
		var state, nodeID string
		var at time.Time
		err = tx.QueryRowContext(ctx, `
			SELECT t.id, t.to_state, t.observed_at, COALESCE(s.node_id, '')
			FROM server_state_transitions t
			JOIN servers s ON s.tenant_id = t.tenant_id AND s.id = t.server_id
			WHERE t.tenant_id = $1 AND t.server_id = $2 AND t.dimension = 'connection'
				AND (t.to_state = 'offline' OR (t.from_state = 'offline' AND t.to_state IN ('connected', 'degraded')))
			ORDER BY t.observed_at DESC, t.id DESC LIMIT 1
		`, tenantID, serverID).Scan(&transitionID, &state, &at, &nodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return monitoring.ServerContact{}, nil
		}
		if err != nil {
			return monitoring.ServerContact{}, err
		}
		if state != string(serverregistry.ConnectionOffline) {
			return monitoring.ServerContact{ResumedAt: at}, tx.Commit()
		}
		var noticed bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM techstack_notification_outbox
				WHERE idempotency_key = $1 AND tenant_id = $2 AND status <> 'failed'
			)
		`, nodeNoticeKey(nodeID, transitionID, nodeUnreachableEventKey)+":in_app", tenantID).Scan(&noticed); err != nil {
			return monitoring.ServerContact{}, err
		}
		if !noticed {
			return monitoring.ServerContact{}, tx.Commit()
		}
		return monitoring.ServerContact{UnreachableSince: at}, tx.Commit()
	}
}
