package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Household setup of one application StackKits runs: the preview names what
// the setup would change, and the owner approves the setup itself. Homelab
// names the workload from its own record of the last setup, never from the
// request, and offers neither before the pinned release dispatches both.
const serviceActionApplicationSetup = "application_setup"

type applicationSetupRequest struct {
	// OwnerApproved runs the setup; without it the request is the preview.
	OwnerApproved             bool  `json:"owner_approved"`
	ExpectedInventoryRevision int64 `json:"expected_inventory_revision"`
}

type applicationSetupResponse struct {
	JobID     string `json:"job_id"`
	ServiceID string `json:"service_id"`
	Preview   bool   `json:"preview"`
	Status    string `json:"status"`
	// Result names settings and states, never a value.
	Result *jobs.ApplicationSetup `json:"result,omitempty"`
	// Error is the reason code of a failed operation, never free text.
	Error string `json:"error,omitempty"`
}

type applicationSetupTarget struct {
	tenant, owner string
	service       *controlplane.ServiceRuntime
	stack         *controlplane.Stack
}

// setupWorkload finds the workload of the last recorded setup by the exact
// runtime ref StackKits gives it, `<workload>-<node>`.
func setupWorkload(stack *controlplane.Stack, runtimeRef string) (string, *jobs.ApplicationSetup) {
	setups := jobs.RecordedApplicationSetups(stack.RuntimeSummary)
	spec, _ := stack.Config["stack_spec_v2"].(map[string]any)
	nodes, _ := spec["nodes"].([]any)
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		nodeRef := stringFromAnyMap(node, "id")
		for workload, setup := range setups {
			if nodeRef != "" && runtimeRef == workload+"-"+nodeRef {
				return workload, &setup
			}
		}
	}
	return "", nil
}

func applicationSetupRefusal(e *httpx.Event, status int, message, reason string) error {
	code := ksapi.ErrCodeConflict
	if status == http.StatusServiceUnavailable {
		code = ksapi.ErrCodeUnavailable
	}
	return httpx.Reject(e, status, code, message, map[string]any{inventoryReasonCodeField: reason})
}

func (h *serviceRuntimeHandlers) applicationSetupTarget(e *httpx.Event) (applicationSetupTarget, error) {
	var t applicationSetupTarget
	owner, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return t, httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.services.setup")
	if err != nil {
		return t, err
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenant, e.Request.PathValue("serviceId"))
	if err != nil {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenant, service.StackID)
	if err != nil || (!isInstanceOwner && stack.OwnerSubjectID != owner) {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	if h.orch == nil || h.jobs == nil {
		return t, applicationSetupRefusal(e, http.StatusServiceUnavailable, "Managed service control is unavailable", "application_setup_unavailable")
	}
	return applicationSetupTarget{tenant: tenant, owner: owner, service: service, stack: stack}, nil
}

// startApplicationSetup queues the preview or the approved setup.
func (h *serviceRuntimeHandlers) startApplicationSetup(e *httpx.Event) error {
	t, err := h.applicationSetupTarget(e)
	if err != nil {
		return err
	}
	key, r, err := decodeApplicationSetupRequest(e)
	if err != nil {
		return err
	}
	workload, _ := setupWorkload(t.stack, registryRuntimeRef(*t.service))
	if !stackkitcommand.ValidTailoringWorkload(workload) {
		return applicationSetupRefusal(e, http.StatusConflict, "StackKits has not set this application up for the household", "application_setup_unavailable")
	}
	operation := jobs.StackKitLifecycleApplicationSetupPreview
	if r.OwnerApproved {
		operation = jobs.StackKitLifecycleApplicationSetup
	}
	lifecycle := jobs.StackKitLifecycleRequest{
		StackID: t.stack.ID, StackKitInstanceID: t.stack.StackKitInstanceID, TenantID: t.tenant, OwnerID: t.owner,
		Operation: operation, OwnerApproved: r.OwnerApproved, ServiceID: t.service.ID, WorkloadRef: workload,
		DurableJobID: jobs.StackKitServiceActionJobID(t.tenant, t.owner, key),
		ServiceActionDigest: serviceActionDigest("", []string{t.tenant, t.service.ID, operation, workload,
			strconv.FormatInt(r.ExpectedInventoryRevision, 10)}),
	}
	if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, operation, lifecycle); replayed || replayErr != nil {
		return replayErr
	}
	if r.OwnerApproved {
		if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.service.ServerID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
		if t.service.MutationLock.Locked() || len(serviceGroupLockSources(*t.service)) != 0 {
			return applicationSetupRefusal(e, http.StatusConflict, "Service is locked", "service_locked")
		}
	}
	target, err := h.validateServiceActionTarget(e, t.tenant, t.service, t.stack,
		serviceActionRequest{Action: serviceActionApplicationSetup, ExpectedInventoryRevision: r.ExpectedInventoryRevision})
	if err != nil {
		return err
	}
	if err := refuseDuringServerMaintenance(e, h.servers, t.tenant, controlplane.ServerMaintenanceScope{ServerID: target.server.ID, AgentID: target.server.WorkerID}); err != nil {
		return err
	}
	if !h.catalogDispatches(e.Request.Context(), t.tenant, t.stack.ID, jobs.ApplicationSetupCatalogOperations()...) {
		return applicationSetupRefusal(e, http.StatusServiceUnavailable, "The pinned StackKits release does not set applications up on request", jobs.ApplicationSetupReleaseUnavailable)
	}
	lifecycle.AgentID, lifecycle.StackKit = target.server.WorkerID, target.stackKit
	return h.enqueueServiceAction(e, t.tenant, t.stack.ID, t.service, operation, lifecycle)
}

func decodeApplicationSetupRequest(e *httpx.Event) (string, applicationSetupRequest, error) {
	var r applicationSetupRequest
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		return key, r, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "A bounded Idempotency-Key is required", nil)
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4097))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return key, r, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid application setup request", nil)
	}
	return key, r, nil
}

// readApplicationSetup returns one preview or setup of this caller and service.
func (h *serviceRuntimeHandlers) readApplicationSetup(e *httpx.Event) error {
	t, err := h.applicationSetupTarget(e)
	if err != nil {
		return err
	}
	job, err := h.jobWithPayload(e.Request.Context(), t.tenant, strings.TrimSpace(e.Request.PathValue("jobId")))
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (job.StackID != t.stack.ID || job.Payload["owner_id"] != t.owner ||
		job.Payload["service_id"] != t.service.ID || !jobs.IsApplicationSetupOperation(stringFromAnyMap(job.Payload, "operation")))) {
		return httpx.NotFound(e, "Application setup not found")
	}
	if err != nil {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the application setup", nil)
	}
	response := applicationSetupResponse{
		JobID: job.ID, ServiceID: t.service.ID, Preview: job.Payload["operation"] == jobs.StackKitLifecycleApplicationSetupPreview,
		Status: serviceActionJobStatus(job.State), Result: jobs.ApplicationSetupAnswer(stringFromAnyMap(job.Payload, "workload_ref"), job.Result),
	}
	if strings.EqualFold(job.State, "failed") {
		response.Error = firstNonEmptyString(stringFromAnyMap(job.Result, "reason_code"), "application_setup_failed")
	}
	return httpx.Success(e, http.StatusOK, response)
}
