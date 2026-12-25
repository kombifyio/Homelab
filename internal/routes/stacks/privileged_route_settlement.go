package stacks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/mcporiginauth"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// privilegedRouteSettlementMFAMaxAge bounds the second factor that approves
// keeping an administration surface reachable from outside.
const privilegedRouteSettlementMFAMaxAge = 5 * time.Minute

const (
	reasonPrivilegedRoutePersonOnly = "privileged_route_owner_decision_person_only"
	reasonPrivilegedRouteStepUp     = "privileged_route_owner_step_up_required"
	// A self-hosted control plane has no signed second factor to verify.
	reasonPrivilegedRouteStepUpUnavailable = "privileged_route_owner_step_up_unavailable"
)

// StoredStackSpec returns the StackSpec v2 a stack stores, nil without one.
func StoredStackSpec(stack *controlplane.Stack) map[string]any {
	if stack == nil {
		return nil
	}
	spec, _ := stackSpecMapFromValue(stack.Config[stackConfigKeySpecV2])
	return spec
}

// PrivilegedRouteDecisionForStack prepares the owner's decision for a stack
// whose stored StackSpec keeps a privileged route reachable without the owner
// opt-in: the settings the current release refuses, and per choice the
// corrected StackSpec the pinned StackKits CLI accepts. Without that CLI the
// decision is prepared from the document alone. The stored StackSpec stays the
// refused one until the server applied a choice, so the decision stays too, with
// the state of the choice already sent. nil when nothing waits for the owner.
func PrivilegedRouteDecisionForStack(ctx context.Context, stack *controlplane.Stack, jobStore controlplane.JobStore) *specv2.PrivilegedRouteDecision {
	committed := StoredStackSpec(stack)
	if len(specv2.LegacyPrivilegedPolicies(committed)) == 0 {
		return nil
	}
	var decision *specv2.PrivilegedRouteDecision
	if corrector, ok := currentSpecMigrator().(specv2.PrivilegedRouteCorrector); ok {
		decision = corrector.CorrectPrivilegedRoutes(ctx, committed)
	} else {
		decision = specv2.PreparePrivilegedRouteDecision(committed)
	}
	if !orchestrator.CanSettlePrivilegedRoutes(stack.Status, stack.Config) {
		decision = decision.WithoutAppliedStackSpec()
	}
	if !tenantguard.Active() {
		decision = decision.WithoutRemoteReach()
	}
	pending, err := controlplane.PendingSettlementOf(stack.Config)
	if err != nil || pending == nil {
		return decision
	}
	return decision.WithAttempt(settlementAttempt(ctx, stack, pending, jobStore), pending.Candidate)
}

// settlementAttempt reads the rollout the choice is bound to. Only a rollout
// that still can finish is running: one that failed, was cancelled by a
// shutdown, or never came to exist leaves the choice open for another attempt.
func settlementAttempt(ctx context.Context, stack *controlplane.Stack, pending *controlplane.PendingSettlement, jobStore controlplane.JobStore) string {
	if jobStore == nil {
		return specv2.PrivilegedRouteAttemptFailed
	}
	job, err := jobStore.GetJob(ctx, stack.TenantID, pending.JobID)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return specv2.PrivilegedRouteAttemptRunning
	}
	if err == nil && orchestrator.JobStateInFlight(job.State) {
		return specv2.PrivilegedRouteAttemptRunning
	}
	return specv2.PrivilegedRouteAttemptFailed
}

// refuseRefusedStackSpecChange answers a change of a stack whose stored
// StackSpec the current release refuses: it names the settings and the way to
// correct them, instead of failing later in a migration or on the server. The
// correction itself goes only through the exact rollout retry, which asks for
// the owner. The document alone answers this, so no StackKits CLI runs.
func refuseRefusedStackSpecChange(e *httpx.Event, stack *controlplane.Stack) error {
	decision := specv2.PreparePrivilegedRouteDecision(StoredStackSpec(stack))
	if decision == nil {
		return nil
	}
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict,
		"This server's saved settings are no longer accepted: "+strings.Join(decision.RefusedFields, ", "), map[string]any{
			"reason_code": tenantguard.ReasonStackSpecCorrectionRequired, "retryable": false, "refused_fields": decision.RefusedFields,
			"guidance": tenantguard.StackSpecCorrectionGuidance,
		})
}

// admitPrivilegedRouteDecision lets a candidate StackSpec through only when
// the person who owns the stack asks for it, whenever the candidate decides
// how a privileged access policy is reached: it settles a policy the stored
// intent keeps reachable without the owner opt-in, or it opens administration
// the stored intent keeps local-only.
// Narrowing to local-only needs the owner's own request; keeping or opening
// remote reach also needs a fresh multi-factor sign-in signed by the Gateway.
// An agent may prepare the candidate and read the notice; it never decides.
// A self-hosted control plane has no Gateway envelope and so no signed second
// factor: there the owner's browser session may narrow administration, and
// remote reach stays a decision taken on the server itself.
func (h crudRouteHandlers) admitPrivilegedRouteDecision(e *httpx.Event, committed, candidate map[string]any) error {
	choices := specv2.ClassifyPrivilegedRouteSettlement(committed, candidate)
	if len(choices) == 0 {
		return nil
	}
	return h.requireOwnerPrivilegedRouteDecision(e, specv2.PrivilegedRouteNotices(candidate, choices), choices)
}

func (h crudRouteHandlers) requireOwnerPrivilegedRouteDecision(e *httpx.Event, notices []specv2.PrivilegedRouteNotice, choices map[string]string) error {
	if h.deploymentMode.IsSelfHosted() {
		for _, choice := range choices {
			if choice == specv2.PrivilegedRouteKeepRemote {
				return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
					"Keeping administration reachable from outside needs a confirmation this control plane cannot verify", map[string]any{
						"reason_code": reasonPrivilegedRouteStepUpUnavailable, "retryable": false, "notices": notices,
						"guidance": "Choose local-only administration here, or set the opt-in on the server with the StackKits CLI.",
					})
			}
		}
	}
	if !OwnerInPerson(e, h.deploymentMode) {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"How administration is reached is the owner's decision", map[string]any{
				"reason_code": reasonPrivilegedRoutePersonOnly, "retryable": false, "notices": notices,
				"guidance": "Show the owner these notices; the owner confirms the choice in Homelab.",
			})
	}
	if h.deploymentMode.IsSelfHosted() {
		return nil
	}
	claims, _ := middleware.VerifiedStepUpFromContext(e.Request.Context())
	for _, choice := range choices {
		if choice != specv2.PrivilegedRouteKeepRemote {
			continue
		}
		if !claims.FreshMultiFactor(time.Now().UTC(), privilegedRouteSettlementMFAMaxAge) {
			return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
				"A fresh multi-factor sign-in is required to keep administration reachable from outside", map[string]any{
					"reason_code": reasonPrivilegedRouteStepUp, "retryable": true, "notices": notices,
					"guidance": "Confirm with your second factor, then repeat the request within five minutes.",
				})
		}
		break
	}
	return nil
}

// OwnerInPerson reports the owner's own sign-in, for a decision an agent, a
// service, a tool key or a delegated token that carries the owner's subject must
// not take. Through the Gateway the signed principal decides. A self-hosted
// control plane has no such envelope; there it is the browser session, never a
// bearer token.
func OwnerInPerson(e *httpx.Event, mode config.DeploymentMode) bool {
	ctx := e.Request.Context()
	if _, viaMCP := mcporiginauth.FromContext(ctx); viaMCP || preenrollment.AgentCall(ctx) {
		return false
	}
	if _, verified := middleware.VerifiedStepUpFromContext(ctx); verified {
		return middleware.OwnerInPerson(ctx)
	}
	authorization := strings.Fields(e.Request.Header.Get("Authorization"))
	bearer := len(authorization) > 0 && strings.EqualFold(authorization[0], "Bearer")
	if !mode.IsSelfHosted() || middleware.IsEdgeAuthenticated(ctx) || bearer {
		return false
	}
	_, err := authsession.ClaimsFrom(ctx)
	return err == nil
}

// admitNotAppliedDeploySettlement validates and persists the owner's chosen
// privileged-route settlement for a stack that has no applied StackSpec yet
// before POST /api/v1/stacks/{id}/deploy starts its rollout. It keeps the
// exact same person-only, step-up and prepared-candidate checks as
// retryStackRollout and never silently opts in to remote access.
func (h crudRouteHandlers) admitNotAppliedDeploySettlement(e *httpx.Event, stack *controlplane.Stack, candidate map[string]any, ownerApproved bool) (*controlplane.Stack, error) {
	if !ownerApproved {
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Settling refused settings requires explicit owner approval", map[string]any{
			"reason_code": "owner_approval_required", "retryable": false,
		})
	}
	if orchestrator.HasAppliedStackSpec(stack.Config) {
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "An applied stack settles refused settings through rollout retry", map[string]any{
			"reason_code": "applied_stack_requires_rollout_retry", "retryable": false,
		})
	}
	committed := StoredStackSpec(stack)
	if len(specv2.LegacyPrivilegedPolicies(committed)) == 0 {
		// If a prior click already saved this exact candidate before deploy
		// dispatch failed transiently (e.g. ErrNoAssignedWorkers), treat the
		// retry with the identical candidate as already settled and proceed.
		if sameJSONDocument(committed, candidate) {
			return stack, nil
		}
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "This stack has no refused privileged settings to settle", map[string]any{
			"reason_code": "privileged_route_settlement_not_required", "retryable": false,
		})
	}
	if pending, err := controlplane.PendingSettlementOf(stack.Config); err != nil {
		return nil, httpx.Reject(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to inspect pending settlement", nil)
	} else if pending != nil {
		return nil, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Another choice for this server's settings is already waiting", map[string]any{
			"reason_code": "privileged_route_settlement_pending", "retryable": false,
		})
	}
	if decisionErr := h.admitPrivilegedRouteDecision(e, committed, candidate); decisionErr != nil {
		return nil, decisionErr
	}
	migrator := h.specMigrator
	if migrator == nil {
		migrator = currentSpecMigrator()
	}
	if corrector, ok := migrator.(specv2.PrivilegedRouteCorrector); ok {
		option, prepared := corrector.CorrectPrivilegedRoutes(e.Request.Context(), committed).PreparedOption(candidate)
		switch {
		case prepared && option.Correction == specv2.CorrectionReady:
		case prepared && option.Correction == specv2.CorrectionNotSupported:
			return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "The installed StackKits release does not accept this correction for the stored StackSpec", map[string]any{
				"reason_code": "privileged_route_correction_not_supported", "retryable": false,
			})
		case prepared:
			return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"The installed StackKits release could not verify this correction right now", map[string]any{
					"reason_code": "privileged_route_correction_unverified", "retryable": true,
				})
		default:
			return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "The submitted StackSpec is not a prepared correction of this stack's refused settings", map[string]any{
				"reason_code": "privileged_route_correction_invalid", "retryable": false,
			})
		}
	} else if _, exact := specv2.IsPrivilegedRouteSettlement(committed, candidate); !exact {
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "The submitted StackSpec is not an exact settlement of this stack's refused settings", map[string]any{
			"reason_code": "privileged_route_correction_invalid", "retryable": false,
		})
	}
	nextConfig := cloneMapForMutation(stack.Config)
	nextConfig[stackConfigKeySpecV2] = cloneMapForMutation(candidate)
	updated, err := h.stackStore.CompareAndSwapStackConfig(e.Request.Context(), controlplane.StackConfigCAS{
		TenantID:          stack.TenantID,
		StackID:           stack.ID,
		ExpectedUpdatedAt: stack.UpdatedAt,
		Config:            nextConfig,
	})
	if err != nil {
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return nil, refusal
		}
		return nil, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Stack settings changed while saving your choice; try again", map[string]any{
			"reason_code": "stack_config_conflict", "retryable": true,
		})
	}
	return updated, nil
}

func sameJSONDocument(left, right map[string]any) bool {
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	leftRaw, leftErr := json.Marshal(left)
	rightRaw, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftRaw, rightRaw)
}
