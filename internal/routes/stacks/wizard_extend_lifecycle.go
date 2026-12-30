package stacks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

const wizardExtendCheckpointKey = "extend_checkpoint"

// The existing WizardRun ledger holds the accepted candidate before the first
// desired-state write. A retry never projects against its own partial result or
// applies a newer request under an earlier acceptance.
type wizardExtendCheckpoint struct {
	BaseDigest     string                          `json:"base_digest"`
	BaseSpec       map[string]any                  `json:"base_spec,omitempty"`
	Projection     *specv2.Projection              `json:"projection"`
	Requests       []jobs.StackKitLifecycleRequest `json:"requests"`
	Recommendation string                          `json:"recommendation_id,omitempty"`
	// Modern is the one Modern rollout an extension of a Modern Homelab runs
	// as, instead of Requests.
	Modern *jobs.ModernChange `json:"modern,omitempty"`
}

func (h wizardRunHandlers) runWizardRunningExtend(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, base map[string]any) error {
	if h.crud.orch == nil {
		return wizardExtendUnavailable(e, "The lifecycle dispatcher is unavailable")
	}
	if locked, err := h.crud.lockedStackServices(e, run.tenantID, stack.ID, jobs.StackKitLifecycleAdvancedChangeSet); err != nil {
		return err
	} else if len(locked) > 0 {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Stack contains locked services", map[string]any{"reason": "service_locked", "locked_service_ids": locked})
	}
	if err := h.crud.refuseDuringServerMaintenance(e, run.tenantID, stack.ID, ""); err != nil {
		return err
	}
	checkpoint, err := loadWizardExtendCheckpoint(run)
	if err != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The original extension acceptance is unavailable", nil)
	}
	if checkpoint == nil {
		if refusal := tenantguard.ExecutionRefusal(controlplane.RequireDecidedRollback(stack.Config)); refusal != nil {
			return refusal
		}
		if refusal := tenantguard.RequireChangePlan(e.Request.Context(), run.tenantID, run.ownerID); refusal != nil {
			return refusal
		}
		intent := run.request.Intent
		if metadata, ok := base["metadata"].(map[string]any); ok {
			if name, _ := metadata["name"].(string); name != "" {
				intent.Name = name
			}
		}
		projection, handled := h.projectAndValidate(e, base, intent, run, h.layoutAcceptanceHook(e, run, stack.ID))
		if handled {
			return nil
		}
		run.captureGoalActivations(projection)
		if strings.TrimSpace(stack.Status) == stackStatusRunning && wizardExtendSpecDigest(specv2.WithRegionOf(projection.Spec, base)) == wizardExtendSpecDigest(specv2.WithSortedCapabilities(base)) {
			// The home runs exactly this setup. StackKits refuses a change set
			// without a change, and that refusal would mark the home as failed.
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This homelab already has these use cases", wizardRunDetails(
				"wizard_extend_nothing_new", false, "You already have these", "These use cases are set up the way you chose. Pick another one or change a setting; nothing was changed."))
		}
		modern, err := h.crud.orch.IsModernStack(e.Request.Context(), run.tenantID, run.ownerID, stack.ID)
		if err != nil {
			return wizardExtendUnavailable(e, err.Error())
		}
		var requests []jobs.StackKitLifecycleRequest
		var change *jobs.ModernChange
		if modern {
			// A Modern Homelab runs the extension as one Modern rollout.
			change = &jobs.ModernChange{RunID: run.runID, RequestDigest: run.requestHash, Operation: "use_case_add", CandidateDigest: wizardExtendSpecDigest(projection.Spec)}
		} else {
			requests, err = h.crud.orch.PrepareWizardExtend(wikiInstallContext(e, run.ownerID, run.tenantID), run.tenantID, run.ownerID, stack.ID, run.runID, run.requestHash, base, projection.Spec)
			var firstSetup *jobs.FirstSetupRefusal
			if errors.As(err, &firstSetup) {
				return firstSetupJoinRefused(e, stack.ID, firstSetup)
			}
			if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
				return managedWikiInstallRefusal(e)
			}
			if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
				return refusal
			}
			if err != nil {
				return wizardExtendUnavailable(e, err.Error())
			}
		}
		checkpoint = &wizardExtendCheckpoint{BaseDigest: wizardExtendSpecDigest(base), BaseSpec: cloneMapForMutation(base), Projection: projection,
			Requests: requests, Recommendation: run.layoutRecommendationID, Modern: change}
		if handled := h.ensureWizardHomelab(e, run, stack.Name); handled {
			return nil
		}
		if err := h.saveWizardExtendCheckpoint(e, run, stack.ID, checkpoint); err != nil {
			return wizardExtendUnavailable(e, "The accepted extension could not be recorded; retry with the same Idempotency-Key")
		}
	} else {
		run.layoutRecommendationID = checkpoint.Recommendation
		run.captureGoalActivations(checkpoint.Projection)
		if handled := h.ensureWizardHomelab(e, run, stack.Name); handled {
			return nil
		}
	}
	// Record the deterministic group before the desired-state write: a crash or partial
	// enqueue must not lose the link needed to reconcile successful execution.
	if err := h.recordProfileExpansionAttempt(e.Request.Context(), run, stack.ID, checkpoint); err != nil {
		return wizardExtendUnavailable(e, "The expansion outcome could not be tracked; retry with the same Idempotency-Key")
	}
	currentDigest := wizardExtendSpecDigest(base)
	candidateDigest := wizardExtendSpecDigest(checkpoint.Projection.Spec)
	isAdvanced := len(checkpoint.Requests) > 0 && checkpoint.Modern == nil
	expectedAdvancedJobIDs := make([]string, 0, len(checkpoint.Requests))
	for _, request := range checkpoint.Requests {
		if request.DurableJobID != "" {
			expectedAdvancedJobIDs = append(expectedAdvancedJobIDs, request.DurableJobID)
		}
	}
	// Never re-save the candidate on top of a rolled-back run or an already
	// terminal failed job during a same-Idempotency-Key retry.
	if jobs.IsWizardExtendRunRolledBack(stack.Config, run.runID) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This extension attempt was already rolled back", wizardRunDetails(
			"wizard_extend_rolled_back", false, "Try adding the use cases again", "The previous extension attempt was rolled back. Submit a new request to try again."))
	}
	if h.crud.jobStore != nil && currentDigest != candidateDigest {
		checkIDs := append([]string(nil), expectedAdvancedJobIDs...)
		if checkpoint.Modern != nil {
			if modernID, idErr := h.crud.orch.ModernChangeJobID(e.Request.Context(), run.tenantID, run.ownerID, stack.ID, checkpoint.Modern.RunID); idErr == nil && modernID != "" {
				checkIDs = append(checkIDs, modernID)
			}
		}
		for _, id := range checkIDs {
			existing, getErr := h.crud.jobStore.GetJob(e.Request.Context(), run.tenantID, id)
			if getErr == nil && existing != nil && existing.StackID == stack.ID {
				state := strings.ToLower(strings.TrimSpace(existing.State))
				if state == string(jobs.JobStateFailed) || state == string(jobs.JobStateCancelled) || state == "cancelled" {
					return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This extension attempt already failed", wizardRunDetails(
						"wizard_extend_rolled_back", false, "Try adding the use cases again", "The previous extension attempt already ended without completing. Submit a new request to try again."))
				}
			}
		}
	}
	rollbackBaseSpec := checkpoint.BaseSpec
	if rollbackBaseSpec == nil && currentDigest == checkpoint.BaseDigest {
		rollbackBaseSpec = cloneMapForMutation(base)
	}
	rollbackSpecDigest := jobs.WizardExtendDocumentDigest(checkpoint.Projection.Spec)
	if currentDigest != candidateDigest {
		if refusal := tenantguard.ExecutionRefusal(controlplane.RequireDecidedRollback(stack.Config)); refusal != nil {
			return refusal
		}
		if currentDigest != checkpoint.BaseDigest {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The homelab changed after this extension was accepted", wizardRunDetails(
				"wizard_extend_config_changed", false, "Review the current setup", "The accepted extension was not applied to a different setup."))
		}
		config := make(map[string]any, len(stack.Config)+1)
		for key, value := range stack.Config {
			config[key] = value
		}
		config[stackConfigKeySpecV2] = checkpoint.Projection.Spec
		if isAdvanced && checkpoint.Requests[0].WizardExtend != nil {
			encodedRollback, encErr := jobs.EncodeWizardExtendRollback(jobs.WizardExtendRollback{
				RunID:           run.runID,
				TenantID:        run.tenantID,
				OwnerID:         run.ownerID,
				StackID:         stack.ID,
				HomelabID:       run.homelab.ID,
				BaseDigest:      checkpoint.BaseDigest,
				CandidateDigest: checkpoint.Requests[0].WizardExtend.CandidateDigest,
				SpecDigest:      rollbackSpecDigest,
				JobIDs:          append([]string(nil), checkpoint.Requests[0].WizardExtend.JobIDs...),
				BaseSpec:        cloneMapForMutation(base),
			})
			if encErr != nil {
				return wizardExtendUnavailable(e, "The extended setup could not be saved; retry with the same Idempotency-Key")
			}
			config[jobs.WizardExtendRollbackConfigKey] = encodedRollback
		} else {
			delete(config, jobs.WizardExtendRollbackConfigKey)
		}
		proof := controlplane.ManagedWikiCommitProof{}
		if len(checkpoint.Requests) > 0 {
			proof.Admission = checkpoint.Requests[0].WikiInstallAdmission
		} else if checkpoint.Modern != nil {
			// A Modern change carries no Advanced request; the managed Wiki
			// admission is issued for this exact commit (wizard_layout.go).
			var proofErr error
			if proof, proofErr = managedWikiCommitProof(e, run.tenantID, run.ownerID, stack.ID, base, checkpoint.Projection.Spec, false); proofErr != nil {
				return proofErr
			}
		}
		_, err := h.crud.stackStore.CompareAndSwapStackConfig(e.Request.Context(), controlplane.StackConfigCAS{
			ManagedWikiCommit: proof,
			TenantID:          run.tenantID, StackID: stack.ID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		})
		if errors.Is(err, controlplane.ErrManagedWikiInstallNotAdmitted) {
			return managedWikiInstallRefusal(e)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		if errors.Is(err, controlplane.ErrConflict) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The homelab changed while the extension was being saved", nil)
		}
		if err != nil {
			return wizardExtendUnavailable(e, "The extended setup could not be saved; retry with the same Idempotency-Key")
		}
	}
	rollbackIfUnenqueued := func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(e.Request.Context()), 10*time.Second)
		defer cancel()
		if isAdvanced {
			_ = h.crud.orch.RollbackWizardExtendIfUnenqueued(rollbackCtx, run.tenantID, run.ownerID, stack.ID, run.homelab.ID, run.runID, expectedAdvancedJobIDs)
		} else if checkpoint.Modern != nil {
			if jobID, idErr := h.crud.orch.ModernChangeJobID(rollbackCtx, run.tenantID, run.ownerID, stack.ID, checkpoint.Modern.RunID); idErr == nil && jobID != "" {
				_ = h.crud.orch.RollbackModernExtendIfUnenqueued(rollbackCtx, run.tenantID, run.ownerID, stack.ID, run.homelab.ID, run.runID, rollbackSpecDigest, rollbackBaseSpec, jobID)
			}
		}
	}
	run.recordIntentRollback = isAdvanced || checkpoint.Modern != nil
	if err := h.persistWizardHomelabIntent(e.Request.Context(), run, stack.ID, checkpoint.Projection); err != nil {
		rollbackIfUnenqueued()
		if details := setupChangeDetails(err, true); details != nil {
			details["run_id"], details["stack_id"] = run.runID, stack.ID
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The saved application choices conflict", details)
		}
		return wizardExtendUnavailable(e, "The extension decisions could not be saved; retry with the same Idempotency-Key")
	}
	jobIDs := make([]string, 0, len(checkpoint.Requests))
	for _, request := range checkpoint.Requests {
		jobID, err := h.crud.orch.EnqueueStackKitLifecycle(e.Request.Context(), request)
		var firstSetup *jobs.FirstSetupRefusal
		if errors.As(err, &firstSetup) {
			if len(jobIDs) == 0 {
				rollbackIfUnenqueued()
			}
			return firstSetupJoinRefused(e, stack.ID, firstSetup)
		}
		if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
			if len(jobIDs) == 0 {
				rollbackIfUnenqueued()
			}
			return managedWikiInstallRefusal(e)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			if len(jobIDs) == 0 {
				rollbackIfUnenqueued()
			}
			return refusal
		}
		if err != nil {
			if len(jobIDs) == 0 {
				rollbackIfUnenqueued()
			}
			return wizardExtendUnavailable(e, "The accepted extension could not be dispatched; retry with the same Idempotency-Key")
		}
		jobIDs = append(jobIDs, jobID)
		h.linkLayoutExecution(e, run, jobID)
	}
	if checkpoint.Modern != nil {
		jobID, err := h.crud.orch.DispatchModernChange(e.Request.Context(), run.tenantID, run.ownerID, stack.ID, *checkpoint.Modern)
		if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
			rollbackIfUnenqueued()
			return managedWikiInstallRefusal(e)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			rollbackIfUnenqueued()
			return refusal
		}
		if err != nil {
			rollbackIfUnenqueued()
			return wizardExtendUnavailable(e, "The accepted extension could not be dispatched; retry with the same Idempotency-Key")
		}
		// Modern Homelab tracks an unfinished change through ModernChangeUnfinished
		// and finishes it on RetryRollout rather than rolling back the saved intent.
		_ = h.crud.orch.ClearWizardExtendIntentRollback(e.Request.Context(), run.tenantID, run.homelab.ID, stack.ID, run.runID)
		jobIDs = append(jobIDs, jobID)
		h.linkLayoutExecution(e, run, jobID)
	}
	state, primaryJobID := wizardRunStateAccepted, ""
	if len(jobIDs) > 0 {
		state, primaryJobID = wizardRunStateProvisioning, jobIDs[0]
	}
	data := map[string]any{
		"run_kind": run.effectiveKind, "requested_run_kind": run.request.Intent.RunKind, "coerced": run.coerced(),
		"homelab_id": run.homelab.ID, "kit_assignment_mode": wizardRunKindExtend,
		"kit_slug": wizardRunKitSlug(run.request, checkpoint.Projection), creationStackIDField: stack.ID,
		"node_id": checkpoint.Projection.NodeID, creationNameField: stack.Name, wizardRunStateField: state,
		"accepted_at": time.Now().UTC(), "job_ids": jobIDs,
	}
	if primaryJobID != "" {
		data[creationJobIDField] = primaryJobID
	}
	if run.layoutRecommendationID != "" {
		data[wizardRunLayoutRecommendationKey] = run.layoutRecommendationID
	}
	addWizardProjectionFields(data, checkpoint.Projection, h.cfg.ReleaseVersion)
	if err := h.recordWizardRun(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.ID, NodeID: checkpoint.Projection.NodeID, JobID: primaryJobID}, data); err != nil {
		return wizardExtendUnavailable(e, "The extension outcome could not be recorded; retry with the same Idempotency-Key")
	}
	data["run_id"] = run.runID
	return httpx.Success(e, http.StatusAccepted, data)
}

func loadWizardExtendCheckpoint(run *wizardRunState) (*wizardExtendCheckpoint, error) {
	if run.priorFailed == nil || run.priorFailed.Result[wizardExtendCheckpointKey] == nil {
		return nil, nil
	}
	if run.priorFailed.RequestSHA256 != run.requestHash {
		return nil, controlplane.ErrConflict
	}
	raw, err := json.Marshal(run.priorFailed.Result[wizardExtendCheckpointKey])
	if err != nil {
		return nil, err
	}
	var checkpoint wizardExtendCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		return nil, err
	}
	if checkpoint.Projection == nil || checkpoint.BaseDigest == "" || specv2.RequireCanonicalV2(checkpoint.Projection.Spec) != nil {
		return nil, controlplane.ErrConflict
	}
	return &checkpoint, nil
}

func (h wizardRunHandlers) saveWizardExtendCheckpoint(e *httpx.Event, run *wizardRunState, stackID string, checkpoint *wizardExtendCheckpoint) error {
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	return h.writeWizardRunLedger(e.Request.Context(), run, controlplane.WizardRun{StackID: stackID}, "failed", "wizard_extend_pending",
		map[string]any{wizardExtendCheckpointKey: value})
}

func wizardExtendSpecDigest(spec map[string]any) string {
	raw, _ := json.Marshal(spec)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func wizardExtendUnavailable(e *httpx.Event, message string) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, message, wizardRunDetails(
		"wizard_extend_dispatch_unavailable", true, "Retry this extension", "Keep this attempt's Idempotency-Key so the original setup and operations are reused."))
}

// An extension has one real job per affected node. The active notice follows
// an unresolved job until every node has a terminal outcome, and never treats
// an unavailable or foreign group member as completed.
func (h wizardRunHandlers) wizardRunOperationJob(ctx context.Context, tenantID string, run *controlplane.WizardRun) (*controlplane.Job, error) {
	primary := h.wizardRunJob(ctx, tenantID, run.JobID)
	raw, err := json.Marshal(run.Result["job_ids"])
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil || len(ids) == 0 {
		return primary, nil
	}
	var live, failed *controlplane.Job
	for _, id := range ids {
		job := h.wizardRunJob(ctx, tenantID, id)
		if job == nil || job.StackID != run.StackID {
			return nil, controlplane.ErrNotFound
		}
		receipt, _ := job.Result[jobs.WizardExtendReceiptKey].(map[string]any)
		if receipt["run_id"] != run.ID || receipt["tenant_id"] != tenantID || receipt["owner_id"] != run.OwnerSubjectID || receipt["stack_id"] != run.StackID || receipt["request_digest"] != run.RequestSHA256 {
			return nil, controlplane.ErrConflict
		}
		if wizardRunJobLive(job.State) && live == nil {
			live = job
		} else if job.State != string(jobs.JobStateCompleted) && failed == nil {
			failed = job
		}
	}
	if live != nil {
		return live, nil
	}
	if failed != nil {
		return failed, nil
	}
	return primary, nil
}
