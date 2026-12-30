package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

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
	if !restoreDenialMatchesExecution(syncReq) || !validConsentProjection(req) {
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
		var releaseStack bool
		if syncReq.ReleaseStack {
			var lockErr error
			_, releaseStack, lockErr = lockStackForJobReleaseTx(ctx, tx, tenantID, strings.TrimSpace(req.StackID))
			if lockErr != nil {
				return lockErr
			}
		}
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET instance_id = COALESCE(NULLIF($3, ''), instance_id),
				type = $5, state = $6, priority = $7, progress = $8,
				step = NULLIF($9, ''), message = NULLIF($10, ''),
				error = NULLIF($11, ''), error_details = NULLIF($12, ''),
				logs_json = $13::jsonb, result_json = `+automaticUpdateResultProjection("type", "payload_json", "result_json", "$14::jsonb")+` ||
					CASE WHEN result_json ?| `+consentEvidenceSQL+` THEN
						(SELECT jsonb_object_agg(k, CASE WHEN k = '`+ContainerRuntimeReceiptsResultKey+`'
							AND jsonb_typeof(result_json->k) = 'object'
							AND jsonb_typeof($14::jsonb->k) = 'object'
							THEN ($14::jsonb->k) || (result_json->k) ELSE result_json->k END)
						 FROM unnest(`+consentEvidenceSQL+`) k WHERE result_json ? k)
					ELSE '{}'::jsonb END ||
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
				AND NOT (result_json ? '`+ApplicationConsentWithdrawnResultKey+`')
				AND NOT ($14::jsonb ? '`+ApplicationConsentWithdrawnResultKey+`' AND result_json ?| `+consentEvidenceSQL+`)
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
		if releaseStack {
			return releaseInterruptedStackTx(ctx, tx, tenantID, job.StackID, job.ID)
		}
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
