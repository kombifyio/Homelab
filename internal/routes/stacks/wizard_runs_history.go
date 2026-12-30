package stacks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// getActiveWizardRun serves the owner's most recent wizard run together with
// a live snapshot of its provision job and the server it targets. A run whose
// notice is over (dismissed, terminal, silent past wizardRunNoticeStaleAfter or
// superseded by a later completed rollout) reads as {run: null}, exactly like
// no run at all; see wizardRunNoticeCurrent.
func (h wizardRunHandlers) getActiveWizardRun(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.wizard.runs.read")
	if tenantErr != nil {
		return tenantErr
	}
	if h.crud.stackStore == nil || h.wizardRuns == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Wizard runs require the Postgres control plane", wizardRunDetails(
				"wizard_runs_require_control_plane", false,
				"Control plane unavailable",
				"Wizard runs persist through the Postgres control plane, which is not configured on this instance.",
			))
	}
	run, err := h.wizardRuns.GetLatestWizardRunByOwner(e.Request.Context(), tenantID, ownerID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.Success(e, http.StatusOK, map[string]any{"run": nil})
		}
		httpx.RecordDependencyFailure(e, "wizard_runs.active.latest", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to read the wizard-run ledger", nil)
	}
	job, groupErr := h.wizardRunOperationJob(e.Request.Context(), tenantID, run)
	if groupErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wizard operation outcomes are unavailable", nil)
	}
	if !h.wizardRunNoticeCurrent(e.Request.Context(), tenantID, run, job, time.Now()) {
		return httpx.Success(e, http.StatusOK, map[string]any{"run": nil})
	}
	payload := map[string]any{
		"run_id":             run.ID,
		routingStatusKey:     run.Status,
		"run_kind":           run.RunKind,
		"requested_run_kind": run.RequestedRunKind,
		"homelab_id":         run.HomelabID,
		creationStackIDField: run.StackID,
		"node_id":            run.NodeID,
		creationJobIDField:   run.JobID,
		"pairing_job_id":     run.PairingJobID,
		"error_reason":       run.ErrorReason,
		"created_at":         run.CreatedAt,
		"updated_at":         run.UpdatedAt,
		"result":             run.Result,
	}
	payload["job"] = wizardRunJobSnapshot(job)
	payload["target_server_id"] = wizardRunTargetServerID(run, job)
	return httpx.Success(e, http.StatusOK, map[string]any{"run": payload})
}

// wizardRunJob reads the run's provision job (nil when the run has no job or
// the job store cannot serve it). The ledger keeps the job the run dispatched;
// when recovery handed that job over to a deterministic replacement, the
// replacement is the live job behind the run.
func (h wizardRunHandlers) wizardRunJob(ctx context.Context, tenantID, jobID string) *controlplane.Job {
	if h.crud.jobStore == nil || strings.TrimSpace(jobID) == "" {
		return nil
	}
	job, err := h.crud.jobStore.GetJob(ctx, tenantID, jobID)
	if err != nil {
		return nil
	}
	return latestSupersedingJob(ctx, h.crud.jobStore, tenantID, job)
}

// latestSupersedingJob follows the recovery replacements of job, every retry
// of a retry, to the last one of the same stack. A replacement that cannot be
// read ends the walk there; a job seen twice ends it, so a cycle cannot loop.
func latestSupersedingJob(ctx context.Context, store interface {
	GetJob(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
}, tenantID string, job *controlplane.Job) *controlplane.Job {
	seen := map[string]bool{}
	for job != nil && !seen[job.ID] {
		seen[job.ID] = true
		replacementID := jobs.SupersededByJobID(job.ID, job.Result)
		if replacementID == "" || seen[replacementID] {
			break
		}
		replacement, err := store.GetJob(ctx, tenantID, replacementID)
		if err != nil || replacement == nil || replacement.StackID != job.StackID {
			break
		}
		job = replacement
	}
	return job
}

// wizardRunJobSnapshot projects the provision job's live state for the notice.
func wizardRunJobSnapshot(job *controlplane.Job) map[string]any {
	if job == nil {
		return nil
	}
	return map[string]any{
		"id":                 job.ID,
		wizardRunStateField:  job.State,
		"progress":           job.Progress,
		"step":               job.Step,
		creationMessageField: job.Message,
		"type":               job.Type,
		"updated_at":         job.UpdatedAt,
	}
}

// replayWizardRunFromLedger serves a completed ledger entry for the request's
// Idempotency-Key. Failed entries never block a retry (they are kept on the
// run state so the lanes can converge on the earlier partial outcome); a
// completed entry with a different request fingerprint is a key-reuse
// conflict.
func (h wizardRunHandlers) replayWizardRunFromLedger(e *httpx.Event, run *wizardRunState) bool {
	if run.key == "" {
		return false
	}
	stored, err := h.wizardRuns.GetWizardRunByKey(e.Request.Context(), run.tenantID, run.ownerID, run.key)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return false
		}
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Wizard run ledger unavailable", wizardRunDetails(
				"wizard_ledger_unavailable", true,
				"Try again",
				"The wizard-run ledger could not be read; retry with the same Idempotency-Key.",
			))
		return true
	}
	if stored.Status != "completed" {
		if (wizardRunTransport(run.request) == specv2.TransportHypervisor || stored.ErrorReason == "projection_pending" || stored.ErrorReason == "intent_projection_failed" || stored.ErrorReason == controlplane.WizardIntentProjectionPending || stored.ErrorReason == controlplane.WizardDesiredProjectionBlocked) && stored.RequestSHA256 != run.requestHash {
			_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key already identifies a different projection request", nil)
			return true
		}
		run.runID = stored.ID
		run.pairingJobID = stored.PairingJobID
		run.priorFailed = stored
		return false
	}
	if stored.RequestSHA256 != run.requestHash {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Idempotency-Key was already used for a different wizard run", wizardRunConflictDetails(stored))
		return true
	}
	response := map[string]any{}
	for key, value := range stored.Result {
		response[key] = value
	}
	response["run_id"] = stored.ID
	response["idempotent_replay"] = true
	_ = httpx.Success(e, http.StatusAccepted, response)
	return true
}

// Every keyed lane crosses this same ledger boundary before mutation. A late
// writer cannot bypass a blocked reservation just because it has no Stack row.
func (h wizardRunHandlers) reserveWizardRun(e *httpx.Event, run *wizardRunState) bool {
	if run.key == "" {
		return false
	}
	entry := h.wizardRunLedgerEntry(run, controlplane.WizardRun{
		Status: "failed", ErrorReason: controlplane.WizardIntentProjectionPending,
	}, map[string]any{})
	stored, err := h.wizardRuns.ReserveWizardRun(e.Request.Context(), entry)
	if errors.Is(err, controlplane.ErrConflict) {
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Idempotency-Key already identifies a different projection request", wizardRunConflictDetails(nil))
		return true
	}
	if err != nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Wizard run reservation unavailable; retry with the same Idempotency-Key", nil)
		return true
	}
	if stored.Status == "completed" {
		return h.replayWizardRunFromLedger(e, run)
	}
	run.runID, run.pairingJobID, run.priorFailed = stored.ID, stored.PairingJobID, stored
	if stored.StackID != "" && run.resumeStack == nil {
		stack, err := h.crud.stackStore.GetStack(e.Request.Context(), run.tenantID, stored.StackID)
		if err != nil || stack.OwnerSubjectID != run.ownerID {
			_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Reserved Wizard deployment unavailable; retry with the same Idempotency-Key", nil)
			return true
		}
		if run.request.Intent.KitAssignment.Mode == wizardRunKindJoin {
			// A join's target predates this attempt. It is not a created Stack
			// to resume; actual Node/job/pairing refs remain recovery guards.
			if stack.ID != run.request.Intent.KitAssignment.KitDeploymentID {
				_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Reserved Wizard target differs from the requested join target", wizardRunConflictDetails(stored))
				return true
			}
		} else {
			run.resumeStack = stack
		}
	}
	return false
}

// wizardRunRequestHash fingerprints the run request for the idempotency
// ledger; a replayed key must carry the identical payload.
func wizardRunRequestHash(request wizardRunRequest) string {
	// The confirmation answers the same run; it does not make it another one.
	request.AddressEnrollment = nil
	payload, err := json.Marshal(request)
	if err != nil {
		payload = []byte(request.Intent.Name + "\x00" + request.Intent.RunKind)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// wizardRunDetails builds the structured denial envelope shared with the
// create-stack denial surfaces (reason_code, retryable, user_guidance).
func wizardRunDetails(reasonCode string, retryable bool, title, body string) map[string]any {
	return map[string]any{
		detailsKeyReasonCode: reasonCode,
		detailsKeyRetryable:  retryable,
		wizardRunUserGuidanceKey: map[string]any{
			wizardRunGuidanceTitle: title,
			wizardRunGuidanceBody:  body,
		},
	}
}

func wizardRunConflictDetails(stored *controlplane.WizardRun) map[string]any {
	details := wizardRunDetails(
		"wizard_idempotency_conflict",
		true,
		"Resume the completed attempt or start fresh",
		"This browser session reused an attempt key from a different submission. Resume the earlier registration or start a fresh attempt with a new key.",
	)
	if stored == nil {
		return details
	}
	details["completed_run_id"] = stored.ID
	if stored.StackID != "" {
		details[creationStackIDField] = stored.StackID
	}
	if stored.NodeID != "" {
		details["node_id"] = stored.NodeID
	}
	if stored.JobID != "" {
		details[creationJobIDField] = stored.JobID
	}
	if stored.PairingJobID != "" {
		details["pairing_job_id"] = stored.PairingJobID
	}
	return details
}
