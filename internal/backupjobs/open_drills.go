package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	openDrillLock     = "backupjobs/open-drills"
	openDrillInterval = 10 * time.Minute
	// openDrillRetry is the wait after a try that failed.
	openDrillRetry = 20 * time.Hour
	// openDrillReportAge is how old the Guard's report about the refused backup
	// may be.
	openDrillReportAge = 24 * time.Hour
)

// OpenDrill is a restore test of Homelab's own, or a server restore whose copy
// of the backup failed, that can have left its restore operation open on a server
// whose own backups fail.
type OpenDrill struct {
	TenantID, OwnerID, StackID, NodeRef, AgentID string
	// CommandID is the command of the test, or the job of the server restore.
	CommandID string
	// RestoreOperationID is the restore operation in StackKits.
	RestoreOperationID string
}

// OpenDrillCloserConfig wires the OpenDrillCloser.
type OpenDrillCloserConfig struct {
	Store *Store
	// Close starts the job that closes exactly this restore operation.
	Close   func(ctx context.Context, drill OpenDrill, jobID string) error
	Lock    *backgroundlock.Locker
	OnError func(tenantID, stackID string, err error)
}

// OpenDrillCloser gives a home its nightly backup back after a restore test of
// Homelab's own, or the failed copy of a server restore, left its restore
// operation open: StackKits takes no new backup until that is closed. It acts only
// when the server says that its own backup failed, and only on operations Homelab
// dispatched itself, whose names it derives from its own jobs. A server restore
// whose activation was admitted is never touched: its copy can be live. Nor is a
// staged restore a person started, which has another name; that home stays marked
// as not backed up.
type OpenDrillCloser struct {
	cfg OpenDrillCloserConfig
	now func() time.Time
}

func NewOpenDrillCloser(cfg OpenDrillCloserConfig) (*OpenDrillCloser, error) {
	if cfg.Store == nil || cfg.Close == nil {
		return nil, errors.New("backupjobs: closing open restore tests needs the schedule store and a job starter")
	}
	return &OpenDrillCloser{cfg: cfg, now: func() time.Time { return time.Now().UTC() }}, nil
}

// Run looks on an interval until the context ends.
func (r *OpenDrillCloser) Run(ctx context.Context) {
	if r == nil {
		return
	}
	ticker := time.NewTicker(openDrillInterval)
	defer ticker.Stop()
	for {
		if _, err := r.cfg.Lock.Run(ctx, openDrillLock, r.pass); err != nil && ctx.Err() == nil {
			r.report("", "", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *OpenDrillCloser) pass(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, reconcilePassLimit)
	defer cancel()
	for after := ""; ; {
		tenants, err := r.cfg.Store.tenantsWithHomes(ctx, after, reconcilePage)
		if err != nil {
			r.report("", "", err)
			return
		}
		for _, tenant := range tenants {
			after = tenant
			if ctx.Err() != nil {
				return
			}
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if !releasechannel.OwnsTenant(tenant) {
				continue
			}
			now := r.now()
			drills, err := r.cfg.Store.openDrills(ctx, tenant, now)
			if err != nil {
				r.report(tenant, "", err)
				continue
			}
			for _, drill := range drills {
				// The hour keeps the id of a second try on the same day apart.
				if err := r.cfg.Close(ctx, drill, drill.CommandID+"-close-"+now.Format("2006010215")); err != nil {
					r.report(tenant, drill.StackID, fmt.Errorf("close an open restore: %w", err))
				}
			}
		}
		if len(tenants) < reconcilePage {
			return
		}
	}
}

func (r *OpenDrillCloser) report(tenantID, stackID string, err error) {
	if r.cfg.OnError != nil && !errors.Is(err, context.Canceled) {
		r.cfg.OnError(tenantID, stackID, err)
	}
}

// openDrillsSQL lists, for every server that is on and reports that its own last
// backup failed, the newest restore test that ended badly after its last backup
// and whose operation was not closed yet. A test of its own has the job's id as
// its command, the test of a rollout adds a suffix (jobs.RolloutDrillSuffix). A
// rollout that ended at another step had no test, or one that passed. A server
// restore counts only while its job has no checkpoint of the activation, which is
// durable before the activation leaves; its account names the copy's operation, or
// the job ended without one and the operation has the first name.
const openDrillsSQL = `
	SELECT DISTINCT ON (s.id, v.id) s.id, s.owner_subject_id,
		` + controlplane.ServerNodeRefSQL + `,
		a.agent_id, d.command_id, d.operation_id
	FROM stacks s
	JOIN servers v ON v.tenant_id = s.tenant_id AND v.stack_id = s.id AND v.decommissioned_at IS NULL
		AND v.desired_state NOT IN ('absent', 'stopped') AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')
		AND v.connection_state = 'connected' AND v.last_heartbeat_at > $3
	JOIN workers w ON w.tenant_id = v.tenant_id AND w.id = v.worker_id AND w.owner_subject_id = s.owner_subject_id
		AND w.approved AND lower(w.status) NOT IN ('rejected', 'revoked')
	JOIN guard_posture_states g ON g.tenant_id = s.tenant_id AND g.worker_id = w.id AND g.server_id = v.id AND g.owner_subject_id = s.owner_subject_id
		AND g.backup_status = 'observed' AND g.backup_reason_code = $4 AND g.backup_reported_at > $5
	CROSS JOIN LATERAL (SELECT COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id', ''), w.id) AS agent_id) a
	JOIN LATERAL (
		SELECT c.command_id, COALESCE(NULLIF(j.result_json #>> ARRAY[$11::text, $12::text], ''), c.command_id || $8) AS operation_id, j.completed_at
		FROM jobs j
		CROSS JOIN LATERAL (SELECT CASE WHEN j.type = 'stackkit_lifecycle' THEN j.id ELSE j.id || $6 END AS command_id) c
		WHERE j.tenant_id = s.tenant_id AND j.stack_id = s.id AND j.state IN ('failed', 'cancelled')
			AND j.payload_json->>'owner_id' = s.owner_subject_id AND j.created_at >= v.created_at
			AND (g.backup_last_snapshot_at IS NULL OR j.completed_at > g.backup_last_snapshot_at - interval '5 minutes')
			AND (j.type IN ('provision', 'deploy') AND j.step = $10
				OR j.type = 'stackkit_lifecycle' AND j.payload_json->>'agent_id' = a.agent_id AND (j.payload_json->>'operation' = 'restore_drill'
					OR j.payload_json->>'operation' = $13 AND COALESCE(j.payload_json->>'server_restore_requested_by', '') <> ''
						AND COALESCE(j.result_json -> $14::text, 'null'::jsonb) = 'null'::jsonb))
	) d ON NOT EXISTS (SELECT 1 FROM jobs c WHERE c.tenant_id = s.tenant_id AND c.stack_id = s.id AND c.type = 'stackkit_lifecycle'
		AND c.payload_json->>'operation' = $7 AND c.payload_json->>'restore_operation_id' = d.operation_id
		AND (c.state NOT IN ('failed', 'cancelled') OR c.created_at > $9))
	WHERE s.tenant_id = $1 AND s.deleted_at IS NULL AND s.owner_subject_id <> ''
		AND COALESCE(s.config_json #>> ARRAY[$2, 'spec_path'], '') <> ''
		AND NOT EXISTS (SELECT 1 FROM server_maintenance_jobs m WHERE m.tenant_id = s.tenant_id AND m.server_id = v.id AND m.action <> 'os_update_plan'
			AND m.state IN ('queued', 'running', 'waiting', 'awaiting_node_return'))
		AND NOT EXISTS (SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = s.tenant_id AND r.stack_id = s.id AND r.state = 'open')
	ORDER BY s.id, v.id, d.completed_at DESC`

func (s *Store) openDrills(ctx context.Context, tenantID string, now time.Time) (drills []OpenDrill, err error) {
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, openDrillsSQL, tenantID, jobs.StackKitRolloutBindingResultField, now.Add(-guardcompat.StaleAfter),
			stackkitcommand.BackupRunFailed, now.Add(-openDrillReportAge), jobs.RolloutDrillSuffix, jobs.StackKitLifecycleBackupRestoreAbandon,
			stackkitcommand.DrillRestoreOperationID(""), now.Add(-openDrillRetry), jobs.StepRestoreDrill,
			jobs.ServerRestoreResultField, jobs.ServerRestoreStageField, jobs.StackKitLifecycleBackupRestoreActivate, jobs.RestoreActivationCheckpointResultKey)
		if err != nil {
			return fmt.Errorf("list the restores that can block a backup: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			drill := OpenDrill{TenantID: tenantID}
			if err := rows.Scan(&drill.StackID, &drill.OwnerID, &drill.NodeRef, &drill.AgentID, &drill.CommandID, &drill.RestoreOperationID); err != nil {
				return err
			}
			drills = append(drills, drill)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		free := drills[:0]
		for _, drill := range drills {
			busy, err := controlplane.NodeIsBusyTx(ctx, tx, tenantID, drill.AgentID, drill.StackID)
			if err != nil {
				return err
			}
			if !busy {
				free = append(free, drill)
			}
		}
		drills = free
		return nil
	})
	return drills, err
}
