package homerestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func isModernNodeRef(nodeRef string) bool {
	return nodeRef == modernHomeNodeRef || nodeRef == modernCloudNodeRef
}

// resolveCopyNode resolves the backup store node_ref for home. Every other home
// has the empty one regardless of ServerID. A Modern Homelab defaults to
// home-main when ServerID is empty, takes the node the server was bound to at
// the setup, else the one its host name spells (same rule as
// ListInventoryBackupFacts), else the link of both servers when the server row
// is gone, and refuses any unknown ServerID.
func resolveCopyNode(ctx context.Context, tx *sql.Tx, home Home) (modern bool, nodeRef, homeServerID string, err error) {
	if err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(s.config_json #>> ARRAY[$3, 'stackkit'], '') = 'modern-homelab'
		FROM stacks s
		WHERE s.tenant_id = $1 AND s.id = $2 AND s.owner_subject_id = $4 AND s.deleted_at IS NULL
	`, home.TenantID, home.StackID, jobs.StackKitRolloutBindingResultField, home.OwnerID).Scan(&modern); err != nil {
		return false, "", "", fmt.Errorf("read the copies of the home: %w", err)
	}
	if !modern {
		return false, "", "", nil
	}
	var homeNodeRef, cloudServerID, cloudNodeRef string
	err = tx.QueryRowContext(ctx, `
		SELECT home_server_id, home_node_ref, cloud_server_id, cloud_node_ref
		FROM stack_federation_links
		WHERE tenant_id = $1 AND stack_id = $2
	`, home.TenantID, home.StackID).Scan(&homeServerID, &homeNodeRef, &cloudServerID, &cloudNodeRef)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, "", "", fmt.Errorf("read the federation link of the home: %w", err)
	}
	serverID := strings.TrimSpace(home.ServerID)
	if serverID == "" {
		return true, modernHomeNodeRef, homeServerID, nil
	}
	var bound string
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname, '')
		FROM servers v
		LEFT JOIN workers w ON w.id = v.worker_id AND w.tenant_id = v.tenant_id
		WHERE v.tenant_id = $1 AND v.stack_id = $2 AND v.id = $3
	`, home.TenantID, home.StackID, serverID).Scan(&bound)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, "", homeServerID, fmt.Errorf("read the server of the home: %w", err)
	}
	if bound = strings.TrimSpace(bound); isModernNodeRef(bound) {
		return true, bound, homeServerID, nil
	}
	if serverID == homeServerID && isModernNodeRef(homeNodeRef) {
		return true, homeNodeRef, homeServerID, nil
	}
	if serverID == cloudServerID && isModernNodeRef(cloudNodeRef) {
		return true, cloudNodeRef, homeServerID, nil
	}
	return true, "", homeServerID, ErrServerNotFound
}

func readFacts(ctx context.Context, tx *sql.Tx, home Home) (*facts, error) {
	modern, nodeRef, homeServerID, err := resolveCopyNode(ctx, tx, home)
	if err != nil {
		return nil, err
	}
	f := &facts{modern: modern, nodeRef: nodeRef, homeServerID: homeServerID}
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(b.owner_keeps_key, false), COALESCE(b.server_key, false), COALESCE(b.include_photos, false),
			`+planStateSQL+`,
			b.last_copy_at, b.home_record_at, b.last_copy_bytes, COALESCE(b.copy_photos, '[]'::jsonb),
			o.stack_id IS NOT NULL, COALESCE(o.bucket, ''), COALESCE(o.endpoint, ''),
			EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id = s.tenant_id AND j.stack_id = s.id
				AND j.type IN ('deploy', 'provision', 'destroy') AND j.state NOT IN ('completed', 'failed', 'cancelled')),
			s.name
		FROM stacks s
		LEFT JOIN stack_backup_schedules b ON b.tenant_id = s.tenant_id AND b.stack_id = s.id AND b.node_ref = $4
		LEFT JOIN stack_backup_stores o ON o.tenant_id = s.tenant_id AND o.stack_id = s.id AND o.node_ref = $4
			AND o.wiped_at IS NULL AND (o.wipe_after IS NULL OR o.wipe_after > now() + interval '1 day')
		WHERE s.tenant_id = $1 AND s.id = $2 AND s.owner_subject_id = $3 AND s.deleted_at IS NULL
	`, home.TenantID, home.StackID, home.OwnerID, nodeRef).Scan(&f.ownKey, &f.serverKey, &f.photosInPlan,
		&f.copyState, &f.lastCopy, &f.record, &f.bytes, &f.photos, &f.hasStore, &f.bucket, &f.endpoint, &f.busy, &f.name)
	if err != nil {
		return nil, fmt.Errorf("read the copies of the home: %w", err)
	}
	if f.servers, err = readServers(ctx, tx, home); err != nil {
		return nil, fmt.Errorf("read the servers of the home: %w", err)
	}
	r := &run{}
	err = tx.QueryRowContext(ctx, `
		SELECT r.id, r.state, r.idempotency_key, r.old_lease_id, r.old_server_id, COALESCE(v.worker_id, ''), r.store_token_id, r.last_error,
			r.server_id, r.job_id, r.copy_at, r.home_record_at, r.created_at, r.old_server_closed_at, r.store_token_revoked_at, r.opened_at,
			r.restored_at, r.store_wipe_after, r.copy_bytes, r.copy_photos, r.result, r.attempts, r.new_server, r.new_server_error
		FROM stack_home_restores r
		LEFT JOIN servers v ON v.tenant_id = r.tenant_id AND v.id = r.old_server_id
		WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.old_server_id <> '' ORDER BY (r.state = 'open') DESC, r.created_at DESC LIMIT 1
	`, home.TenantID, home.StackID).Scan(&r.id, &r.state, &r.key, &r.oldLease, &r.oldServer, &r.oldWorker, &r.storeToken, &r.lastError,
		&r.serverID, &r.jobID, &r.copyAt, &r.recordAt, &r.created, &r.closed, &r.tokenRevoked, &r.opened,
		&r.restored, &r.wipeAfter, &r.bytes, &r.photos, &r.result, &r.attempts, &r.order, &r.orderError)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("read the restore of the home: %w", err)
	default:
		f.run = r
	}
	if r.state == stateOpen {
		if f.failedSetUps, err = readFailedSetUps(ctx, tx, home, r.created); err != nil {
			return nil, fmt.Errorf("read the set-ups of the restored home: %w", err)
		}
	}
	if f.change, err = backupstore.PendingKeyChange(ctx, tx, home.TenantID, home.StackID, f.nodeRef); err != nil {
		return nil, err
	}
	if f.change != nil {
		f.hasStore, f.bucket, f.endpoint = f.change.Kept, f.change.Bucket, f.change.Endpoint
		// The row of the change speaks of that store alone.
		f.lastCopy, f.record = sql.NullTime{Time: f.change.CopyAt, Valid: true}, sql.NullTime{Time: f.change.RecordAt, Valid: true}
		f.bytes, f.photos = f.change.Bytes, f.change.Photos
	}
	if f.earlier, err = backupstore.NewestEarlierStore(ctx, tx, home.TenantID, home.StackID, f.nodeRef); err != nil {
		return nil, err
	}
	return f, nil
}

func readFailedSetUps(ctx context.Context, tx *sql.Tx, home Home, since time.Time) ([]failedSetUp, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(completed_at, updated_at), COALESCE(NULLIF(error, ''), NULLIF(message, ''), 'The set-up of the restored home failed.')
		FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND type = 'deploy' AND state = 'failed' AND created_at >= $3
		ORDER BY 2 DESC LIMIT $4
	`, home.TenantID, home.StackID, since, len(retryPauses)+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var failed []failedSetUp
	for rows.Next() {
		var one failedSetUp
		if err := rows.Scan(&one.jobID, &one.at, &one.error); err != nil {
			return nil, err
		}
		failed = append(failed, one)
	}
	return failed, rows.Err()
}

func readServers(ctx context.Context, tx *sql.Tx, home Home) ([]server, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT v.id, COALESCE(v.lease_id, ''), COALESCE(v.worker_id, ''),
			COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname, ''), v.name, v.lifecycle_state, v.connection_state, v.health_state, v.last_heartbeat_at,
			v.decommissioned_at IS NOT NULL OR v.lifecycle_state = 'decommissioned',
			v.metadata_json ? $3::text AND COALESCE(v.metadata_json -> $3::text ->> 'state', '') <> 'reinstated',
			v.desired_state = 'stopped', v.created_at,
			COALESCE(l.lease_json #>> ARRAY['metadata', $4::text], ''), COALESCE(o.status = 'failed' OR o.phase = 'failed', false),
			v.desired_state, COALESCE(v.lifecycle_reason_code, ''), v.decommissioned_at
		FROM servers v
		LEFT JOIN workers w ON w.id = v.worker_id AND w.tenant_id = v.tenant_id
		LEFT JOIN managed_runtime_server_slot_generations g ON g.tenant_id = v.tenant_id AND g.lease_id = v.lease_id
		LEFT JOIN techstack_vm_leases l ON l.tenant_id = v.tenant_id AND l.id = v.lease_id
		LEFT JOIN provider_operations o ON o.tenant_id = g.tenant_id AND o.operation_id = g.provision_operation_id
		WHERE v.tenant_id = $1 AND v.stack_id = $2 ORDER BY v.created_at DESC, v.id
	`, home.TenantID, home.StackID, monthlyruntime.BillingHoldMetadataKey, vmlease.MetadataHomeRestoreID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var servers []server
	for rows.Next() {
		var s server
		var custody controlplane.ServerRuntime
		if err := rows.Scan(&s.id, &s.lease, &s.worker, &s.node, &s.name, &s.lifecycle, &s.connection, &s.health, &s.seen, &s.gone, &s.held, &s.off, &s.created,
			&s.restore, &s.createFailed, &custody.DesiredState, &custody.LifecycleReasonCode, &s.ended); err != nil {
			return nil, err
		}
		custody.LifecycleState, custody.DecommissionedAt = s.lifecycle, timePointer(s.ended)
		s.detached = controlplane.OwnerDisconnectedServer(custody)
		servers = append(servers, s)
	}
	return servers, rows.Err()
}

func (s *Service) facts(ctx context.Context, home Home) (f *facts, err error) {
	err = s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		f, err = readFacts(ctx, tx, home)
		return err
	})
	return f, err
}

func timePointer(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	at := value.Time.UTC()
	return &at
}
