package stacks

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

type retryStackRolloutRequest struct {
	SourceJobID     string         `json:"source_job_id"`
	LeaseID         string         `json:"lease_id"`
	CandidateSpec   map[string]any `json:"candidate_spec,omitempty"`
	OwnerApproved   bool           `json:"owner_approved,omitempty"`
	CurrentSpecHash *string        `json:"current_spec_hash,omitempty"`
}

//nolint:dupl // Keep the typed retry contract explicit; authorization, bootstrap, and response projection are shared with enrollment recovery.
func (h crudRouteHandlers) retryStackRollout(e *httpx.Event) error {
	stack, err := h.requireRecoveryStack(e, rolloutRetryUnavailable, "The durable exact rollout retry service is not configured")
	if err != nil {
		return err
	}
	var req retryStackRolloutRequest
	if decodeErr := decodeStrictJSONBody(e.Request.Body, &req); decodeErr != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid exact rollout retry request", map[string]any{
			detailsKeyReasonCode: "invalid_rollout_retry_body",
		})
	}
	req.SourceJobID = strings.TrimSpace(req.SourceJobID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	// Without a failed deploy job only the owner's exact privileged route
	// settlement may start a rollout; the orchestrator refuses any other
	// candidate without source_job_id.
	if (req.SourceJobID == "" && len(req.CandidateSpec) == 0) || req.LeaseID == "" {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "source_job_id and lease_id are required", map[string]any{
			detailsKeyReasonCode: "rollout_retry_target_required",
		})
	}
	currentSpecHash := ""
	if req.CurrentSpecHash != nil {
		currentSpecHash = *req.CurrentSpecHash
		if currentSpecHash == "" {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "current_spec_hash must be a normalized SHA-256 binding", map[string]any{
				detailsKeyReasonCode: "invalid_rollout_retry_current_spec_hash",
			})
		}
	}
	committed, _ := stackSpecMapFromValue(stack.Config[stackConfigKeySpecV2])
	switch {
	case orchestrator.ApprovedPrivilegedRouteSettlement(stack.Config, req.CandidateSpec):
		settled := req.CandidateSpec
		if len(settled) == 0 {
			settled = committed
		}
		if decisionErr := h.admitApprovedPrivilegedRouteSettlementReplay(e, settled); decisionErr != nil {
			return decisionErr
		}
	case len(req.CandidateSpec) > 0:
		if decisionErr := h.admitPrivilegedRouteDecision(e, committed, req.CandidateSpec); decisionErr != nil {
			return decisionErr
		}
	}
	var ownerSpecAccess ownerSpecBootstrapAccess
	result, retryErr := h.orch.RetryRollout(orchestrator.RolloutRetryRequest{
		RequestContext: wikiInstallContext(e, stack.OwnerSubjectID, stack.TenantID), StackID: stack.ID, TenantID: stack.TenantID,
		OwnerID: stack.OwnerSubjectID, StackName: stack.Name, SourceJobID: req.SourceJobID,
		LeaseID:       req.LeaseID,
		CandidateSpec: req.CandidateSpec, OwnerApproved: req.OwnerApproved,
		CurrentSpecHash:         currentSpecHash,
		IssueOwnerSpecBootstrap: h.recoveryOwnerSpecIssuer(e.Request.Context(), stack, &ownerSpecAccess),
	})
	if retryErr != nil {
		return writeRolloutRetryError(e, retryErr)
	}
	return writeRecoveryAccepted(e, recoveryAcceptedResponse{
		Message: "Exact rollout retry accepted", StackID: stack.ID, JobID: result.JobID,
		SourceJobID: req.SourceJobID, LeaseID: result.LeaseID, ServerID: result.ServerID, Replay: result.IdempotentReplay,
	}, ownerSpecAccess)
}

func writeRolloutRetryError(e *httpx.Event, err error) error {
	if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
		return managedWikiInstallRefusal(e)
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	var notYet *orchestrator.RolloutRetryNotYetError
	if errors.As(err, &notYet) {
		retryAfter := notYet.RetryAfter.UTC()
		seconds := int64(math.Ceil(time.Until(retryAfter).Seconds()))
		if seconds < 1 {
			seconds = 1
		}
		e.Response.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The certificate authority refuses this address until its retry-after time", map[string]any{
			detailsKeyReasonCode: "rollout_retry_before_retry_after",
			"retryable":          true,
			"retry_after":        retryAfter.Format(time.RFC3339),
		})
	}
	switch {
	case errors.Is(err, orchestrator.ErrDeployRuntimeEvidenceUnavailable):
		return rolloutRetryUnavailable(e, "Canonical Guard runtime evidence is temporarily unavailable")
	case errors.Is(err, orchestrator.ErrNoAssignedWorkers):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The managed server is not currently connected through kombify Guard", map[string]any{
			detailsKeyReasonCode: "rollout_retry_guard_not_connected",
		})
	case errors.Is(err, orchestrator.ErrRolloutRetryInvalid), errors.Is(err, stackrouting.ErrInvalid), errors.Is(err, stackrouting.ErrIdempotencyConflict):
		// One reason code covered a dozen distinct rejections, so an operator
		// could not tell "wrong lease" from "wrong job type" from "stack in the
		// wrong state". The bounded detail names the invariant that refused.
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The failed rollout no longer matches this stack and exact active lease", map[string]any{
			detailsKeyReasonCode: "rollout_retry_conflict",
			"detail":             rolloutRetryConflictDetail(err),
		})
	case errors.Is(err, orchestrator.ErrRolloutRetryUnavailable), errors.Is(err, stackrouting.ErrUnavailable):
		return rolloutRetryUnavailable(e, "Exact rollout retry is temporarily unavailable")
	default:
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to retry rollout", map[string]any{
			detailsKeyReasonCode: "rollout_retry_internal",
		})
	}
}

// rolloutRetryConflictDetail reduces a rejection to the bounded invariant name
// the orchestrator reported. These messages name a binding or a state, never an
// observed secret or a caller-supplied value, so they are safe to return to the
// owner who asked for the retry.
func rolloutRetryConflictDetail(err error) string {
	if err == nil {
		return ""
	}
	detail := err.Error()
	if _, remainder, found := strings.Cut(detail, ": "); found {
		detail = remainder
	}
	detail = strings.TrimSpace(detail)
	if len(detail) > 200 {
		detail = detail[:200]
	}
	return detail
}

func rolloutRetryUnavailable(e *httpx.Event, message string) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, message, map[string]any{
		detailsKeyReasonCode: "rollout_retry_unavailable",
	})
}
