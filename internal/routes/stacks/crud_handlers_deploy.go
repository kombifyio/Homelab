package stacks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

func (h crudRouteHandlers) provisionStack(e *httpx.Event) error {
	if h.stackStore == nil || h.jobStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack provision authority is temporarily unavailable", map[string]any{
				"reason_code": "stack_provision_authority_unavailable",
				"retryable":   true,
			})
	}
	stackID := e.Request.PathValue("id")
	stack, findErr := h.findOwnedStoreStack(e, stackID)
	if findErr != nil {
		return findErr
	}
	idempotencyKey, idempotencyErr := readStackLifecycleIdempotencyKey(e.Request)
	if idempotencyErr != nil {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
			"Exactly one valid Idempotency-Key header is required when provision retries are keyed", map[string]any{
				"reason_code": "idempotency_key_invalid", "retryable": false,
			})
	}
	if idempotencyKey == "" {
		if activeErr := h.rejectActiveStoreStackDeploy(e, stack); activeErr != nil {
			return activeErr
		}
	} else {
		replayJobID, replayIDErr := orchestrator.ProvisionIdempotencyJobID(stack.TenantID, stack.OwnerSubjectID, stack.ID, idempotencyKey)
		if replayIDErr != nil {
			return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
				"Invalid Idempotency-Key header", map[string]any{"reason_code": "idempotency_key_invalid", "retryable": false})
		}
		if _, replayErr := h.jobStore.GetJob(e.Request.Context(), stack.TenantID, replayJobID); errors.Is(replayErr, controlplane.ErrNotFound) {
			if activeErr := h.rejectActiveStoreStackDeploy(e, stack); activeErr != nil {
				return activeErr
			}
		} else if replayErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"Provision retry state is temporarily unavailable", map[string]any{
					"reason_code": "provision_idempotency_unavailable", "retryable": true,
				})
		}
	}
	if idempotencyKey != "" && h.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Keyed provision retries require the durable orchestrator", map[string]any{
				"reason_code": "provision_idempotency_unavailable", "retryable": true,
			})
	}
	spec, msg := stackSpecFromRequestOrStore(e.Request.Body, stack)
	if msg != "" {
		return httpx.BadRequest(e, msg)
	}
	spec, providerErr := canonicalizeFreshProvisionSpec(spec)
	if providerErr != nil {
		return httpx.BadRequest(e, "Invalid provider selection: "+providerErr.Error(), nil)
	}

	ownerSpecAccess, ownerSpecErr := h.ownerSpecBootstrapAccessForStoreDeploy(e.Request.Context(), stack)
	if ownerSpecErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to issue owner bootstrap token", nil)
	}

	if h.orch != nil {
		jobID, provisionErr := h.orch.ProvisionStackWithOptions(stackID, spec, orchestrator.ProvisionStackOptions{
			RequestContext:     wikiInstallContext(e, stack.OwnerSubjectID, stack.TenantID),
			TenantID:           stack.TenantID,
			OwnerID:            stack.OwnerSubjectID,
			StackName:          stack.Name,
			IdempotencyKey:     idempotencyKey,
			OwnerSpecBootstrap: ownerSpecRuntimeBootstrap(ownerSpecAccess),
		})
		if provisionErr != nil {
			if errors.Is(provisionErr, jobs.ErrManagedWikiInstallNotAdmitted) {
				return managedWikiInstallRefusal(e)
			}
			if refusal := tenantguard.ExecutionRefusal(provisionErr); refusal != nil {
				return refusal
			}
			if errors.Is(provisionErr, orchestrator.ErrProvisionIdempotencyConflict) {
				return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
					"Idempotency-Key was already used for a different provision request", map[string]any{
						"reason_code": "idempotency_conflict", "retryable": false,
					})
			}
			h.markStackProvisionStartFailed(e.Request.Context(), stackID, stack.TenantID)
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Failed to start provisioning", map[string]any{
				"reason": provisionErr.Error(),
			})
		}
		return jobAccepted(e, "Provisioning started", jobID)
	}

	jobID, err := h.createQueuedJob(e, queuedJobParams{
		tenantID:    stack.TenantID,
		jobType:     "provision",
		stackID:     stackID,
		currentStep: "Queued (no orchestrator available)",
		stackStatus: "provisioning",
	})
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create job", nil)
	}
	return jobAccepted(e, "Provisioning job created (orchestrator not connected)", jobID)
}

func readStackLifecycleIdempotencyKey(request *http.Request) (string, error) {
	if request == nil {
		return "", nil
	}
	values := request.Header.Values("Idempotency-Key")
	if len(values) == 0 {
		return "", nil
	}
	if len(values) != 1 {
		return "", fmt.Errorf("multiple Idempotency-Key values")
	}
	return orchestrator.ValidateProvisionIdempotencyKey(values[0])
}

type deployStackRequest struct {
	CandidateSpec map[string]any `json:"candidate_spec,omitempty"`
	OwnerApproved bool           `json:"owner_approved,omitempty"`
	// FirstSetupApproval answers the document a refused deploy handed out for a
	// server that already runs a Home Assistant.
	FirstSetupApproval *firstSetupAnswer `json:"first_setup_approval,omitempty"`
}

func readOptionalDeployStackRequest(body io.ReadCloser) (deployStackRequest, error) {
	if body == nil {
		return deployStackRequest{}, nil
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return deployStackRequest{}, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return deployStackRequest{}, nil
	}
	var req deployStackRequest
	if err := decodeStrictJSONBody(bytes.NewReader(raw), &req); err != nil {
		return deployStackRequest{}, err
	}
	return req, nil
}

func (h crudRouteHandlers) deployStack(e *httpx.Event) error {
	if h.stackStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack deploy authority is temporarily unavailable", map[string]any{
				"reason_code": "stack_deploy_authority_unavailable",
				"retryable":   true,
			})
	}
	stackID := e.Request.PathValue("id")
	stack, findErr := h.findOwnedStoreStack(e, stackID)
	if findErr != nil {
		return findErr
	}
	deployReq, bodyErr := readOptionalDeployStackRequest(e.Request.Body)
	if bodyErr != nil {
		return httpx.BadRequest(e, "Invalid deploy request body", map[string]any{
			"reason_code": "invalid_deploy_body", "retryable": false,
		})
	}
	if deployReq.OwnerApproved && len(deployReq.CandidateSpec) == 0 {
		return httpx.BadRequest(e, "candidate_spec is required when owner_approved is set", map[string]any{
			"reason_code": "invalid_deploy_body", "retryable": false,
		})
	}
	firstSetup, approvalErr := h.readFirstSetupAnswer(e, stack, deployReq.FirstSetupApproval)
	if approvalErr != nil {
		return approvalErr
	}
	idempotencyKey, idempotencyErr := readStackLifecycleIdempotencyKey(e.Request)
	if idempotencyErr != nil {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
			"Exactly one valid Idempotency-Key header is required when deploy retries are keyed", map[string]any{
				"reason_code": "idempotency_key_invalid", "retryable": false,
			})
	}
	isIdempotencyReplay := false
	if idempotencyKey == "" {
		if activeErr := rejectActiveStoreStack(e, stack); activeErr != nil {
			return activeErr
		}
	} else if h.jobStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Deploy retry state is temporarily unavailable", map[string]any{
				"reason_code": "deploy_idempotency_unavailable", "retryable": true,
			})
	} else {
		replayJobID, replayIDErr := orchestrator.DeployIdempotencyJobID(stack.TenantID, stack.OwnerSubjectID, stack.ID, idempotencyKey)
		if replayIDErr != nil {
			return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
				"Invalid Idempotency-Key header", map[string]any{"reason_code": "idempotency_key_invalid", "retryable": false})
		}
		if _, replayErr := h.jobStore.GetJob(e.Request.Context(), stack.TenantID, replayJobID); errors.Is(replayErr, controlplane.ErrNotFound) {
			if activeErr := rejectActiveStoreStack(e, stack); activeErr != nil {
				return activeErr
			}
		} else if replayErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"Deploy retry state is temporarily unavailable", map[string]any{
					"reason_code": "deploy_idempotency_unavailable", "retryable": true,
				})
		} else {
			isIdempotencyReplay = true
		}
	}
	// A rollout saves recovery material and StackKit outputs in the owner's
	// kombify Wallet, so it does not start while Homelab may not save there.
	if walletErr := h.requireWalletCreateRight(e, stack.OwnerSubjectID); walletErr != nil {
		return walletErr
	}
	if h.orch == nil {
		return deployOrchestratorUnavailable(e, stackID)
	}
	if !isIdempotencyReplay {
		if len(deployReq.CandidateSpec) > 0 {
			var settleErr error
			stack, settleErr = h.admitNotAppliedDeploySettlement(e, stack, deployReq.CandidateSpec, deployReq.OwnerApproved)
			if settleErr != nil {
				return settleErr
			}
		}
		pending, migrateErr := controlplane.PendingSettlementOf(stack.Config)
		// While the owner's choice waits there is nothing to migrate: the
		// orchestrator refuses the deploy, or starts it with the choice when the
		// server the choice was sent to was given up.
		if migrateErr == nil && pending == nil {
			stack, migrateErr = h.ensureStoredStackSpecBootstrapLevel(e.Request.Context(), stack)
		}
		if migrateErr != nil {
			return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Stored StackSpec migration failed", map[string]any{"cause": migrateErr.Error()})
		}
	}

	// The create-time owner-spec bootstrap token (15 min TTL) is long expired by
	// "Review + Start", so every rollout mints fresh canonical access.
	ownerSpecAccess, ownerSpecErr := h.ownerSpecBootstrapAccessForStoreDeploy(e.Request.Context(), stack)
	if ownerSpecErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to issue owner bootstrap token", nil)
	}

	jobID, deployErr := h.orch.DeployStackWithOptions(stackID, orchestrator.ProvisionStackOptions{
		RequestContext:     wikiInstallContext(e, stack.OwnerSubjectID, stack.TenantID),
		TenantID:           stack.TenantID,
		OwnerID:            stack.OwnerSubjectID,
		StackName:          stack.Name,
		IdempotencyKey:     idempotencyKey,
		OwnerSpecBootstrap: ownerSpecRuntimeBootstrap(ownerSpecAccess),
		FirstSetupApproval: firstSetup,
	})
	if deployErr != nil {
		return h.deployStartError(e, stackID, deployErr)
	}
	return deployAccepted(e, jobID, ownerSpecAccess)
}

func deployOrchestratorUnavailable(e *httpx.Event, stackID string) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Rollout execution is unavailable; no orchestrator is connected", map[string]any{
		"stack_id":    stackID,
		"retryable":   true,
		"reason_code": "rollout_executor_unavailable",
	})
}

// deployStartError maps orchestrator deploy-start failures onto the existing
// response contract shared by both deploy paths.
func (h crudRouteHandlers) deployStartError(e *httpx.Event, stackID string, deployErr error) error {
	if errors.Is(deployErr, jobs.ErrManagedWikiInstallNotAdmitted) {
		return managedWikiInstallRefusal(e)
	}
	if refusal := tenantguard.ExecutionRefusal(deployErr); refusal != nil {
		return refusal
	}
	var firstSetup *jobs.FirstSetupRefusal
	if errors.As(deployErr, &firstSetup) {
		return firstSetupRefused(e, stackID, firstSetup)
	}
	if errors.Is(deployErr, orchestrator.ErrModernChangeUnfinished) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, modernChangeUnfinishedMessage, map[string]any{
			"reason_code": modernChangeUnfinishedReason, "retryable": true, "stack_id": stackID,
		})
	}
	if errors.Is(deployErr, orchestrator.ErrDeployIdempotencyConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Idempotency-Key was already used for a different deploy request", map[string]any{
				"reason_code": "idempotency_conflict", "retryable": false,
			})
	}
	if errors.Is(deployErr, orchestrator.ErrDeployRuntimeEvidenceUnavailable) {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Canonical Guard runtime evidence is temporarily unavailable", map[string]any{
			"stack_id":    stackID,
			"retryable":   true,
			"reason_code": "deploy_runtime_evidence_unavailable",
		})
	}
	if errors.Is(deployErr, orchestrator.ErrNoAssignedWorkers) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Connect at least one assigned server with a fresh canonical Guard heartbeat before rollout", map[string]any{
			"stack_id": stackID,
		})
	}
	return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Failed to start deployment", map[string]any{
		"reason": deployErr.Error(),
	})
}

// deployAccepted mirrors jobAccepted but also surfaces the freshly minted
// owner-spec bootstrap access on the deploy response for observability.
func deployAccepted(e *httpx.Event, jobID string, access ownerSpecBootstrapAccess) error {
	return httpx.Success(e, http.StatusAccepted, addOwnerSpecResponseFields(e.Request.Context(), map[string]any{
		"success": true,
		"message": "Deployment started",
		"job_id":  jobID,
	}, access))
}
