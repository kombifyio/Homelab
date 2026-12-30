package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// PendingJobHolderSilence is how long a pending job's row must have been
	// quiet before another process may take the job over. The process that has
	// it in its queue writes the row about once a second, waiting or not.
	PendingJobHolderSilence = 30 * time.Second
	// pendingJobHolderSilenceInterval is the same window expressed for SQL.
	pendingJobHolderSilenceInterval = "30 seconds"

	stackStatusProvisioning = "provisioning"
	stackStatusStopping     = "stopping"
	stackStatusError        = "error"

	// homeTakeoverOperation mirrors jobs.StackKitLifecycleHomeTakeover: the one
	// lifecycle job that puts a home into "provisioning".
	homeTakeoverOperation = "home_takeover"
)

// PendingJobClaim names one pending job as a recovery pass read it.
type PendingJobClaim struct {
	TenantID  string
	JobID     string
	StackID   string
	StartedAt *time.Time
}

// EndPendingJobRequest ends one pending job that nothing will run any more.
type EndPendingJobRequest struct {
	PendingJobClaim
	Error        string
	ErrorDetails string
}

// pendingJobFreeSQL admits a pending row no process holds: nobody claimed it
// and nobody has written it lately. A row that was only created was never held.
// The database clock decides, so two hosts never disagree about it.
const pendingJobFreeSQL = `state = 'pending' AND started_at IS NOT DISTINCT FROM $4
	AND (execution_lease_expires_at IS NULL OR execution_lease_expires_at <= clock_timestamp())
	AND (updated_at = created_at OR updated_at <= clock_timestamp() - interval '` + pendingJobHolderSilenceInterval + `')`

// newerSetupSQL finds the job a home's "provisioning" belongs to instead of
// job $3: a later setup, removal or takeover, or one that runs now.
const newerSetupSQL = `SELECT 1 FROM jobs other, jobs mine
	WHERE mine.tenant_id = $1 AND mine.id = $3
		AND other.tenant_id = $1 AND other.stack_id = $2 AND other.id <> $3
		AND (other.type IN ('provision', 'deploy', 'destroy')
			OR (other.type = 'stackkit_lifecycle' AND other.payload_json->>'operation' = '` + homeTakeoverOperation + `'))
		AND (other.created_at > mine.created_at OR other.state = 'running')`

func (c PendingJobClaim) valid() bool {
	return strings.TrimSpace(c.TenantID) != "" && strings.TrimSpace(c.JobID) != "" && strings.TrimSpace(c.StackID) != ""
}

// ClaimPendingJob takes over a pending job whose process is gone. Exactly one
// caller wins; everybody else, and every caller while a process still holds the
// job, gets ErrConflict. The claim lapses by itself, and the winner's first
// progress write replaces it.
func (s *PostgresStore) ClaimPendingJob(ctx context.Context, claim PendingJobClaim) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	if !claim.valid() {
		return fmt.Errorf("controlplane: exact pending job identity required")
	}
	return s.withTenant(ctx, claim.TenantID, func(tx *sql.Tx) error {
		return affectedOrConflict(tx.ExecContext(ctx, `
			UPDATE jobs SET execution_owner_id = $5,
				execution_lease_expires_at = clock_timestamp() + interval '`+jobExecutionLeaseTTLInterval+`'
			WHERE tenant_id = $1 AND stack_id = $2 AND id = $3 AND `+pendingJobFreeSQL,
			claim.TenantID, claim.StackID, claim.JobID, nullableTime(claim.StartedAt), processExecutionOwnerID))
	})
}

// EndPendingJob fails a pending job no process holds and, in the same
// transaction, releases the home that still waits for exactly this job.
func (s *PostgresStore) EndPendingJob(ctx context.Context, req EndPendingJobRequest) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	if !req.valid() {
		return fmt.Errorf("controlplane: exact pending job identity required")
	}
	return s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		_, live, err := lockStackForJobReleaseTx(ctx, tx, req.TenantID, req.StackID)
		if err != nil {
			return err
		}
		job, err := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs SET state = 'failed', error = $5, error_details = $6,
				completed_at = clock_timestamp(), result_json = COALESCE(result_json, '{}'::jsonb) - '`+jobWaitResultKey+`',
				execution_owner_id = NULL, execution_lease_expires_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND id = $3 AND `+pendingJobFreeSQL+`
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at`,
			req.TenantID, req.StackID, req.JobID, nullableTime(req.StartedAt), req.Error, req.ErrorDetails))
		if err == sql.ErrNoRows {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		recordFailureOccurrenceTx(ctx, tx, job, failureOccurrenceForStoredJob(job, ""))
		if !live {
			return nil
		}
		return releaseInterruptedStackTx(ctx, tx, req.TenantID, req.StackID, req.JobID)
	})
}

// ReleaseInterruptedStack marks a home whose setup or removal was interrupted as
// failed, so that the owner can try again. Only the newest one of the home may do
// that; any status other than its own "provisioning" or "stopping" belongs to
// somebody else.
func (s *PostgresStore) ReleaseInterruptedStack(ctx context.Context, tenantID, stackID, jobID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, live, err := lockStackForJobReleaseTx(ctx, tx, tenantID, stackID)
		if err != nil || !live {
			return err
		}
		return releaseInterruptedStackTx(ctx, tx, tenantID, stackID, jobID)
	})
}

// Match archiveStack: lock the stack before its content and then the job.
// NO KEY UPDATE still lets in-flight job inserts finish their FK checks.
// If the stack is gone a snapshot can settle the job, but must skip status release.
func lockStackForJobReleaseTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) (string, bool, error) {
	if stackID == "" {
		return "", false, nil
	}
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(owner_subject_id, '') FROM stacks
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL FOR NO KEY UPDATE`,
		tenantID, stackID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if err := LockStackJobsTx(ctx, tx, tenantID, stackID); err != nil {
		return "", false, err
	}
	return owner, true, nil
}

func releaseInterruptedStackTx(ctx context.Context, tx *sql.Tx, tenantID, stackID, jobID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE stacks SET status = '`+stackStatusError+`'
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
			AND status = (SELECT CASE
				WHEN type = 'destroy' THEN '`+stackStatusStopping+`'
				WHEN type IN ('provision', 'deploy')
					OR (type = 'stackkit_lifecycle' AND payload_json->>'operation' = '`+homeTakeoverOperation+`')
					THEN '`+stackStatusProvisioning+`'
				END FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND id = $3)
			AND NOT EXISTS (`+newerSetupSQL+`)`, tenantID, stackID, jobID)
	return err
}

func affectedOrConflict(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrConflict
	}
	return nil
}

// ClaimPendingJob is the memory store's ClaimPendingJob.
func (s *MemoryStore) ClaimPendingJob(_ context.Context, claim PendingJobClaim) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.freePendingJobLocked(claim); err != nil {
		return err
	}
	s.issueJobExecutionLeaseLocked(claim.JobID, s.now())
	return nil
}

// EndPendingJob is the memory store's EndPendingJob.
func (s *MemoryStore) EndPendingJob(_ context.Context, req EndPendingJobRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.freePendingJobLocked(req.PendingJobClaim)
	if err != nil {
		return err
	}
	now := s.now()
	job.State, job.Error, job.ErrorDetails = jobStateFailed, req.Error, req.ErrorDetails
	job.CompletedAt, job.UpdatedAt = &now, now
	job.Result = cloneMap(job.Result)
	delete(job.Result, jobWaitResultKey)
	s.jobs[job.ID] = job
	s.releaseJobExecutionLeaseLocked(job.ID)
	s.releaseInterruptedStackLocked(req.TenantID, req.StackID, req.JobID)
	return nil
}

// ReleaseInterruptedStack is the memory store's ReleaseInterruptedStack.
func (s *MemoryStore) ReleaseInterruptedStack(_ context.Context, tenantID, stackID, jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseInterruptedStackLocked(tenantID, stackID, jobID)
	return nil
}

func (s *MemoryStore) freePendingJobLocked(claim PendingJobClaim) (Job, error) {
	job, ok := s.jobs[claim.JobID]
	now := s.now()
	if !ok || !claim.valid() || job.TenantID != claim.TenantID || job.StackID != claim.StackID ||
		job.State != jobStatePending || !sameOptionalTime(job.StartedAt, claim.StartedAt) {
		return Job{}, ErrConflict
	}
	if lease, held := s.jobLeases[job.ID]; held && lease.ExpiresAt.After(now) {
		return Job{}, ErrConflict
	}
	if !job.UpdatedAt.Equal(job.CreatedAt) && job.UpdatedAt.After(now.Add(-PendingJobHolderSilence)) {
		return Job{}, ErrConflict
	}
	return job, nil
}

func (s *MemoryStore) releaseInterruptedStackLocked(tenantID, stackID, jobID string) {
	stack, ok := s.stacks[stackID]
	if !ok || stack.TenantID != tenantID || stack.DeletedAt != nil {
		return
	}
	mine := s.jobs[jobID]
	held := stackStatusProvisioning
	if mine.Type == jobTypeDestroy {
		held = stackStatusStopping
	}
	if stack.Status != held || !changesSetupStatus(mine, tenantID, stackID) {
		return
	}
	for _, other := range s.jobs {
		if other.ID != jobID && changesSetupStatus(other, tenantID, stackID) &&
			(other.CreatedAt.After(mine.CreatedAt) || other.State == jobStateRunning) {
			return
		}
	}
	stack.Status, stack.UpdatedAt = stackStatusError, s.now()
	s.stacks[stackID] = stack
}

func changesSetupStatus(job Job, tenantID, stackID string) bool {
	if job.TenantID != tenantID || job.StackID != stackID {
		return false
	}
	switch job.Type {
	case jobTypeProvision, jobTypeDeploy, jobTypeDestroy:
		return true
	default:
		return job.Type == "stackkit_lifecycle" && job.Payload["operation"] == homeTakeoverOperation
	}
}
