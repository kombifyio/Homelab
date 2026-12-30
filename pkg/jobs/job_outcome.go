package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type jobOutcomeIdentity struct {
	ID, TargetType, TargetID, Step, ProviderID, RequestID string
	Type                                                  JobType
}

func (q *Queue) recordJobOutcome(job *Job, decision outcome.Decision) {
	if err := setJobOutcome(job, decision); err != nil {
		q.log.Error("job_outcome_rejected", "id", job.ID, "error", err)
	}
}

func setJobOutcome(job *Job, decision outcome.Decision) error {
	normalized, err := outcome.Normalize(decision, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("normalize job outcome: %w", err)
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.Result == nil {
		job.Result = make(map[string]interface{})
	}
	job.Result["last_outcome"] = normalized
	for _, key := range []string{
		"error_code", "reason_code", "capability", "provider_id", "required_features",
		"missing_features", "user_guidance", "remediation", "provider_diagnostics",
		"request_id", "support_context", "retry_after",
	} {
		delete(job.Result, key)
	}
	job.Result["retryable"] = normalized.Retryable
	if normalized.RetryAfter != nil {
		job.Result["retry_after"] = normalized.RetryAfter.UTC().Format(time.RFC3339)
	}
	if normalized.ErrorCode != "" {
		job.Result["error_code"] = normalized.ErrorCode
	}
	if normalized.ReasonCode != "" {
		job.Result["reason_code"] = normalized.ReasonCode
	}
	if normalized.Capability != "" {
		job.Result["capability"] = normalized.Capability
	}
	if normalized.ProviderID != "" {
		job.Result["provider_id"] = normalized.ProviderID
	}
	if len(normalized.RequiredFeatures) > 0 {
		job.Result["required_features"] = normalized.RequiredFeatures
	}
	if len(normalized.MissingFeatures) > 0 {
		job.Result["missing_features"] = normalized.MissingFeatures
	}
	if normalized.UserGuidance != nil {
		job.Result["user_guidance"] = normalized.UserGuidance
	}
	if normalized.Remediation != "" {
		job.Result["remediation"] = normalized.Remediation
	}
	if len(normalized.ProviderDiagnostics) > 0 {
		job.Result["provider_diagnostics"] = normalized.ProviderDiagnostics
	}
	if normalized.RequestID != "" {
		job.Result["request_id"] = normalized.RequestID
	}
	if len(normalized.SupportContext) > 0 {
		job.Result["support_context"] = normalized.SupportContext
	}
	return nil
}

func jobOutcomeIdentityOf(job *Job) jobOutcomeIdentity {
	job.mu.RLock()
	defer job.mu.RUnlock()
	return jobOutcomeIdentity{
		ID: job.ID, Type: job.Type, TargetType: job.TargetType, TargetID: job.TargetID, Step: job.Step,
		ProviderID: firstJobString(job.Payload, job.Result, "provider_id"),
		RequestID:  firstJobString(job.Payload, job.Result, "request_id"),
	}
}

func (identity jobOutcomeIdentity) supportContext(extra map[string]any) map[string]any {
	context := map[string]any{
		"job_id": identity.ID, "job_type": string(identity.Type),
		"target_type": identity.TargetType, "target_id": identity.TargetID,
	}
	if identity.Step != "" {
		context["step"] = identity.Step
	}
	for key, value := range extra {
		context[key] = value
	}
	return context
}

func jobPendingOutcome(job *Job, reasonCode string, extra map[string]any) outcome.Decision {
	identity := jobOutcomeIdentityOf(job)
	title, body, step := pendingJobGuidance(reasonCode)
	return outcome.Decision{
		Status: outcome.StatusPending, ReasonCode: reasonCode,
		Capability: jobOutcomeCapability(identity.Type), ProviderID: identity.ProviderID, Retryable: false,
		UserGuidance: &outcome.Guidance{
			Title: title, Body: body,
			NextSteps: []outcome.Step{step},
		},
		RequestID: identity.RequestID, SupportContext: identity.supportContext(extra),
	}
}

func jobFailedOutcome(job *Job, reasonCode string, retryable bool, extra map[string]any) outcome.Decision {
	identity := jobOutcomeIdentityOf(job)
	step := outcome.Step{ID: "open-support", Label: "Open support with this job context", Kind: "handoff"}
	body := "The operation stopped before completion. The job and resource identifiers below can be handed to support without exposing credentials."
	if retryable {
		step = outcome.Step{ID: "retry-operation", Label: "Retry the operation", Kind: "retry"}
		body = "The operation stopped after a temporary failure. Retrying is safe from this job state."
	}
	return outcome.Decision{
		Status: outcome.StatusFailed, ErrorCode: "JOB_EXECUTION_FAILED", ReasonCode: reasonCode,
		Capability: jobOutcomeCapability(identity.Type), ProviderID: identity.ProviderID, Retryable: retryable,
		UserGuidance: &outcome.Guidance{
			Title: "The operation needs attention", Body: body, NextSteps: []outcome.Step{step},
		},
		RequestID: identity.RequestID, SupportContext: identity.supportContext(extra),
	}
}

// provisionFailureOutcome keeps the generic provision reason unless the
// StackKits rollout reported a certificate authority rate limit. That refusal
// has one honest next step -- retry after the authority's named time -- and a
// new server for the same address would request the same certificate again.
func provisionFailureOutcome(job *Job, provisionErr *ProvisionError) outcome.Decision {
	extra := map[string]any{"failed_step": provisionErr.Step}
	if errors.Is(provisionErr, ErrAutoDeployAdmissionTimeout) {
		decision := jobFailedOutcome(job, GuardHeartbeatTimeoutReason, true, extra)
		decision.UserGuidance = &outcome.Guidance{
			Title: "Guard admission did not complete in time",
			Body:  "The provider created the server, but canonical Guard admission did not finish within its total enrollment budget. Inspect the bootstrap failure before retrying; application rollout has not started.",
			NextSteps: []outcome.Step{
				{ID: "retry-rollout", Label: "Retry the rollout once the server is reachable", Kind: "retry"},
				{ID: "decommission-server", Label: "Or decommission the server so it stops running", Kind: "handoff"},
			},
		}
		return decision
	}
	var firstSetup *FirstSetupRefusal
	if errors.As(provisionErr, &firstSetup) {
		// Nothing reached the server. The next start asks the owner.
		decision := jobFailedOutcome(job, firstSetup.Reason, true, extra)
		decision.UserGuidance = &outcome.Guidance{
			Title: "The setup has not started", Body: firstSetup.text() + " " + firstSetup.Guidance(),
			NextSteps: []outcome.Step{{ID: "retry-operation", Label: "Start the setup again", Kind: "retry"}},
		}
		return decision
	}
	if refusal, refused := destroyAdmissionRefusalOf(provisionErr); refused {
		// The deletion's admission at this attempt refused it; its reason
		// says why and what the person can do.
		return jobFailedOutcome(job, refusal.Code, false, extra)
	}
	// The apps are on the server. A part was left out, or a check got no answer
	// in time, for example because the server was restarted meanwhile.
	unanswered := (provisionErr.Step == StepVerifyRollout || provisionErr.Step == StepRestoreDrill) &&
		(errors.Is(provisionErr, context.DeadlineExceeded) || commandInterrupted(provisionErr))
	if unanswered || errors.Is(provisionErr, errRolloutIncomplete) {
		return jobFailedOutcome(job, "provision_failed", true, extra)
	}
	var operationErr *typedStackKitOperationError
	if errors.As(provisionErr, &operationErr) && operationErr.Failure.ReasonCode == "" && operationErr.restartable() {
		// The step was ended on the clock or by a restart of the server, not
		// refused: a new start continues on the same server, so the person gets
		// that button instead of support.
		return jobFailedOutcome(job, "provision_failed", true, extra)
	}
	if operationErr == nil || operationErr.Failure.ReasonCode == "" {
		return jobFailedOutcome(job, "provision_failed", false, extra)
	}
	failure := operationErr.Failure
	extra["stackkit_reason_code"] = failure.ReasonCode
	if failure.ReasonCode == stackKitReasonRuntimeConvergencePending {
		// The server never ran the step: a new start continues there.
		return jobFailedOutcome(job, "provision_failed", true, extra)
	}
	if failure.ReasonCode != StackKitReasonACMERateLimited || !failure.Retryable || failure.RetryAfter.IsZero() {
		return jobFailedOutcome(job, "provision_failed", false, extra)
	}
	retryAfter := failure.RetryAfter.UTC()
	decision := jobFailedOutcome(job, "stackkit_"+StackKitReasonACMERateLimited, true, extra)
	decision.RetryAfter = &retryAfter
	when := retryAfter.Format(time.RFC3339)
	decision.UserGuidance = &outcome.Guidance{
		Title: "The certificate authority is rate-limiting this address",
		Body: "The public certificate authority refused new certificates for this address until " + when +
			". Retrying the rollout earlier, or creating a new server for the same address, is refused again.",
		NextSteps: []outcome.Step{{ID: "retry-after-certificate-authority", Label: "Retry the rollout after " + when, Kind: "retry"}},
	}
	return decision
}

// stackKitLifecycleFailureOutcome keeps the reason a pinned StackKits command
// reported in its typed actionable error instead of the generic job category.
// The job is not retried and a lifecycle operation has no retry action, so
// the guidance never calls a retry safe, whatever StackKits says about it.
// An upgrade that the kit's CUE policy does not support is refused before
// StackKits resolves a release or touches the node, so the owner is told so.
func stackKitLifecycleFailureOutcome(job *Job, failed *StackKitLifecycleFailedError, extra map[string]any) outcome.Decision {
	extra["stackkit_operation"] = failed.Operation
	extra["stackkit_reason_code"] = failed.Failure.ReasonCode
	decision := jobFailedOutcome(job, failed.Failure.ReasonCode, false, extra)
	if failed.PlanAdmission {
		decision.UserGuidance.Title = "StackKits could not admit the plan"
		decision.UserGuidance.Body = "StackKits stopped during plan admission and did not run the requested operation. Use the reason code and job ID when contacting support."
	}
	if failed.Failure.ReasonCode == stackKitReasonRuntimeConvergencePending {
		decision.UserGuidance.Title = "The Guard is still preparing StackKits"
		decision.UserGuidance.Body = "The Guard reported that its StackKits runtime was not ready. Wait for the server's StackKits runtime to become ready. The requested operation did not start."
		decision.UserGuidance.NextSteps = append([]outcome.Step{{ID: "wait-for-stackkits", Label: "Wait for the StackKits runtime to become ready", Kind: "note"}}, decision.UserGuidance.NextSteps...)
	}
	if failed.Failure.ReasonCode == StackKitReasonServiceStopped {
		decision.UserGuidance = &outcome.Guidance{
			Title: "A service was intentionally stopped",
			Body:  "The operation could have started a service its owner stopped. The current deployment stays in place.",
			NextSteps: []outcome.Step{
				{ID: "respect-owner-stop", Label: "Leave the service stopped until the owner explicitly requests a start", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonTargetCLINotInstalled {
		decision.UserGuidance = &outcome.Guidance{
			Title: "The StackKits update did not start",
			Body:  "The server did not finish downloading the new StackKits command, which runs the update. Nothing was changed, and the server keeps running its current release and services.",
			NextSteps: []outcome.Step{
				{ID: "start-update-again", Label: "Check that the server is online, then start the update again", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonUpdatesOnHold {
		decision.UserGuidance = &outcome.Guidance{
			Title: "StackKits updates are on hold",
			Body:  "Nothing was changed. The server keeps running its current release and services.",
			NextSteps: []outcome.Step{
				{ID: "wait-for-update-offer", Label: "Start the update when Homelab offers it again", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonChangeNotUndoable {
		extra[ChangeUndoResultField] = failed.Failure.Message
		decision.UserGuidance = &outcome.Guidance{
			Title: "The last change was not undone",
			Body:  "The server or its setup changed after this was asked for, so undoing the change no longer applies. Nothing was changed.",
			NextSteps: []outcome.Step{
				{ID: "read-last-change", Label: "Look at the last change of the server again", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonServerNotRestored {
		extra[ServerRestoreResultField] = failed.Failure.Message
		decision.UserGuidance = &outcome.Guidance{
			Title: "The server was not restored",
			Body:  "Homelab stopped before it touched the data your applications use, so nothing was changed.",
			NextSteps: []outcome.Step{
				{ID: "read-server-restore", Label: "Look at the newest backup of the server again", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonUpgradeServiceStopped {
		_, services, _ := strings.Cut(failed.Failure.Message, "start it first: ")
		decision.UserGuidance = &outcome.Guidance{
			Title: "Start the stopped service first",
			Body:  "The StackKits update needs every service running. Nothing was changed. Stopped: " + services + ".",
			NextSteps: []outcome.Step{
				{ID: "start-services", Label: "Start " + services + ", then start the update again", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonUpgradeUnfinished {
		decision.UserGuidance = &outcome.Guidance{
			Title: "The StackKits update is not finished yet",
			Body:  "It needs more time than one run has, usually because of a slow internet connection. What the server already downloaded stays there. Some services can be paused until the update is finished.",
			NextSteps: []outcome.Step{
				{ID: "continue-update", Label: "Start the update again to continue it", Kind: "note"},
			},
		}
	}
	if failed.Failure.ReasonCode == StackKitReasonUpgradeKitUnsupported {
		decision.UserGuidance = &outcome.Guidance{
			Title: "This StackKit cannot be upgraded in place yet",
			Body:  "Its upgrade policy does not support an in-place upgrade, so StackKits refused before changing anything. The server keeps running its current release and services.",
			NextSteps: []outcome.Step{
				{ID: "keep-current-release", Label: "Keep the current release", Kind: "note"},
			},
		}
	}
	if storedPlanNeedsRollout(failed.Failure.ReasonCode) {
		body := "The StackKits release on the server did not compile the stack's saved plan, so it cannot check or change the deployment. A new rollout on the same server compiles the plan with that release."
		if failed.Failure.ReasonCode == StackKitReasonStoredPlanRegenerateRequired {
			body = "The StackKits release on the server is newer than the release that compiled the stack's saved plan, so it cannot check or change the deployment, and an approved StackKits update cannot start either. A new rollout on the same server compiles and applies the plan with the server's release."
		}
		decision.UserGuidance = &outcome.Guidance{
			Title: "The server needs a new rollout of this stack",
			Body:  body,
			NextSteps: []outcome.Step{
				{ID: "roll-out-again", Label: "Roll the stack out again", Kind: "handoff"},
			},
		}
	}
	if failed.Failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision {
		body := "A privileged access policy is not local-only and has no explicit owner opt-in. StackKits cannot admit this specification."
		if refs := failed.Failure.AccessPolicyRefs; len(refs) > 0 {
			body += " Affected access policies: " + strings.Join(refs, ", ") + "."
		}
		decision.UserGuidance = &outcome.Guidance{
			Title: "The owner needs to decide how to reach administration",
			Body:  body,
			NextSteps: []outcome.Step{
				{ID: "choose-local-administration", Label: "Choose local-only administration", Kind: "note"},
				{ID: "choose-public-administration", Label: "Keep public administration only with explicit owner approval, enrolled-device authentication and owner step-up", Kind: "note"},
				{ID: "open-support", Label: "Contact support if there is no available way to change the access policy", Kind: "handoff"},
			},
		}
	}
	return decision
}

func jobAvailableOutcome(job *Job) outcome.Decision {
	identity := jobOutcomeIdentityOf(job)
	decision := outcome.Decision{
		Status: outcome.StatusAvailable, Capability: jobOutcomeCapability(identity.Type),
		ProviderID: identity.ProviderID, Retryable: false, RequestID: identity.RequestID,
		SupportContext: identity.supportContext(nil),
	}
	job.mu.RLock()
	operation, _ := job.Result["operation"].(string)
	backup, _ := job.Result["backup"].(map[string]interface{})
	warning, _ := backup["warning_reason_code"].(string)
	job.mu.RUnlock()
	if operation == StackKitLifecycleBackupStatus && warning == stackKitReasonPrivilegedRouteOwnerDecision {
		decision.UserGuidance = &outcome.Guidance{
			Title:     "Backup status from the last verified Apply",
			Body:      "The saved privileged access policy still needs the owner's decision. No route was changed.",
			NextSteps: []outcome.Step{{ID: "review-backup-status", Label: "Review the snapshot and staged-restore receipt states in this result", Kind: "note"}},
		}
	}
	if (operation == StackKitLifecycleBackupStatus || operation == StackKitLifecycleBackupRun) && warning == stackkitcommand.BackupApplyUnfinished {
		decision.UserGuidance = &outcome.Guidance{
			Title:     "Backup of the last finished change",
			Body:      "A later change to this homelab did not finish. The backup covers the state before it.",
			NextSteps: []outcome.Step{{ID: "finish-change", Label: "Finish the change or run the repair, then check the backup again", Kind: "note"}},
		}
	}
	if (operation == StackKitLifecycleBackupStatus || operation == StackKitLifecycleBackupRun) && warning == stackkitcommand.BackupOwnApplicationUnsettled {
		decision.UserGuidance = &outcome.Guidance{
			Title:     "One of your own apps is not in this backup",
			Body:      "Its last change did not finish, so its current data is not backed up. Everything else is.",
			NextSteps: []outcome.Step{{ID: "settle-own-application", Label: "Open the app, restart, update or remove it, then run the backup again", Kind: "note"}},
		}
	}
	return decision
}

func pendingJobGuidance(reasonCode string) (string, string, outcome.Step) {
	switch strings.TrimSpace(reasonCode) {
	case WaitReasonManagedRuntimeProvider:
		return "The provider is still creating the server",
			"The durable provider operation is still in progress. Starting another request could create a duplicate resource.",
			outcome.Step{ID: "wait-provider", Label: "Keep this operation open; it resumes automatically", Kind: "note"}
	case WaitReasonManagedRuntimeEnrollment, WaitReasonCanonicalGuardEvidence:
		return "The server connection is still being verified",
			"Homelab Runtime is waiting for authenticated Guard evidence from the exact server before continuing.",
			outcome.Step{ID: "keep-server-online", Label: "Keep the server online; the operation resumes automatically", Kind: "connect"}
	case WaitReasonHomeAddressConfirmation:
		return "Confirm the home's kombify.me address",
			"Your new server is ready and sent a confirmation e-mail for its kombify.me address. Click the link in the e-mail, or choose access at home only.",
			outcome.Step{ID: "confirm-home-address", Label: "Confirm the e-mail link to continue setup automatically", Kind: "note"}
	case WaitReasonRetryBackoff:
		return "The operation will retry automatically",
			"A temporary dependency failed. Homelab Runtime retained the job and scheduled the next bounded attempt.",
			outcome.Step{ID: "wait-retry", Label: "No action is required while the retry is scheduled", Kind: "note"}
	default:
		return "The operation is still in progress", "The operation is waiting for a dependency and will continue automatically.",
			outcome.Step{ID: "wait-dependency", Label: "Keep this operation open for the next update", Kind: "note"}
	}
}

func jobOutcomeCapability(jobType JobType) string {
	switch jobType {
	case JobTypeProvision:
		return "homelab.managed.runtime.provision"
	case JobTypeDeploy:
		return "homelab.stackkit.deploy"
	case JobTypeDestroy, JobTypeReconcileLease:
		return "homelab.managed.runtime.decommission"
	case JobTypeDriftCheck, JobTypeDriftResolve:
		return "homelab.runtime.drift"
	case JobTypeCommand:
		return "homelab.runtime.command"
	case JobTypeStackKitLifecycle:
		return "homelab.stackkit.lifecycle"
	case JobTypeSupportIONOSMemoryReplacement:
		return "homelab.support.ionos_memory_replacement"
	default:
		return "homelab.job.execute"
	}
}

func jobCompletionOutcomeIsActionable(job *Job) bool {
	job.mu.RLock()
	defer job.mu.RUnlock()
	value, ok := job.Result["last_outcome"]
	if !ok {
		return false
	}
	switch decision := value.(type) {
	case outcome.Decision:
		return decision.Status != outcome.StatusAvailable && decision.Status != outcome.StatusPending
	case *outcome.Decision:
		return decision != nil && decision.Status != outcome.StatusAvailable && decision.Status != outcome.StatusPending
	default:
		return false
	}
}

// RolloutInterruptedReason marks a rollout whose control-plane process died
// mid-run. Re-driving it through retry-rollout is the product contract.
const RolloutInterruptedReason = "rollout_interrupted"

// InterruptedRolloutResult is the job result a reclaimer stores for such a
// rollout: the same outcome keys a failing job records, with the retry the
// product offers instead of a generic failure.
func InterruptedRolloutResult(jobID string, now time.Time) (map[string]any, error) {
	decision, err := outcome.Normalize(outcome.Decision{
		Status: outcome.StatusFailed, ErrorCode: "JOB_EXECUTION_FAILED", ReasonCode: RolloutInterruptedReason,
		Capability: jobOutcomeCapability(JobTypeDeploy), Retryable: true,
		UserGuidance: &outcome.Guidance{
			Title:     "The rollout was interrupted",
			Body:      "Homelab Runtime restarted while this rollout was running, so it stopped before finishing. Nothing is left half-reserved; retrying starts a fresh attempt from the same plan.",
			NextSteps: []outcome.Step{{ID: "retry-rollout", Label: "Retry the rollout", Kind: "retry"}},
		},
		SupportContext: map[string]any{"job_id": jobID},
	}, now)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"last_outcome": decision, "retryable": true, "error_code": decision.ErrorCode,
		"reason_code": decision.ReasonCode, "capability": decision.Capability, "user_guidance": decision.UserGuidance,
	}, nil
}
