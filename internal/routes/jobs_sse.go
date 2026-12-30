// Package routes provides the Jobs SSE endpoint for real-time progress updates.
//
//nolint:goconst
package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// JobProgress represents a job progress update sent via SSE.
type JobProgress struct {
	ID                string `json:"id"`
	State             string `json:"state"`
	WaitReason        string `json:"wait_reason,omitempty"`
	NextResumeAt      string `json:"next_resume_at,omitempty"`
	ResumeAvailableAt string `json:"resume_available_at,omitempty"`
	ResumeAvailable   bool   `json:"resume_available,omitempty"`
	Progress          int    `json:"progress"`
	Step              string `json:"step,omitempty"`
	CurrentStep       string `json:"current_step"`
	Message           string `json:"message,omitempty"`
	Error             string `json:"error,omitempty"`
	ErrorDetails      string `json:"error_details,omitempty"`
	SupersededByJobID string `json:"superseded_by_job_id,omitempty"`
}

type JobRouteStores struct {
	Stacks controlplane.StackStore
	Jobs   controlplane.JobStore
	// Services names the service a job acts on; nil leaves service_name to the
	// receipt's service_key.
	Services controlplane.ServiceRuntimeStore
}

// RegisterJobsSSERoutes adds the SSE endpoint for job progress streaming.
func RegisterJobsSSERoutes(r *httpx.Router, stores JobRouteStores) {
	if stores.Jobs == nil || stores.Stacks == nil {
		panic("RegisterJobsSSERoutes: canonical stack and job stores are required")
	}
	handlers := jobRouteHandlers{stores: stores}
	// GET /api/v1/jobs - List jobs owned by the authenticated user.
	r.GET("/api/v1/jobs", handlers.list)
	// GET /api/v1/jobs/{id} - Get current job state for authenticated UI polling.
	r.GET("/api/v1/jobs/{id}", handlers.read)
	// GET /api/v1/jobs/{id}/stream - Stream job progress updates via SSE
	r.GET("/api/v1/jobs/{id}/stream", handlers.stream)
	// GET /api/v1/jobs/{id}/logs - Get job logs
	r.GET("/api/v1/jobs/{id}/logs", handlers.logs)
}

type jobRouteHandlers struct {
	stores JobRouteStores
}

// jobRouteScope resolves the signed-in caller and the tenant the request acts
// in. A non-nil error means the request is already refused.
func jobRouteScope(e *httpx.Event, capability string) (ownerID, tenantID string, err error) {
	ownerID, authErr := requireAuth(e)
	if authErr != nil {
		return "", "", authErr
	}
	tenantID, err = requireJobRouteTenant(e, ownerID, capability)
	if err != nil {
		return "", "", err
	}
	return ownerID, tenantID, nil
}

func (h jobRouteHandlers) list(e *httpx.Event) error {
	ownerID, tenantID, err := jobRouteScope(e, "homelab.jobs.list")
	if err != nil {
		return err
	}
	enrichment := newJobEnrichment(e.Request.Context(), tenantID, h.stores.Services, func() []controlplane.Job {
		recent, listErr := h.stores.Jobs.ListJobsByTenant(e.Request.Context(), tenantID, 1000)
		if listErr != nil {
			return nil
		}
		return recent
	})
	payload, err := listOwnedJobsFromStore(e.Request.Context(), h.stores, tenantID, ownerID, parseJobListQuery(e.Request), enrichment)
	if err != nil {
		return err
	}
	return httpx.Success(e, http.StatusOK, payload)
}

func (h jobRouteHandlers) read(e *httpx.Event) error {
	ownerID, tenantID, err := jobRouteScope(e, "homelab.jobs.read")
	if err != nil {
		return err
	}
	job, err := findJobAndAuthorizeFromStore(e, h.stores, tenantID, e.Request.PathValue("id"), ownerID)
	if err != nil {
		return err
	}
	details := jobDetailsFromStore(*job)
	newJobEnrichment(e.Request.Context(), tenantID, h.stores.Services, func() []controlplane.Job {
		recent, listErr := h.stores.Jobs.ListJobsByStack(e.Request.Context(), tenantID, job.StackID, jobETASampleScan)
		if listErr != nil {
			return nil
		}
		return recent
	}).apply(details, *job)
	return httpx.Success(e, http.StatusOK, details)
}

func (h jobRouteHandlers) stream(e *httpx.Event) error {
	ownerID, tenantID, err := jobRouteScope(e, "homelab.jobs.stream")
	if err != nil {
		return err
	}
	return streamJobFromStore(e, h.stores, tenantID, e.Request.PathValue("id"), ownerID)
}

func (h jobRouteHandlers) logs(e *httpx.Event) error {
	ownerID, tenantID, err := jobRouteScope(e, "homelab.jobs.logs.read")
	if err != nil {
		return err
	}
	job, err := findJobAndAuthorizeFromStore(e, h.stores, tenantID, e.Request.PathValue("id"), ownerID)
	if err != nil {
		return err
	}
	return httpx.Success(e, http.StatusOK, jobDetailsFromStore(*job))
}

func requireJobRouteTenant(e *httpx.Event, ownerID, capability string) (string, error) {
	return tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
}

func jobDetailsFromStore(job controlplane.Job) map[string]any {
	message := secrets.Redact(job.Message)
	if message == "" {
		message = secrets.Redact(job.Step)
	}
	state, waitReason, nextResumeAt := apiJobWaitProjection(job.State, job.Result)
	resumeAvailableAt, resumeAvailable := apiJobResumeAvailability(waitReason, nextResumeAt, time.Now().UTC())
	details := map[string]any{
		"id":            job.ID,
		"type":          job.Type,
		"state":         state,
		"progress":      job.Progress,
		"step":          job.Step,
		"current_step":  job.Step,
		"message":       message,
		"error":         secrets.Redact(job.Error),
		"error_details": secrets.Redact(job.ErrorDetails),
		"error_message": secrets.Redact(job.Error),
		"stack_id":      job.StackID,
		"result":        publicJobMap(job.Result, 0),
		"logs":          publicJobLogs(job.Logs),
		"created":       job.CreatedAt,
		"updated":       job.UpdatedAt,
		"created_at":    job.CreatedAt,
		"updated_at":    job.UpdatedAt,
		"started_at":    job.StartedAt,
	}
	// An agent's SSH receipt holds the command exactly as it ran and never one with
	// a recognized credential, so the owner reads it as it is stored.
	if result, ok := details["result"].(map[string]any); ok && job.Type == agentSSHJobType {
		if command, ok := job.Result["command"].(string); ok {
			result["command"] = command
		}
	}
	if waitReason != "" {
		details["wait_reason"] = waitReason
	}
	if nextResumeAt != "" {
		details["next_resume_at"] = nextResumeAt
	}
	if resumeAvailableAt != "" {
		details["resume_available_at"] = resumeAvailableAt
		details["resume_available"] = resumeAvailable
	}
	if replacement := jobs.SupersededByJobID(job.ID, job.Result); replacement != "" {
		details["superseded_by_job_id"] = replacement
	}
	return details
}

const publicJobMaxDepth = 12

// agentSSHJobType is the type of the receipts of agent SSH sessions.
const agentSSHJobType = "agent-terminal.ssh"

func publicJobLogs(logs []map[string]any) []map[string]any {
	if logs == nil {
		return nil
	}
	out := make([]map[string]any, 0, len(logs))
	for _, entry := range logs {
		out = append(out, publicJobMap(entry, 0))
	}
	return out
}

func publicJobMap(input map[string]any, depth int) map[string]any {
	if input == nil || depth > publicJobMaxDepth {
		return nil
	}
	out := make(map[string]any, len(input))
	for key, value := range input {
		if secrets.SensitiveKey(key) {
			continue
		}
		if sanitized, ok := publicJobValue(value, depth+1); ok {
			out[key] = sanitized
		}
	}
	return out
}

func publicJobValue(value any, depth int) (any, bool) {
	if depth > publicJobMaxDepth {
		return nil, false
	}
	switch typed := value.(type) {
	case string:
		return secrets.Redact(typed), true
	case json.RawMessage:
		var decoded any
		if err := json.Unmarshal(typed, &decoded); err == nil {
			return publicJobValue(decoded, depth+1)
		}
		return secrets.Redact(string(typed)), true
	case []byte:
		var decoded any
		if err := json.Unmarshal(typed, &decoded); err == nil {
			return publicJobValue(decoded, depth+1)
		}
		return secrets.Redact(string(typed)), true
	case map[string]any:
		return publicJobMap(typed, depth), true
	case []map[string]any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, publicJobMap(item, depth+1))
		}
		return out, true
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			if sanitized, ok := publicJobValue(item, depth+1); ok {
				out = append(out, sanitized)
			}
		}
		return out, true
	default:
		return value, true
	}
}

func apiJobWaitProjection(storedState string, result any) (state, reason, nextResumeAt string) {
	resultMap, hasResult := mapFromJSONAny(result)
	if storedState == "cancelled" {
		if hasResult {
			if recoveryReason, recoveryAt, ok := claimedManagedRolloutRecoveryWait(resultMap); ok {
				return "waiting", recoveryReason, recoveryAt
			}
		}
		// PostgreSQL uses British spelling in its legacy state constraint while
		// the public v1 API has always exposed the canonical `canceled` value.
		return "canceled", "", ""
	}
	state = storedState
	if storedState != "pending" {
		return state, "", ""
	}
	if !hasResult {
		return state, "", ""
	}
	wait, ok := mapFromJSONAny(resultMap["job_wait"])
	if !ok || jobWaitString(wait, "state") != "waiting" {
		return state, "", ""
	}
	return "waiting", jobWaitString(wait, "reason"), jobWaitString(wait, "next_resume_at")
}

// claimedManagedRolloutRecoveryWait keeps the exact recovery affordance visible
// after the source compare-and-set has been persisted but before its
// deterministic replacement deploy was admitted. A repeated request is safe:
// the recovery receipt rehydrates the same replacement job and never re-enters
// provider creation.
func claimedManagedRolloutRecoveryWait(result map[string]interface{}) (reason, nextResumeAt string, ok bool) {
	wait, waitOK := mapFromJSONAny(result["job_wait"])
	if !waitOK || jobWaitString(wait, "state") != string(jobs.JobStateWaiting) {
		return "", "", false
	}
	reason = jobWaitString(wait, "reason")
	if !managedRolloutRecoveryWaitReason(reason) {
		return "", "", false
	}
	nextResumeAt = jobWaitString(wait, "next_resume_at")
	if nextResumeAt == "" || jobWaitString(result, "enrollment_resume_kind") != reason {
		return "", "", false
	}
	for _, field := range []string{
		"enrollment_resume_key",
		"enrollment_resume_source_job_id",
		"enrollment_resume_lease_id",
		"enrollment_resume_server_id",
		"enrollment_resume_scheduled_at",
	} {
		if jobWaitString(result, field) == "" {
			return "", "", false
		}
	}
	return reason, nextResumeAt, true
}

func apiJobResumeAvailability(reason, nextResumeAt string, now time.Time) (string, bool) {
	if !managedRolloutRecoveryWaitReason(reason) {
		return "", false
	}
	scheduledAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(nextResumeAt))
	if err != nil {
		return "", false
	}
	availableAt := scheduledAt.UTC().Add(jobs.ManagedRuntimeEnrollmentRecoveryGrace)
	return availableAt.Format(time.RFC3339Nano), !now.Before(availableAt)
}

// managedRolloutRecoveryWaitReason lists the waits ResumeEnrollment can hand
// over to an exact-target replacement.
func managedRolloutRecoveryWaitReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case jobs.WaitReasonManagedRuntimeEnrollment, jobs.WaitReasonManagedRuntimeProvider, jobs.WaitReasonCanonicalGuardEvidence, jobs.WaitReasonHomeAddressConfirmation:
		return true
	default:
		return false
	}
}

func jobWaitString(wait map[string]interface{}, key string) string {
	value, _ := wait[key].(string)
	return strings.TrimSpace(value)
}

// findJobAndAuthorizeFromStore returns refusals without writing to the response.
// The router renders them before streaming starts. An open stream uses SSE.
func findJobAndAuthorizeFromStore(e *httpx.Event, stores JobRouteStores, tenantID, jobID, userID string) (*controlplane.Job, error) {
	job, err := stores.Jobs.GetJob(e.Request.Context(), tenantID, jobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, httpx.NewNotFoundError("Job not found", nil)
	}
	if err != nil {
		return nil, httpx.NewInternalServerError("Failed to fetch job", nil)
	}
	if strings.TrimSpace(job.StackID) == "" {
		if job.TenantID != "usr:"+userID {
			return nil, httpx.NewNotFoundError("Job not found", nil)
		}
		return nil, httpx.NewInternalServerError("Job missing stack_id", nil)
	}
	stack, err := stackForJobAuthorization(e.Request.Context(), stores.Stacks, tenantID, job.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		if job.TenantID != "usr:"+userID {
			return nil, httpx.NewNotFoundError("Job not found", nil)
		}
		return nil, httpx.NewNotFoundError("Stack not found", nil)
	}
	if err != nil {
		if job.TenantID != "usr:"+userID {
			httpx.RecordDependencyFailure(e, "jobs.stack_lookup", err)
			return nil, httpx.NewNotFoundError("Job not found", nil)
		}
		return nil, httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != userID {
		// Another owner's job answers exactly like a missing one
		// (platform-s95wlq).
		return nil, httpx.NewNotFoundError("Job not found", nil)
	}
	return job, nil
}

func stackForJobAuthorization(ctx context.Context, stacks controlplane.StackStore, tenantID, stackID string) (*controlplane.Stack, error) {
	stack, err := stacks.GetStack(ctx, tenantID, stackID)
	if !errors.Is(err, controlplane.ErrNotFound) {
		return stack, err
	}
	reader, ok := stacks.(controlplane.ArchivedStackReceiptReader)
	if !ok {
		return nil, err
	}
	return reader.GetStackIncludingDeleted(ctx, tenantID, stackID)
}
