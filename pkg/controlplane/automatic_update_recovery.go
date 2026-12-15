package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The active-claim index catches lost outcome writes even after a tenant
// leaves the pending directory. The directory also covers a pending job
// whose claim has already closed. Only tenant IDs cross this boundary.
func (s *PostgresStore) ListAutomaticUpdateTenants(ctx context.Context, afterTenant string, limit int) ([]string, error) {
	if s == nil || s.db == nil || limit < 1 || limit > 100 {
		return nil, fmt.Errorf("controlplane: invalid application recovery page")
	}
	rows, err := s.db.QueryContext(ctx, `
  (SELECT DISTINCT tenant_id FROM app_update_policy_claims
   WHERE tenant_id > $1 AND status IN ('claimed','dispatched')
   ORDER BY tenant_id LIMIT $2::integer)
  UNION SELECT tenant_id FROM public.techstack_list_pending_job_tenants($1,$2::integer)
  ORDER BY tenant_id LIMIT $2::integer`, afterTenant, limit)
	if err != nil {
		return nil, err
	}
	return scanTenantIDPage(rows, limit)
}

// Expired running work belongs to the lease reclaimer. A terminal job can
// still have an active claim if the process lost its outcome write.
func (s *PostgresStore) ListAutomaticUpdateClaims(ctx context.Context, tenantID, afterID string, limit int) ([]string, error) {
	if s == nil || s.db == nil || tenantID == "" || limit < 1 || limit > 100 {
		return nil, fmt.Errorf("controlplane: invalid application claim page")
	}
	var ids []string
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
   SELECT c.id FROM app_update_policy_claims c
   JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id
   WHERE c.tenant_id=$1 AND c.id>$2
     AND (j.state='pending' OR
       (c.status IN ('claimed','dispatched') AND j.state IN ('completed','failed','canceled','cancelled')))
   ORDER BY c.id LIMIT $3`, tenantID, afterID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

type automaticRecovery struct {
	job      *Job
	status   string
	deadline time.Time
}

// Lock the breaker, claim and job in the same order used at dispatch. Never
// reconstruct authority from the queue, a job ID prefix or a missing command.
func lockAutomaticRecovery(ctx context.Context, tx *sql.Tx, tenantID, id string) (automaticRecovery, error) {
	var a automaticRecovery
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return a, err
	}
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT true FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE`, tenantID).Scan(&present); err != nil {
		return a, err
	}
	var server, workload, oldDigest, indexDigest string
	if err := tx.QueryRowContext(ctx, `
   SELECT status,execute_before,server_id,workload_ref,expected_old_platform_manifest_digest,target_index_digest
   FROM app_update_policy_claims WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenantID, id).
		Scan(&a.status, &a.deadline, &server, &workload, &oldDigest, &indexDigest); err != nil {
		return a, err
	}
	j, err := scanJobWithPayload(tx.QueryRowContext(ctx, `
   SELECT id,tenant_id,instance_id,stack_id,type,state,priority,progress,step,message,error,error_details,
    logs_json::text,result_json::text,payload_json::text,scheduled_for,started_at,completed_at,created_at,updated_at
   FROM jobs WHERE tenant_id=$1 AND id=$2 AND type='stackkit_lifecycle' FOR UPDATE`, tenantID, id))
	if err != nil {
		return a, err
	}
	p := j.Payload
	if j.StackID == "" || p["operation"] != "application_update" || p["tenant_id"] != tenantID ||
		p["automatic_policy_authorized"] != true || p["owner_approved"] != false ||
		p["automatic_policy_claim_id"] != id || p["durable_job_id"] != id ||
		p["managed_runtime_server_id"] != server || p["workload_ref"] != workload ||
		p["application_digest"] != indexDigest || p["expected_old_platform_manifest_digest"] != oldDigest ||
		p["automatic_execute_before"] != a.deadline.UTC().Format(time.RFC3339) {
		return a, fmt.Errorf("controlplane: application recovery identity mismatch")
	}
	a.job = j
	return a, nil
}

// A dispatch is a point of no return. Even if the worker died before sending,
// a missing receipt cannot distinguish that case from an applied update.
func (a automaticRecovery) interrupt(ctx context.Context, tx *sql.Tx, reason string) (string, error) {
	status := "refused"
	if a.status == "dispatched" {
		status, reason = "outcome_unknown", "node_outcome_unknown"
		if _, err := tx.ExecContext(ctx, `
   UPDATE app_update_tenant_breakers SET tripped=true,reason=$2,updated_at=clock_timestamp()
   WHERE tenant_id=$1`, a.job.TenantID, reason); err != nil {
			return "", err
		}
	} else if a.status != "claimed" {
		return a.status, nil
	}
	_, err := tx.ExecContext(ctx, `
  UPDATE app_update_policy_claims SET status=$3,reason=$4,updated_at=clock_timestamp()
  WHERE tenant_id=$1 AND id=$2`, a.job.TenantID, a.job.ID, status, reason)
	return status, err
}

// RecoverAutomaticUpdate returns a pending job for a queue wake only. The
// scheduler's policy decision is never refreshed or extended here.
func (s *PostgresStore) RecoverAutomaticUpdate(ctx context.Context, tenantID, id string) (*Job, error) {
	if s == nil || s.db == nil || tenantID == "" || id == "" {
		return nil, ErrNotFound
	}
	var pending *Job
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		a, err := lockAutomaticRecovery(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		j := a.job
		switch j.State {
		case jobStateRunning, jobStateWaiting:
			return nil
		case jobStateCompleted, jobStateFailed, jobStateCanceled, jobStateCancelled:
			_, err := a.interrupt(ctx, tx, "job_closed_before_dispatch")
			return err
		case jobStatePending:
			if a.status != "claimed" {
				// A dispatched claim never becomes eligible for another wake,
				// even if a stale queue snapshot put its job back in pending.
				return a.closePending(ctx, tx, "automatic_update_already_settled")
			}
		default:
			return ErrConflict
		}
		var now time.Time
		var superseded bool
		if err := tx.QueryRowContext(ctx, `
   SELECT clock_timestamp(), EXISTS (SELECT 1 FROM jobs WHERE tenant_id=$1 AND stack_id=$2 AND created_at>$3 AND id<>$4)`,
			tenantID, j.StackID, j.CreatedAt, id).Scan(&now, &superseded); err != nil {
			return err
		}
		if !superseded && now.Before(a.deadline) && !j.CreatedAt.Before(now.Add(-time.Hour)) {
			if !j.ScheduledFor.After(now) {
				pending = j
			}
			return nil
		}
		reason := "automatic_update_expired"
		if superseded {
			reason = "automatic_update_superseded"
		} else if now.Before(a.deadline) {
			reason = "automatic_update_recovery_window_elapsed"
		}
		return a.closePending(ctx, tx, reason)
	})
	if err != nil {
		return nil, err
	}
	return pending, nil
}

func (a automaticRecovery) closePending(ctx context.Context, tx *sql.Tx, reason string) error {
	status, err := a.interrupt(ctx, tx, reason)
	if err != nil {
		return err
	}
	if status == "outcome_unknown" {
		status, reason = "unresolved", "node_outcome_unknown"
	}
	_, err = tx.ExecContext(ctx, `
   UPDATE jobs SET state='failed',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
    error='Automatic update job closed without a new dispatch',
    result_json=COALESCE(result_json,'{}'::jsonb)||jsonb_build_object('application_update_outcome',
      jsonb_build_object('result',$3::text,'reason_code',$4::text))
   WHERE tenant_id=$1 AND id=$2 AND state='pending'`, a.job.TenantID, a.job.ID, status, reason)
	return err
}

// This runs inside the existing expired-execution transaction. A renewed
// lease, competing reclaimer or live node command rolls back every change.
func reclaimAutomaticUpdate(ctx context.Context, tx *sql.Tx, req *ReclaimExpiredJobExecutionRequest) error {
	var automatic bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs
  WHERE tenant_id=$1 AND id=$2 AND type='stackkit_lifecycle'
   AND payload_json->'automatic_policy_authorized'='true'::jsonb)`, req.TenantID, req.JobID).Scan(&automatic)
	if err != nil || !automatic {
		return err
	}
	a, err := lockAutomaticRecovery(ctx, tx, req.TenantID, req.JobID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if a.job.State != jobStateRunning || a.job.StackID != req.StackID {
		return ErrConflict
	}
	status, err := a.interrupt(ctx, tx, "job_interrupted_before_dispatch")
	if err != nil {
		return err
	}
	var code, guidance string
	switch status {
	case "outcome_unknown":
		status, code = "unresolved", "node_outcome_unknown"
		guidance = "The node may have applied the update. Verify its outcome before allowing another operation."
	case "refused":
		code = "action_refused"
		guidance = "No application update was authorized to run. The next eligible window requires a fresh decision."
	default:
		// A verified terminal outcome always wins over a late job timeout.
		return nil
	}
	req.ResultPatch = cloneMap(req.ResultPatch)
	if req.ResultPatch == nil {
		req.ResultPatch = map[string]any{}
	}
	req.ResultPatch["application_update_outcome"] = map[string]any{"result": status, "reason_code": code}
	if prior, ok := req.ResultPatch["job_execution_reclaim"].(map[string]any); ok {
		record := cloneMap(prior)
		record["retryable"], record["user_guidance"] = false, guidance
		req.ResultPatch["job_execution_reclaim"] = record
	}
	req.Error = "Automatic application update interrupted"
	req.ErrorDetails = guidance
	return nil
}
