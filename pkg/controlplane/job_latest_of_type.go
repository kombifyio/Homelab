package controlplane

import "context"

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
