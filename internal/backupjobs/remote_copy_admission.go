package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/jobs"
)

// AdmitRemoteCopy admits a due copy by the terms last read from the plan. The
// scanner runs without the owner's session, so it cannot ask for them itself.
// When the persisted plan terms carry a fixed remote_copy_max_bytes cap
// (D-2026-12-25-02), admission verifies control-plane measured usage through
// the supplied UsageReader and fails closed if the cap is reached or usage
// cannot be measured for an existing store.
func (s *Store) AdmitRemoteCopy(now func() time.Time, usage ...UsageReader) jobs.BackupAdmission {
	var reader UsageReader
	for _, candidate := range usage {
		if candidate != nil {
			reader = candidate
			break
		}
	}
	return func(ctx context.Context, req jobs.BackupAdmissionRequest) (jobs.BackupAdmissionDecision, error) {
		denied := func(reason string) jobs.BackupAdmissionDecision {
			return jobs.BackupAdmissionDecision{Denied: true, Details: map[string]any{"reason_code": reason}}
		}
		var state, owner string
		var checked sql.NullTime
		var maxBytes sql.NullInt64
		err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT b.copy_state, b.owner_id, b.terms_checked_at, b.remote_copy_max_bytes FROM stack_backup_schedules b
				JOIN stacks s ON s.tenant_id = b.tenant_id AND s.id = b.stack_id AND s.deleted_at IS NULL
				WHERE b.tenant_id = $1 AND b.stack_id = $2 AND b.node_ref = $3`, req.TenantID, req.StackID, req.NodeRef).Scan(&state, &owner, &checked, &maxBytes)
		})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return denied(denialNotIncluded), nil
		case err != nil:
			return denied("remote_copy_terms_unavailable"), err
		case state != copyIncluded || owner != req.UserID:
			return denied(denialNotIncluded), nil
		case !checked.Valid || now().Sub(checked.Time) > termsMaxAge:
			return denied("remote_copy_terms_stale"), nil
		}
		var capBytes int64
		if maxBytes.Valid && maxBytes.Int64 > 0 {
			capBytes = maxBytes.Int64
		}
		if decision, blocked := enforceRemoteCopyCap(ctx, reader, req.TenantID, req.StackID, req.NodeRef, capBytes); blocked {
			return decision, nil
		}
		return jobs.BackupAdmissionDecision{IncludeContent: true}, nil
	}
}

// BeginRemoteCopy implements jobs.RemoteCopyLedger.
func (s *Store) BeginRemoteCopy(ctx context.Context, tenantID, stackID, nodeRef, jobID string) (jobs.RemoteCopyRun, error) {
	var run jobs.RemoteCopyRun
	var state string
	var since sql.NullTime
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			UPDATE stack_backup_schedules SET copy_job_id = $4 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
			RETURNING copy_state, keep_daily, keep_weekly, keep_monthly, keep_yearly, include_photos, server_key, copy_running_since,
				NOT server_key AND owner_keeps_key <> EXISTS (SELECT 1 FROM stack_home_restores r
					WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = $3 AND r.old_server_id = '' AND r.restored_at IS NULL)
		`, tenantID, stackID, nodeRef, jobID).Scan(&state, &run.Policy.KeepDaily, &run.Policy.KeepWeekly, &run.Policy.KeepMonthly, &run.Policy.KeepYearly,
			&run.Policy.Photos, &run.Policy.ServerKey, &since, &run.Policy.OwnerKey)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.RemoteCopyRun{}, nil
	}
	if err != nil {
		return jobs.RemoteCopyRun{}, err
	}
	run.Included, run.RunningSince = state == copyIncluded, since.Time
	return run, nil
}

// nextTry is when a home is copied again after the failed-th failure since the
// last night slot.
func nextTry(at, nextNight time.Time, failed int) time.Time {
	if failed <= len(copyPauses) {
		if next := at.Add(copyPauses[failed-1]); next.Before(nextNight) {
			return next
		}
	}
	return nextNight
}

// claimedDue reports the time MarkRan sets when it claims a due copy: a pause
// after the claim, for the case that the job never reports. Any other time was
// set by somebody else.
func claimedDue(nextDue time.Time, lastRun sql.NullTime) bool {
	return lastRun.Valid && slices.Contains(copyPauses[:], nextDue.Sub(lastRun.Time))
}

// failedCopies counts the copies of one server that failed since the last night
// slot, without those of jobID. A job that ended with its process counts too.
func failedCopies(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef, jobID string, nextNight time.Time) (failed int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs
		WHERE tenant_id = $1 AND stack_id = $2 AND type = $3 AND id <> $4 AND created_at >= $5 AND state IN ('failed', 'cancelled')
			AND COALESCE(payload_json->>'node_ref', '') = $6 AND result_json #>> ARRAY[$7, $8] IS DISTINCT FROM 'true'
	`, tenantID, stackID, string(jobs.JobTypeBackup), jobID, nextNight.AddDate(0, 0, -1), nodeRef,
		jobs.RemoteCopyResultField, jobs.RemoteCopyNeverStartedField).Scan(&failed)
	if err != nil {
		return 0, fmt.Errorf("count the failed copies of stack %s: %w", stackID, err)
	}
	return failed, nil
}

// neverStartedCopies counts the copies of one server since the last night slot
// that never reached an agent, without jobID. They keep their own copyPauses
// budget so an offline server still retries 3 times during the day without
// burning the retry budget of real backup runs or looping every two hours.
func neverStartedCopies(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef, jobID string, nextNight time.Time) (failed int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs
		WHERE tenant_id = $1 AND stack_id = $2 AND type = $3 AND id <> $4 AND created_at >= $5 AND state IN ('failed', 'cancelled')
			AND COALESCE(payload_json->>'node_ref', '') = $6 AND result_json #>> ARRAY[$7, $8] = 'true'
	`, tenantID, stackID, string(jobs.JobTypeBackup), jobID, nextNight.AddDate(0, 0, -1), nodeRef,
		jobs.RemoteCopyResultField, jobs.RemoteCopyNeverStartedField).Scan(&failed)
	if err != nil {
		return 0, fmt.Errorf("count the never-started copies of stack %s: %w", stackID, err)
	}
	return failed, nil
}

// copyDue is what a home's row says about its next copy when a job reports.
type copyDue struct {
	regular, next time.Time
	claimed       bool
}

// readCopyDue reads and locks the row of the job that reports. ok is false when
// a later job took over.
func readCopyDue(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef, jobID string, at time.Time) (due copyDue, ok bool, err error) {
	var rhythm Schedule
	var lastRun sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT cadence, hour_utc, minute_utc, weekday_utc, next_due_at, last_run_at FROM stack_backup_schedules
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND copy_job_id = $4 FOR UPDATE`, tenantID, stackID, nodeRef, jobID).
		Scan(&rhythm.Cadence, &rhythm.HourUTC, &rhythm.MinuteUTC, &rhythm.WeekdayUTC, &due.next, &lastRun)
	if errors.Is(err, sql.ErrNoRows) {
		return due, false, nil
	}
	due.regular, due.claimed = rhythm.NextDue(at), claimedDue(due.next, lastRun)
	return due, err == nil, err
}

// at is when the next copy starts: at next, unless somebody asked for an
// earlier one while the job ran.
func (d copyDue) at(next time.Time) time.Time {
	if !d.claimed && d.next.Before(next) {
		return d.next
	}
	return next
}
