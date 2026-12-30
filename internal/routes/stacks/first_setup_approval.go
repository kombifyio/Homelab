package stacks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// firstSetupAnswer names the document the owner was shown. The server builds
// the document again and takes no other content from the request.
type firstSetupAnswer struct {
	Digest    string    `json:"digest"`
	ApproveBy time.Time `json:"approve_by"`
}

// firstSetupOwnerInPerson admits only the stack owner's own sign-in: an agent,
// a tool key, a delegated token or another signed person prepares, never approves.
func firstSetupOwnerInPerson(e *httpx.Event, stack *controlplane.Stack) bool {
	return stack != nil && strings.TrimSpace(stack.TenantID) != "" && OwnerInPersonFor(e, stack.TenantID, stack.OwnerSubjectID)
}

// OwnerInPersonFor binds an owner decision to the signed person and, for
// household resources, the signed tenant. Reject conflicting projections.
func OwnerInPersonFor(e *httpx.Event, tenant, owner string) bool {
	owner, tenant = strings.TrimSpace(owner), strings.TrimSpace(tenant)
	if e == nil || e.Request == nil || owner == "" {
		return false
	}
	ctx := e.Request.Context()
	if id := identity.FromContext(ctx); id != nil {
		if !id.IsAuthenticated() || strings.TrimSpace(id.UserID) != owner {
			return false
		}
		if idOrg := strings.TrimSpace(id.OrgID); tenant != "" && idOrg != "" && idOrg != tenant {
			return false
		}
	}
	if e.Auth != nil {
		if strings.TrimSpace(e.Auth.Id) != owner {
			return false
		}
		if e.Auth.Identity != nil {
			if userID := strings.TrimSpace(e.Auth.Identity.UserID); userID != "" && userID != owner {
				return false
			}
		}
		if orgID := strings.TrimSpace(e.Auth.GetString("org_id")); tenant != "" && orgID != "" && orgID != tenant {
			return false
		}
	}
	if tenantguard.Active() || middleware.IsEdgeAuthenticated(ctx) {
		if !OwnerInPerson(e, config.ModeSaaS) {
			return false
		}
		envelope := middleware.VerifiedEdgeEnvelopeFromContext(ctx)
		if envelope == nil || strings.TrimSpace(envelope.Header.Get(commonedgeauth.HeaderUserID)) != owner {
			return false
		}
		if envOrg := strings.TrimSpace(envelope.Header.Get(commonedgeauth.HeaderOrgID)); tenant != "" && envOrg != tenant {
			return false
		}
		return true
	}
	if !sessionpolicy.FromSignIn(ctx) || !OwnerInPerson(e, config.ModeSelfHosted) {
		return false
	}
	claims, err := authsession.ClaimsFrom(ctx)
	if err != nil || claims == nil || strings.TrimSpace(claims.Subject) != owner {
		return false
	}
	if claimTenant := strings.TrimSpace(claims.TenantID); tenant != "" && claimTenant != "" && claimTenant != tenant {
		return false
	}
	return true
}

func (h crudRouteHandlers) readFirstSetupAnswer(e *httpx.Event, stack *controlplane.Stack, answer *firstSetupAnswer) (*orchestrator.FirstSetupAnswer, error) {
	if answer == nil {
		return nil, nil
	}
	if !firstSetupOwnerInPerson(e, stack) {
		return nil, firstSetupPersonOnly(e)
	}
	if strings.TrimSpace(answer.Digest) == "" || answer.ApproveBy.IsZero() {
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "The digest and the approve_by of the shown document are required", map[string]any{
			detailsKeyReasonCode: "invalid_deploy_body", detailsKeyRetryable: false,
		})
	}
	return &orchestrator.FirstSetupAnswer{Digest: answer.Digest, ApproveBy: answer.ApproveBy}, nil
}

func firstSetupPersonOnly(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The household owner decides this themselves", map[string]any{
		detailsKeyReasonCode: "household_decision_required", detailsKeyRetryable: false,
		agentGuidanceField: "Open the setup in kombify, read what changes on the server and decide with your own sign-in.",
	})
}

// firstSetupRefused answers with the document the owner can approve, if any.
func firstSetupRefused(e *httpx.Event, stackID string, refusal *jobs.FirstSetupRefusal) error {
	details := map[string]any{
		detailsKeyReasonCode: refusal.Reason, detailsKeyRetryable: refusal.Retryable, agentGuidanceField: refusal.Guidance(),
		creationStackIDField: stackID, "host_changed": false,
	}
	if refusal.Offer != nil {
		details["approval"] = refusal.Offer
	}
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, refusal.Error(), details)
}

// firstSetupJoinRefused answers a join or lifecycle refusal when no approval
// document is offered on that route, giving honest user-visible guidance.
func firstSetupJoinRefused(e *httpx.Event, stackID string, refusal *jobs.FirstSetupRefusal) error {
	title, guidance := firstSetupJoinGuidance(refusal)
	details := wizardRunDetails(refusal.Reason, refusal.Retryable, title, guidance)
	details[agentGuidanceField] = guidance
	details[creationStackIDField] = stackID
	details["host_changed"] = false
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, refusal.Error(), details)
}

func firstSetupJoinGuidance(refusal *jobs.FirstSetupRefusal) (string, string) {
	switch refusal.Reason {
	case jobs.FirstSetupApprovalMissing:
		return "Existing Home Assistant on server",
			"This server already runs a Home Assistant. Joining an existing homelab does not collect first-setup host-change approval or confirm your independent SSH login. Keep this server as it is, or set it up as a new deployment first so you can review each change, its return path, and confirm your SSH login. Nothing on the server was changed."
	case jobs.FirstSetupRuntimeApproval:
		return "Docker must be prepared first",
			"Docker on this server has to be prepared before it can join an existing homelab. Set this server up as a new deployment first so you can review the Docker changes and confirm your independent SSH login, or prepare Docker yourself and try again. Nothing on the server was changed."
	case jobs.FirstSetupRuntimeUnsupported:
		return "Unsupported container runtime", refusal.Guidance()
	case jobs.FirstSetupRuntimeMasked:
		return "Docker is blocked on this server", refusal.Guidance()
	case jobs.FirstSetupRuntimeBusy:
		return "Docker preparation is running", refusal.Guidance()
	case jobs.FirstSetupPackagesInterrupted:
		return "Package installation is unfinished", refusal.Guidance()
	case jobs.FirstSetupRuntimeReconnect:
		return "Server reconnection required", refusal.Guidance()
	case jobs.FirstSetupRuntimeUnknown:
		return "Container runtime is unknown", refusal.Guidance()
	default:
		return "Server inventory is not verified", refusal.Guidance()
	}
}

// jobWithPayload reads one job with its payload. The PostgreSQL GetJob leaves
// the payload out; its recovery read carries it.
func (h crudRouteHandlers) jobWithPayload(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	if reader, ok := h.jobStore.(interface {
		GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
	}); ok {
		return reader.GetJobForRecovery(ctx, tenantID, jobID)
	}
	return h.jobStore.GetJob(ctx, tenantID, jobID)
}

func firstSetupJobActive(job *controlplane.Job) bool {
	if job == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(job.State)) {
	case "pending", "running", "waiting":
		return true
	default:
		return false
	}
}

func classifyFirstSetupWithdrawalJob(
	job *controlplane.Job,
	answer func(status string) error,
	started func() error,
) (bool, error) {
	_, withdrawn := jobs.ApplicationConsentJobMarks(job.Result)
	switch {
	case controlplane.ConsentExecutionRecorded(job.Result) || strings.EqualFold(strings.TrimSpace(job.State), "completed"):
		return true, started()
	case withdrawn:
		return true, answer("withdrawn")
	case !firstSetupJobActive(job):
		return true, answer("not_started")
	}
	return false, nil
}

// withdrawFirstSetup takes an approval back while nothing has left for the
// server. Later it says so and never claims to stop a sent command.
func (h crudRouteHandlers) withdrawFirstSetup(e *httpx.Event) error {
	unavailable := func() error {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The withdrawal is not confirmed yet", map[string]any{
			detailsKeyReasonCode: "first_setup_withdrawal_unconfirmed", detailsKeyRetryable: true, agentGuidanceField: "Repeat the withdrawal.",
		})
	}
	if h.stackStore == nil || h.jobStore == nil || h.orch == nil {
		return unavailable()
	}
	stack, err := h.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	if !firstSetupOwnerInPerson(e, stack) {
		return firstSetupPersonOnly(e)
	}
	ctx, jobID := e.Request.Context(), e.Request.PathValue("jobId")
	job, err := h.jobWithPayload(ctx, stack.TenantID, jobID)
	switch {
	case errors.Is(err, controlplane.ErrNotFound) || (err == nil && (job == nil || job.StackID != stack.ID || !strings.EqualFold(strings.TrimSpace(job.Type), string(jobs.JobTypeDeploy)) || job.Payload[jobs.FirstSetupApprovalField] == nil)):
		return httpx.Error(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "There is no such approved setup", nil)
	case err != nil:
		return unavailable()
	}
	answer := func(status string) error {
		return httpx.Success(e, http.StatusOK, map[string]any{creationJobIDField: jobID, "status": status, "host_changed": false})
	}
	started := func() error {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The setup already started on the server", map[string]any{
			detailsKeyReasonCode: "first_setup_started", detailsKeyRetryable: false,
			agentGuidanceField: "Wait for it to finish. Your approval can no longer be taken back.",
		})
	}
	if settled, settledErr := classifyFirstSetupWithdrawalJob(job, answer, started); settled {
		return settledErr
	}
	switch err = h.orch.WithdrawFirstSetup(ctx, jobID); {
	case err == nil:
		return answer("withdrawn")
	case errors.Is(err, jobs.ErrApplicationConsentUsed):
		return started()
	case errors.Is(err, jobs.ErrApplicationConsentNotHeld):
		if pendingStore, ok := h.jobStore.(controlplane.PendingConsentJobWithdrawer); ok {
			if _, casErr := pendingStore.WithdrawPendingConsentJob(ctx, controlplane.WithdrawPendingConsentJobRequest{
				Kind:        controlplane.PendingConsentWithdrawalFirstSetup,
				TenantID:    stack.TenantID,
				OwnerID:     stack.OwnerSubjectID,
				StackID:     stack.ID,
				JobID:       jobID,
				Reason:      jobs.FirstSetupApprovalWithdrawnReason,
				WithdrawnAt: time.Now().UTC(),
			}); casErr == nil {
				return answer("withdrawn")
			}
		}
	}
	// Another writer may have stored the same withdrawal first, or started it.
	if job, err = h.jobStore.GetJob(ctx, stack.TenantID, jobID); err == nil && job != nil && job.StackID == stack.ID {
		if settled, settledErr := classifyFirstSetupWithdrawalJob(job, answer, started); settled {
			return settledErr
		}
	}
	return unavailable()
}
