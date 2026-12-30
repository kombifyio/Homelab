package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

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
		if err := LockLiveStackTx(ctx, tx, tenantID, stackID); err != nil {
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
	return s.startJob(ctx, tenantID, jobID, at, nil)
}

func (s *PostgresStore) StartKnownJob(ctx context.Context, tenantID, jobID string, at time.Time, known *time.Time) (*Job, error) {
	return s.startJob(ctx, tenantID, jobID, at, func(last *time.Time) bool { return sameOptionalTime(last, known) })
}

func (s *PostgresStore) startJob(ctx context.Context, tenantID, jobID string, at time.Time, knows func(*time.Time) bool) (*Job, error) {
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
		var last sql.NullTime
		var withdrawn bool
		if err := tx.QueryRowContext(ctx, `
			SELECT state, COALESCE(stack_id, ''), COALESCE(payload_json->>'agent_id', ''), type, payload_json::text,
				started_at, COALESCE(result_json, '{}'::jsonb) ? '`+ApplicationConsentWithdrawnResultKey+`' FROM jobs
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tenantID, jobID).Scan(&state, &stackID, &agentID, &jobType, &payload, &last, &withdrawn); err != nil {
			if err == sql.ErrNoRows {
				return ErrNotFound
			}
			return err
		}
		if state != jobStatePending || withdrawn || (knows != nil && !knows(nullTimePointer(last))) {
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
