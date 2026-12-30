package controlplane

import (
	"context"
	"math"
)

// LatestStackJobReader reads the newest job of one type of a stack with its
// payload. It filters by type before the limit, so newer jobs of other types
// (backups, drift checks, service operations) cannot hide it.
type LatestStackJobReader interface {
	LatestStackJobOfType(ctx context.Context, tenantID, stackID, jobType string) (*Job, error)
}

func (s *MemoryStore) LatestStackJobOfType(_ context.Context, tenantID, stackID, jobType string) (*Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var latest *Job
	for _, job := range s.jobs {
		if job.TenantID != tenantID || job.StackID != stackID || job.Type != jobType {
			continue
		}
		if latest == nil || job.CreatedAt.After(latest.CreatedAt) ||
			(job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID) {
			latest = cloneJob(job)
		}
	}
	if latest == nil {
		return nil, ErrNotFound
	}
	return latest, nil
}

func (s *PostgresStore) LatestStackJobOfType(ctx context.Context, tenantID, stackID, jobType string) (*Job, error) {
	return queryOneTenantRow(ctx, s, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, payload_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND stack_id = $2 AND type = $3
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, scanJobWithPayload, stackID, jobType)
}

// ServiceActionReader finds the last attempt at one exact admitted intent.
// The digest is shared by its attempts, even if a result update lost the
// service receipt. Never infer absence from a page of unrelated history.
type ServiceActionReader interface {
	LatestServiceAction(ctx context.Context, tenantID, stackID, serviceID, digest string) (*Job, error)
}

// ServiceActionAttempt reads both the in-memory integer and its JSON
// projection. An initial reservation has no continuation number.
func ServiceActionAttempt(job *Job) (int32, error) {
	raw, found := job.Payload["service_action_attempt"]
	if !found {
		return 0, nil
	}
	var n float64
	switch v := raw.(type) {
	case int32:
		n = float64(v)
	case float64:
		n = v
	default:
		return 0, ErrConflict
	}
	if n < 0 || n > math.MaxInt32 || n != math.Trunc(n) {
		return 0, ErrConflict
	}
	return int32(n), nil
}

func (s *MemoryStore) LatestServiceAction(_ context.Context, tenantID, stackID, serviceID, digest string) (*Job, error) {
	if serviceJobScope(tenantID, stackID, serviceID) != nil || digest == "" {
		return nil, ErrConflict
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var latest *Job
	var lastAttempt int32
	for _, job := range s.jobs {
		if job.TenantID != tenantID || job.StackID != stackID || job.Payload["service_id"] != serviceID ||
			job.Payload["service_action_digest"] != digest {
			continue
		}
		attempt, err := ServiceActionAttempt(&job)
		if err != nil {
			return nil, err
		}
		if latest == nil || attempt > lastAttempt || (attempt == lastAttempt &&
			(job.CreatedAt.After(latest.CreatedAt) || (job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID))) {
			latest = cloneJob(job)
			lastAttempt = attempt
		}
	}
	if latest == nil {
		return nil, ErrNotFound
	}
	return latest, nil
}

func (s *PostgresStore) LatestServiceAction(ctx context.Context, tenantID, stackID, serviceID, digest string) (*Job, error) {
	if serviceJobScope(tenantID, stackID, serviceID) != nil || digest == "" {
		return nil, ErrConflict
	}
	// Sort malformed attempts first so the same validation as the memory
	// store refuses the entire history. A missing field is the initial job.
	latest, err := queryOneTenantRow(ctx, s, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, payload_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND stack_id = $2 AND payload_json->>'service_id' = $3
			AND payload_json->>'service_action_digest' = $4
		ORDER BY CASE
			WHEN payload_json->'service_action_attempt' IS NULL THEN 0
			WHEN (payload_json->'service_action_attempt')::text ~ '^[0-9]{1,10}([.]0+)?$'
				THEN (payload_json->>'service_action_attempt')::numeric
		END DESC NULLS FIRST,
			created_at DESC, id DESC
		LIMIT 1
	`, scanJobWithPayload, stackID, serviceID, digest)
	if err != nil {
		return nil, err
	}
	if _, err := ServiceActionAttempt(latest); err != nil {
		return nil, err
	}
	return latest, nil
}
