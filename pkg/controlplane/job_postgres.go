package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

func (s *PostgresStore) CreateJob(ctx context.Context, req UpsertJobRequest) (*Job, error) {
	return s.createJob(ctx, req, "")
}

func (s *PostgresStore) CreateServiceOperationJob(ctx context.Context, req UpsertJobRequest, serviceID string) (*Job, error) {
	if err := serviceJobReservation(req, serviceID); err != nil {
		return nil, err
	}
	return s.createJob(ctx, req, serviceID)
}

// CreateServiceOperationJobTx keeps the service reservation and the caller's
// policy claim on the same connection. The scheduler owns commit and rollback.
func (s *PostgresStore) CreateServiceOperationJobTx(ctx context.Context, tx *sql.Tx, req UpsertJobRequest, serviceID string) (*Job, error) {
	if tx == nil {
		return nil, fmt.Errorf("controlplane: transaction required")
	}
	if err := serviceJobReservation(req, serviceID); err != nil {
		return nil, err
	}
	if err := tenantcontext.ApplyTenant(ctx, tx, req.TenantID); err != nil {
		return nil, err
	}
	return s.createJobTx(ctx, tx, req, serviceID)
}

func (s *PostgresStore) createJob(ctx context.Context, req UpsertJobRequest, serviceID string) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	var out *Job
	err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var err error
		out, err = s.createJobTx(ctx, tx, req, serviceID)
		return err
	})
	return out, err
}

// CreateJobTx reserves an ordinary durable job inside an existing aggregate
// transaction. It never commits; scheduler cadence and job insertion are one
// commit, and execution remains behind the existing StartJob lease fence.
func (s *PostgresStore) CreateJobTx(ctx context.Context, tx *sql.Tx, req UpsertJobRequest) (*Job, error) {
	if tx == nil {
		return nil, fmt.Errorf("controlplane: transaction required")
	}
	if err := tenantcontext.ApplyTenant(ctx, tx, req.TenantID); err != nil {
		return nil, err
	}
	return s.createJobTx(ctx, tx, req, "")
}

func (s *PostgresStore) createJobTx(ctx context.Context, tx *sql.Tx, req UpsertJobRequest, serviceID string) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" || strings.TrimSpace(req.ID) == "" {
		return nil, fmt.Errorf("controlplane: tenant id and job id required")
	}
	if jobWriteBypassesExecutionClaim(req.State) {
		return nil, fmt.Errorf("%w: running jobs must be admitted with StartJob", ErrConflict)
	}
	logsJSON, err := marshalArray(req.Logs)
	if err != nil {
		return nil, err
	}
	resultJSON, err := marshalJobResult(req.Result)
	if err != nil {
		return nil, err
	}
	if _, reserved := req.Payload[automaticDispatchKey]; reserved {
		return nil, ErrConflict
	}
	payloadJSON, err := marshalObject(req.Payload)
	if err != nil {
		return nil, err
	}
	scheduledFor := req.ScheduledFor
	if scheduledFor.IsZero() {
		scheduledFor = time.Now().UTC()
	}

	var out *Job
	err = func() error {
		if serviceID != "" {
			if err := LockServiceReservationTx(ctx, tx, tenantID, req.StackID); err != nil {
				return err
			}
			var competing string
			if err := tx.QueryRowContext(ctx, unresolvedServiceJobSQL, tenantID, req.StackID, serviceID, req.ID).Scan(&competing); err != nil {
				return err
			}
			if competing != "" {
				return ErrServiceOperationBusy
			}
		}
		if err := lockLiveStackTx(ctx, tx, tenantID, req.StackID); err != nil {
			return err
		}
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			INSERT INTO jobs (
				id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json,
				result_json, payload_json, scheduled_for
			) VALUES (
				$1, $2, NULLIF($3, ''), NULLIF($4, ''), $5, $6, $7,
				$8, NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''),
				NULLIF($12, ''), $13::jsonb, `+automaticUpdateResultProjection("$5", "$15::jsonb", "'{}'::jsonb", "$14::jsonb")+`, $15::jsonb, $16
			)
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, req.ID, tenantID, req.InstanceID, req.StackID, req.Type, firstNonEmpty(req.State, jobStatePending),
			req.Priority, req.Progress, req.Step, req.Message, req.Error, req.ErrorDetails, logsJSON, resultJSON, payloadJSON, scheduledFor))
		if isUniqueViolation(scanErr) {
			return ErrConflict
		}
		if scanErr != nil {
			return scanErr
		}
		out = job
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// LockServiceReservationTx serializes service reservations on a stack. Acquire
// it before locking installation rows. Re-acquiring it in the same transaction
// is safe. READ COMMITTED ensures the next query sees the previous commit.
func LockServiceReservationTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	if tx == nil || tenantID == "" || stackID == "" {
		return fmt.Errorf("controlplane: transaction, tenant and stack required")
	}
	key := fmt.Sprintf("%d:%s%s", len(tenantID), tenantID, stackID)
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key)
	return err
}

// lockLiveStackTx refuses a job payload write against a soft-deleted stack and
// serializes that write with the stack deletion purge.
//
// SoftDeleteStack updates the stack row, takes the stack content lock and then
// purges stack_spec_files, stack_disk_archive, the stack config and the stack
// spec keys of jobs.payload_json. Taking that lock here in shared mode makes the
// two orders mutually exclusive: either the enqueue commits first, releases the
// lock and the purge sees its job row, or the deletion commits first and this
// check, taken after the lock wait, refuses the write. Without it a job admitted
// while its stack is being deleted keeps spec and stack_spec_v2 in
// jobs.payload_json, because the purge statement cannot see a row that commits
// after it and a deleted stack never purges again.
//
// The lock is advisory, not a row lock: a row lock mode would need UPDATE on
// stacks, which the backup worker principal's SELECT-only grant does not give.
func lockLiveStackTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	stackID = strings.TrimSpace(stackID)
	if stackID == "" {
		return nil
	}
	if err := shareStackJobsLockTx(ctx, tx, tenantID, stackID); err != nil {
		return err
	}
	var live bool
	err := tx.QueryRowContext(ctx, `
		SELECT deleted_at IS NULL
		FROM stacks
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, stackID).Scan(&live)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: stack %s", ErrNotFound, stackID)
	}
	if err != nil {
		return err
	}
	if !live {
		return fmt.Errorf("%w: stack %s was deleted", ErrConflict, stackID)
	}
	return nil
}

// shareStackJobsLockTx is the side of LockStackJobsTx that a job write takes.
func shareStackJobsLockTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, stackContentLockKey(tenantID, stackID))
	return err
}

func (s *PostgresStore) UpsertJob(ctx context.Context, req UpsertJobRequest) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}
	if jobWriteBypassesExecutionClaim(req.State) {
		return nil, fmt.Errorf("%w: running jobs must be admitted with StartJob", ErrConflict)
	}

	var out *Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		logsJSON, err := marshalArray(req.Logs)
		if err != nil {
			return err
		}
		resultJSON, err := marshalJobResult(req.Result)
		if err != nil {
			return err
		}
		scheduledFor := req.ScheduledFor
		if scheduledFor.IsZero() {
			scheduledFor = time.Now().UTC()
		}
		if strings.TrimSpace(req.StackID) != "" {
			if err = shareStackJobsLockTx(ctx, tx, tenantID, req.StackID); err != nil {
				return err
			}
		}
		job, err := scanJob(tx.QueryRowContext(ctx, `
			INSERT INTO jobs (
				id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json,
				result_json, scheduled_for
			) VALUES (
				$1, $2, NULLIF($3, ''), NULLIF($4, ''), $5, $6, $7,
				$8, NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''),
				NULLIF($12, ''), $13::jsonb, $14::jsonb, $15
			)
			ON CONFLICT (id) DO UPDATE SET
				state = EXCLUDED.state,
				priority = EXCLUDED.priority,
				progress = EXCLUDED.progress,
				step = EXCLUDED.step,
				message = EXCLUDED.message,
				error = EXCLUDED.error,
				error_details = EXCLUDED.error_details,
				logs_json = EXCLUDED.logs_json,
				result_json = `+automaticUpdateResultProjection("jobs.type", "jobs.payload_json", "jobs.result_json", "EXCLUDED.result_json")+`,
				scheduled_for = EXCLUDED.scheduled_for,
				updated_at = now()
			WHERE jobs.tenant_id = EXCLUDED.tenant_id AND jobs.state <> 'running'
				AND NOT (COALESCE(jobs.result_json, '{}'::jsonb) ? '`+RestoreActivationAdmissionResultKey+`')
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`,
			req.ID,
			tenantID,
			req.InstanceID,
			req.StackID,
			req.Type,
			firstNonEmpty(req.State, jobStatePending),
			req.Priority,
			req.Progress,
			req.Step,
			req.Message,
			req.Error,
			req.ErrorDetails,
			logsJSON,
			resultJSON,
			scheduledFor,
		))
		if err == sql.ErrNoRows {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) SyncJobSnapshot(ctx context.Context, syncReq SyncJobSnapshotRequest) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req := syncReq.Job
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" || strings.TrimSpace(req.ID) == "" || strings.TrimSpace(req.Type) == "" {
		return nil, fmt.Errorf("controlplane: exact job snapshot identity required")
	}
	observedState := strings.ToLower(strings.TrimSpace(syncReq.ObservedState))
	switch observedState {
	case jobStatePending, jobStateRunning, jobStateWaiting, jobStateCompleted, jobStateFailed, jobStateCanceled, jobStateCancelled:
	default:
		return nil, fmt.Errorf("controlplane: unsupported observed job state %q", syncReq.ObservedState)
	}
	if !validJobSnapshotProjection(observedState, req.State) {
		return nil, fmt.Errorf("%w: observed state %q cannot project as %q", ErrConflict, observedState, req.State)
	}
	if !restoreDenialMatchesExecution(syncReq) {
		return nil, ErrConflict
	}
	logsJSON, err := marshalArray(req.Logs)
	if err != nil {
		return nil, err
	}
	resultJSON, err := marshalJobResult(req.Result)
	if err != nil {
		return nil, err
	}
	scheduledFor := req.ScheduledFor
	if scheduledFor.IsZero() {
		scheduledFor = time.Now().UTC()
	}
	updatedAt := time.Now().UTC()

	var out *Job
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET instance_id = COALESCE(NULLIF($3, ''), instance_id),
				type = $5, state = $6, priority = $7, progress = $8,
				step = NULLIF($9, ''), message = NULLIF($10, ''),
				error = NULLIF($11, ''), error_details = NULLIF($12, ''),
				logs_json = $13::jsonb, result_json = `+automaticUpdateResultProjection("type", "payload_json", "result_json", "$14::jsonb")+` ||
					CASE WHEN COALESCE(result_json, '{}'::jsonb) ? '`+RestoreActivationAdmissionResultKey+`'
					THEN jsonb_build_object('`+RestoreActivationAdmissionResultKey+`', result_json -> '`+RestoreActivationAdmissionResultKey+`')
					ELSE '{}'::jsonb END ||
					CASE WHEN COALESCE(result_json, '{}'::jsonb) ? '`+RestoreActivationRequestResultKey+`'
					THEN jsonb_build_object('`+RestoreActivationRequestResultKey+`', result_json -> '`+RestoreActivationRequestResultKey+`')
					ELSE '{}'::jsonb END,
				scheduled_for = $15, completed_at = $18, updated_at = $19,
				execution_owner_id = CASE WHEN $6 = 'running' THEN execution_owner_id ELSE NULL END,
				execution_lease_expires_at = CASE WHEN $6 <> 'running' THEN NULL
					WHEN $20::boolean THEN clock_timestamp()
					ELSE clock_timestamp() + interval '`+jobExecutionLeaseTTLInterval+`' END
			WHERE tenant_id = $1 AND id = $2
				AND stack_id IS NOT DISTINCT FROM NULLIF($4, '')
				AND (type = $5 OR (type = 'provision' AND $5 = 'deploy'))
				AND state IN ('pending', 'running')
				AND started_at IS NOT DISTINCT FROM $17
				AND (COALESCE($14::jsonb #>> '{backup,mode}', '') <> 'not-admitted' OR
					(NOT (COALESCE(result_json, '{}'::jsonb) ? '`+RestoreActivationAdmissionResultKey+`')
					AND NOT ($14::jsonb ? '`+RestoreActivationAdmissionResultKey+`')))
				AND (NOT ($14::jsonb ? '`+RestoreActivationAdmissionResultKey+`') OR
					(jsonb_typeof($14::jsonb -> '`+RestoreActivationAdmissionResultKey+`') = 'object'
					AND $14::jsonb -> '`+RestoreActivationAdmissionResultKey+`' <> '{}'::jsonb))
				AND (NOT (COALESCE($14::jsonb -> '`+RestoreActivationAdmissionResultKey+`', '{}'::jsonb) ? 'working_directory') OR
					(jsonb_typeof($14::jsonb #> '{`+RestoreActivationAdmissionResultKey+`,working_directory}') = 'string'
					AND $14::jsonb #>> '{`+RestoreActivationAdmissionResultKey+`,working_directory}' <> ''
					AND $14::jsonb #> '{`+RestoreActivationAdmissionResultKey+`,working_directory}' = payload_json -> 'working_directory'))
				AND (NOT (COALESCE(result_json, '{}'::jsonb) ? '`+RestoreActivationAdmissionResultKey+`') OR
					(jsonb_typeof(result_json -> '`+RestoreActivationAdmissionResultKey+`') = 'object'
					AND result_json -> '`+RestoreActivationAdmissionResultKey+`' <> '{}'::jsonb
					AND (NOT ($14::jsonb ? '`+RestoreActivationAdmissionResultKey+`') OR
						result_json -> '`+RestoreActivationAdmissionResultKey+`' = $14::jsonb -> '`+RestoreActivationAdmissionResultKey+`'
						OR (NOT ((result_json -> '`+RestoreActivationAdmissionResultKey+`') ? 'working_directory')
							AND ($14::jsonb -> '`+RestoreActivationAdmissionResultKey+`') - 'working_directory' = result_json -> '`+RestoreActivationAdmissionResultKey+`'))))
				AND (
					($16 = 'pending' AND (state = 'pending' OR (state = 'running' AND $17 IS NOT NULL))) OR
					($16 = 'running' AND state = 'running') OR
					$16 IN ('waiting', 'completed', 'failed', 'canceled', 'cancelled')
				)
				AND (NOT ($14::jsonb ? '`+RestoreActivationRequestResultKey+`') OR
					(jsonb_typeof($14::jsonb -> '`+RestoreActivationRequestResultKey+`') = 'object'
					AND $14::jsonb -> '`+RestoreActivationRequestResultKey+`' <> '{}'::jsonb))
				AND (NOT (COALESCE(result_json, '{}'::jsonb) ? '`+RestoreActivationRequestResultKey+`') OR
					(jsonb_typeof(result_json -> '`+RestoreActivationRequestResultKey+`') = 'object'
					AND result_json -> '`+RestoreActivationRequestResultKey+`' <> '{}'::jsonb
					AND (NOT ($14::jsonb ? '`+RestoreActivationRequestResultKey+`') OR
						result_json -> '`+RestoreActivationRequestResultKey+`' = $14::jsonb -> '`+RestoreActivationRequestResultKey+`')))
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, tenantID, strings.TrimSpace(req.ID), req.InstanceID, strings.TrimSpace(req.StackID),
			strings.TrimSpace(req.Type), firstNonEmpty(req.State, jobStatePending), req.Priority, req.Progress,
			req.Step, req.Message, req.Error, req.ErrorDetails, logsJSON, resultJSON, scheduledFor,
			observedState, nullableTime(syncReq.AttemptStartedAt), nullableTime(syncReq.CompletedAt), updatedAt,
			syncReq.HandOver))
		if scanErr == sql.ErrNoRows {
			return ErrConflict
		}
		if scanErr != nil {
			return scanErr
		}
		recordFailureOccurrenceTx(ctx, tx, job, syncReq.FailureOccurrence)
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out.State == jobStateFailed || (out.State == jobStateCompleted && syncReq.RepairPlaybook != "") {
		var code string
		if syncReq.FailureOccurrence != nil {
			code = syncReq.FailureOccurrence.ErrorCode
		}
		var duration time.Duration
		if out.StartedAt != nil && out.CompletedAt != nil {
			duration = out.CompletedAt.Sub(*out.StartedAt)
		}
		s.emitFailureTelemetry(ctx, tenantID, out.StackID, code, syncReq.StackKitVersion, syncReq.RepairPlaybook, out.State == jobStateCompleted, duration)
	}
	return out, nil
}

func (s *PostgresStore) CancelPendingStackOperations(
	ctx context.Context,
	tenantID, stackID string,
	cancelledAt time.Time,
) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	stackID = strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return nil, fmt.Errorf("controlplane: tenant and stack id required")
	}
	if cancelledAt.IsZero() {
		cancelledAt = time.Now().UTC()
	}
	cancelledAt = cancelledAt.UTC()

	var cancelled []string
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			UPDATE jobs
			SET state = 'cancelled',
				message = CASE WHEN type = 'destroy'
					THEN 'Superseded by newer stack destroy'
					ELSE 'Superseded by stack destroy' END,
				error = CASE WHEN type = 'destroy'
					THEN 'Job superseded by newer stack destroy'
					ELSE 'Job superseded by stack destroy' END,
				error_details = NULL,
				result_json = result_json || CASE WHEN type = 'destroy'
					THEN jsonb_build_object(
						'destroy_supersession', jsonb_build_object(
							'schema', 'techstack.stack-destroy-supersession/v1',
							'stack_id', $2,
							'superseded_at', to_char($3::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
							'authority', 'new_destroy_admission'
						)
					)
					ELSE jsonb_build_object(
						'destroy_cancellation', jsonb_build_object(
							'schema', 'techstack.stack-rollout-destroy-cancellation/v1',
							'stack_id', $2,
							'cancelled_at', to_char($3::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
						)
					) END,
				completed_at = $3, updated_at = $3,
				execution_owner_id = NULL, execution_lease_expires_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2
				AND type IN ('provision', 'deploy', 'destroy', 'modern_link_renew') AND state = 'pending'
			RETURNING id
		`, tenantID, stackID, cancelledAt)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				return scanErr
			}
			cancelled = append(cancelled, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("controlplane: cancel pending stack operations: %w", err)
	}
	sort.Strings(cancelled)
	return cancelled, nil
}

func (s *PostgresStore) ClaimWaitingJobResume(ctx context.Context, req ClaimWaitingJobResumeRequest) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req = normalizeClaimWaitingJobResumeRequest(req)
	if !validClaimWaitingJobResumeRequest(req) {
		return nil, fmt.Errorf("controlplane: exact waiting job identity required")
	}
	patchJSON, err := marshalJobResult(req.ResultPatch)
	if err != nil {
		return nil, err
	}

	var out *Job
	claimedAt := req.ClaimedAt.UTC()
	if claimedAt.IsZero() {
		claimedAt = time.Now().UTC()
	}
	err = s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'cancelled', result_json = `+automaticUpdateResultProjection("type", "payload_json", "result_json", "result_json || $7::jsonb")+`,
				message = 'Superseded by deterministic managed rollout recovery',
				completed_at = $8, updated_at = $8
			WHERE tenant_id = $1 AND id = $2 AND stack_id = $3 AND type = $4
				AND state = 'pending'
				AND result_json->'job_wait'->>'state' = 'waiting'
				AND result_json->'job_wait'->>'reason' = $5
				AND result_json->'job_wait'->>'next_resume_at' = $6
				AND COALESCE(NULLIF(result_json->>'lease_id', ''), NULLIF(result_json->>'runtime_lease_id', ''),
					NULLIF(result_json->>'enrollment_resume_lease_id', '')) = $9
				AND COALESCE(result_json->>'lease_id', '') IN ('', $9)
				AND COALESCE(result_json->>'runtime_lease_id', '') IN ('', $9)
				AND COALESCE(result_json->>'enrollment_resume_lease_id', '') IN ('', $9)
				AND COALESCE(result_json->>'server_id', '') IN ('', $10)
				AND COALESCE(result_json->>'runtime_server_id', '') IN ('', $10)
				AND COALESCE(result_json->>'enrollment_resume_server_id', '') IN ('', $10)
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, req.TenantID, req.JobID, req.StackID, req.JobType, req.WaitReason, req.NextResumeAt, patchJSON, claimedAt,
			req.LeaseID, req.ServerID))
		if scanErr == sql.ErrNoRows {
			return ErrConflict
		}
		if scanErr != nil {
			return scanErr
		}
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeClaimWaitingJobResumeRequest(req ClaimWaitingJobResumeRequest) ClaimWaitingJobResumeRequest {
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.JobID = strings.TrimSpace(req.JobID)
	req.StackID = strings.TrimSpace(req.StackID)
	req.JobType = strings.TrimSpace(req.JobType)
	req.WaitReason = strings.TrimSpace(req.WaitReason)
	req.NextResumeAt = strings.TrimSpace(req.NextResumeAt)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	req.ServerID = strings.TrimSpace(req.ServerID)
	return req
}

func validClaimWaitingJobResumeRequest(req ClaimWaitingJobResumeRequest) bool {
	return req.TenantID != "" && req.JobID != "" && req.StackID != "" && req.JobType != "" &&
		req.WaitReason != "" && req.NextResumeAt != "" && req.LeaseID != "" && req.ServerID != ""
}

// ReclaimStaleManagedDestroyRecovery is deliberately narrower than a generic
// stale-job retry: it can only move one server-marked managed destroy from a
// silent running generation back to pending. The exact marker, tenant, stack,
// type and heartbeat cutoff all participate in the same UPDATE, so a live
// execution or an arbitrary result JSON row cannot be reclaimed.
func (s *PostgresStore) ReclaimStaleManagedDestroyRecovery(
	ctx context.Context,
	req ReclaimStaleManagedDestroyRecoveryRequest,
) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req = normalizeReclaimStaleManagedDestroyRecoveryRequest(req)
	if !validReclaimStaleManagedDestroyRecoveryRequest(req) {
		return nil, fmt.Errorf("controlplane: exact stale managed destroy recovery identity required")
	}
	reclaimedAt := req.ReclaimedAt
	if reclaimedAt.IsZero() {
		reclaimedAt = time.Now().UTC()
	}

	var out *Job
	err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'pending', scheduled_for = $6, started_at = NULL,
				completed_at = NULL,
				message = 'Recovering stale managed provider decommission execution',
				error = NULL, error_details = NULL, updated_at = $6,
				execution_owner_id = NULL, execution_lease_expires_at = NULL
			WHERE tenant_id = $1 AND id = $2 AND stack_id = $3
				AND type = 'destroy' AND state = 'running' AND started_at IS NOT NULL
				AND updated_at <= $7
				AND (result_json -> $4::text ->> 'schema') = $5
				AND (result_json -> $4::text ->> 'tenant_id') = $1
				AND (result_json -> $4::text ->> 'stack_id') = $3
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, req.TenantID, req.JobID, req.StackID, req.RecoveryMarkerKey,
			req.RecoveryMarkerSchema, reclaimedAt, req.StaleBefore))
		if scanErr == sql.ErrNoRows {
			return ErrConflict
		}
		if scanErr != nil {
			return scanErr
		}
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) GetJob(ctx context.Context, tenantID, jobID string) (*Job, error) {
	return s.getJob(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, jobID)
}

// GetJobForRecovery reads the same exact job with its non-public recovery
// payload. Admission needs its recorded owner/server binding even after the
// operation leaves pending state; public GetJob responses keep omitting payload.
func (s *PostgresStore) GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*Job, error) {
	return queryOneTenantRow(ctx, s, tenantID, `
  SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
   progress, step, message, error, error_details, logs_json::text,
   result_json::text, payload_json::text, scheduled_for, started_at, completed_at,
   created_at, updated_at
  FROM jobs WHERE tenant_id = $1 AND id = $2
 `, scanJobWithPayload, jobID)
}

func (s *PostgresStore) GetOriginalRestoreActivation(ctx context.Context, tenantID, stackID, jobID string) (*OriginalRestoreActivation, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	var out *OriginalRestoreActivation
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var job Job
		var admissionJSON, directoryJSON []byte
		err := tx.QueryRowContext(ctx, `SELECT id, tenant_id, COALESCE(stack_id, ''), type,
			jsonb_build_object('`+RestoreActivationAdmissionResultKey+`', result_json -> '`+RestoreActivationAdmissionResultKey+`')::text,
			jsonb_build_object('working_directory', payload_json -> 'working_directory', 'operation', payload_json -> 'operation')::text
			FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND id = $3`, tenantID, stackID, jobID).
			Scan(&job.ID, &job.TenantID, &job.StackID, &job.Type, &admissionJSON, &directoryJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err = decodeObject(admissionJSON, &job.Result); err != nil {
			return err
		}
		if err = decodeObject(directoryJSON, &job.Payload); err != nil {
			return err
		}
		out, err = originalRestoreActivationFromJob(job)
		return err
	})
	return out, err
}

func (s *PostgresStore) ListJobsByTenant(ctx context.Context, tenantID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	// Finished Modern link renewals are left out as in ListJobsByStack: the
	// job list and its ETA samples need the rollouts, not hourly checks.
	return s.listJobs(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1
			AND (type <> 'modern_link_renew' OR state IN ('pending', 'waiting', 'running'))
		ORDER BY created_at DESC
		LIMIT $2
	`, tenantID, limit)
}

func (s *PostgresStore) ListProviderProvisionRecoveryCandidates(
	ctx context.Context,
	tenantID, operationID string,
	limit int,
) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	tenantID = strings.TrimSpace(tenantID)
	operationID = strings.TrimSpace(operationID)
	if tenantID == "" || operationID == "" {
		return nil, fmt.Errorf("controlplane: tenant and provider operation identity required")
	}
	return s.listJobs(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1
			AND type = 'provision'
			AND state = 'pending'
			AND result_json->>'operation_id' = $2
			AND result_json->'job_wait'->>'state' = 'waiting'
			AND result_json->'job_wait'->>'reason' = 'waiting_provider_provision'
		ORDER BY scheduled_for ASC, id ASC
		LIMIT $3
	`, tenantID, operationID, limit)
}

func (s *PostgresStore) ListManagedDestroyRecoveryCandidates(
	ctx context.Context,
	tenantID, markerKey, markerSchema string,
	limit int,
) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	tenantID = strings.TrimSpace(tenantID)
	markerKey = strings.TrimSpace(markerKey)
	markerSchema = strings.TrimSpace(markerSchema)
	if tenantID == "" || markerKey == "" || markerSchema == "" {
		return nil, fmt.Errorf("controlplane: tenant and managed destroy recovery marker required")
	}
	return s.listJobs(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND type = 'destroy' AND state IN ('pending', 'running')
			AND (result_json -> $2::text ->> 'schema') = $3
			AND (result_json -> $2::text ->> 'tenant_id') = $1
			AND (result_json -> $2::text ->> 'stack_id') = stack_id
			AND (state = 'running' OR scheduled_for <= now())
		ORDER BY CASE WHEN state = 'running' THEN updated_at ELSE scheduled_for END ASC, id ASC
		LIMIT $4
	`, tenantID, markerKey, markerSchema, limit)
}

func (s *PostgresStore) ListJobsByStack(ctx context.Context, tenantID, stackID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	// The payload is projected to the target ids only: the operations read
	// needs the one server a job ran on, and a job that failed before its
	// handler recorded a result carries that target only in its payload. The
	// rest of the recovery payload never leaves the store here.
	//
	// A finished Modern link renewal is left out: it runs hourly, its outcome
	// lives in stack_federation_links, and as history it would push the
	// stack's deploys out of every "latest N jobs" window (S7). An active one
	// stays, so the stack fence and the sweeper still see it.
	return queryTenantRows(ctx, s, tenantID, jobsByStackSQL, scanJobWithPayload, stackID, limit)
}

const jobsByStackSQL = `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text,
			jsonb_strip_nulls(jsonb_build_object(
				'server_id', payload_json->'server_id',
				'agent_id', payload_json->'agent_id',
				'runtime_agent_id', payload_json->'runtime_agent_id',
				'node_id', payload_json->'node_id',
				'workers', (
					SELECT jsonb_agg(jsonb_build_object('id', worker->'id', 'server_id', worker->'server_id'))
					FROM jsonb_array_elements(
						CASE WHEN jsonb_typeof(payload_json->'workers') = 'array'
							THEN payload_json->'workers' ELSE '[]'::jsonb END
					) AS worker
				)
			))::text,
			scheduled_for, started_at, completed_at, created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND stack_id = $2
			AND (type <> 'modern_link_renew' OR state IN ('pending', 'waiting', 'running'))
		ORDER BY created_at DESC
		LIMIT $3
	`

func (s *PostgresStore) ListPendingJobs(ctx context.Context, tenantID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.listJobsWithPayload(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, payload_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND state = 'pending' AND scheduled_for <= now()
		ORDER BY priority DESC, created_at ASC
		LIMIT $2
	`, tenantID, limit)
}

// ListPendingNonBackupJobs keeps the hosted HTTP owner from filling its page
// with work assigned to the separate backup process. Native combined-mode
// callers retain ListPendingJobs and its original ordering/recovery contract.
func (s *PostgresStore) ListPendingNonBackupJobs(ctx context.Context, tenantID string, limit int) ([]Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return s.listJobsWithPayload(ctx, tenantID, `SELECT id,tenant_id,instance_id,stack_id,type,state,priority,
  progress,step,message,error,error_details,logs_json::text,result_json::text,payload_json::text,
  scheduled_for,started_at,completed_at,created_at,updated_at FROM jobs
  WHERE tenant_id=$1 AND state='pending' AND type<>'backup' AND scheduled_for<=now()
  ORDER BY priority DESC,created_at ASC LIMIT $2`, tenantID, limit)
}

// ListPendingBackupJobPage reuses the pending jobs authority with a bounded
// keyset, exact purpose and database-clock recovery window. Expired admissions
// are not re-executed; their presence cannot hide a newer eligible backup.
func (s *PostgresStore) ListPendingBackupJobPage(ctx context.Context, tenantID string, after time.Time, afterID string, limit int) ([]Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	var out []Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		out, err = ReadPendingBackupJobPageTx(ctx, tx, tenantID, after, afterID, limit)
		return err
	})
	return out, err
}

// ReadPendingBackupJobPageTx is the same production SQL inside a caller-owned
// scoped transaction (including governed Stage denial/rollback probes).
func ReadPendingBackupJobPageTx(ctx context.Context, tx *sql.Tx, tenantID string, after time.Time, afterID string, limit int) ([]Job, error) {
	if tx == nil || strings.TrimSpace(tenantID) == "" {
		return nil, fmt.Errorf("backup pending page requires its tenant transaction")
	}
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var cursor any
	if !after.IsZero() {
		cursor = after.UTC()
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,tenant_id,instance_id,stack_id,type,state,priority,
  progress,step,message,error,error_details,logs_json::text,result_json::text,payload_json::text,
  scheduled_for,started_at,completed_at,created_at,updated_at FROM jobs
  WHERE tenant_id=$1 AND state='pending' AND type='backup' AND scheduled_for<=now()
   AND created_at>=now()-interval '1 hour'
   AND ($2::timestamptz IS NULL OR (scheduled_for,id)>($2::timestamptz,$3::text))
  ORDER BY scheduled_for ASC,id ASC LIMIT $4`, tenantID, cursor, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		job, err := scanJobWithPayload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

// ListPendingJobTenants pages the secret-free pending-tenant directory. It
// returns tenant IDs only; the job rows themselves are read afterwards inside
// the tenant-scoped RLS boundary.
func (s *PostgresStore) ListPendingJobTenants(ctx context.Context, afterTenantID string, limit int) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("controlplane: pending job tenant limit from 1 to 100 is required")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id FROM public.techstack_list_pending_job_tenants($1,$2)
	`, strings.TrimSpace(afterTenantID), limit)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list pending job tenants: %w", err)
	}
	return scanTenantIDPage(rows, limit)
}

// CompactPendingJobTenant retires the directory entry once the tenant has no
// pending job left, so a completed tenant stops appearing in the scan.
func (s *PostgresStore) CompactPendingJobTenant(ctx context.Context, tenantID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("controlplane: pending job tenant id required")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			SELECT public.techstack_compact_pending_job_tenant($1)
		`, tenantID)
		return err
	})
}

// SetJobPayload replaces the recovery payload of a pending job.
func (s *PostgresStore) SetJobPayload(ctx context.Context, tenantID, jobID string, payload map[string]any) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	jobID = strings.TrimSpace(jobID)
	if tenantID == "" || jobID == "" {
		return fmt.Errorf("controlplane: tenant and job id required")
	}
	if len(payload) == 0 {
		return nil
	}
	if _, reserved := payload[automaticDispatchKey]; reserved {
		return ErrConflict
	}
	payloadJSON, err := marshalObject(payload)
	if err != nil {
		return err
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var stackID string
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(stack_id, '') FROM jobs WHERE tenant_id = $1 AND id = $2
		`, tenantID, jobID).Scan(&stackID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: job %s is missing or no longer pending", ErrConflict, jobID)
			}
			return err
		}
		if err := lockLiveStackTx(ctx, tx, tenantID, stackID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET payload_json = $3::jsonb, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND state = 'pending'
 AND NOT (payload_json ? 'automatic_update_dispatch')
				AND (NOT (result_json ? '`+RestoreActivationAdmissionResultKey+`') OR
					(jsonb_typeof(payload_json -> 'working_directory') = 'string'
					AND payload_json ->> 'working_directory' <> ''
					AND payload_json -> 'working_directory' = $3::jsonb -> 'working_directory'
					AND payload_json -> 'operation' = $3::jsonb -> 'operation'
					AND (NOT ((result_json -> '`+RestoreActivationAdmissionResultKey+`') ? 'working_directory')
						OR result_json #> '{`+RestoreActivationAdmissionResultKey+`,working_directory}' = payload_json -> 'working_directory')))
		`, tenantID, jobID, payloadJSON)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return fmt.Errorf("%w: job %s is missing or no longer pending", ErrConflict, jobID)
		}
		return nil
	})
}

func (s *PostgresStore) StartJob(ctx context.Context, tenantID, jobID string, at time.Time) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	jobID = strings.TrimSpace(jobID)
	if tenantID == "" || jobID == "" {
		return nil, fmt.Errorf("controlplane: tenant and job id required")
	}
	var out *Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var state, stackID, agentID, jobType string
		var payload []byte
		if err := tx.QueryRowContext(ctx, `
			SELECT state, COALESCE(stack_id, ''), COALESCE(payload_json->>'agent_id', ''), type, payload_json::text FROM jobs
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tenantID, jobID).Scan(&state, &stackID, &agentID, &jobType, &payload); err != nil {
			if err == sql.ErrNoRows {
				return ErrNotFound
			}
			return err
		}
		if state != jobStatePending {
			return ErrConflict
		}
		candidate := Job{ID: jobID, StackID: stackID, Type: jobType}
		if json.Unmarshal(payload, &candidate.Payload) != nil {
			return ErrConflict
		}
		targets, err := jobExecutionTargets(candidate)
		if err != nil {
			return err
		}
		if err := lockExecutionTargetsTx(ctx, tx, tenantID, targets); err != nil {
			return err
		}
		if conflictErr := refuseExecutionTargetConflictTx(ctx, tx, tenantID, jobID, unwindExemptRelocationID(candidate), targets, s.backupWorker); conflictErr != nil {
			return conflictErr
		}
		// A claimed reboot or OS update holds the job's resolved agent (or its
		// stack when the job names no agent); the job waits until it settles.
		// The node admission lock serializes this read with a maintenance
		// claim, which checks for pending and running jobs under the same lock.
		for _, target := range targets {
			if err := refuseNodeUnderMaintenanceTx(ctx, tx, tenantID, target.AgentID, target.StackID); err != nil {
				return err
			}
		}
		deadline, err := automaticStartDeadline(ctx, tx, tenantID, candidate)
		if err != nil {
			return err
		}
		// StartJob is the only transition into 'running', so it is the only
		// place an execution lease is issued. The deadline comes from the
		// database clock, never a caller clock, so replicas with skewed clocks
		// cannot shorten or extend another replica's fence.
		job, err := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'running', started_at = $3, updated_at = $3,
				execution_owner_id = NULLIF($4, ''),
				execution_lease_expires_at = clock_timestamp() + interval '`+jobExecutionLeaseTTLInterval+`'
			WHERE tenant_id = $1 AND id = $2 AND state = 'pending'
                AND ($5::timestamptz IS NULL OR $5 > clock_timestamp())
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, tenantID, jobID, at, processExecutionOwnerID, deadline))
		if err == sql.ErrNoRows && deadline != nil {
			// The grant expired while the job was pending. Commit the
			// refusal before reporting lost admission to the local queue.
			page, closeErr := pendingUpdatesTx(ctx, tx, tenantID, "", jobID)
			if closeErr != nil {
				return closeErr
			}
			if page.Expired != 1 {
				return ErrConflict
			}
			return nil
		}
		if err == sql.ErrNoRows {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, ErrConflict
	}
	return out, nil
}

func (s *PostgresStore) CompleteJob(ctx context.Context, tenantID, jobID string, result map[string]any, at time.Time) (*Job, error) {
	resultJSON, err := marshalJobResult(result)
	if err != nil {
		return nil, err
	}
	return s.updateRunningJob(ctx, tenantID, `
		UPDATE jobs
		SET state = 'completed', progress = 100, result_json = `+automaticUpdateResultProjection("type", "payload_json", "result_json", "$3::jsonb")+`,
			completed_at = $4, updated_at = $4,
			execution_owner_id = NULL, execution_lease_expires_at = NULL
		WHERE tenant_id = $1 AND id = $2 AND state = 'running'
			AND NOT (COALESCE(result_json, '{}'::jsonb) ? '`+RestoreActivationAdmissionResultKey+`')
		RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
	`, tenantID, jobID, resultJSON, at)
}

func (s *PostgresStore) FailJob(ctx context.Context, tenantID, jobID string, message, details string, at time.Time) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}
	var out *Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		job, err := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'failed', error = NULLIF($3, ''), error_details = NULLIF($4, ''),
				completed_at = $5, updated_at = $5,
				execution_owner_id = NULL, execution_lease_expires_at = NULL
			WHERE tenant_id = $1 AND id = $2 AND state = 'running'
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
			`, tenantID, jobID, message, details, at))
		if err == sql.ErrNoRows {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		recordFailureOccurrenceTx(ctx, tx, job, failureOccurrenceForStoredJob(job, ""))
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) getJob(ctx context.Context, tenantID, query string, args ...any) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}

	var out *Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		job, err := scanJob(tx.QueryRowContext(ctx, query, args...))
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) listJobs(ctx context.Context, tenantID, query string, args ...any) ([]Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}

	var out []Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			job, err := scanJob(rows)
			if err != nil {
				return err
			}
			out = append(out, *job)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) updateRunningJob(ctx context.Context, tenantID, query string, args ...any) (*Job, error) {
	job, err := s.getJob(ctx, tenantID, query, args...)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrConflict
	}
	return job, err
}

func scanJob(row rowScanner) (*Job, error) {
	return scanJobProjection(row, false)
}

// scanJobWithPayload scans the payload-inclusive projection used by the
// pending-job list and exact internal service recovery; public reads omit it.
func scanJobWithPayload(row rowScanner) (*Job, error) {
	return scanJobProjection(row, true)
}

func scanJobProjection(row rowScanner, includePayload bool) (*Job, error) {
	var job Job
	var instanceID, stackID, step, message, jobError, errorDetails sql.NullString
	var startedAt, completedAt sql.NullTime
	var logsJSON, resultJSON, payloadJSON []byte
	dest := []any{
		&job.ID,
		&job.TenantID,
		&instanceID,
		&stackID,
		&job.Type,
		&job.State,
		&job.Priority,
		&job.Progress,
		&step,
		&message,
		&jobError,
		&errorDetails,
		&logsJSON,
		&resultJSON,
	}
	if includePayload {
		dest = append(dest, &payloadJSON)
	}
	dest = append(dest,
		&job.ScheduledFor,
		&startedAt,
		&completedAt,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	job.InstanceID = instanceID.String
	job.StackID = stackID.String
	job.Step = step.String
	job.Message = message.String
	job.Error = jobError.String
	job.ErrorDetails = errorDetails.String
	if startedAt.Valid {
		job.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}
	if err := decodeArray(logsJSON, &job.Logs); err != nil {
		return nil, err
	}
	if err := decodeObject(resultJSON, &job.Result); err != nil {
		return nil, err
	}
	openJobResult(job.ID, job.Result)
	if includePayload {
		if err := decodeObject(payloadJSON, &job.Payload); err != nil {
			return nil, err
		}
	}
	return &job, nil
}

// listJobsWithPayload mirrors listJobs for the payload-inclusive projection.
func (s *PostgresStore) listJobsWithPayload(ctx context.Context, tenantID, query string, args ...any) ([]Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}

	var out []Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			job, err := scanJobWithPayload(rows)
			if err != nil {
				return err
			}
			out = append(out, *job)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var _ JobStore = (*PostgresStore)(nil)

// The aggregate is over the complete scoped predicate, not a history page.
const unresolvedServiceJobSQL = `
 SELECT COALESCE(min(id), '') FROM jobs
 WHERE tenant_id = $1 AND stack_id = $2 AND id <> $4
 AND ((jsonb_typeof(result_json->'service_action_receipt'->'service_id') = 'string' AND result_json->'service_action_receipt'->>'service_id' = $3)
   OR (jsonb_typeof(payload_json->'service_id') = 'string' AND payload_json->>'service_id' = $3))
 AND (lower(btrim(state)) IN ('pending', 'running', 'waiting') OR result_json->'connector_outcome_unresolved' = 'true'::jsonb
   OR EXISTS (SELECT 1 FROM app_update_policy_claims c
      WHERE c.tenant_id=jobs.tenant_id AND c.id=jobs.id AND c.status IN ('dispatched','outcome_unknown')))
`

func (s *PostgresStore) FindUnresolvedServiceJob(ctx context.Context, tenantID, stackID, serviceID, excludeJobID string) (string, error) {
	if s == nil || s.db == nil {
		return "", fmt.Errorf("controlplane: database not configured")
	}
	if err := serviceJobScope(tenantID, stackID, serviceID); err != nil {
		return "", err
	}
	var id string
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, unresolvedServiceJobSQL, tenantID, stackID, serviceID, excludeJobID).Scan(&id)
	})
	return id, err
}

func (s *PostgresStore) GetServiceOperationJob(ctx context.Context, tenantID, stackID, serviceID, jobID string) (*Job, error) {
	if err := serviceJobScope(tenantID, stackID, serviceID); err != nil {
		return nil, err
	}
	return queryOneTenantRow(ctx, s, tenantID, `
  SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
   progress, step, message, error, error_details, logs_json::text,
   result_json::text, payload_json::text, scheduled_for, started_at, completed_at,
   created_at, updated_at
  FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND id = $4
  AND ((jsonb_typeof(result_json->'service_action_receipt'->'service_id') = 'string' AND result_json->'service_action_receipt'->>'service_id' = $3)
   OR (jsonb_typeof(payload_json->'service_id') = 'string' AND payload_json->>'service_id' = $3))
 `, scanJobWithPayload, stackID, serviceID, jobID)
}
