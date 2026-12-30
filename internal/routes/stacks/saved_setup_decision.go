package stacks

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
)

const (
	reasonSavedSetupPersonOnly   = "saved_setup_owner_person_only"
	reasonSavedSetupConfirmation = "saved_setup_confirmation_required"
	reasonSavedSetupChanged      = "saved_setup_changed"
)

// SavedSetupDecision is what the owner decides after a rollback that kept the
// saved setup: apply the setup, the undone change included, or not. Nothing
// applies it before.
type SavedSetupDecision struct {
	ReasonCode string `json:"reason_code"`
	Message    string `json:"message"`
	// SpecSHA256 names the setup saved now; the confirmation repeats it.
	SpecSHA256        string    `json:"spec_sha256"`
	JobID             string    `json:"job_id,omitempty"`
	AgentID           string    `json:"agent_id,omitempty"`
	RollbackTargetRef string    `json:"rollback_target_ref,omitempty"`
	RolledBackAt      time.Time `json:"rolled_back_at,omitzero"`
}

// SavedSetupDecisionForStack returns the open decision, nil when none is.
func SavedSetupDecisionForStack(stack *controlplane.Stack) *SavedSetupDecision {
	if stack == nil || controlplane.RequireDecidedRollback(stack.Config) == nil {
		return nil
	}
	decision := &SavedSetupDecision{}
	if record, err := controlplane.RolledBackSetupOf(stack.Config); err == nil && record != nil {
		decision = &SavedSetupDecision{ReasonCode: record.Reason, Message: jobs.SavedSetupMessage(record.Reason), JobID: record.JobID,
			AgentID: record.AgentID, RollbackTargetRef: record.RollbackTargetRef, RolledBackAt: record.RolledBackAt}
	}
	if digest, err := controlplane.StoredSpecDigest(stack.Config); err == nil {
		decision.SpecSHA256 = digest
	}
	return decision
}

type confirmSavedSetupRequest struct {
	SpecSHA256 string `json:"spec_sha256"`
	Confirmed  bool   `json:"confirmed"`
}

// confirmSavedSetup handles POST /api/v1/stacks/{id}/saved-setup/confirm. It
// starts nothing: rollouts and changes of the setup are admitted again.
func (h crudRouteHandlers) confirmSavedSetup(e *httpx.Event) error {
	stack, err := h.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	if !OwnerInPerson(e, h.deploymentMode) {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can confirm the saved setup, signed in personally",
			map[string]any{detailsKeyReasonCode: reasonSavedSetupPersonOnly, "retryable": false})
	}
	var request confirmSavedSetupRequest
	if err := decodeStrictJSONBody(e.Request.Body, &request); err != nil || !request.Confirmed || request.SpecSHA256 == "" {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Confirm the saved setup by its digest",
			map[string]any{detailsKeyReasonCode: reasonSavedSetupConfirmation, "retryable": false})
	}
	digest, err := controlplane.StoredSpecDigest(stack.Config)
	if err != nil {
		return httpx.NewInternalServerError("The saved setup cannot be read", nil)
	}
	if digest != request.SpecSHA256 {
		return savedSetupChanged(e)
	}
	record, _ := controlplane.RolledBackSetupOf(stack.Config)
	if controlplane.RequireDecidedRollback(stack.Config) != nil {
		_, err := h.stackStore.CompareAndSwapStackConfig(e.Request.Context(), controlplane.StackConfigCAS{
			TenantID: stack.TenantID, StackID: stack.ID, ExpectedUpdatedAt: stack.UpdatedAt, Config: stack.Config,
			RolledBackSetup: &controlplane.RolledBackSetupWrite{},
		})
		if errors.Is(err, controlplane.ErrConflict) {
			return savedSetupChanged(e)
		}
		if err != nil {
			logger.Get().Warn("saved_setup_confirmation_not_saved", "stack_id", stack.ID, "error", err)
			return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The confirmation could not be saved",
				map[string]any{detailsKeyReasonCode: "saved_setup_state_unavailable", "retryable": true})
		}
		h.recordSavedSetupConfirmed(e, stack, record, digest)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"status": "confirmed", "spec_sha256": digest})
}

func savedSetupChanged(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The saved setup changed since you looked at it",
		map[string]any{detailsKeyReasonCode: reasonSavedSetupChanged, "retryable": true, "guidance": "Reload the server page, check the saved setup and confirm again."})
}

func (h crudRouteHandlers) recordSavedSetupConfirmed(e *httpx.Event, stack *controlplane.Stack, record *controlplane.RolledBackSetup, digest string) {
	details := map[string]any{"resource_type": "stack", "resource_id": stack.ID, "spec_sha256": digest}
	if record != nil {
		details["rollback_job_id"], details["rollback_target_ref"], details[detailsKeyReasonCode] = record.JobID, record.RollbackTargetRef, record.Reason
	}
	logger.Get().Info("saved_setup_confirmed", "stack_id", stack.ID, "spec_sha256", digest)
	if h.activityStore == nil {
		return
	}
	if _, err := h.activityStore.AppendActivity(e.Request.Context(), controlplane.ActivityEvent{
		ID: uuid.NewString(), TenantID: stack.TenantID, StackID: stack.ID, ActorSubjectID: stack.OwnerSubjectID,
		Action: "stack.saved_setup.confirmed", Category: "stack", Severity: "info",
		Message: "The owner confirmed the saved setup after a rollback", Details: details,
	}); err != nil {
		logger.Get().Warn("saved_setup_audit_failed", "stack_id", stack.ID, "error", err)
	}
}
