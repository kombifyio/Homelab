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

// PendingConsentWithdrawalKind identifies the exact consent-gated job class a
// cross-replica pending withdrawal may cancel.
type PendingConsentWithdrawalKind string

const (
	// PendingConsentWithdrawalApplicationAdoption withdraws one pending
	// in-place application adoption execution job bound to tenant, owner,
	// stack, service, and plan.
	PendingConsentWithdrawalApplicationAdoption PendingConsentWithdrawalKind = "application_adoption"
	// PendingConsentWithdrawalFirstSetup withdraws one pending approved
	// first-setup deploy job bound to tenant, owner, and stack, releasing the
	// interrupted stack status in the same transaction.
	PendingConsentWithdrawalFirstSetup PendingConsentWithdrawalKind = "first_setup"
)

// Durable job result keys that indicate a consent-gated operation may already
// have sent a command to a server or recorded server evidence.
const (
	ApplicationConsentUsedResultKey       = "application_consent_used_at"
	ContainerRuntimeApprovalUsedResultKey = "container_runtime_approval_used_at"
	ContainerRuntimePreparedResultKey     = "container_runtime_prepared_at"
	ContainerRuntimeReceiptsResultKey     = "container_runtime_receipts"
	ApplicationResultProofResultKey       = "application_result_proof"
)

const (
	jobTypeStackKitLifecycle       = "stackkit_lifecycle"
	operationApplicationAdopt      = "application_adopt"
	firstSetupApprovalPayloadField = "first_setup_approval"
)

// WithdrawPendingConsentJobRequest names one exact pending consent-gated job
// to cancel when no local queue holds it. Every scope, kind, and consent field
// is compared atomically inside the same update; any unmet precondition returns
// ErrConflict without modifying the row.
type WithdrawPendingConsentJobRequest struct {
	Kind        PendingConsentWithdrawalKind
	TenantID    string
	OwnerID     string
	StackID     string
	JobID       string
	ServiceID   string
	PlanID      string
	Reason      string
	WithdrawnAt time.Time
}

// PendingConsentJobWithdrawer atomically cancels one unleased pending
// consent-gated job whose consent has neither been spent nor already withdrawn.
type PendingConsentJobWithdrawer interface {
	WithdrawPendingConsentJob(ctx context.Context, req WithdrawPendingConsentJobRequest) (*Job, error)
}

var (
	_ PendingConsentJobWithdrawer = (*PostgresStore)(nil)
	_ PendingConsentJobWithdrawer = (*MemoryStore)(nil)
)

func normalizeWithdrawPendingConsentJobRequest(req WithdrawPendingConsentJobRequest) WithdrawPendingConsentJobRequest {
	req.Kind = PendingConsentWithdrawalKind(strings.TrimSpace(string(req.Kind)))
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.StackID = strings.TrimSpace(req.StackID)
	req.JobID = strings.TrimSpace(req.JobID)
	req.ServiceID = strings.TrimSpace(req.ServiceID)
	req.PlanID = strings.TrimSpace(req.PlanID)
	req.Reason = strings.TrimSpace(req.Reason)
	return req
}

func validWithdrawPendingConsentJobRequest(req WithdrawPendingConsentJobRequest) bool {
	if req.TenantID == "" || req.OwnerID == "" || req.StackID == "" || req.JobID == "" || req.Reason == "" {
		return false
	}
	switch req.Kind {
	case PendingConsentWithdrawalApplicationAdoption:
		return req.ServiceID != "" && req.PlanID != ""
	case PendingConsentWithdrawalFirstSetup:
		return req.ServiceID == "" && req.PlanID == ""
	default:
		return false
	}
}

const consentEvidenceSQL = `ARRAY[
	'` + ApplicationConsentUsedResultKey + `', '` + ContainerRuntimeApprovalUsedResultKey + `',
	'` + ContainerRuntimePreparedResultKey + `', '` + ContainerRuntimeReceiptsResultKey + `', '` + ApplicationResultProofResultKey + `'
]`

const withdrawPendingConsentBaseSQL = `
	UPDATE jobs
	SET state = 'cancelled',
		error = $4,
		error_details = NULL,
		completed_at = $5,
		updated_at = $5,
		result_json = (COALESCE(result_json, '{}'::jsonb) - '` + jobWaitResultKey + `') ||
			jsonb_build_object('` + ApplicationConsentWithdrawnResultKey + `', $6::text),
		execution_owner_id = NULL,
		execution_lease_expires_at = NULL
	WHERE tenant_id = $1
		AND stack_id = $2
		AND id = $3
		AND state = 'pending'
		AND completed_at IS NULL
		AND jsonb_typeof(COALESCE(result_json, '{}'::jsonb)) = 'object'
		AND payload_json->'owner_id' = to_jsonb($7::text)
		AND (
			(COALESCE(execution_owner_id, '') = '' AND execution_lease_expires_at IS NULL)
			OR (execution_lease_expires_at IS NOT NULL AND execution_lease_expires_at <= clock_timestamp())
		)
		AND NOT (COALESCE(result_json, '{}'::jsonb) ? '` + ApplicationConsentWithdrawnResultKey + `')
		AND NOT (result_json ?| ` + consentEvidenceSQL + `)
`

const withdrawPendingConsentReturningSQL = `
	RETURNING id, tenant_id, instance_id, stack_id, type, state, priority,
		progress, step, message, error, error_details, logs_json::text,
		result_json::text, scheduled_for, started_at, completed_at,
		created_at, updated_at
`

const withdrawPendingAdoptionSQL = withdrawPendingConsentBaseSQL + `
		AND type = '` + jobTypeStackKitLifecycle + `'
		AND payload_json @> jsonb_build_object(
			'operation', '` + operationApplicationAdopt + `',
			'service_id', $8::text,
			'application_binding', jsonb_build_object(
				'plan_job_id', $9::text,
				'consent', jsonb_build_object(
					'household_id', $1::text, 'decided_by', $7::text,
					'service_id', $8::text, 'plan_id', $9::text)))
		AND result_json->'service_action_receipt' @> jsonb_build_object(
			'service_id', $8::text, 'action', '` + operationApplicationAdopt + `')
` + withdrawPendingConsentReturningSQL

const withdrawPendingFirstSetupSQL = withdrawPendingConsentBaseSQL + `
		AND type = '` + jobTypeDeploy + `'
		AND payload_json->'` + firstSetupApprovalPayloadField + `' @> jsonb_build_object(
			'household_id', $1::text, 'decided_by', $7::text, 'stack_id', $2::text)
		AND jsonb_typeof(payload_json->'` + firstSetupApprovalPayloadField + `'->'digest') = 'string'
		AND payload_json->'` + firstSetupApprovalPayloadField + `'->>'digest' ~ '[^[:space:]]'
` + withdrawPendingConsentReturningSQL

// WithdrawPendingConsentJob atomically withdraws one exact unleased pending
// adoption or first-setup job under the current owner's stack lock. An
// interrupted first setup releases provisioning in the same transaction.
func (s *PostgresStore) WithdrawPendingConsentJob(
	ctx context.Context,
	req WithdrawPendingConsentJobRequest,
) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req = normalizeWithdrawPendingConsentJobRequest(req)
	if !validWithdrawPendingConsentJobRequest(req) {
		return nil, fmt.Errorf("controlplane: exact pending consent withdrawal identity required")
	}
	withdrawnAt := req.WithdrawnAt.UTC()
	if withdrawnAt.IsZero() {
		withdrawnAt = time.Now().UTC()
	}
	stamp := withdrawnAt.Format(time.RFC3339Nano)

	var out *Job
	err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		owner, live, err := lockStackForJobReleaseTx(ctx, tx, req.TenantID, req.StackID)
		if err != nil {
			return err
		}
		if !live || owner != req.OwnerID {
			return ErrConflict
		}
		var row *sql.Row
		switch req.Kind {
		case PendingConsentWithdrawalApplicationAdoption:
			row = tx.QueryRowContext(
				ctx,
				withdrawPendingAdoptionSQL,
				req.TenantID,
				req.StackID,
				req.JobID,
				req.Reason,
				withdrawnAt,
				stamp,
				req.OwnerID,
				req.ServiceID,
				req.PlanID,
			)
		case PendingConsentWithdrawalFirstSetup:
			row = tx.QueryRowContext(
				ctx,
				withdrawPendingFirstSetupSQL,
				req.TenantID,
				req.StackID,
				req.JobID,
				req.Reason,
				withdrawnAt,
				stamp,
				req.OwnerID,
			)
		default:
			return fmt.Errorf("controlplane: unsupported pending consent withdrawal kind %q", req.Kind)
		}
		job, scanErr := scanJob(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrConflict
		}
		if scanErr != nil {
			return scanErr
		}
		if req.Kind == PendingConsentWithdrawalFirstSetup {
			if err := releaseInterruptedStackTx(ctx, tx, req.TenantID, job.StackID, job.ID); err != nil {
				return err
			}
		}
		out = job
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// WithdrawPendingConsentJob is the in-memory store's atomic compare-and-set
// equivalent for cross-replica pending consent withdrawal.
func (s *MemoryStore) WithdrawPendingConsentJob(
	_ context.Context,
	req WithdrawPendingConsentJobRequest,
) (*Job, error) {
	req = normalizeWithdrawPendingConsentJobRequest(req)
	if !validWithdrawPendingConsentJobRequest(req) {
		return nil, fmt.Errorf("controlplane: exact pending consent withdrawal identity required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stack, ok := s.stacks[req.StackID]
	if !ok || stack.TenantID != req.TenantID || stack.DeletedAt != nil || stack.OwnerSubjectID != req.OwnerID {
		return nil, ErrConflict
	}
	job, ok := s.jobs[req.JobID]
	if !ok || job.TenantID != req.TenantID || job.StackID != req.StackID ||
		job.State != jobStatePending || job.CompletedAt != nil {
		return nil, ErrConflict
	}
	now := s.now()
	if lease, held := s.jobLeases[job.ID]; held && (lease.ExpiresAt.IsZero() || lease.ExpiresAt.After(now)) {
		return nil, ErrConflict
	}
	if consentDecisionRecorded(job.Result) || !memoryPendingConsentJobMatches(job, req) {
		return nil, ErrConflict
	}

	withdrawnAt := req.WithdrawnAt.UTC()
	if withdrawnAt.IsZero() {
		withdrawnAt = now
	}
	job.State = jobStateCancelled
	job.Error = req.Reason
	job.ErrorDetails = ""
	job.CompletedAt = &withdrawnAt
	job.UpdatedAt = withdrawnAt
	job.Result = cloneMap(job.Result)
	delete(job.Result, jobWaitResultKey)
	job.Result[ApplicationConsentWithdrawnResultKey] = withdrawnAt.Format(time.RFC3339Nano)
	s.jobs[job.ID] = job
	s.releaseJobExecutionLeaseLocked(job.ID)
	if req.Kind == PendingConsentWithdrawalFirstSetup {
		s.releaseInterruptedStackLocked(job.TenantID, job.StackID, job.ID)
	}
	return cloneJob(job), nil
}

var consentEvidenceKeys = [...]string{
	ApplicationConsentUsedResultKey, ContainerRuntimeApprovalUsedResultKey,
	ContainerRuntimePreparedResultKey, ContainerRuntimeReceiptsResultKey, ApplicationResultProofResultKey,
}

// ConsentExecutionRecorded prevents a withdrawal even when evidence is
// incomplete. A key with a malformed or null value cannot prove a safe stop.
func ConsentExecutionRecorded(result map[string]any) bool {
	for _, key := range consentEvidenceKeys {
		if _, exists := result[key]; exists {
			return true
		}
	}
	return false
}

func consentDecisionRecorded(result map[string]any) bool {
	_, withdrawn := result[ApplicationConsentWithdrawnResultKey]
	return withdrawn || ConsentExecutionRecorded(result)
}

func validConsentProjection(job UpsertJobRequest) bool {
	_, withdrawn := job.Result[ApplicationConsentWithdrawnResultKey]
	return !withdrawn || ((job.State == jobStateCancelled || job.State == jobStateCanceled) && !ConsentExecutionRecorded(job.Result))
}

// Evidence belongs to the execution, not to the last progress report. Receipts
// can grow as additional servers answer. A stale report cannot erase one.
func retainConsentEvidence(stored, result map[string]any) {
	for _, key := range consentEvidenceKeys {
		previous, found := stored[key]
		if !found {
			continue
		}
		if key == ContainerRuntimeReceiptsResultKey {
			old, ok := previous.(map[string]any)
			added, more := result[key].(map[string]any)
			if ok && more {
				merged := cloneMap(added)
				for id, receipt := range old {
					merged[id] = receipt
				}
				previous = merged
			}
		}
		result[key] = previous
	}
}

func memoryPendingConsentJobMatches(job Job, req WithdrawPendingConsentJobRequest) bool {
	if memoryJobResultString(job.Payload["owner_id"]) != req.OwnerID {
		return false
	}
	switch req.Kind {
	case PendingConsentWithdrawalApplicationAdoption:
		if job.Type != jobTypeStackKitLifecycle ||
			memoryJobResultString(job.Payload["operation"]) != operationApplicationAdopt ||
			memoryJobResultString(job.Payload["service_id"]) != req.ServiceID {
			return false
		}
		receipt, ok := job.Result["service_action_receipt"].(map[string]any)
		if !ok || memoryJobResultString(receipt["service_id"]) != req.ServiceID ||
			memoryJobResultString(receipt["action"]) != operationApplicationAdopt {
			return false
		}
		var binding struct {
			PlanJobID string `json:"plan_job_id"`
			Consent   *struct {
				HouseholdID string `json:"household_id"`
				DecidedBy   string `json:"decided_by"`
				ServiceID   string `json:"service_id"`
				PlanJobID   string `json:"plan_id"`
			} `json:"consent"`
		}
		if !decodeMemoryJobField(job.Payload["application_binding"], &binding) {
			return false
		}
		return binding.PlanJobID == req.PlanID &&
			binding.Consent != nil &&
			binding.Consent.HouseholdID == req.TenantID &&
			binding.Consent.DecidedBy == req.OwnerID &&
			binding.Consent.ServiceID == req.ServiceID &&
			binding.Consent.PlanJobID == req.PlanID
	case PendingConsentWithdrawalFirstSetup:
		if job.Type != jobTypeDeploy {
			return false
		}
		var approval struct {
			HouseholdID string `json:"household_id"`
			DecidedBy   string `json:"decided_by"`
			StackID     string `json:"stack_id"`
			Digest      string `json:"digest"`
		}
		if !decodeMemoryJobField(job.Payload[firstSetupApprovalPayloadField], &approval) {
			return false
		}
		return approval.HouseholdID == req.TenantID &&
			approval.DecidedBy == req.OwnerID &&
			approval.StackID == req.StackID &&
			strings.TrimSpace(approval.Digest) != ""
	default:
		return false
	}
}

func decodeMemoryJobField(raw any, dst any) bool {
	if raw == nil {
		return false
	}
	encoded, err := json.Marshal(raw)
	if err != nil || len(encoded) == 0 || encoded[0] != '{' {
		return false
	}
	return json.Unmarshal(encoded, dst) == nil
}
