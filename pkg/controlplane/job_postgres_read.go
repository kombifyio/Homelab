package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"strings"
	"time"
)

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

// FirstSetupApprovalJobs names every job of the stack that carries this
// approval, whatever became of it.
func (s *PostgresStore) FirstSetupApprovalJobs(ctx context.Context, tenantID, stackID, digest string) ([]string, error) {
	return queryTenantRows(ctx, s, tenantID, `
		SELECT id FROM jobs
		WHERE tenant_id = $1 AND stack_id = $2
			AND payload_json #>> '{first_setup_approval,digest}' = $3
	`, func(row rowScanner) (*string, error) {
		var id string
		return &id, row.Scan(&id)
	}, stackID, digest)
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
