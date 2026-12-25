package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A person or an agent may ask for the restore test of one server between two
// of the schedule. It is the same test: the same claim, job, checks for room and
// a quiet server, settlement and notices. It reads the newest backup that exists,
// so no application stops, and never writes to live data. A test that turns out
// to have to wait is tried again in the next night, like one of the schedule.

// Why no test can start on request, besides the codes of a test that waits
// (jobs.RestoreCheckServerOff and the others).
const (
	// RestoreCheckNoHome: the server is not the one a set-up home runs on now.
	RestoreCheckNoHome = "restore_drill_no_home"
	// RestoreCheckRunning: a test of this server was started and has not ended.
	RestoreCheckRunning = "restore_drill_running"
	// RestoreCheckRecent: a test of this server ended a moment ago.
	RestoreCheckRecent = "restore_drill_recent"
	// RestoreCheckProven: the last test already restored the newest backup.
	RestoreCheckProven = "backup_already_proven"
	// RestoreCheckTooMany: as many tests of the tenant run as may run at once.
	RestoreCheckTooMany = "too_many_restore_drills"
)

// restoreCheckRequestWait is how long after a test that passed or failed no
// further one starts on request.
const restoreCheckRequestWait = 30 * time.Minute

// How the newest test of a server stands, besides jobs.RestoreCheckPassed,
// jobs.RestoreCheckFailed and jobs.RestoreCheckWaiting.
const (
	RestoreCheckRunQueued    = "queued"
	RestoreCheckRunRunning   = "running"
	RestoreCheckRunCancelled = "cancelled"
)

// RestoreCheckRun is one test of a server, of the schedule or on request.
type RestoreCheckRun struct {
	JobID string
	State string
	// Code says why it waits or failed.
	Code    string
	EndedAt *time.Time
	// provenAt is when it proved the backup, by the clock of the server.
	provenAt *time.Time
}

func (r *RestoreCheckRun) active() bool {
	return r != nil && (r.State == RestoreCheckRunQueued || r.State == RestoreCheckRunRunning)
}

// RestoreCheckStatus is what is known about the restore tests of one server.
type RestoreCheckStatus struct {
	// Blocker is why none can start now, empty when one can.
	Blocker string
	// ProvenAt is the newest proof that a backup of this server restores.
	ProvenAt *time.Time
	// NewestBackupAt is the newest backup the server reported.
	NewestBackupAt *time.Time
	// NextAt is when Homelab tests by itself again.
	NextAt *time.Time
	Last   *RestoreCheckRun
}

// RestoreCheckRequest asks for the test of one server.
type RestoreCheckRequest struct {
	TenantID, OwnerID, StackID, ServerID string
	// JobID is the id its job gets. The same id again is the same test.
	JobID string
	// RequestedBy is recorded in the job.
	RequestedBy string
}

// restoreCheckRunSQL reads a test of this owner's home by its job.
const restoreCheckRunSQL = `SELECT j.state, COALESCE(j.result_json #>> ARRAY[$4, 'status'], ''), COALESCE(j.result_json #>> ARRAY[$4, 'code'], ''),
	j.result_json -> $4::text, j.completed_at
	FROM jobs j WHERE j.tenant_id = $1 AND j.id = $2 AND j.payload_json->>'owner_id' = $3 AND ` + scheduledRestoreCheckSQL

// restoreCheckRun reads one test, nil when there is no job of it.
func restoreCheckRun(ctx context.Context, tx *sql.Tx, tenantID, ownerID, jobID string, now time.Time) (*RestoreCheckRun, error) {
	if jobID == "" {
		return nil, nil
	}
	var state, status string
	var tested []byte
	var ended sql.NullTime
	run := &RestoreCheckRun{JobID: jobID}
	err := tx.QueryRowContext(ctx, restoreCheckRunSQL, tenantID, jobID, ownerID, jobs.RestoreCheckResultField).Scan(&state, &status, &run.Code, &tested, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read a restore test: %w", err)
	}
	run.EndedAt = nullTime(ended)
	switch jobs.JobState(state) {
	case jobs.JobStatePending, jobs.JobStateWaiting:
		run.State = RestoreCheckRunQueued
	case jobs.JobStateRunning:
		run.State = RestoreCheckRunRunning
	case jobs.JobStateCompleted, jobs.JobStateFailed:
		proof := stackkitcommand.StoredRestoreProof(tested, now)
		switch {
		case state == string(jobs.JobStateCompleted) && proof != nil:
			run.State, run.Code, run.provenAt = jobs.RestoreCheckPassed, "", &proof.VerifiedAt
		case state == string(jobs.JobStateCompleted) && status == jobs.RestoreCheckWaiting:
			run.State = jobs.RestoreCheckWaiting
		default:
			run.State = jobs.RestoreCheckFailed
			if status != jobs.RestoreCheckFailed || run.Code == "" {
				run.Code = jobs.RestoreCheckInterrupted
			}
		}
	default:
		run.State = RestoreCheckRunCancelled
	}
	return run, nil
}

// restoreCheckStatus judges one server for a test on request. The read shows it
// and the start obeys it, in one transaction each, so the two cannot differ.
func restoreCheckStatus(ctx context.Context, tx *sql.Tx, tenantID, ownerID, stackID, serverID string, now time.Time) (out RestoreCheckStatus, server restoreCheckServer, err error) {
	servers, err := restoreCheckServers(ctx, tx, tenantID, stackID, now)
	if err != nil {
		return out, server, fmt.Errorf("judge a server for its restore test: %w", err)
	}
	at := slices.IndexFunc(servers, func(s restoreCheckServer) bool { return s.serverID == serverID && s.ownerID == ownerID })
	if stackID == "" || at < 0 {
		out.Blocker = RestoreCheckNoHome
		return out, server, nil
	}
	server = servers[at]
	out.ProvenAt, out.NewestBackupAt, out.NextAt = nullTime(server.passedAt), nullTime(server.newestBackupAt), nullTime(server.nextDue)
	if server.nextDue.Valid {
		var jobID string
		if err = tx.QueryRowContext(ctx, `SELECT job_id FROM stack_restore_checks WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`,
			tenantID, server.stackID, server.nodeRef).Scan(&jobID); err != nil {
			return out, server, fmt.Errorf("read the last restore test: %w", err)
		}
		if out.Last, err = restoreCheckRun(ctx, tx, tenantID, ownerID, jobID, now); err != nil {
			return out, server, err
		}
		if out.Last == nil && server.startedAt.Valid {
			// Claimed; its job is on record in a moment.
			out.Last = &RestoreCheckRun{JobID: jobID, State: RestoreCheckRunQueued}
		}
	}
	if out.Last != nil && out.Last.provenAt != nil && (out.ProvenAt == nil || out.Last.provenAt.After(*out.ProvenAt)) {
		out.ProvenAt = out.Last.provenAt
	}
	out.Blocker, err = server.requestBlocker(ctx, tx, servers, out, now)
	return out, server, err
}

// requestBlocker names what keeps a test on request from starting now.
func (s restoreCheckServer) requestBlocker(ctx context.Context, tx *sql.Tx, home []restoreCheckServer, status RestoreCheckStatus, now time.Time) (string, error) {
	if status.Last.active() {
		return RestoreCheckRunning, nil
	}
	why := s.why(now)
	if why != jobs.RestoreCheckServerOff && !stackkitcommand.ReleaseAtLeast(s.stackKits, stackkitcommand.MinRestoreTestRelease) {
		return jobs.RestoreCheckNeedsUpdate, nil
	}
	if why != "" {
		return why, nil
	}
	// A change of a Modern Homelab is on record for one of its two servers and
	// works on both.
	for _, server := range home {
		busy, err := controlplane.NodeIsBusyTx(ctx, tx, s.tenantID, server.agentID, s.stackID)
		if err != nil {
			return "", err
		}
		if busy {
			return jobs.RestoreCheckServerBusy, nil
		}
	}
	if last := status.Last; last != nil {
		if last.provenAt != nil && status.NewestBackupAt != nil && last.provenAt.After(*status.NewestBackupAt) {
			return RestoreCheckProven, nil
		}
		if last.EndedAt != nil && last.State != jobs.RestoreCheckWaiting && now.Sub(*last.EndedAt) < restoreCheckRequestWait {
			return RestoreCheckRecent, nil
		}
	}
	return "", nil
}

// claimRequestedRestoreCheck takes the test of one server for a request, as
// claimRestoreCheck does for one that is due. run is set when the request was
// made before, blocker when nothing may start.
func (s *Store) claimRequestedRestoreCheck(ctx context.Context, req RestoreCheckRequest, now time.Time, notify RestoreCheckNotifier) (check restoreCheck, run *RestoreCheckRun, blocker string, err error) {
	err = s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		if run, err = restoreCheckRun(ctx, tx, req.TenantID, req.OwnerID, req.JobID, now); err != nil || run != nil {
			return err
		}
		// A test that ended since the last pass of the schedule frees its place.
		running, settleErr := settleRestoreChecks(ctx, tx, req.TenantID, now, notify)
		if settleErr != nil {
			return settleErr
		}
		status, server, judgeErr := restoreCheckStatus(ctx, tx, req.TenantID, req.OwnerID, req.StackID, req.ServerID, now)
		if judgeErr != nil {
			return judgeErr
		}
		if blocker = status.Blocker; blocker == "" && running >= restoreChecksAtOnce {
			blocker = RestoreCheckTooMany
		}
		if status.Last.active() && status.Last.JobID == req.JobID {
			run = status.Last
			return nil
		}
		if blocker != "" {
			return nil
		}
		check = server.restoreCheck
		check.jobID = req.JobID
		if _, err = tx.ExecContext(ctx, `INSERT INTO stack_restore_checks (tenant_id, stack_id, node_ref, next_due_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (tenant_id, stack_id, node_ref) DO NOTHING`, check.tenantID, check.stackID, check.nodeRef, now); err != nil {
			return err
		}
		// One test of a server at a time, whoever started it: the row is taken only
		// while nobody else holds it.
		taken, takeErr := tx.ExecContext(ctx, `UPDATE stack_restore_checks SET started_at = $4, job_id = $5
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND started_at IS NULL`, check.tenantID, check.stackID, check.nodeRef, now, check.jobID)
		if takeErr != nil {
			return takeErr
		}
		if rows, rowsErr := taken.RowsAffected(); rowsErr != nil {
			return rowsErr
		} else if rows == 0 {
			blocker = RestoreCheckRunning
		}
		return nil
	})
	return check, run, blocker, err
}

// Status says how the restore tests of one server stand and whether one can
// start now. It changes nothing.
func (r *RestoreChecker) Status(ctx context.Context, tenantID, ownerID, stackID, serverID string) (status RestoreCheckStatus, err error) {
	err = r.cfg.Store.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		status, _, err = restoreCheckStatus(ctx, tx, tenantID, ownerID, stackID, serverID, r.now())
		return err
	})
	return status, err
}

// StartNow starts the test of one server that somebody asked for. blocker says
// why nothing started. A request that was made before gets its own test back.
func (r *RestoreChecker) StartNow(ctx context.Context, req RestoreCheckRequest) (run RestoreCheckRun, blocker string, err error) {
	if req.TenantID == "" || req.OwnerID == "" || req.ServerID == "" || req.JobID == "" {
		return run, "", errors.New("backupjobs: a restore test on request needs its tenant, owner, server and job id")
	}
	now := r.now()
	check, earlier, blocker, err := r.cfg.Store.claimRequestedRestoreCheck(ctx, req, now, r.cfg.Notify)
	if err != nil {
		return run, "", err
	}
	if earlier != nil {
		return *earlier, "", nil
	}
	if blocker != "" {
		return run, blocker, nil
	}
	if err := r.startClaimed(ctx, check, req.RequestedBy, now); err != nil {
		return run, "", err
	}
	return RestoreCheckRun{JobID: check.jobID, State: RestoreCheckRunQueued}, "", nil
}
