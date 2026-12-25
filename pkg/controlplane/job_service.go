package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// ServiceJobLister applies the recorded service target before the bounded
// storage window, so unrelated newer jobs cannot hide a service's activity.
type ServiceJobLister interface {
	ListJobsByService(context.Context, string, string, string, int) ([]Job, error)
}

// FilteredJobQuery filters and paginates one stack's jobs directly in storage
// so old receipts (such as agent SSH commands) are never hidden behind a fixed
// recent-job scan window.
type FilteredJobQuery struct {
	StackID   string
	Type      string
	ServiceID string
	ServerID  string
	Page      int
	PerPage   int
}

// FilteredJobPage holds one paginated slice of matching jobs and the total
// count of jobs matching the filter.
type FilteredJobPage struct {
	Items      []Job
	TotalItems int
}

// FilteredJobLister applies stack, type, service, and server filters directly
// in storage before paginating.
type FilteredJobLister interface {
	ListFilteredJobs(ctx context.Context, tenantID string, query FilteredJobQuery) (FilteredJobPage, error)
}

func normalizeFilteredJobQuery(query FilteredJobQuery) FilteredJobQuery {
	query.StackID = strings.TrimSpace(query.StackID)
	query.Type = strings.TrimSpace(query.Type)
	query.ServiceID = strings.TrimSpace(query.ServiceID)
	query.ServerID = strings.TrimSpace(query.ServerID)
	if query.Page < 1 {
		query.Page = 1
	}
	if query.PerPage <= 0 {
		query.PerPage = 50
	}
	if query.PerPage > 200 {
		query.PerPage = 200
	}
	return query
}

func (s *MemoryStore) ListFilteredJobs(_ context.Context, tenantID string, query FilteredJobQuery) (FilteredJobPage, error) {
	query = normalizeFilteredJobQuery(query)
	s.mu.RLock()
	defer s.mu.RUnlock()
	matched := make([]Job, 0)
	for _, job := range s.jobs {
		if job.TenantID != tenantID || finishedLinkRenewal(job) {
			continue
		}
		if query.StackID != "" && job.StackID != query.StackID {
			continue
		}
		if query.Type != "" && job.Type != query.Type {
			continue
		}
		if query.ServiceID != "" {
			receipt, _ := job.Result["service_action_receipt"].(map[string]any)
			if memoryJobResultString(job.Result["service_id"]) != query.ServiceID && memoryJobResultString(receipt["service_id"]) != query.ServiceID {
				continue
			}
		}
		if query.ServerID != "" && memoryJobResultString(job.Result["server_id"]) != query.ServerID {
			continue
		}
		matched = append(matched, *cloneJob(job))
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID > matched[j].ID
	})
	total := len(matched)
	start := (query.Page - 1) * query.PerPage
	if start >= total {
		return FilteredJobPage{Items: []Job{}, TotalItems: total}, nil
	}
	end := start + query.PerPage
	if end > total {
		end = total
	}
	return FilteredJobPage{Items: matched[start:end], TotalItems: total}, nil
}

func (s *PostgresStore) ListFilteredJobs(ctx context.Context, tenantID string, query FilteredJobQuery) (FilteredJobPage, error) {
	if s == nil || s.db == nil {
		return FilteredJobPage{}, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return FilteredJobPage{}, fmt.Errorf("controlplane: tenant id required")
	}
	query = normalizeFilteredJobQuery(query)
	offset := (query.Page - 1) * query.PerPage

	const filterWhere = `
		WHERE tenant_id = $1
			AND ($2 = '' OR stack_id = $2)
			AND ($3 = '' OR type = $3)
			AND (type <> 'modern_link_renew' OR state IN ('pending', 'waiting', 'running'))
			AND ($4 = '' OR result_json->>'service_id' = $4 OR result_json->'service_action_receipt'->>'service_id' = $4)
			AND ($5 = '' OR result_json->>'server_id' = $5)`

	var page FilteredJobPage
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM jobs`+filterWhere,
			tenantID, query.StackID, query.Type, query.ServiceID, query.ServerID,
		).Scan(&page.TotalItems); err != nil {
			return err
		}
		if page.TotalItems == 0 || offset >= page.TotalItems {
			page.Items = []Job{}
			return nil
		}
		items, err := queryTenantRowsTx(
			ctx,
			tx,
			tenantID,
			`SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
				progress, step, message, error, error_details, logs_json::text,
				result_json::text, scheduled_for, started_at, completed_at,
				created_at, updated_at
			FROM jobs`+filterWhere+`
			ORDER BY created_at DESC, id DESC
			LIMIT $6 OFFSET $7`,
			scanJob,
			query.StackID, query.Type, query.ServiceID, query.ServerID, query.PerPage, offset,
		)
		if err != nil {
			return err
		}
		page.Items = items
		return nil
	})
	if err != nil {
		return FilteredJobPage{}, err
	}
	return page, nil
}

func (s *MemoryStore) ListJobsByService(_ context.Context, tenantID, stackID, serviceID string, limit int) ([]Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Job, 0)
	for _, job := range s.jobs {
		if job.TenantID != tenantID || (stackID != "" && job.StackID != stackID) {
			continue
		}
		receipt, _ := job.Result["service_action_receipt"].(map[string]any)
		if memoryJobResultString(job.Result["service_id"]) == serviceID || memoryJobResultString(receipt["service_id"]) == serviceID {
			out = append(out, *cloneJob(job))
		}
	}
	return limitJobs(out, limit), nil
}

func (s *PostgresStore) ListJobsByService(ctx context.Context, tenantID, stackID, serviceID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.listJobs(ctx, tenantID, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs
		WHERE tenant_id = $1 AND ($2 = '' OR stack_id = $2)
			AND (result_json->>'service_id' = $3 OR result_json->'service_action_receipt'->>'service_id' = $3)
		ORDER BY created_at DESC, id DESC
		LIMIT $4
	`, tenantID, stackID, serviceID, limit)
}
