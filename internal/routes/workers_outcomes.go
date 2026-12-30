package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
)

// outcomeResolutionStepUpMaxAge bounds how old the multi-factor sign-in behind
// an operator release of an unresolved outcome may be. Releasing the fence lets
// conflicting work run against a server whose state is unknown, so it needs the
// same fresh step-up as a reboot.
const outcomeResolutionStepUpMaxAge = 300 * time.Second

// WorkerOutcomeControl is the operator side of the typed command rendezvous.
type WorkerOutcomeControl interface {
	ListUnresolvedOutcomes(ctx context.Context, tenantID, agentID string) ([]agentcontrol.UnresolvedOutcome, error)
	ResolveOutcomeByOperator(ctx context.Context, req agentcontrol.OperatorResolution) (guardbinding.ResultReport, error)
}

// RollbackGapOutcomeControl lists and commits independently verified owner
// resolutions for blocked governed rollback runs whose command record was
// already removed.
type RollbackGapOutcomeControl interface {
	ListBlockedRollbackGaps(ctx context.Context, tenantID, ownerID, agentID string) ([]workflow.BlockedRollbackGap, error)
	ResolveBlockedRollbackGap(ctx context.Context, req workflow.ResolveRollbackGapRequest) (workflow.RollbackGapResolution, error)
}

// Guard side of the same rendezvous: operator resolutions handed to a Guard that
// still holds the command as unsettled.
type workerOutcomeNotices interface {
	OperatorResolutionsForTenant(ctx context.Context, tenantID, agentID string, known []string) ([]guardbinding.OperatorResolutionNotice, error)
}

var resolveOutcomeRequestFields = map[string]bool{"disposition": true, "expected_revision": true, "note": true}

var verifyRollbackRequestFields = map[string]bool{"disposition": true, "expected_revision": true, "note": true, "rollback_run_id": true}

type resolveOutcomeRequest struct {
	RollbackRunID    string `json:"rollback_run_id,omitempty"`
	Disposition      string `json:"disposition"`
	ExpectedRevision int64  `json:"expected_revision"`
	Note             string `json:"note"`
}

type resolveOutcomeResponse struct {
	CommandID   string `json:"command_id"`
	Revision    int64  `json:"revision"`
	Disposition string `json:"disposition"`
	Actor       string `json:"actor"`
	Released    bool   `json:"fence_released"`
}

// ownedWorkerForOutcomes authenticates the operator and proves that the worker
// belongs to the caller inside the caller's tenant. A worker of another tenant
// or owner is indistinguishable from a missing one.
func (h workerRouteHandlers) ownedWorkerForOutcomes(e *httpx.Event, capability string) (ownerID, tenantID, workerID string, control WorkerOutcomeControl, err error) {
	ownerID, authErr := requireWorkerOwner(e)
	if authErr != nil || ownerID == "" {
		return "", "", "", nil, authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if tenantErr != nil {
		return "", "", "", nil, tenantErr
	}
	control, ok := h.typedControl.(WorkerOutcomeControl)
	if !ok {
		return "", "", "", nil, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Durable Guard outcomes are unavailable", nil)
	}
	workerID = strings.TrimSpace(e.Request.PathValue("id"))
	worker, getErr := h.wst.GetWorker(e.Request.Context(), tenantID, workerID)
	if errors.Is(getErr, controlplane.ErrNotFound) || (getErr == nil && (worker == nil || worker.OwnerSubjectID != ownerID)) {
		return "", "", "", nil, httpx.NotFound(e, "Worker not found")
	}
	if getErr != nil {
		return "", "", "", nil, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to read worker", nil)
	}
	return ownerID, tenantID, workerID, control, nil
}

func (h workerRouteHandlers) listUnresolvedOutcomes(e *httpx.Event) error {
	ownerID, tenantID, workerID, control, err := h.ownedWorkerForOutcomes(e, "homelab.workers.outcomes.list")
	if err != nil || ownerID == "" {
		return err
	}
	outcomes, listErr := control.ListUnresolvedOutcomes(e.Request.Context(), tenantID, workerID)
	if listErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Unresolved outcomes are unavailable", nil)
	}
	if outcomes == nil {
		outcomes = []agentcontrol.UnresolvedOutcome{}
	}
	if h.rollbackGaps != nil && inventoryOwnerInPerson(e) {
		gaps, gapErr := h.listBlockedRollbackOutcomes(e.Request.Context(), tenantID, ownerID, workerID)
		if gapErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Unresolved outcomes are unavailable", nil)
		}
		outcomes = append(outcomes, gaps...)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, map[string]any{"worker_id": workerID, "outcomes": outcomes})
}

func (h workerRouteHandlers) listBlockedRollbackOutcomes(ctx context.Context, tenantID, ownerID, workerID string) ([]agentcontrol.UnresolvedOutcome, error) {
	gaps, err := h.rollbackGaps.ListBlockedRollbackGaps(ctx, tenantID, ownerID, workerID)
	if err != nil {
		return nil, err
	}
	// A Guard command and separate rollback runs can refer to the same ID.
	// Only duplicate rows for the exact same rollback attempt are equivalent.
	type attempt struct{ run, command string }
	seen := make(map[attempt]bool, len(gaps))
	out := make([]agentcontrol.UnresolvedOutcome, 0, len(gaps))
	for _, gap := range gaps {
		key := attempt{gap.RunID, gap.MissingCommandID}
		if key.run == "" || key.command == "" || seen[key] {
			continue
		}
		if err := h.authorizeRollbackGapServer(ctx, tenantID, ownerID, gap.ServerID, workerID); err != nil {
			if errors.Is(err, controlplane.ErrNotFound) {
				continue
			}
			return nil, err
		}
		seen[key] = true
		since := gap.DetectedAt.UTC()
		out = append(out, agentcontrol.UnresolvedOutcome{
			RollbackRunID:   gap.RunID,
			CommandID:       gap.MissingCommandID,
			Operation:       agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK.String(),
			State:           agentcontrol.OutcomeNeedsOperator,
			Revision:        gap.Revision,
			Reason:          gap.Gap,
			Escalated:       true,
			UnresolvedSince: since,
			NeedsOperatorAt: since,
		})
	}
	return out, nil
}

func (h workerRouteHandlers) authorizeRollbackGapServer(ctx context.Context, tenantID, ownerID, serverID, workerID string) error {
	if h.serverStore == nil || strings.TrimSpace(serverID) == "" {
		return controlplane.ErrNotFound
	}
	server, err := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil {
		return err
	}
	if server == nil || server.OwnerSubjectID != ownerID || server.WorkerID != workerID {
		return controlplane.ErrNotFound
	}
	return nil
}

// resolveOutcome releases the fence of an unresolved outcome_unknown with an
// explicit operator disposition. The actor is the authenticated subject, the
// person's step-up must be fresh (an agent acting for the person needs none)
// and the revision the operator saw must still be the current one.
func (h workerRouteHandlers) resolveOutcome(e *httpx.Event) error {
	ownerID, tenantID, workerID, control, err := h.ownedWorkerForOutcomes(e, "homelab.workers.outcomes.resolve")
	if err != nil || ownerID == "" {
		return err
	}
	agentID, admitted := freshPersonOrActingAgent(e.Request.Context(), h.entitlements, time.Now().UTC(), outcomeResolutionStepUpMaxAge)
	if !admitted {
		message, details := stepUpRefusal(e.Request.Context(), "A fresh multi-factor sign-in is required to release an unresolved outcome", "outcome_resolution_step_up_required")
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, message, details)
	}
	request, valid := readOutcomeResolution(e, resolveOutcomeRequestFields)
	if !valid {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	commandID := strings.TrimSpace(e.Request.PathValue("command_id"))
	disposition := strings.ToLower(strings.TrimSpace(request.Disposition))
	report, resolveErr := control.ResolveOutcomeByOperator(e.Request.Context(), agentcontrol.OperatorResolution{
		TenantID: tenantID, AgentID: workerID, CommandID: commandID, ActorID: ownerID,
		Disposition: disposition, Note: request.Note, ExpectedRevision: request.ExpectedRevision,
	})
	if resolveErr != nil {
		var denial *guardbinding.Denial
		switch {
		case errors.As(resolveErr, &denial):
			status := http.StatusConflict
			if denial.Code == guardbinding.CodeOperatorNotAllowed {
				status = http.StatusBadRequest
			}
			return httpx.Error(e, status, ksapi.ErrCodeConflict, denial.Message, map[string]any{"reason": denial.Code, "guidance": denial.Guidance})
		case errors.Is(resolveErr, agentcontrol.ErrCommandNotPending):
			return httpx.NotFound(e, "Operation not found")
		default:
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve the outcome", nil)
		}
	}
	slog.Warn("guard_outcome_operator_resolution", "tenant_id", tenantID, "worker_id", workerID, "command_id", commandID,
		"revision", report.Revision, "disposition", report.Resolution, "actor", ownerID, "agent_id", agentID)
	return httpx.Success(e, http.StatusOK, resolveOutcomeResponse{
		CommandID: commandID, Revision: report.Revision, Disposition: report.Resolution, Actor: ownerID, Released: true,
	})
}

func readOutcomeResolution(e *httpx.Event, fields map[string]bool) (request resolveOutcomeRequest, valid bool) {
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, 4097))
	if readErr != nil || len(raw) > 4096 || !exactJSONObjectKeys(raw, fields) {
		return request, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return request, false
	}
	return request, true
}

// verifyRollback records an observation about a missing command. A separate
// personal action keeps an ordinary operator release from ever settling a
// rollback, even when the record disappears between the list and the decision.
func (h workerRouteHandlers) verifyRollback(e *httpx.Event) error {
	ownerID, tenantID, workerID, _, err := h.ownedWorkerForOutcomes(e, "homelab.workers.outcomes.resolve")
	if err != nil || ownerID == "" {
		return err
	}
	if !inventoryOwnerInPerson(e) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can verify a rollback in person", map[string]any{"reason": reasonHouseholdDecision, "retryable": false})
	}
	now := time.Now().UTC()
	if !entitlementGateOrHosted(h.entitlements).FreshMultiFactor(e.Request.Context(), now, outcomeResolutionStepUpMaxAge) {
		message, details := stepUpRefusal(e.Request.Context(), "A fresh multi-factor sign-in is required to verify the rollback", "outcome_resolution_step_up_required")
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, message, details)
	}
	if h.rollbackGaps == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Rollback records are unavailable", nil)
	}
	request, valid := readOutcomeResolution(e, verifyRollbackRequestFields)
	if !valid || strings.TrimSpace(request.RollbackRunID) == "" {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	commandID := strings.TrimSpace(e.Request.PathValue("command_id"))
	disposition := strings.ToLower(strings.TrimSpace(request.Disposition))
	res, err := h.rollbackGaps.ResolveBlockedRollbackGap(e.Request.Context(), workflow.ResolveRollbackGapRequest{
		TenantID:         tenantID,
		OwnerID:          ownerID,
		AgentID:          workerID,
		CommandID:        commandID,
		Disposition:      disposition,
		ExpectedRevision: request.ExpectedRevision,
		Note:             request.Note,
		Now:              now,
		RunID:            request.RollbackRunID,
	})
	if err != nil {
		switch {
		case errors.Is(err, workflow.ErrNotFound), errors.Is(err, controlplane.ErrNotFound):
			return httpx.NotFound(e, "Operation not found")
		case errors.Is(err, workflow.ErrRollbackGapNotAllowed):
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeConflict,
				"A verified outcome (verified_applied or verified_not_applied), the revision you saw and a note of at most 400 bytes are required",
				map[string]any{
					"reason":   guardbinding.CodeOperatorNotAllowed,
					"guidance": "Check the server independently, choose verified_applied or verified_not_applied, and describe what you verified.",
				})
		case errors.Is(err, workflow.ErrRollbackGapRevisionStale):
			denial := guardbinding.Denyf(guardbinding.CodeOutcomeRevisionStale, "the blocked rollback outcome changed since revision %d", request.ExpectedRevision)
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, denial.Message, map[string]any{"reason": denial.Code, "guidance": denial.Guidance})
		case errors.Is(err, workflow.ErrRollbackGapNotOpen):
			denial := guardbinding.Denyf(guardbinding.CodeOutcomeNotUnresolved, "the blocked rollback outcome is no longer open")
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, denial.Message, map[string]any{"reason": denial.Code, "guidance": denial.Guidance})
		default:
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve the outcome", nil)
		}
	}
	slog.Warn("governed_rollback_gap_operator_resolution", "tenant_id", tenantID, "worker_id", workerID, "run_id", res.RunID,
		"command_id", commandID, "rollback_gap", res.Gap, "revision", res.Revision, "disposition", res.Disposition,
		"actor", ownerID)
	return httpx.Success(e, http.StatusOK, resolveOutcomeResponse{
		CommandID: commandID, Revision: res.Revision, Disposition: res.Disposition, Actor: ownerID, Released: false,
	})
}
