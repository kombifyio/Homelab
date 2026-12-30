package routes

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/secrets"
)

type jobListQuery struct {
	Page      int
	PerPage   int
	StackID   string
	ServiceID string
	ServerID  string
	State     string
	Type      string
	Search    string
}

type jobListPayload struct {
	Items      []map[string]any `json:"items"`
	Page       int              `json:"page"`
	PerPage    int              `json:"per_page"`
	TotalItems int              `json:"total_items"`
	TotalPages int              `json:"total_pages"`
}

func parseJobListQuery(r *http.Request) jobListQuery {
	values := r.URL.Query()
	page := parseBoundedPositiveInt(values.Get("page"), 1, 10_000, 1)
	perPage := parseBoundedPositiveInt(values.Get("per_page"), 1, 200, 50)
	if values.Get("limit") != "" {
		perPage = parseBoundedPositiveInt(values.Get("limit"), 1, 200, perPage)
	}
	return jobListQuery{
		Page:      page,
		PerPage:   perPage,
		StackID:   strings.TrimSpace(values.Get("stack_id")),
		ServiceID: strings.TrimSpace(values.Get("service_id")),
		ServerID:  strings.TrimSpace(values.Get("server_id")),
		State:     strings.TrimSpace(values.Get("state")),
		Type:      strings.TrimSpace(firstNonEmptyString(values.Get("type"), values.Get("job_type"))),
		Search:    strings.ToLower(strings.TrimSpace(values.Get("search"))),
	}
}

func parseBoundedPositiveInt(raw string, min, max, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func listOwnedJobsFromStore(ctx context.Context, stores JobRouteStores, tenantID, ownerID string, query jobListQuery, enrichment *jobEnrichment) (jobListPayload, error) {
	if query.StackID != "" {
		if payload, paged, err := answerStackScopedJobList(ctx, stores, tenantID, ownerID, query, enrichment); err != nil || paged {
			return payload, err
		}
	}
	candidates, err := loadJobListCandidates(ctx, stores, tenantID, query)
	if err != nil {
		return jobListPayload{}, err
	}
	filtered := filterOwnedJobs(ctx, stores.Stacks, tenantID, ownerID, query, candidates)
	return jobListResponseFromStore(filtered, query, enrichment), nil
}

// answerStackScopedJobList checks the requested stack and lets a store that
// filters and pages itself answer. Otherwise the caller filters candidates.
func answerStackScopedJobList(ctx context.Context, stores JobRouteStores, tenantID, ownerID string, query jobListQuery, enrichment *jobEnrichment) (payload jobListPayload, paged bool, err error) {
	stack, stackErr := stackForJobAuthorization(ctx, stores.Stacks, tenantID, query.StackID)
	if errors.Is(stackErr, controlplane.ErrNotFound) {
		return jobListPayload{}, false, httpx.NewNotFoundError("Stack not found", nil)
	}
	if stackErr != nil {
		return jobListPayload{}, false, httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Indistinguishable from a missing stack (platform-s95wlq).
		return jobListPayload{}, false, httpx.NewNotFoundError("Stack not found", nil)
	}
	if query.State != "" || query.Search != "" {
		return jobListPayload{}, false, nil
	}
	reader, ok := stores.Jobs.(controlplane.FilteredJobLister)
	if !ok {
		return jobListPayload{}, false, nil
	}
	page, listErr := reader.ListFilteredJobs(ctx, tenantID, controlplane.FilteredJobQuery{
		StackID:   query.StackID,
		Type:      query.Type,
		ServiceID: query.ServiceID,
		ServerID:  query.ServerID,
		Page:      query.Page,
		PerPage:   query.PerPage,
	})
	if listErr != nil {
		return jobListPayload{}, false, httpx.NewInternalServerError("Failed to fetch jobs", nil)
	}
	return jobListPageResponseFromStore(page.Items, page.TotalItems, query, enrichment), true, nil
}

// loadJobListCandidates reads the narrowest store list the query allows.
func loadJobListCandidates(ctx context.Context, stores JobRouteStores, tenantID string, query jobListQuery) ([]controlplane.Job, error) {
	var candidates []controlplane.Job
	var err error
	if query.ServiceID != "" {
		reader, ok := stores.Jobs.(controlplane.ServiceJobLister)
		if !ok {
			return nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service activity is unavailable", nil)
		}
		candidates, err = reader.ListJobsByService(ctx, tenantID, query.StackID, query.ServiceID, 1000)
	} else if query.StackID != "" {
		candidates, err = stores.Jobs.ListJobsByStack(ctx, tenantID, query.StackID, 1000)
	} else {
		candidates, err = stores.Jobs.ListJobsByTenant(ctx, tenantID, 1000)
	}
	if err != nil {
		return nil, httpx.NewInternalServerError("Failed to fetch jobs", nil)
	}
	return candidates, nil
}

// filterOwnedJobs keeps the jobs that match the query and belong to a stack the
// caller owns.
func filterOwnedJobs(ctx context.Context, stacks controlplane.StackStore, tenantID, ownerID string, query jobListQuery, candidates []controlplane.Job) []controlplane.Job {
	filtered := make([]controlplane.Job, 0, len(candidates))
	ownedStacks := map[string]bool{}
	for _, job := range candidates {
		if !jobMatchesListQuery(job, query) {
			continue
		}
		if !ownedStacks[job.StackID] {
			stack, stackErr := stackForJobAuthorization(ctx, stacks, tenantID, job.StackID)
			if stackErr != nil || stack.OwnerSubjectID != ownerID {
				continue
			}
			ownedStacks[job.StackID] = true
		}
		filtered = append(filtered, job)
	}
	return filtered
}

func jobMatchesListQuery(job controlplane.Job, query jobListQuery) bool {
	if query.StackID != "" && job.StackID != query.StackID {
		return false
	}
	if query.ServiceID != "" && !jobTargetsService(job, query.ServiceID) {
		return false
	}
	if query.ServerID != "" && stringFromAnyMap(job.Result, "server_id") != query.ServerID {
		return false
	}
	projectedState, _, _ := apiJobWaitProjection(job.State, job.Result)
	if query.State != "" && projectedState != query.State {
		return false
	}
	if query.Type != "" && job.Type != query.Type {
		return false
	}
	return query.Search == "" || jobMatchesSearchFromStore(job, query.Search)
}

func jobTargetsService(job controlplane.Job, serviceID string) bool {
	if stringFromAnyMap(job.Result, "service_id") == serviceID {
		return true
	}
	receipt, _ := mapFromJSONAny(job.Result["service_action_receipt"])
	return stringFromAnyMap(receipt, "service_id") == serviceID
}

// jobMatchesSearchFromStore matches only the redacted text a caller can read
// in the job, so a search never tells whether a redacted value was there.
func jobMatchesSearchFromStore(job controlplane.Job, search string) bool {
	haystack := strings.ToLower(strings.Join([]string{
		job.Type,
		job.State,
		secrets.Redact(job.Step),
		secrets.Redact(job.Message),
		secrets.Redact(job.Error),
	}, " "))
	return strings.Contains(haystack, search)
}

func jobListResponseFromStore(jobs []controlplane.Job, query jobListQuery, enrichment *jobEnrichment) jobListPayload {
	totalItems := len(jobs)
	start := (query.Page - 1) * query.PerPage
	if start > totalItems {
		start = totalItems
	}
	end := start + query.PerPage
	if end > totalItems {
		end = totalItems
	}
	return jobListPageResponseFromStore(jobs[start:end], totalItems, query, enrichment)
}

func jobListPageResponseFromStore(pageJobs []controlplane.Job, totalItems int, query jobListQuery, enrichment *jobEnrichment) jobListPayload {
	totalPages := 0
	if totalItems > 0 {
		totalPages = (totalItems + query.PerPage - 1) / query.PerPage
	}
	items := make([]map[string]any, 0, len(pageJobs))
	for _, job := range pageJobs {
		details := jobDetailsFromStore(job)
		enrichment.apply(details, job)
		items = append(items, details)
	}
	return jobListPayload{
		Items:      items,
		Page:       query.Page,
		PerPage:    query.PerPage,
		TotalItems: totalItems,
		TotalPages: totalPages,
	}
}
