package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// restoreCheckResultKey is jobs.RestoreCheckResultField, which this package
// cannot import.
const restoreCheckResultKey = "restore_check"

// ServerNodeRefSQL is the name under which the server v with the worker w has its
// own schedules in the stack s: the node it was bound to in a Modern Homelab, or
// its host's name without that binding, and empty for the one server of every
// other home (stack_restore_checks and stack_backup_schedules).
const ServerNodeRefSQL = `(CASE WHEN COALESCE(s.config_json #>> ARRAY['` + StackKitRolloutBindingKey + `', 'stackkit'], '') = 'modern-homelab'
	THEN COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname, '') ELSE '' END)`

// RestoreCheckServerUnconfirmed is why the restore test of a Modern Homelab's
// Cloud server waits when nobody confirmed that server at home yet. Only the
// person can do that: Home signs nothing for a server that is not confirmed.
const RestoreCheckServerUnconfirmed = "server_unconfirmed"

// The restore test of the Cloud server v of the stack s with the schedule row c
// and the link row l (CloudServerLinkSQL) needs that confirmation.
// CloudServerUnconfirmedSQL is true while Homelab knows that it is missing, so no
// command is worth sending: the server waits and has no sign-in state of Home, or
// Home refused the last test for it. CloudServerUnconfirmedTestSQL also holds
// after such a refusal when Homelab has no news about the server's state.
const (
	CloudServerLinkSQL = `LEFT JOIN stack_federation_links l ON l.tenant_id = v.tenant_id AND l.stack_id = v.stack_id AND l.cloud_server_id = v.id AND l.state = 'active'`

	refusedUnconfirmedSQL     = `c.waiting_code = '` + RestoreCheckServerUnconfirmed + `'`
	CloudServerUnconfirmedSQL = `COALESCE(l.member_identity = '` + stackkitcommand.ModernMemberIdentityWaiting + `' AND (l.bundle_expires_at IS NULL OR ` + refusedUnconfirmedSQL + `), false)`

	CloudServerUnconfirmedTestSQL = `(` + CloudServerUnconfirmedSQL + ` OR COALESCE(` + refusedUnconfirmedSQL + ` AND COALESCE(l.member_identity, '') <> '` + stackkitcommand.ModernMemberIdentityJoined + `', false))`
)

// ScheduledRestoreCheckJobSQL is true for a job j that is the scheduled restore
// test of the schedule row c on the server with the worker w, for the owner of
// the stack s. The result of any other job says nothing about that server: one
// of another kind or stack, of a server that was replaced, of the other server of
// a Modern Homelab, or of a former owner. The row's server and its worker are
// joined by their node, so the agent is also the node.
const ScheduledRestoreCheckJobSQL = `(j.type = 'stackkit_lifecycle' AND j.payload_json->>'operation' = 'restore_drill'
	AND j.payload_json->>'scheduled_restore_check' = 'true' AND j.stack_id = c.stack_id
	AND j.payload_json->>'owner_id' = s.owner_subject_id
	AND j.payload_json->>'agent_id' = COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id', ''), w.id))`

// HomeProtectionFacts is what the control plane knows about one whole home for
// its protection verdict. The verdict itself is made in internal/protection.
type HomeProtectionFacts struct {
	StackID, Name, StackKit string
	CreatedAt               time.Time
	// SetUp: the first rollout finished. SettingUp: a setup job works on it now.
	SetUp, SettingUp bool
	// Restoring: the home is coming back on another server.
	Restoring bool
	// RestoredAt is when it last came back on another server, nil when it never did.
	RestoredAt *time.Time
	Servers    []ServerProtectionFacts
}

// LivesSince is when the home began on its present server.
func (h *HomeProtectionFacts) LivesSince() time.Time {
	if h.RestoredAt != nil && h.RestoredAt.After(h.CreatedAt) {
		return *h.RestoredAt
	}
	return h.CreatedAt
}

// ServerProtectionFacts is one server of a home that is still there.
type ServerProtectionFacts struct {
	ServerID, WorkerID, Name string
	// Online: the server answered within the last heartbeats.
	Online bool
	// ReturnedAt is when it last connected again, nil when that is not on record.
	ReturnedAt *time.Time
	// ReportedAt is when the Guard last reported about the backup.
	ReportedAt *time.Time
	// LastBackupAt and LastRestoreAt are the newest authenticated receipts the
	// Guard ever reported, whatever their age or that of the report.
	LastBackupAt, LastRestoreAt *time.Time
	// DriveCopy is the state of an open finding about the backup drive that is
	// old enough to tell the owner: disconnected or outdated.
	DriveCopy string
	// Unconfirmed: nobody confirmed this Cloud server at home, so its restore test
	// cannot run (CloudServerUnconfirmedTestSQL).
	Unconfirmed bool
	// RestoreCheck is nil while Homelab does not repeat the test by itself.
	RestoreCheck *RestoreCheckFact
}

// RestoreCheckFact is the schedule of a server's repeated restore test.
type RestoreCheckFact struct {
	NextAt      time.Time
	Running     bool
	WaitingCode string
	FailedAt    *time.Time
	FailureCode string
	Failures    int
	// ProvenAt is when the newest scheduled test verified the restored backup,
	// from the receipt in its job's result. The Guard reads the same receipt
	// hours later. Nil without a receipt, and for a test of another server.
	ProvenAt *time.Time
}

// HomeProtectionReader reads the homes of one owner. It is separate from the
// visible servers of a read scope: only the owner of a home gets a verdict about
// it, and never a household member or another delegated reader.
type HomeProtectionReader interface {
	ListHomeProtectionFacts(ctx context.Context, tenantID, ownerID string, now time.Time) ([]HomeProtectionFacts, error)
}

var _ HomeProtectionReader = (*PostgresStore)(nil)

// ListHomeProtectionFacts implements HomeProtectionReader.
func (s *PostgresStore) ListHomeProtectionFacts(ctx context.Context, tenantID, ownerID string, now time.Time) ([]HomeProtectionFacts, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	if tenantID == "" || ownerID == "" {
		return nil, ErrInvalidInventoryReadScope
	}
	var homes []HomeProtectionFacts
	err := s.withTenantInventorySnapshot(ctx, tenantID, func(tx *sql.Tx) error {
		position := map[string]int{}
		rows, err := tx.QueryContext(ctx, `
			SELECT s.id, s.name, COALESCE(s.config_json #>> ARRAY[$3, 'stackkit'], ''), s.created_at,
				COALESCE(s.config_json #>> ARRAY[$3, 'spec_path'], '') <> '',
				EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id = s.tenant_id AND j.stack_id = s.id AND j.type IN ('provision', 'deploy')
					AND j.state IN ('pending', 'waiting', 'running')),
				EXISTS (SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = s.tenant_id AND r.stack_id = s.id AND r.state = 'open'),
				(SELECT max(r.restored_at) FROM stack_home_restores r WHERE r.tenant_id = s.tenant_id AND r.stack_id = s.id
					AND r.state = 'restored' AND r.old_server_id <> '')
			FROM stacks s
			WHERE s.tenant_id = $1 AND s.owner_subject_id = $2 AND s.deleted_at IS NULL
			ORDER BY s.created_at, s.id LIMIT $4
		`, tenantID, ownerID, StackKitRolloutBindingKey, InventoryMonitoringServerLimit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var home HomeProtectionFacts
			var restoredAt sql.NullTime
			if err = rows.Scan(&home.StackID, &home.Name, &home.StackKit, &home.CreatedAt, &home.SetUp, &home.SettingUp, &home.Restoring, &restoredAt); err != nil {
				return err
			}
			home.RestoredAt = nullTimePointer(restoredAt)
			position[home.StackID] = len(homes)
			homes = append(homes, home)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		_ = rows.Close()
		servers, err := tx.QueryContext(ctx, `
			SELECT v.stack_id, v.id, COALESCE(v.worker_id, ''), COALESCE(NULLIF(btrim(v.display_name), ''), v.name),
				COALESCE(v.connection_state = 'connected' AND v.last_heartbeat_at > $3 AND v.desired_state <> 'stopped', false),
				CASE WHEN g.backup_snapshot_state = 'recorded' THEN g.backup_last_snapshot_at END,
				CASE WHEN g.backup_restore_state = 'recorded' THEN g.backup_last_restore_at END,
				COALESCE((SELECT f.state FROM guard_posture_findings f WHERE f.tenant_id = v.tenant_id AND f.worker_id = v.worker_id
					AND f.finding_key = 'recovery:backup_drive' AND f.resolved_at IS NULL AND f.alert_due_at <= $4 LIMIT 1), ''),
				c.next_due_at, c.started_at IS NOT NULL, c.waiting_code, c.failed_at, c.failure_code, c.failures,
				g.backup_reported_at, `+CloudServerUnconfirmedTestSQL+`,
				(SELECT t.observed_at FROM server_state_transitions t WHERE t.tenant_id = v.tenant_id AND t.server_id = v.id
					AND t.dimension = 'connection' AND t.to_state = 'connected' ORDER BY t.observed_at DESC, t.id DESC LIMIT 1),
				(SELECT j.result_json -> $5::text FROM jobs j WHERE j.tenant_id = c.tenant_id AND j.id = c.job_id AND j.state = 'completed'
					AND `+ScheduledRestoreCheckJobSQL+`)
			FROM servers v
			JOIN stacks s ON s.tenant_id = v.tenant_id AND s.id = v.stack_id AND s.owner_subject_id = $2 AND s.deleted_at IS NULL
			LEFT JOIN workers w ON w.tenant_id = v.tenant_id AND w.id = v.worker_id
			LEFT JOIN guard_posture_states g ON g.tenant_id = v.tenant_id AND g.worker_id = v.worker_id
				AND g.server_id = v.id AND g.owner_subject_id = v.owner_subject_id
			LEFT JOIN stack_restore_checks c ON c.tenant_id = v.tenant_id AND c.stack_id = v.stack_id
				AND c.node_ref = `+ServerNodeRefSQL+`
			`+CloudServerLinkSQL+`
			WHERE v.tenant_id = $1 AND v.owner_subject_id = $2 AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
				AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')
			ORDER BY v.created_at, v.id
		`, tenantID, ownerID, now.UTC().Add(-guardcompat.StaleAfter), now.UTC(), restoreCheckResultKey)
		if err != nil {
			return err
		}
		defer func() { _ = servers.Close() }()
		for servers.Next() {
			var stackID string
			var server ServerProtectionFacts
			var backupAt, restoreAt, nextAt, failedAt, reportedAt, returnedAt sql.NullTime
			var tested []byte
			var waiting, failure sql.NullString
			var running bool
			var failures sql.NullInt64
			if err := servers.Scan(&stackID, &server.ServerID, &server.WorkerID, &server.Name, &server.Online,
				&backupAt, &restoreAt, &server.DriveCopy, &nextAt, &running, &waiting, &failedAt, &failure, &failures,
				&reportedAt, &server.Unconfirmed, &returnedAt, &tested); err != nil {
				return err
			}
			server.LastBackupAt, server.LastRestoreAt = nullTimePointer(backupAt), nullTimePointer(restoreAt)
			server.ReportedAt, server.ReturnedAt = nullTimePointer(reportedAt), nullTimePointer(returnedAt)
			if nextAt.Valid {
				server.RestoreCheck = &RestoreCheckFact{NextAt: nextAt.Time.UTC(), Running: running, WaitingCode: waiting.String,
					FailedAt: nullTimePointer(failedAt), FailureCode: failure.String, Failures: int(failures.Int64)}
				if proof := stackkitcommand.StoredRestoreProof(tested, now.UTC()); proof != nil {
					server.RestoreCheck.ProvenAt = &proof.VerifiedAt
				}
			}
			if at, ok := position[stackID]; ok {
				homes[at].Servers = append(homes[at].Servers, server)
			}
		}
		return servers.Err()
	})
	return homes, err
}
