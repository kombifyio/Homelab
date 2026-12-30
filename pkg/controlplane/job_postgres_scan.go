package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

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
