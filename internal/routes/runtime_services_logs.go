package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type serviceLogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
}

type serviceLogsResponse struct {
	ServiceID  string            `json:"service_id"`
	JobID      string            `json:"job_id,omitempty"`
	Status     string            `json:"status"`
	Entries    []serviceLogEntry `json:"entries"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

// serviceLogsRequest is the body of the log read; it names no action.
type serviceLogsRequest struct {
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	Limit                     int32  `json:"limit,omitempty"`
	Cursor                    string `json:"cursor,omitempty"`
}

func decodeServiceLogsRequest(e *httpx.Event) (string, string, serviceActionRequest, bool, error) {
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if serviceID == "" || idempotencyKey == "" || len(idempotencyKey) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Service ID and a bounded Idempotency-Key are required", nil)
	}
	var body serviceLogsRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Request body must contain one JSON document", nil)
	}
	request := serviceActionRequest{
		Action: serviceActionLogs, ExpectedInventoryRevision: body.ExpectedInventoryRevision,
		Limit: body.Limit, Cursor: strings.TrimSpace(body.Cursor),
	}
	if request.Limit == 0 {
		request.Limit = 100
	}
	if request.Limit < 1 || request.Limit > 200 || !stackkitcommand.ValidServiceLogCursor(request.Cursor) {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Use a limit from 1 to 200 and a cursor from a previous log page", nil)
	}
	return serviceID, idempotencyKey, request, false, nil
}

// requestLogs asks the service's agent for a fresh bounded log page. It runs
// the same inventory-bound, idempotent read job the action endpoint used to
// queue for `logs`, so the change and the read are separate operations.
func (h *serviceRuntimeHandlers) requestLogs(e *httpx.Event) error {
	return h.serviceRequest(e, "homelab.services.logs", decodeServiceLogsRequest)
}

func (h *serviceRuntimeHandlers) logs(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.logs")
	if tenantErr != nil {
		return tenantErr
	}
	if h.jobs == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service logs are unavailable", nil)
	}
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	if serviceID == "" {
		return httpx.BadRequest(e, "Service ID is required", nil)
	}
	limit := 100
	if raw := strings.TrimSpace(e.Request.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			return httpx.BadRequest(e, "limit must be between 1 and 200", nil)
		}
		limit = parsed
	}
	cursor := strings.TrimSpace(e.Request.URL.Query().Get("cursor"))
	if !stackkitcommand.ValidServiceLogCursor(cursor) {
		return httpx.BadRequest(e, "Use a cursor from a previous log page", nil)
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load service", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && !isInstanceOwner && stack.OwnerSubjectID != ownerID) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to authorize service", nil)
	}
	// A server-bound read answers only while the service is on the pinned
	// server, and only with a page that server's agent collected: a page
	// collected before a relocation (another agent, or none recorded) is
	// skipped, so it never crosses to a lease of the new server.
	pinnedServerID := e.Request.URL.Query().Get("expected_server_id")
	if err := rejectServiceOffPinnedServer(e, service, pinnedServerID); err != nil {
		return err
	}
	pinnedAgentID := ""
	if pinnedServerID != "" {
		if h.servers == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service logs are unavailable", nil)
		}
		server, serverErr := h.servers.GetServerRuntime(e.Request.Context(), tenantID, pinnedServerID)
		if errors.Is(serverErr, controlplane.ErrNotFound) || (serverErr == nil && strings.TrimSpace(server.WorkerID) == "") {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service placement changed", map[string]any{"reason_code": "service_server_changed"})
		}
		if serverErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to load service logs", nil)
		}
		pinnedAgentID = strings.TrimSpace(server.WorkerID)
	}
	rows, err := h.jobs.ListJobsByStack(e.Request.Context(), tenantID, service.StackID, 100)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to load service logs", nil)
	}
	for _, row := range rows {
		receipt, _ := row.Result["service_action_receipt"].(map[string]any)
		if stringFromAnyMap(receipt, "service_id") != serviceID || stringFromAnyMap(receipt, "action") != "logs" ||
			stringFromAnyMap(receipt, "log_cursor") != cursor {
			continue
		}
		if strings.EqualFold(row.State, "pending") || strings.EqualFold(row.State, "running") || strings.EqualFold(row.State, "waiting") {
			return httpx.Success(e, http.StatusAccepted, serviceLogsResponse{
				ServiceID: serviceID, JobID: row.ID, Status: serviceActionJobStatus(row.State), Entries: []serviceLogEntry{},
			})
		}
		if pinnedAgentID != "" && strings.TrimSpace(stringFromAnyMap(row.Result, "agent_id")) != pinnedAgentID {
			continue
		}
		// The newest request decides. A collection that ended without a page is
		// no empty log and no reason to show an older page as the current one.
		if !strings.EqualFold(row.State, "completed") {
			return httpx.Success(e, http.StatusOK, serviceLogsResponse{
				ServiceID: serviceID, JobID: row.ID, Status: "failed", Entries: []serviceLogEntry{},
			})
		}
		page, _ := row.Result["service_logs"].(map[string]any)
		entries := sanitizedServiceLogEntries(page["entries"], limit)
		raw, _ := page["entries"].([]any)
		next := firstNonEmptyString(stringFromAnyMap(page, "nextCursor"), stringFromAnyMap(page, "next_cursor"))
		// The receipt's cursor starts before its oldest row. If the read
		// omitted any rows, forwarding it could silently skip those rows.
		if len(entries) == 0 || len(entries) != len(raw) || next == cursor || !stackkitcommand.ValidServiceLogCursor(next) {
			next = ""
		}
		return httpx.Success(e, http.StatusOK, serviceLogsResponse{
			ServiceID: serviceID, JobID: row.ID, Status: "completed", Entries: entries,
			NextCursor: next,
		})
	}
	return httpx.Success(e, http.StatusOK, serviceLogsResponse{ServiceID: serviceID, Status: "empty", Entries: []serviceLogEntry{}})
}

func sanitizedServiceLogEntries(value any, limit int) []serviceLogEntry {
	rows, _ := value.([]any)
	entries := make([]serviceLogEntry, 0, min(len(rows), limit))
	for _, raw := range slices.Backward(rows) {
		row, _ := raw.(map[string]any)
		timestamp, err := time.Parse(time.RFC3339Nano, stringFromAnyMap(row, "timestamp"))
		if err != nil {
			continue
		}
		message := strings.TrimSpace(secrets.Redact(stringFromAnyMap(row, "message")))
		if len(message) > 16*1024 {
			message = message[:16*1024]
		}
		entries = append(entries, serviceLogEntry{Timestamp: timestamp.UTC(), Message: message})
		if len(entries) == limit {
			break
		}
	}
	slices.Reverse(entries)
	return entries
}
