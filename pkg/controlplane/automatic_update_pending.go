package controlplane

import (
	"context"
	"database/sql"
	"time"
)

// Both the sweeper and lease admission must see the same unstarted job and
// claim. This join never makes an existing command resumable.
const pendingUpdateJoin = `
   FROM app_update_policy_claims c
   JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id
   WHERE c.tenant_id=$1 AND c.status='claimed' AND c.id>$2
    AND j.state='pending'
    AND j.started_at IS NULL AND j.completed_at IS NULL
    AND j.execution_owner_id IS NULL AND j.execution_lease_expires_at IS NULL
    AND j.type='stackkit_lifecycle' AND j.payload_json->>'operation'='application_update'
    AND j.payload_json->>'tenant_id'=c.tenant_id
    AND j.payload_json->>'managed_runtime_server_id'=c.server_id
    AND j.payload_json->>'workload_ref'=c.workload_ref
    AND j.payload_json->>'durable_job_id'=c.id
    AND j.payload_json->>'automatic_policy_claim_id'=c.id
    AND j.payload_json->'automatic_policy_authorized'='true'::jsonb
    AND j.payload_json->'owner_approved'='false'::jsonb`

const pendingUpdatePageSize = 16

type PendingUpdatePage struct {
	Jobs    []string
	NextID  string
	Expired int
}

// ReadPendingUpdatesTx uses the same scoped transaction for reading and
// retiring expired pairs. Lock contention just leaves work for another tick.
func ReadPendingUpdatesTx(ctx context.Context, tx *sql.Tx, tenant, after string) (PendingUpdatePage, error) {
	return pendingUpdatesTx(ctx, tx, tenant, after, "")
}

func pendingUpdatesTx(ctx context.Context, tx *sql.Tx, tenant, after, exact string) (PendingUpdatePage, error) {
	rows, err := tx.QueryContext(ctx, `
 WITH due AS MATERIALIZED (
   SELECT c.id,c.execute_before<=statement_timestamp() AS expired
`+pendingUpdateJoin+`
    AND (j.scheduled_for<=statement_timestamp() OR c.execute_before<=statement_timestamp())
    AND ($4::text='' OR c.id=$4)
   ORDER BY c.id LIMIT $3 FOR UPDATE OF j,c SKIP LOCKED
 ), closed AS (
   UPDATE jobs j SET state='failed', completed_at=statement_timestamp(),updated_at=statement_timestamp(),
    step='Automatic update expired',message='The update deadline passed before execution.',
    error='automatic_update_expired_before_start'
   FROM due WHERE due.expired AND j.tenant_id=$1 AND j.id=due.id
   RETURNING j.id
 ), refused AS (
   UPDATE app_update_policy_claims c SET status='refused',reason='expired_before_start',updated_at=statement_timestamp()
   FROM closed WHERE c.tenant_id=$1 AND c.id=closed.id RETURNING c.id
 )
 SELECT due.id,due.expired,refused.id IS NOT NULL FROM due LEFT JOIN refused USING(id) ORDER BY due.id`, tenant, after, pendingUpdatePageSize, exact)
	if err != nil {
		return PendingUpdatePage{}, err
	}
	defer rows.Close()
	var page PendingUpdatePage
	var last string
	for rows.Next() {
		var expired, closed bool
		if err := rows.Scan(&last, &expired, &closed); err != nil {
			return PendingUpdatePage{}, err
		}
		if closed != expired {
			return PendingUpdatePage{}, ErrConflict
		}
		if expired {
			page.Expired++
		} else {
			page.Jobs = append(page.Jobs, last)
		}
	}
	if err := rows.Err(); err != nil {
		return PendingUpdatePage{}, err
	}

	if page.Expired+len(page.Jobs) == pendingUpdatePageSize {
		page.NextID = last
	}
	return page, nil
}

// StartJob already holds the pending job. Skip a contended claim instead of
// waiting in the opposite order to dispatch. The final UPDATE, after all
// target and maintenance waits, compares this deadline to the database clock.
func automaticStartDeadline(ctx context.Context, tx *sql.Tx, tenant string, job Job) (*time.Time, error) {
	if job.Type != "stackkit_lifecycle" {
		return nil, nil
	}
	p := job.Payload
	if _, present := p["automatic_policy_claim_id"]; !present && p["automatic_policy_authorized"] != true {
		return nil, nil
	}
	var deadline time.Time
	err := tx.QueryRowContext(ctx, `SELECT c.execute_before`+pendingUpdateJoin+`
       AND c.id=$3 FOR UPDATE OF c SKIP LOCKED`, tenant, "", job.ID).Scan(&deadline)
	if err == sql.ErrNoRows {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if p["automatic_execute_before"] != deadline.UTC().Format(time.RFC3339) {
		return nil, ErrConflict
	}
	return &deadline, nil
}
