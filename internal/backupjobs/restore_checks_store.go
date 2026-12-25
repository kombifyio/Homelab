package backupjobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// restoreCheckBusyRetry is the wait after a server turned out to be busy.
	restoreCheckBusyRetry = 30 * time.Minute
	// failedCheckNoticeEvery is the time between two lines about a failed test of
	// one home, whatever happened between them.
	failedCheckNoticeEvery = 28 * 24 * time.Hour
	// diskReportMaxAge is how old the last report about the disk may be. A server
	// confirms it about once a minute, and at once when a GiB more or less is free.
	diskReportMaxAge = 2 * time.Minute
	// roomReserve stays free on the server while the test copy exists, on a large
	// disk a twentieth of it up to roomReserveMax.
	roomReserve, roomReserveMax = 5 * gib, 20 * gib

	gib = float64(1 << 30)
)

// restoreCheck is one server whose test is due. jobID is the job of its claim.
type restoreCheck struct {
	tenantID, stackID, nodeRef, ownerID, serverID, agentID, jobID string
	dueAt                                                         time.Time
}

// oldestRestoreChecks keeps the longest waiting tests.
func oldestRestoreChecks(checks []restoreCheck, limit int) []restoreCheck {
	slices.SortStableFunc(checks, func(a, b restoreCheck) int { return a.dueAt.Compare(b.dueAt) })
	return checks[:min(len(checks), limit)]
}

// restoreCheckServer is what is known about one server of a home.
type restoreCheckServer struct {
	restoreCheck
	online, restoring, copying, maintained, hasBackup, observed bool
	// unconfirmed and homeOff keep only the Cloud server of a Modern Homelab from
	// its test: Home has to approve it.
	unconfirmed, homeOff bool
	// stackKits is the release its Guard last reported as installed.
	stackKits                                            string
	passedAt, nextDue, startedAt, failedAt, waitingSince sql.NullTime
	host, tested                                         []byte
	waitingCode, openLine                                sql.NullString
	// heardAt is when the server last reported, sourceAt the same moment by its
	// own clock and diskAt, by that clock too, when it last confirmed its disk.
	heardAt, sourceAt, diskAt sql.NullTime
	// reportedAt is the Guard's report about the backup. photos is the record of
	// its photo libraries, which names the look that report repeats.
	reportedAt sql.NullTime
	photos     []byte
	// newestBackupAt is the newest backup the Guard reported.
	newestBackupAt sql.NullTime
}

// restoreCheckServersSQL lists the server of every set-up home whose restore
// test Homelab can repeat, with what decides whether a test may start. A home
// that was replaced onto another server has one row, the server seen last. A
// Modern Homelab has one row for each of its two servers.
const restoreCheckServersSQL = `
	SELECT DISTINCT ON (s.id, n.node_ref) s.id, n.node_ref, s.owner_subject_id, v.id, COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id', ''), w.id),
		COALESCE(v.connection_state = 'connected' AND v.last_heartbeat_at > $3 AND v.desired_state <> 'stopped', false),
		EXISTS (SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = s.tenant_id AND r.stack_id = s.id AND r.state = 'open'),
		COALESCE(b.copy_running_since IS NOT NULL, false),
		EXISTS (SELECT 1 FROM server_maintenance_jobs m WHERE m.tenant_id = s.tenant_id AND m.server_id = v.id AND m.action <> 'os_update_plan'
			AND m.state IN ('queued', 'running', 'waiting', 'awaiting_node_return')),
		COALESCE(g.backup_snapshot_state = 'recorded' AND g.backup_last_snapshot_at IS NOT NULL, false),
		g.backup_reported_at IS NOT NULL,
		CASE WHEN g.backup_restore_state = 'recorded' THEN g.backup_last_restore_at END,
		COALESCE(w.resources_json->'host', '{}'::jsonb)::text, v.last_heartbeat_at, v.source_observed_at,
		(SELECT i.observed_at FROM server_inventory_snapshots i WHERE i.tenant_id = v.tenant_id AND i.server_id = v.id AND i.revision = v.inventory_revision),
		c.next_due_at, c.started_at, c.failed_at, c.waiting_code, c.waiting_since, ` + ownFailedLineSQL + `,
		(SELECT j.result_json -> $4::text FROM jobs j WHERE j.tenant_id = c.tenant_id AND j.id = c.job_id AND j.state = 'completed'
			AND ` + controlplane.ScheduledRestoreCheckJobSQL + `),
		g.backup_reported_at, CASE WHEN g.backup_status = 'observed' THEN g.backup_photo_evidence::text END,
		` + controlplane.CloudServerUnconfirmedSQL + `, COALESCE(w.resources_json->>'` + controlplane.WorkerStackKitsInstalledResourceKey + `', ''),
		CASE WHEN g.backup_snapshot_state = 'recorded' THEN g.backup_last_snapshot_at END
	FROM stacks s
	JOIN servers v ON v.tenant_id = s.tenant_id AND v.stack_id = s.id AND v.decommissioned_at IS NULL
		AND v.desired_state <> 'absent' AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')
	JOIN workers w ON w.tenant_id = v.tenant_id AND w.id = v.worker_id AND w.owner_subject_id = s.owner_subject_id
		AND w.approved AND lower(w.status) NOT IN ('rejected', 'revoked')
	CROSS JOIN LATERAL (SELECT ` + controlplane.ServerNodeRefSQL + ` AS node_ref) n
	LEFT JOIN guard_posture_states g ON g.tenant_id = s.tenant_id AND g.worker_id = w.id AND g.server_id = v.id AND g.owner_subject_id = s.owner_subject_id
	LEFT JOIN stack_restore_checks c ON c.tenant_id = s.tenant_id AND c.stack_id = s.id AND c.node_ref = n.node_ref
	` + controlplane.CloudServerLinkSQL + `
	LEFT JOIN stack_backup_schedules b ON b.tenant_id = s.tenant_id AND b.stack_id = s.id AND b.node_ref = n.node_ref
	WHERE s.tenant_id = $1 AND s.deleted_at IS NULL AND s.owner_subject_id <> '' AND ($5 = '' OR s.id = $5)
		AND COALESCE(s.config_json #>> ARRAY[$2, 'spec_path'], '') <> ''
		AND (COALESCE(s.config_json #>> ARRAY[$2, 'stackkit'], '') <> 'modern-homelab' OR n.node_ref IN ('` + modernHomeNode + `', '` + modernCloudNode + `'))
	ORDER BY s.id, n.node_ref, v.last_heartbeat_at DESC NULLS LAST, v.created_at DESC`

// ownFailedLineSQL is the failed test whose line in the feed is still open, empty
// when that line went to a former owner of the home.
const ownFailedLineSQL = `COALESCE((SELECT f.id FROM jobs f WHERE f.tenant_id = c.tenant_id AND f.id = c.failed_notice_job
	AND f.payload_json->>'owner_id' = s.owner_subject_id), '')`

// restoreCheckServers reads the servers of a tenant, or of one stack.
func restoreCheckServers(ctx context.Context, tx *sql.Tx, tenantID, stackID string, now time.Time) ([]restoreCheckServer, error) {
	rows, err := tx.QueryContext(ctx, restoreCheckServersSQL, tenantID, jobs.StackKitRolloutBindingResultField,
		now.Add(-guardcompat.StaleAfter), jobs.RestoreCheckResultField, stackID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var servers []restoreCheckServer
	for rows.Next() {
		server := restoreCheckServer{restoreCheck: restoreCheck{tenantID: tenantID}}
		if err := rows.Scan(&server.stackID, &server.nodeRef, &server.ownerID, &server.serverID, &server.agentID, &server.online, &server.restoring, &server.copying,
			&server.maintained, &server.hasBackup, &server.observed, &server.passedAt, &server.host, &server.heardAt, &server.sourceAt, &server.diskAt,
			&server.nextDue, &server.startedAt, &server.failedAt, &server.waitingCode, &server.waitingSince, &server.openLine,
			&server.tested, &server.reportedAt, &server.photos, &server.unconfirmed, &server.stackKits, &server.newestBackupAt); err != nil {
			return nil, err
		}
		servers = append(servers, server)
	}
	for i := range servers {
		cloud := &servers[i]
		cloud.homeOff = cloud.nodeRef == modernCloudNode && slices.ContainsFunc(servers, func(home restoreCheckServer) bool {
			return home.stackID == cloud.stackID && home.nodeRef == modernHomeNode && !home.online
		})
	}
	return servers, rows.Err()
}

// The servers of a Modern Homelab, as their schedules name them.
const (
	modernHomeNode  = "home-main"
	modernCloudNode = "cloud-edge"
)

// why names what keeps a due test from starting, empty when nothing does. It is
// asked when the test is planned, again at the claim together with the jobs of
// the server, and by the job. How much the test writes only the server knows, so
// the job asks it and judges the room then (roomForRestoreCheck).
func (s restoreCheckServer) why(now time.Time) string {
	switch {
	case s.restoring, s.copying, s.maintained:
		return jobs.RestoreCheckServerBusy
	case !s.online:
		return jobs.RestoreCheckServerOff
	case !s.hasBackup:
		return jobs.RestoreCheckNoBackup
	case s.unconfirmed:
		return jobs.RestoreCheckServerUnconfirmed
	case s.homeOff:
		return jobs.RestoreCheckHomeOff
	case !s.diskReportFresh(now):
		return jobs.RestoreCheckRoomUnknown
	}
	return ""
}

// diskReportFresh: how long the server has not confirmed its disk is counted by
// its own clock up to its last report and by ours from there, so a clock that is
// wrong changes nothing.
func (s restoreCheckServer) diskReportFresh(now time.Time) bool {
	if !s.heardAt.Valid || !s.sourceAt.Valid || !s.diskAt.Valid {
		return false
	}
	return max(now.Sub(s.heardAt.Time), 0)+max(s.sourceAt.Time.Sub(s.diskAt.Time), 0) <= diskReportMaxAge
}

// offEveryNight: the test has waited for a week because the server, or the home
// server that has to approve its test, was off in every one of its nights. Then
// it may start by day, as soon as the server is on; a household that switches its
// server off at night gets its proof too. No application stops for the test.
func (s restoreCheckServer) offEveryNight(now time.Time) bool {
	return (s.waitingCode.String == jobs.RestoreCheckServerOff || s.waitingCode.String == jobs.RestoreCheckHomeOff) && s.waitingSince.Valid && now.Sub(s.waitingSince.Time) >= restoreCheckNightsOff
}

// roomForRestoreCheck judges whether the restored copy fits on the server for
// the time of the test. bytes is what the server said a restore of its newest
// backup writes; nil when it does not know, and then nobody else does. Only the
// free space of the applications' disk counts, which a server confirms with every
// report.
func roomForRestoreCheck(host []byte, bytes *int64) string {
	var report struct {
		Total   float64 `json:"disk_total_bytes"`
		Used    float64 `json:"disk_used_bytes"`
		Storage *struct {
			Free float64 `json:"free_gib"`
		} `json:"storage_capacity"`
		Volumes []struct {
			Size float64 `json:"size_gb"`
			Free float64 `json:"free_gb"`
		} `json:"volumes"`
	}
	if bytes == nil || json.Unmarshal(host, &report) != nil || report.Total <= 0 || report.Storage == nil {
		return jobs.RestoreCheckRoomUnknown
	}
	free, total := report.Storage.Free*gib, report.Total
	// A file system keeps up to a twentieth of the disk for itself.
	if rest := report.Total - report.Used; free > rest+2*gib || free < rest-report.Total/20-2*gib {
		// The applications live on a disk of their own.
		for _, volume := range report.Volumes {
			if volume.Size > 0 && math.Abs(volume.Free-report.Storage.Free) <= 1 {
				total = volume.Size * gib
				break
			}
		}
	}
	if float64(*bytes) > free-min(max(roomReserve, total/20), roomReserveMax) {
		return jobs.RestoreCheckNoRoom
	}
	return ""
}

// RestoreCheckBlocker implements jobs.RestoreCheckGate.
func (s *Store) RestoreCheckBlocker(ctx context.Context, tenantID, stackID, agentID string, size jobs.RestoreSize) (code string, err error) {
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		servers, readErr := restoreCheckServers(ctx, tx, tenantID, stackID, now)
		if readErr != nil {
			return fmt.Errorf("read the server before its restore test: %w", readErr)
		}
		code = jobs.RestoreCheckNotStarted
		for _, server := range servers {
			if server.agentID != agentID {
				continue
			}
			code = server.why(now)
			if code == "" && size.Asked {
				code = roomForRestoreCheck(server.host, size.Bytes)
			}
		}
		return nil
	})
	return code, err
}

// planRestoreChecks brings one tenant's schedule up to date: it settles the
// tests that ended, plans the homes that have no slot yet, moves a slot behind a
// newer proof, and returns how many tests still run and which are due.
func (s *Store) planRestoreChecks(ctx context.Context, tenantID string, now time.Time, notify RestoreCheckNotifier) (running int, due []restoreCheck, err error) {
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var servers []restoreCheckServer
		if running, err = settleRestoreChecks(ctx, tx, tenantID, now, notify); err != nil {
			return err
		}
		if servers, err = restoreCheckServers(ctx, tx, tenantID, "", now); err != nil {
			return fmt.Errorf("list homes for the restore test: %w", err)
		}
		for _, server := range servers {
			if server.startedAt.Valid {
				continue
			}
			settled, planErr := server.plan(ctx, tx, now, notify)
			if planErr != nil {
				return planErr
			}
			night := restoreCheckTime(now)
			if settled || server.nextDue.Time.After(now) || !night && !server.offEveryNight(now) {
				continue
			}
			server.dueAt = server.nextDue.Time
			blocker := server.why(now)
			if blocker == "" {
				due = append(due, server.restoreCheck)
				continue
			}
			if !night {
				continue // the night's own reason stays
			}
			if waitErr := waitRestoreCheck(ctx, tx, server.restoreCheck, blocker, server.dueAt, now); waitErr != nil {
				return waitErr
			}
		}
		return nil
	})
	return running, due, err
}

// plan gives the server its slot, or moves the one it has. It reports whether
// that settled everything there is to do about it in this pass.
func (s restoreCheckServer) plan(ctx context.Context, tx *sql.Tx, now time.Time, notify RestoreCheckNotifier) (settled bool, err error) {
	if !s.nextDue.Valid {
		// A home whose Guard never reported a backup is not planned yet: its setup
		// may just have finished, and that ends with a test of its own. Neither is a
		// server whose StackKits cannot run the test: only its update helps, and until
		// then its last passed test stays a dated fact.
		if s.observed && stackkitcommand.ReleaseAtLeast(s.stackKits, stackkitcommand.MinRestoreTestRelease) {
			_, err = tx.ExecContext(ctx, `INSERT INTO stack_restore_checks (tenant_id, stack_id, node_ref, next_due_at) VALUES ($1, $2, $3, $4)
				ON CONFLICT (tenant_id, stack_id, node_ref) DO NOTHING`, s.tenantID, s.stackID, s.nodeRef,
				firstRestoreCheck(s.stackID, s.nodeRef, s.passedAt.Time, now))
		}
		return true, err
	}
	if s.passedAt.Valid && (!s.failedAt.Valid || s.passedAt.Time.After(s.failedAt.Time)) {
		if next := nextRestoreCheck(s.stackID, s.nodeRef, s.passedAt.Time); next.After(s.nextDue.Time) {
			// Someone else proved it: a rollout, an update or the owner.
			return true, s.provenElsewhere(ctx, tx, next, notify)
		}
	}
	if lost, next := s.proofLost(now); lost {
		_, err = tx.ExecContext(ctx, `UPDATE stack_restore_checks SET next_due_at = $4
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND started_at IS NULL`, s.tenantID, s.stackID, s.nodeRef, next)
		return true, err
	}
	return false, nil
}

// proofLost: the slot is weeks away because of a proof that counts no more. That
// is so on another server, when the backup was set up anew, and when the Guard
// has looked past a test without finding its receipt. The home then takes one of
// the next seven nights, as one that is overdue. After a test of the last week it
// is the last of them, so that a receipt the Guard never finds costs one test a
// week and not one a night.
func (s restoreCheckServer) proofLost(now time.Time) (lost bool, next time.Time) {
	if !s.observed || !s.hasBackup || s.failedAt.Valid || s.nextDue.Time.Before(now.Add((restoreCheckCatchUpNights+1)*24*time.Hour)) {
		return false, next
	}
	last := s.passedAt.Time
	proof := stackkitcommand.StoredRestoreProof(s.tested, now)
	if proof != nil && guardposture.DefaultPolicy().ProofStands(proof.VerifiedAt, nullTime(s.reportedAt), guardposture.StoredLook(s.photos)) && proof.VerifiedAt.After(last) {
		last = proof.VerifiedAt
	}
	if !last.IsZero() {
		if next = nextRestoreCheck(s.stackID, s.nodeRef, last); next.After(now) {
			// An older proof still counts, so the slot goes back to where it puts it.
			return s.nextDue.Time.Sub(next) > 36*time.Hour, next
		}
	}
	if proof != nil && now.Sub(proof.VerifiedAt) < restoreCheckCatchUpNights*24*time.Hour {
		return true, restoreCheckNight(s.stackID, s.nodeRef, now.Add((restoreCheckCatchUpNights-1)*24*time.Hour))
	}
	return true, firstRestoreCheck(s.stackID, s.nodeRef, time.Time{}, now)
}

func nullTime(at sql.NullTime) *time.Time {
	if !at.Valid {
		return nil
	}
	return &at.Time
}

// provenElsewhere moves the schedule behind a newer proof and closes the line of
// a failed test the household still reads.
func (s restoreCheckServer) provenElsewhere(ctx context.Context, tx *sql.Tx, next time.Time, notify RestoreCheckNotifier) error {
	if notify != nil && s.openLine.String != "" {
		if err := notify(ctx, tx, RestoreCheckNotice{TenantID: s.tenantID, OwnerID: s.ownerID, StackID: s.stackID, ServerID: s.serverID,
			JobID: s.openLine.String, Passed: true, Quiet: true, ClosesJob: s.openLine.String}); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE stack_restore_checks SET next_due_at = $4, waiting_code = '', waiting_since = NULL,
		failed_at = NULL, failure_code = '', failures = 0, failed_notice_job = ''
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND started_at IS NULL`, s.tenantID, s.stackID, s.nodeRef, next)
	return err
}

// waitRestoreCheck records why a test has not started and when to look again.
func waitRestoreCheck(ctx context.Context, tx *sql.Tx, check restoreCheck, code string, next, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE stack_restore_checks SET started_at = NULL, next_due_at = $4, waiting_code = $5, waiting_since = COALESCE(waiting_since, $6)
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, check.tenantID, check.stackID, check.nodeRef, next, code, now)
	return err
}

// claimRestoreCheck takes the due test for this process. Everything is judged
// again in the transaction that claims it: which server the home has now, whether
// it is on, what runs on it, its backup and its disk. The server it returns is the
// one that was judged, and the only one the test may start on.
func (s *Store) claimRestoreCheck(ctx context.Context, due restoreCheck, now time.Time) (check restoreCheck, claimed bool, err error) {
	err = s.withTenant(ctx, due.tenantID, func(tx *sql.Tx) error {
		var dueAt time.Time
		err = tx.QueryRowContext(ctx, `SELECT next_due_at FROM stack_restore_checks
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND started_at IS NULL AND next_due_at <= $4 FOR UPDATE SKIP LOCKED`,
			due.tenantID, due.stackID, due.nodeRef, now).Scan(&dueAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var servers []restoreCheckServer
		if servers, err = restoreCheckServers(ctx, tx, due.tenantID, due.stackID, now); err != nil {
			return fmt.Errorf("judge the server of a restore test: %w", err)
		}
		// The other server of a Modern Homelab has a test of its own. A change of
		// that home is on record for one of the two and works on both.
		agents := make([]string, 0, len(servers))
		for _, server := range servers {
			agents = append(agents, server.agentID)
		}
		servers = slices.DeleteFunc(servers, func(server restoreCheckServer) bool { return server.nodeRef != due.nodeRef })
		if len(servers) == 0 {
			// The home has no such server any more.
			return waitRestoreCheck(ctx, tx, due, jobs.RestoreCheckNotStarted, restoreCheckNight(due.stackID, due.nodeRef, now), now)
		}
		check = servers[0].restoreCheck
		blocker := servers[0].why(now)
		for _, agentID := range agents {
			if blocker != "" {
				break
			}
			busy, busyErr := controlplane.NodeIsBusyTx(ctx, tx, check.tenantID, agentID, check.stackID)
			if busyErr != nil {
				return busyErr
			}
			if busy {
				blocker = jobs.RestoreCheckServerBusy
			}
		}
		if blocker != "" {
			return waitRestoreCheck(ctx, tx, check, blocker, dueAt, now)
		}
		// The id is on record before there is a job, so no job can be missed.
		check.jobID = jobs.NewID()
		_, err = tx.ExecContext(ctx, `UPDATE stack_restore_checks SET started_at = $4, job_id = $5
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, check.tenantID, check.stackID, check.nodeRef, now, check.jobID)
		claimed = err == nil
		return err
	})
	return check, claimed && err == nil, err
}

// releaseRestoreCheck gives up a claim whose job could not be started.
func (s *Store) releaseRestoreCheck(ctx context.Context, check restoreCheck, now time.Time) error {
	return s.withTenant(ctx, check.tenantID, func(tx *sql.Tx) error {
		// The job can be on record although starting it failed.
		if err := closeUnbegunRestoreCheck(ctx, tx, check, now); err != nil {
			return err
		}
		return waitRestoreCheck(ctx, tx, check, jobs.RestoreCheckNotStarted, restoreCheckNight(check.stackID, check.nodeRef, now), now)
	})
}

// startedCheck is a test that was started and is not settled yet.
type startedCheck struct {
	restoreCheck
	jobState, status, code, openLine string
	tested                           []byte
	// own: the job is the scheduled test of the server the home has now.
	own       bool
	startedAt time.Time
	// begunAt is when the job began to run.
	begunAt                     sql.NullTime
	completedAt, failedNoticeAt sql.NullTime
	failures                    int
}

// scheduledRestoreCheckSQL is true for a job j the schedule created.
const scheduledRestoreCheckSQL = `(j.type = 'stackkit_lifecycle' AND j.payload_json->>'operation' = 'restore_drill' AND j.payload_json->>'scheduled_restore_check' = 'true')`

// liveClaimSQL is true for a job j that a test which was started still waits for.
const liveClaimSQL = `EXISTS (SELECT 1 FROM stack_restore_checks c JOIN stacks s ON s.tenant_id = c.tenant_id AND s.id = c.stack_id AND s.deleted_at IS NULL
	WHERE c.tenant_id = j.tenant_id AND c.job_id = j.id AND c.started_at IS NOT NULL)`

// closeUnbegunSQL ends jobs that never began. It changes only jobs that are
// pending: a job starts by leaving that state under a lock of its row, so one
// that is closed here can never start, neither from a queue in memory nor after a
// boot, and no longer holds the server.
const closeUnbegunSQL = `
	UPDATE jobs j SET state = 'cancelled', message = 'The restore test did not begin', error = 'The restore test did not begin in time and is planned again',
		error_details = NULL, completed_at = $2, updated_at = $2, execution_owner_id = NULL, execution_lease_expires_at = NULL
	WHERE j.tenant_id = $1 AND j.state = 'pending' AND `

// closeUnbegunRestoreCheck ends the job of one claim if it never began. The claim
// chose its id, so whatever is on record under it belongs to this test.
func closeUnbegunRestoreCheck(ctx context.Context, tx *sql.Tx, check restoreCheck, now time.Time) error {
	if check.jobID == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, closeUnbegunSQL+`j.id = $3`, check.tenantID, now, check.jobID); err != nil {
		return fmt.Errorf("close a restore test that never began: %w", err)
	}
	return nil
}

// closeOrphanedRestoreChecks ends every scheduled test of a tenant that never
// began and that no claim waits for. None should exist; a process that hung for
// longer than its claim held can still have written one. A claim is committed
// before its job is, so a job that is seen without one has none.
func closeOrphanedRestoreChecks(ctx context.Context, tx *sql.Tx, tenantID string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, closeUnbegunSQL+scheduledRestoreCheckSQL+` AND NOT `+liveClaimSQL, tenantID, now); err != nil {
		return fmt.Errorf("close the restore tests nobody waits for: %w", err)
	}
	return nil
}

// runningOnSQL counts the scheduled tests that no claim waits for any more and
// that still run: those that were cut off after restoreCheckLongest. Whoever runs
// a job renews its lease; when nobody does, it is over.
const runningOnSQL = `SELECT count(*) FROM jobs j WHERE j.tenant_id = $1 AND j.state = 'running' AND j.execution_lease_expires_at > clock_timestamp()
	AND ` + scheduledRestoreCheckSQL + ` AND NOT ` + liveClaimSQL

// runningRestoreChecksSQL reads the tests that were started. A deleted home is
// left alone: its row goes with it, and nobody is told. The owner cannot change
// before the line of this transaction is written.
const runningRestoreChecksSQL = `
		SELECT c.stack_id, c.node_ref, s.owner_subject_id, COALESCE(v.id, ''),
			c.job_id, COALESCE(j.state, ''), COALESCE(j.result_json #>> ARRAY[$2, 'status'], ''), COALESCE(j.result_json #>> ARRAY[$2, 'code'], ''), j.result_json -> $2::text,
			COALESCE(` + controlplane.ScheduledRestoreCheckJobSQL + `, false),
			` + ownFailedLineSQL + `, c.started_at, j.started_at, j.completed_at, c.failed_notice_at, c.failures
		FROM stack_restore_checks c
		JOIN stacks s ON s.tenant_id = c.tenant_id AND s.id = c.stack_id AND s.deleted_at IS NULL
		LEFT JOIN LATERAL (SELECT v.id, v.worker_id FROM servers v LEFT JOIN workers w ON w.tenant_id = v.tenant_id AND w.id = v.worker_id
			WHERE v.tenant_id = c.tenant_id AND v.stack_id = c.stack_id AND ` + controlplane.ServerNodeRefSQL + ` = c.node_ref
			AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent' AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')
			ORDER BY v.last_heartbeat_at DESC NULLS LAST, v.created_at DESC LIMIT 1) v ON true
		LEFT JOIN workers w ON w.tenant_id = c.tenant_id AND w.id = v.worker_id
		LEFT JOIN jobs j ON j.tenant_id = c.tenant_id AND j.id = c.job_id AND c.job_id <> ''
		WHERE c.tenant_id = $1 AND c.started_at IS NOT NULL ORDER BY c.stack_id, c.node_ref FOR UPDATE OF c FOR SHARE OF s`

func settleRestoreChecks(ctx context.Context, tx *sql.Tx, tenantID string, now time.Time, notify RestoreCheckNotifier) (running int, err error) {
	rows, err := tx.QueryContext(ctx, runningRestoreChecksSQL, tenantID, jobs.RestoreCheckResultField)
	if err != nil {
		return 0, fmt.Errorf("read the restore tests that run: %w", err)
	}
	var started []startedCheck
	for rows.Next() {
		check := startedCheck{restoreCheck: restoreCheck{tenantID: tenantID}}
		var owner sql.NullString
		if err := rows.Scan(&check.stackID, &check.nodeRef, &owner, &check.serverID, &check.jobID, &check.jobState, &check.status, &check.code, &check.tested, &check.own,
			&check.openLine, &check.startedAt, &check.begunAt, &check.completedAt, &check.failedNoticeAt, &check.failures); err != nil {
			_ = rows.Close()
			return 0, err
		}
		check.ownerID = owner.String
		started = append(started, check)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, check := range started {
		runs, err := check.settle(ctx, tx, now, notify)
		if err != nil {
			return 0, fmt.Errorf("settle the restore test of stack %s: %w", check.stackID, err)
		}
		if runs {
			running++
		}
	}
	if err := closeOrphanedRestoreChecks(ctx, tx, tenantID, now); err != nil {
		return 0, err
	}
	var runningOn int
	if err := tx.QueryRowContext(ctx, runningOnSQL, tenantID).Scan(&runningOn); err != nil {
		return 0, fmt.Errorf("count the restore tests that run on: %w", err)
	}
	return running + runningOn, nil
}

// ofAnother: the job ended and is not the scheduled test of the server this home
// has now. It says nothing about that server, and nobody is told.
func (c startedCheck) ofAnother() bool {
	state := jobs.JobState(c.jobState)
	return !c.own && (state == jobs.JobStateCompleted || state == jobs.JobStateFailed)
}

// settle records what one test came to. It reports whether the test still runs.
//
//nolint:gocyclo // one closed table: what each end of a job means
func (c startedCheck) settle(ctx context.Context, tx *sql.Tx, now time.Time, notify RestoreCheckNotifier) (runs bool, err error) {
	at := now
	if c.completedAt.Valid {
		at = c.completedAt.Time.UTC()
	}
	tonight := restoreCheckNight(c.stackID, c.nodeRef, now)
	if c.ofAnother() {
		return false, waitRestoreCheck(ctx, tx, c.restoreCheck, jobs.RestoreCheckNotStarted, tonight, now)
	}
	switch jobs.JobState(c.jobState) {
	case "":
		if now.Sub(c.startedAt) < restoreCheckLost {
			return true, nil
		}
		// The process stopped before the job was there.
		return false, waitRestoreCheck(ctx, tx, c.restoreCheck, jobs.RestoreCheckNotStarted, tonight, now)
	case jobs.JobStateCompleted:
		switch c.status {
		case jobs.RestoreCheckPassed:
			// Only the receipt of a verified restore proves anything.
			if stackkitcommand.StoredRestoreProof(c.tested, now) != nil {
				return false, c.passed(ctx, tx, at, notify)
			}
		case jobs.RestoreCheckWaiting:
			next := tonight
			if c.code == jobs.RestoreCheckServerBusy {
				next = now.Add(restoreCheckBusyRetry)
			}
			return false, waitRestoreCheck(ctx, tx, c.restoreCheck, c.code, next, now)
		}
		return false, c.failed(ctx, tx, at, jobs.RestoreCheckInterrupted, notify)
	case jobs.JobStateFailed:
		code := c.code
		if c.status != jobs.RestoreCheckFailed || code == "" {
			code = jobs.RestoreCheckInterrupted
		}
		return false, c.failed(ctx, tx, at, code, notify)
	case jobs.JobStatePending, jobs.JobStateWaiting:
		return c.unbegun(ctx, tx, now)
	case jobs.JobStateRunning:
		return c.longRunning(ctx, tx, now, notify)
	default:
		// Stopped before it came to a result.
		return false, waitRestoreCheck(ctx, tx, c.restoreCheck, jobs.RestoreCheckNotStarted, tonight, now)
	}
}

// unbegun settles a test whose job still waits to begin.
func (c startedCheck) unbegun(ctx context.Context, tx *sql.Tx, now time.Time) (runs bool, err error) {
	if now.Sub(c.startedAt) < restoreCheckUnbegun {
		return true, nil
	}
	if err := closeUnbegunRestoreCheck(ctx, tx, c.restoreCheck, now); err != nil {
		return false, err
	}
	// It can have begun a moment ago. Then it goes on.
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE tenant_id = $1 AND id = $2`, c.tenantID, c.jobID).Scan(&state); err != nil {
		return false, err
	}
	if jobs.JobState(state) == jobs.JobStateRunning {
		return true, nil
	}
	// The night it was meant for is over.
	return false, waitRestoreCheck(ctx, tx, c.restoreCheck, jobs.RestoreCheckNotStarted, restoreCheckRetry(c.stackID, c.nodeRef, now, 1), now)
}

// longRunning settles a test that runs longer than one can: it counts as cut off.
// Its job is left to whoever runs it, and keeps its place among the tests that run
// at once for as long (runningOnSQL). When nobody does, its lease ends and the
// reclaimer of the queue closes it.
func (c startedCheck) longRunning(ctx context.Context, tx *sql.Tx, now time.Time, notify RestoreCheckNotifier) (runs bool, err error) {
	begun := c.startedAt
	if c.begunAt.Valid {
		begun = c.begunAt.Time
	}
	if now.Sub(begun) < restoreCheckLongest {
		return true, nil
	}
	if !c.own {
		return false, waitRestoreCheck(ctx, tx, c.restoreCheck, jobs.RestoreCheckNotStarted, restoreCheckRetry(c.stackID, c.nodeRef, now, 1), now)
	}
	return false, c.failed(ctx, tx, now, jobs.RestoreCheckInterrupted, notify)
}

func (c startedCheck) passed(ctx context.Context, tx *sql.Tx, at time.Time, notify RestoreCheckNotifier) error {
	// One line in a calendar month per home, and none when the Guard's own notice
	// already closes an overdue test with the same news.
	var told bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM stack_restore_checks WHERE tenant_id = $1 AND stack_id = $2 AND passed_notice_at >= $3)
		OR EXISTS (SELECT 1 FROM guard_posture_findings f WHERE f.tenant_id = $1 AND f.server_id = $4 AND f.finding_key = 'recovery:restore_drill'
			AND f.alerted_at IS NOT NULL AND (f.resolved_at IS NULL OR f.resolved_at >= $5))`,
		c.tenantID, c.stackID, time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC), c.serverID, c.startedAt).Scan(&told); err != nil {
		return err
	}
	if notify != nil && (!told || c.openLine != "") {
		notice := RestoreCheckNotice{TenantID: c.tenantID, OwnerID: c.ownerID, StackID: c.stackID, ServerID: c.serverID, JobID: c.jobID,
			Passed: true, Quiet: told, ClosesJob: c.openLine}
		if err := notify(ctx, tx, notice); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE stack_restore_checks SET started_at = NULL, next_due_at = $4, waiting_code = '', waiting_since = NULL,
		failed_at = NULL, failure_code = '', failures = 0, failed_notice_job = '',
		passed_notice_at = CASE WHEN $5 THEN passed_notice_at ELSE $6::timestamptz END
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, c.tenantID, c.stackID, c.nodeRef, nextRestoreCheck(c.stackID, c.nodeRef, at), told, at)
	return err
}

func (c startedCheck) failed(ctx context.Context, tx *sql.Tx, at time.Time, code string, notify RestoreCheckNotifier) error {
	failures := c.failures + 1
	// A job that was cut off once says little about the backup. A passed test in
	// between does not shorten the time to the next line.
	tell := notify != nil && (code != jobs.RestoreCheckInterrupted || failures > 1) &&
		(!c.failedNoticeAt.Valid || at.Sub(c.failedNoticeAt.Time) >= failedCheckNoticeEvery)
	if tell {
		if err := notify(ctx, tx, RestoreCheckNotice{TenantID: c.tenantID, OwnerID: c.ownerID, StackID: c.stackID, ServerID: c.serverID, JobID: c.jobID,
			Code: code, ClosesJob: c.openLine}); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE stack_restore_checks SET started_at = NULL, next_due_at = $4, waiting_code = '', waiting_since = NULL,
		failed_at = $5, failure_code = $6, failures = $7,
		failed_notice_at = CASE WHEN $8 THEN $5::timestamptz ELSE failed_notice_at END,
		failed_notice_job = CASE WHEN $8 THEN job_id ELSE failed_notice_job END
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, c.tenantID, c.stackID, c.nodeRef,
		restoreCheckRetry(c.stackID, c.nodeRef, at, failures), at, code, failures, tell)
	return err
}
