package stacks

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth/relocation"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const workloadRelocationExposurePath = "/internal/mcp/workload-relocation/exposure"

// Called from the existing CRUD route composition with its configured stores.
func (h crudRouteHandlers) registerWorkloadRelocationRoutes(r *httpx.Router) {
	r.POST(workloadRelocationExposurePath, h.workloadRelocationExposure)
	r.POST("/api/v1/stacks/{id}/relocations", h.startWorkloadRelocation)
	r.GET("/api/v1/stacks/{id}/relocations/{jobId}", h.inspectWorkloadRelocation)
	r.POST("/api/v1/stacks/{id}/relocations/{jobId}/resolve", h.resolveWorkloadRelocation)
	r.POST("/api/v1/stacks/{id}/relocations/{jobId}/abort", h.abortWorkloadRelocation)
	r.POST("/api/v1/stacks/{id}/relocations/{jobId}/unwind", h.unwindWorkloadRelocation)
}

// Reason codes of the unwind route (APPLICATION-MOVE-UNWIND.md, section 10).
const (
	unwindReasonRunning         = "unwind_running"
	unwindReasonMoveRunning     = "move_running"
	unwindReasonNotUnwindable   = "move_not_unwindable"
	unwindNotUnwindableTextHead = "controlplane: the move cannot be unwound: "
)

// unwindWorkloadRelocation starts an owner's unwind attempt of an interrupted
// native move: the destination stops the transfer and the application runs
// on its source server again (APPLICATION-MOVE-UNWIND.md, section 10). The
// owner of the move, signed in to its tenant, may call it for a move on the
// stack in the path. Every refusal claims and sends nothing; the answer is
// JSON only.
func (h crudRouteHandlers) unwindWorkloadRelocation(e *httpx.Event) error {
	owner, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenant, err := tenantguard.TenantScope(tenantIDFromRequest(e), owner, "homelab.workload.relocation")
	if err != nil {
		return err
	}
	if h.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Workload relocation is unavailable", nil)
	}
	if e.Request.Body == nil {
		e.Request.Body = http.NoBody
	}
	if body, readErr := io.ReadAll(io.LimitReader(e.Request.Body, 1)); readErr != nil || len(body) != 0 {
		return httpx.BadRequest(e, "Starting an application on its source again takes no request body")
	}
	stackID, moveID := strings.TrimSpace(e.Request.PathValue("id")), strings.TrimSpace(e.Request.PathValue("jobId"))
	if stackID == "" || moveID == "" || len(moveID) > 128 {
		return httpx.BadRequest(e, "Source stack and move are required")
	}
	claim, err := h.orch.UnwindWorkloadRelocation(e.Request.Context(), tenant, owner, stackID, moveID)
	if err != nil {
		return unwindRefusal(e, err)
	}
	return httpx.Success(e, http.StatusAccepted, map[string]any{"unwind_job_id": claim.UnwindJobID, "epoch": claim.Epoch})
}

// unwindRefusal answers a refused unwind claim with its code.
func unwindRefusal(e *httpx.Event, err error) error {
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	switch {
	case errors.Is(err, controlplane.ErrNotFound):
		return httpx.NotFound(e, "Relocation not found")
	case errors.Is(err, controlplane.ErrUnwindRunning):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The application is already being started on its source again", map[string]any{detailsKeyReasonCode: unwindReasonRunning})
	case errors.Is(err, controlplane.ErrMoveRunning):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The move is still running", map[string]any{detailsKeyReasonCode: unwindReasonMoveRunning})
	case errors.Is(err, controlplane.ErrNotUnwindable):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This move cannot be started on its source again", map[string]any{
			detailsKeyReasonCode: unwindReasonNotUnwindable, "detail": strings.TrimPrefix(err.Error(), unwindNotUnwindableTextHead)})
	case errors.Is(err, controlplane.ErrRelocationSourceStackDeleted):
		// The caller's own move; anyone else's claim answered ErrNotFound.
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This move cannot be started on its source again", map[string]any{
			detailsKeyReasonCode: unwindReasonNotUnwindable, "detail": "the source stack is deleted"})
	case errors.Is(err, jobs.ErrNativeMoveCommandChannelUnfenced):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Relocation prerequisites are unavailable", map[string]any{
			detailsKeyReasonCode: jobs.NativeMoveCommandChannelReasonCode})
	default:
		httpx.RecordDependencyFailure(e, "relocation.unwind", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Relocation prerequisites are unavailable", nil)
	}
}

func (h crudRouteHandlers) workloadRelocationExposure(e *httpx.Event) error {
	ctx := e.Request.Context()
	envelope := middleware.VerifiedEdgeEnvelopeFromContext(ctx)
	grants, signed := middleware.SignedEntitlementsFromContext(ctx)
	if envelope == nil || envelope.Method != http.MethodPost || !signed || !grants.Has("homelab.inventory.write") {
		return httpx.Forbidden(e, "Signed Gateway relocation authority is required")
	}
	owner, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenant, err := tenantguard.TenantScope(tenantIDFromRequest(e), owner, "homelab.workload.relocation")
	if err != nil {
		return err
	}
	if h.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Workload relocation is unavailable", nil)
	}
	const maxBody = 32 << 10
	body, err := io.ReadAll(io.LimitReader(e.Request.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return httpx.BadRequest(e, "Invalid relocation exposure request")
	}
	if envelope.RequestURI != fmt.Sprintf("%s?body_sha256=%x", workloadRelocationExposurePath, sha256.Sum256(body)) {
		return httpx.Forbidden(e, "Signed Gateway relocation authority is required")
	}
	var input orchestrator.WorkloadRelocationInput
	if err := decodeStrictJSONBody(bytes.NewReader(body), &input); err != nil || input.SourceStackID == "" || input.SourceAgentID == "" || input.DestinationStackID == "" || input.DestinationAgentID == "" {
		return httpx.BadRequest(e, "Invalid relocation exposure request")
	}
	publishes, err := h.orch.WorkloadRelocationPublishes(ctx, tenant, owner, input)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Relocation target not found")
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Relocation exposure is unavailable", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]bool{"publishes_publicly": publishes})
}

func (h crudRouteHandlers) inspectWorkloadRelocation(e *httpx.Event) error {
	return h.readbackWorkloadRelocation(e, false)
}
func (h crudRouteHandlers) resolveWorkloadRelocation(e *httpx.Event) error {
	return h.readbackWorkloadRelocation(e, true)
}
func (h crudRouteHandlers) abortWorkloadRelocation(e *httpx.Event) error {
	return h.readbackWorkloadRelocation(e, true)
}
func (h crudRouteHandlers) readbackWorkloadRelocation(e *httpx.Event, resolve bool) error {
	owner, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenant, err := tenantguard.TenantScope(tenantIDFromRequest(e), owner, "homelab.workload.relocation")
	if err != nil {
		return err
	}
	if h.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Relocation observation is unavailable", nil)
	}
	var result map[string]any
	if strings.HasSuffix(e.Request.URL.Path, "/abort") {
		if body, err := io.ReadAll(io.LimitReader(e.Request.Body, 1)); err != nil || len(body) != 0 {
			return httpx.BadRequest(e, "Relocation abort takes no request body")
		}
		result, err = h.orch.AbortWorkloadRelocation(e.Request.Context(), tenant, owner, e.Request.PathValue("id"), e.Request.PathValue("jobId"))
	} else {
		result, err = h.orch.InspectWorkloadRelocation(e.Request.Context(), tenant, owner, e.Request.PathValue("id"), e.Request.PathValue("jobId"), resolve)
	}
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Relocation not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Relocation remains fenced until both nodes verify the exact transfer", map[string]any{"reason": err.Error()})
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h crudRouteHandlers) startWorkloadRelocation(e *httpx.Event) error {
	owner, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenant, err := tenantguard.TenantScope(tenantIDFromRequest(e), owner, "homelab.workload.relocation")
	if err != nil {
		return err
	}
	if h.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Workload relocation is unavailable", nil)
	}
	var body struct {
		Engine             string   `json:"engine,omitempty"`
		UseCase            string   `json:"use_case,omitempty"`
		Workloads          []string `json:"workloads,omitempty"`
		SourceAgentID      string   `json:"source_agent_id"`
		DestinationStackID string   `json:"destination_stack_id"`
		DestinationAgentID string   `json:"destination_agent_id"`
		Projects           []string `json:"projects,omitempty"`
		ResourceUUIDs      []string `json:"resource_uuids,omitempty"`
		WalletItemID       string   `json:"wallet_item_id"`
		DomainSwitches     []string `json:"domain_switches,omitempty"`
	}
	if err := decodeStrictJSONBody(e.Request.Body, &body); err != nil {
		return httpx.BadRequest(e, "Invalid relocation request")
	}
	if len(e.Request.Header.Values("Idempotency-Key")) != 1 {
		return httpx.BadRequest(e, "Exactly one Idempotency-Key is required")
	}
	input := orchestrator.WorkloadRelocationInput{Engine: strings.TrimSpace(body.Engine), UseCase: strings.TrimSpace(body.UseCase), Workloads: body.Workloads, SourceStackID: strings.TrimSpace(e.Request.PathValue("id")), SourceAgentID: body.SourceAgentID, DestinationStackID: body.DestinationStackID, DestinationAgentID: body.DestinationAgentID, Projects: body.Projects, ResourceUUIDs: body.ResourceUUIDs, WalletItemID: body.WalletItemID, DomainSwitches: body.DomainSwitches}
	if input.SourceStackID == "" || input.DestinationStackID == "" {
		return httpx.BadRequest(e, "Source and destination are required")
	}
	switch input.Engine {
	case jobs.RelocationEngineNative:
		if len(input.Projects) != 0 || len(input.ResourceUUIDs) != 0 || input.WalletItemID != "" || len(input.DomainSwitches) != 0 {
			return httpx.BadRequest(e, "A native move takes a use case or one application, not Coolify projects, a Wallet item or domain switches")
		}
		if err := stackkitcommand.ValidateApplicationTransferSelection(input.UseCase, input.Workloads); err != nil {
			return httpx.BadRequest(e, err.Error())
		}
	case "", jobs.RelocationEngineCoolify:
		if input.UseCase != "" || len(input.Workloads) != 0 {
			return httpx.BadRequest(e, "Use cases and applications move with engine native")
		}
		if err := jobs.ValidateWorkloadRelocationSelection(input.Projects, input.ResourceUUIDs); err != nil {
			return httpx.BadRequest(e, err.Error())
		}
	default:
		return httpx.BadRequest(e, "engine must be coolify or native")
	}
	for _, target := range []struct{ stack, agent string }{{input.SourceStackID, input.SourceAgentID}, {input.DestinationStackID, input.DestinationAgentID}} {
		if h.stackStore == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Stack ownership is unavailable", nil)
		}
		stack, err := h.stackStore.GetStack(e.Request.Context(), tenant, target.stack)
		if err != nil || stack == nil || stack.OwnerSubjectID != owner {
			return httpx.NotFound(e, "Relocation target not found")
		}
		if locked, err := h.lockedStackServices(e, tenant, target.stack, jobs.StackKitLifecycleAdvancedChangeSet); err != nil {
			return err
		} else if len(locked) > 0 {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A relocation target contains locked services", map[string]any{"locked_service_ids": locked})
		}
		if err := h.refuseDuringServerMaintenance(e, tenant, target.stack, target.agent); err != nil {
			return err
		}
	}
	ctx := e.Request.Context()
	if refusal := tenantguard.RequireChangePlan(ctx, tenant, owner); refusal != nil {
		return refusal
	}
	id, err := h.orch.EnqueueWorkloadRelocation(ctx, tenant, owner, e.Request.Header.Get("Idempotency-Key"), input, preenrollment.AgentCall(ctx))
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Relocation target not found")
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Relocation identity conflicts with an existing operation", nil)
	}
	if errors.Is(err, relocation.ErrPublicApprovalRequired) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Public relocation requires Gateway approval; no move was queued. Make a new request to ask for approval", map[string]any{"reason_code": err.Error()})
	}
	if err != nil {
		details := map[string]any{"reason": err.Error()}
		if errors.Is(err, jobs.ErrNativeMoveCommandChannelUnfenced) || errors.Is(err, jobs.ErrRelocationCommandChannelUnfenced) {
			// Refused before a job exists (APPLICATION-MOVE-UNWIND.md, section 5.3).
			details["reason_code"] = jobs.NativeMoveCommandChannelReasonCode
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Relocation prerequisites are unavailable", details)
	}
	engine := input.Engine
	if engine == "" {
		engine = jobs.RelocationEngineCoolify
	}
	return httpx.Success(e, http.StatusAccepted, map[string]any{"job_id": id, "kit_deployment_id": input.SourceStackID, "operation": "workload_relocation", "engine": engine, "source_retained": true})
}
