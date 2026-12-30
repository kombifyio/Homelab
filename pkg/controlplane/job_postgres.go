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
	jobID := strings.TrimSpace(req.ID)
	if tenantID == "" || jobID == "" {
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
		if IsServiceActionReservationID(jobID) {
			if err := LockServiceActionReservationTx(ctx, tx, tenantID, jobID); err != nil {
				return err
			}
			var heldByCard bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM ril_action_cards
					WHERE tenant_id = $1 AND id = $2
				)
			`, tenantID, jobID).Scan(&heldByCard); err != nil {
				return err
			}
			if heldByCard {
				return ErrConflict
			}
		}
		if serviceID != "" {
			if err := LockServiceReservationTx(ctx, tx, tenantID, req.StackID); err != nil {
				return err
			}
			var competing string
			if err := tx.QueryRowContext(ctx, unresolvedServiceJobSQL, tenantID, req.StackID, serviceID, jobID).Scan(&competing); err != nil {
				return err
			}
			if competing != "" {
				return ErrServiceOperationBusy
			}
		}
		if claimErr := claimFirstSetupApprovalTx(ctx, tx, tenantID, req); claimErr != nil {
			return claimErr
		}
		if err := LockLiveStackTx(ctx, tx, tenantID, req.StackID); err != nil {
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
		`, jobID, tenantID, req.InstanceID, req.StackID, req.Type, firstNonEmpty(req.State, jobStatePending),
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

// ServiceActionReservationIDPrefix is the shared tenant/owner/key-derived ID
// prefix reserved exclusively across durable service jobs and governed RIL
// action cards.
const ServiceActionReservationIDPrefix = "job-stackkit-service-"

// IsServiceActionReservationID reports whether id belongs to the shared
// service-action reservation namespace.
func IsServiceActionReservationID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), ServiceActionReservationIDPrefix)
}

// LockServiceActionReservationTx serializes cross-table reservations of a
// shared service-action identity across jobs and ril_action_cards. Acquire it
// before any row locks or stack-level advisory locks inside a READ COMMITTED
// tenant transaction.
func LockServiceActionReservationTx(ctx context.Context, tx *sql.Tx, tenantID, id string) error {
	tenantID = strings.TrimSpace(tenantID)
	id = strings.TrimSpace(id)
	if tx == nil || tenantID == "" || id == "" {
		return fmt.Errorf("controlplane: transaction, tenant and reservation id required")
	}
	key := fmt.Sprintf("service-action-reservation/v1:%d:%s:%s", len(tenantID), tenantID, id)
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key)
	return err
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

// claimFirstSetupApprovalTx lets one job per household approval exist. The lock
// holds until the job row is committed, so of two replicas that both saw the
// approval unused, the second one finds the row of the first.
func claimFirstSetupApprovalTx(ctx context.Context, tx *sql.Tx, tenantID string, req UpsertJobRequest) error {
	digest := firstSetupApprovalDigest(req.Payload)
	if digest == "" {
		return nil
	}
	key := fmt.Sprintf("first-setup-approval:%d:%s%d:%s%s", len(tenantID), tenantID, len(req.StackID), req.StackID, digest)
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); err != nil {
		return err
	}
	var taken bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM jobs
			WHERE tenant_id = $1 AND stack_id = $2 AND id <> $3
				AND payload_json #>> '{first_setup_approval,digest}' = $4
		)
	`, tenantID, req.StackID, req.ID, digest).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrFirstSetupApprovalTaken
	}
	return nil
}

// LockLiveStackTx refuses a job payload write against a soft-deleted stack and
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
func LockLiveStackTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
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
	if !validConsentProjection(req) {
		return nil, ErrConflict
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
				AND NOT (COALESCE(jobs.result_json, '{}'::jsonb) ? '`+ApplicationConsentWithdrawnResultKey+`')
				AND NOT (jobs.result_json ?| `+consentEvidenceSQL+`)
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
