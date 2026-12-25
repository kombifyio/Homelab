package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

var _ JobExecutionReclaimStore = (*PostgresStore)(nil)

// reclaimNodeCommandSettleGrace is how long past its own budget a dispatched
// node command of an orphaned job may still report before the job is reclaimed
// anyway: the result grace plus one report round trip of the Guard.
const reclaimNodeCommandSettleGrace = 60 * time.Second

// ListJobExecutionReclaimTenants pages the secret-free wake-up directory. It
// returns tenant IDs only; the job rows themselves are read afterwards inside
// the tenant-scoped RLS boundary.
func (s *PostgresStore) ListJobExecutionReclaimTenants(
	ctx context.Context,
	afterTenantID string,
	limit int,
	leaseCutoff time.Time,
) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("controlplane: job execution reclaim tenant limit from 1 to 100 is required")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id FROM public.techstack_list_job_execution_reclaim_tenants($1,$2,$3)
	`, strings.TrimSpace(afterTenantID), leaseCutoff.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list job execution reclaim tenants: %w", err)
	}
	return scanTenantIDPage(rows, limit)
}

// CompactJobExecutionReclaimTenant recomputes the tenant's wake-up entry from
// its own leased executions and retires the entry once none remain, so a tenant
// with no running work stops appearing in the due directory.
func (s *PostgresStore) CompactJobExecutionReclaimTenant(ctx context.Context, tenantID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("controlplane: job execution reclaim tenant id required")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			SELECT public.techstack_compact_job_execution_reclaim_tenant($1)
		`, tenantID)
		return err
	})
}

// ListExpiredJobExecutionLeases returns the tenant's running jobs whose
// execution lease has lapsed, oldest lease first. Discovery only: the store
// compare-and-set in ReclaimExpiredJobExecution is the authority.
func (s *PostgresStore) ListExpiredJobExecutionLeases(
	ctx context.Context,
	tenantID string,
	expiredBefore time.Time,
	limit int,
) ([]JobExecutionLease, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}
	if limit <= 0 {
		limit = 50
	}
	var out []JobExecutionLease
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			SELECT id, COALESCE(stack_id, ''), type, COALESCE(step, ''),
				COALESCE(execution_owner_id, ''), started_at, updated_at,
				execution_lease_expires_at, result_json::text
			FROM jobs
			WHERE tenant_id = $1 AND state = 'running'
			  AND execution_lease_expires_at IS NOT NULL
			  AND execution_lease_expires_at <= $2
			ORDER BY execution_lease_expires_at ASC, id ASC
			LIMIT $3
		`, tenantID, expiredBefore.UTC(), limit)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			lease := JobExecutionLease{TenantID: tenantID}
			var startedAt sql.NullTime
			var resultJSON []byte
			if scanErr := rows.Scan(
				&lease.JobID, &lease.StackID, &lease.Type, &lease.Step,
				&lease.OwnerID, &startedAt, &lease.UpdatedAt,
				&lease.LeaseExpiresAt, &resultJSON,
			); scanErr != nil {
				return scanErr
			}
			if startedAt.Valid {
				lease.StartedAt = &startedAt.Time
			}
			if decodeErr := decodeObject(resultJSON, &lease.Result); decodeErr != nil {
				return decodeErr
			}
			openJobResult(lease.JobID, lease.Result)
			out = append(out, lease)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("controlplane: list expired job execution leases: %w", err)
	}
	return out, nil
}

// ReclaimExpiredJobExecution terminalizes exactly one running job whose lease
// has expired and releases the per-stack execution claim it was holding.
//
// It never completes a job and never re-dispatches one: the only transition it
// can make is running -> failed, carrying an operator-readable reason. Every
// observed fact from the scan (owner, lease deadline, stack, state) is part of
// the same conditional UPDATE, so an execution that renewed its lease in the
// meantime is refused with ErrConflict rather than stolen.
//
// A job whose mutating StackKits command is still running on its node is not
// orphaned in effect: the Guard executes it durably across a control-plane
// restart and withholds every later mutation on that server until it settles.
// Reclaiming it would tell the owner the stack is free while a retry's first
// command can only queue behind the old one and time out, so the row stays
// running (ErrConflict) until that command reports or outlives its budget.
func (s *PostgresStore) ReclaimExpiredJobExecution(
	ctx context.Context,
	req ReclaimExpiredJobExecutionRequest,
) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req = normalizeReclaimExpiredJobExecutionRequest(req)
	if !validReclaimExpiredJobExecutionRequest(req) {
		return nil, fmt.Errorf("controlplane: exact expired job execution identity required")
	}
	reclaimedAt := req.ReclaimedAt.UTC()
	if reclaimedAt.IsZero() {
		reclaimedAt = time.Now().UTC()
	}

	var out *Job
	err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		if err := reclaimAutomaticUpdate(ctx, tx, &req); err != nil {
			return err
		}
		if relocationReclaim(req.JobType) {
			if err := prepareRelocationReclaimTx(ctx, tx, req); err != nil {
				return err
			}
		}
		patchJSON, err := marshalJobResult(req.ResultPatch)
		if err != nil {
			return err
		}
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'failed', error = $4, error_details = NULLIF($5, ''),
				result_json = `+automaticUpdateResultProjection("type", "payload_json", "result_json", "result_json || $6::jsonb")+`,
				completed_at = $7, updated_at = $7,
				execution_owner_id = NULL, execution_lease_expires_at = NULL
			WHERE tenant_id = $1 AND id = $2 AND stack_id = $3
				AND state = 'running'
				AND execution_lease_expires_at IS NOT NULL
				AND execution_lease_expires_at <= $8
				AND execution_lease_expires_at <= clock_timestamp()
				AND COALESCE(execution_owner_id, '') = $9
				AND (type NOT IN ('workload_relocation', 'workload_relocation_unwind') OR $11::boolean)
				AND NOT EXISTS (
					SELECT 1 FROM typed_agent_commands c
					WHERE c.tenant_id = $1
						AND (c.command_id = $2 OR left(c.command_id, length($2) + 1) = $2 || '-')
						AND c.command_family = 'stackkit' AND c.mutating
						AND c.state = 'dispatched'
						AND c.dispatched_at + make_interval(secs => COALESCE((c.command_json->>'timeoutSeconds')::int, 0) + $10) > now()
				)
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, req.TenantID, req.JobID, req.StackID, req.Error, req.ErrorDetails,
			patchJSON, reclaimedAt, req.LeaseExpiredBefore.UTC(), req.ExpectedOwnerID,
			int(reclaimNodeCommandSettleGrace/time.Second), relocationReclaim(req.JobType)))
		if scanErr == sql.ErrNoRows {
			return ErrConflict
		}
		if scanErr != nil {
			return scanErr
		}
		recordFailureOccurrenceTx(ctx, tx, job, failureOccurrenceForStoredJob(job, req.ReasonCode))
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) ResumeExpiredJobExecution(
	ctx context.Context,
	req ResumeExpiredJobExecutionRequest,
) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req = normalizeResumeExpiredJobExecutionRequest(req)
	if !validResumeExpiredJobExecutionRequest(req) {
		return nil, fmt.Errorf("controlplane: exact resumable job execution identity required")
	}
	resumedAt := req.ResumedAt.UTC()
	if resumedAt.IsZero() {
		resumedAt = time.Now().UTC()
	}
	patchJSON, err := marshalJobResult(req.ResultPatch)
	if err != nil {
		return nil, err
	}
	var out *Job
	err = s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		job, scanErr := scanJob(tx.QueryRowContext(ctx, `
			UPDATE jobs
			SET state = 'pending', scheduled_for = $4, updated_at = $4,
				result_json = COALESCE(result_json, '{}'::jsonb) || $7::jsonb,
				execution_owner_id = NULL, execution_lease_expires_at = NULL,
				completed_at = NULL, error = NULL, error_details = NULL
			WHERE tenant_id = $1 AND id = $2 AND stack_id = $3
				AND state = 'running'
				AND execution_lease_expires_at IS NOT NULL
				AND execution_lease_expires_at <= $5
				AND COALESCE(execution_owner_id, '') = $6
			RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
		`, req.TenantID, req.JobID, req.StackID, resumedAt,
			req.LeaseExpiredBefore.UTC(), req.ExpectedOwnerID, patchJSON))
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
