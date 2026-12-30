package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// advancedGenerationCandidate sets generation.target terramate on the
// managed rollout's candidate StackSpec. Every managed rollout generates the
// Terramate target from its first rollout; a pinned release without its own
// Advanced operations catalog cannot serve it and fails the rollout.
func advancedGenerationCandidate(candidate []byte, release stackkitrelease.Release) ([]byte, error) {
	if _, err := release.AdvancedOperations(); err != nil {
		return nil, &AdvancedPrerequisiteError{Prerequisite: advancedPrerequisiteCatalog, Err: err}
	}
	if len(candidate) == 0 {
		return nil, fmt.Errorf("managed rollout requires the candidate StackSpec for its Terramate generation")
	}
	return TerramateGenerationCandidate(candidate)
}

// TerramateGenerationCandidate sets generation.target terramate on a candidate
// StackSpec. A node, either server of a Modern Homelab included, generates the
// Terramate target from its first managed rollout and StackKits admits an
// Advanced change set only for that target, while the stored desired setup
// keeps the kit's default target. Every Day-2 candidate (wizard extend, owner
// apply with a candidate) passes through here.
func TerramateGenerationCandidate(candidate []byte) ([]byte, error) {
	var document map[string]interface{}
	if decodeErr := json.Unmarshal(candidate, &document); decodeErr != nil {
		return nil, fmt.Errorf("decode Advanced candidate: %w", decodeErr)
	}
	generation := mapFromInterface(document["generation"])
	if generation == nil {
		generation = map[string]interface{}{}
	}
	generation["target"] = advancedGenerationTarget
	document["generation"] = generation
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("encode Advanced candidate: %w", err)
	}
	return encoded, nil
}

// runAdvancedStackKitLifecycleJob runs an operator Advanced operation as a
// lifecycle job. A restore drill proves the backup on the server itself, which
// belongs to every home and to no plan (D-2026-12-21-17). It first configures
// that repository for the applied plan, which the drill's snapshot needs.
func runAdvancedStackKitLifecycleJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	if req.Operation == StackKitLifecycleRestoreDrill && req.ScheduledRestoreCheck {
		return runScheduledRestoreCheck(ctx, cfg, job, q, req, release)
	}
	if req.UndoneChangeID != "" {
		return runChangeUndoJob(ctx, cfg, job, q, req, release)
	}
	return dispatchAdvancedStackKitLifecycleJob(ctx, cfg, job, q, req, release)
}

func dispatchAdvancedStackKitLifecycleJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	if req.Operation == StackKitLifecycleRestoreDrill {
		job.setStep("stackkit_backup_configure")
		q.UpdateProgress(job.ID, 20, "Configuring the owner-bound backup repository for the restore drill")
		err := configureStackKitBackupForDrill(ctx, cfg.Sender, job.ID, req, release)
		if err == nil && req.ModernHomeAgentID != "" && req.SnapshotAnchorID == "" {
			// Home approves the test of one named backup of the Cloud server.
			var newest stackkitcommand.NewestBackup
			newest, err = newestServerBackup(ctx, cfg.Sender, job.ID, req, release)
			req.SnapshotAnchorID = newest.AnchorID
		}
		if err != nil {
			return NewPermanentError(err)
		}
	}
	job.setStep("stackkit_advanced_" + req.Operation)
	q.UpdateProgress(job.ID, 40, "Dispatching StackKits Advanced "+req.Operation)
	commandScope := job.ID
	if req.Operation == StackKitLifecyclePublicTLSRepair {
		// Each queue attempt is a new pair of node commands: an at-most-once
		// command id is never dispatched twice.
		job.mu.RLock()
		commandScope = fmt.Sprintf("%s-a%d", job.ID, job.Attempts)
		job.mu.RUnlock()
	}
	cfg.decisionTrack = jobDecisionTracker(job, q)
	cfg.serverBusy = func(step string) {
		message := "Dispatching StackKits Advanced " + req.Operation
		switch step {
		case StepServerBusy:
			message = "The server is busy, usually with its backup. The change starts when that is done."
		case StepServerStayedBusy:
			message = "The server stayed busy, usually with its backup. The change did not start."
		default:
			step = "stackkit_advanced_" + req.Operation
		}
		job.setStep(step)
		q.UpdateProgress(job.ID, 40, message)
	}
	job.mu.RLock()
	interrupted := job.Interrupted
	job.mu.RUnlock()
	replayed := AfterRestart(ctx) || interrupted
	if replayed && !AfterRestart(ctx) {
		ctx = contextWithInterruptedRun(ctx, job)
	}
	summary, err := runAdvancedStackKitLifecycle(ctx, cfg, release, commandScope, req)
	if summary != nil {
		if replayed {
			delete(summary, WizardExtendApplyNotDispatchedKey)
		}
		job.replaceStackKitLifecycleResult(req, summary)
	} else if err != nil && req.Operation == StackKitLifecycleAdvancedChangeSet && !replayed {
		// runAdvancedStackKitLifecycle only returns a nil summary on preflight
		// failures before any change-set command is dispatched, and never on a
		// restart replay where an earlier process may have dispatched apply.
		job.mutateResult(func(result map[string]interface{}) {
			result[WizardExtendApplyNotDispatchedKey] = true
		})
	} else if replayed {
		job.mutateResult(func(result map[string]interface{}) {
			delete(result, WizardExtendApplyNotDispatchedKey)
		})
	}
	if err != nil {
		if errors.Is(err, advancedissuer.ErrUnavailable) {
			return NewConfigError(err)
		}
		var refused *StackKitLifecycleFailedError
		if errors.As(err, &refused) && refused.Failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision {
			return NewPermanentError(err)
		}
		var unavailable *AdvancedOperationUnavailableError
		if req.Operation == StackKitLifecyclePublicTLSRepair && !errors.As(err, &unavailable) {
			// Cloudflare issuance and node install failures are transient: the
			// queue retries this job with backoff instead of giving up.
			return NewTransientError(err)
		}
		return NewPermanentError(err)
	}
	message := "StackKits Advanced " + req.Operation + " completed"
	if saved := mapFromInterface(summary[SavedSetupResultField]); saved[advancedReasonCodeField] != nil {
		message = stringFromInterface(saved[advancedDenialDetailKey])
	}
	q.UpdateProgress(job.ID, 100, message)
	return nil
}

func configureStackKitBackupForDrill(ctx context.Context, sender StackKitCommandSender, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	configure := req
	configure.Operation = StackKitLifecycleBackupConfigure
	planHash := ""
	if configure.StackKitInstanceID != "" {
		var err error
		if planHash, err = planStackKitLifecycleApply(ctx, sender, jobID, configure, release); err != nil {
			return fmt.Errorf("bind restore drill to the node plan: %w", err)
		}
	}
	command, err := stackKitLifecycleCommand(jobID+"-backup_configure", configure, release)
	if err != nil {
		return err
	}
	command.ExpectedPlanHash = planHash
	result, err := sendStackKitCommandBoundedForTenant(ctx, sender, req.TenantID, req.AgentID, command)
	if err != nil {
		return fmt.Errorf("restore-drill backup configuration dispatch failed: %w", err)
	}
	if stackKitServerBusy(result) {
		return errStackKitServerBusy
	}
	if err := requireSuccessfulNativeBackupStep("backup configure", result); err != nil {
		return err
	}
	return stackkitcommand.ParseBackupConfigurationEvidence(command, result)
}

// requireAdvancedRestoreDrill fails a rollout whose drill cannot run as the
// Advanced restore.drill of the pinned release: a missing issuer, catalog or
// available restore.drill entry is an error. There is no native staged
// restore fallback.
func (r *deployRollout) requireAdvancedRestoreDrill(release stackkitrelease.Release) error {
	if r.cfg.AdvancedIssuer == nil {
		return &AdvancedPrerequisiteError{Prerequisite: advancedPrerequisiteIssuer, Err: advancedissuer.ErrUnavailable}
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return &AdvancedPrerequisiteError{Prerequisite: advancedPrerequisiteCatalog, Err: err}
	}
	drill := stackkitcommand.AdvancedCatalogOperation(agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL)
	if dispatchErr := catalog.Dispatchable(drill); dispatchErr != nil {
		return &AdvancedOperationUnavailableError{Operation: drill, Err: dispatchErr}
	}
	return nil
}

// RolloutDrillSuffix makes the command id of a rollout's restore drill from the
// rollout's job.
const RolloutDrillSuffix = "-restore-drill"

// runAdvancedRestoreDrill runs the rollout's restore drill as the Advanced
// restore.drill operation of the pinned release.
func (r *deployRollout) runAdvancedRestoreDrill(ctx context.Context, request StackKitLifecycleRequest, release stackkitrelease.Release, planHash string) (map[string]interface{}, error) {
	request.Operation = StackKitLifecycleRestoreDrill
	request.OwnerApproved = true
	cfg := r.cfg.StackKitLifecycle
	cfg.Sender = r.cfg.StackKitCommander
	cfg.AdvancedIssuer = r.cfg.AdvancedIssuer
	if cfg.ManagedStackKitInventory == nil {
		cfg.ManagedStackKitInventory = r.cfg.ManagedStackKitInventory
	}
	summary, err := runAdvancedStackKitLifecycle(ctx, cfg, release, r.job.ID+RolloutDrillSuffix, request)
	if err != nil {
		return nil, err
	}
	advanced, _ := summary[advancedResultField].(map[string]interface{})
	report, _ := advanced["report"].(map[string]interface{})
	out := map[string]interface{}{
		resultActionField:       string(runtimeaction.ActionRestoreDrill),
		resultStatusField:       string(runtimeaction.StatusVerified),
		resultModeField:         "advanced-restore-drill",
		stackKitInstanceIDField: request.StackKitInstanceID,
		resultPlanHashField:     planHash,
		"drill_id":              report["drillId"],
		resultSnapshotAnchorKey: report["anchorId"],
		"restore_result_id":     report["restoreResultId"],
		"capability_id":         summary["capability_id"],
	}
	if proof, ok := summary["recovery_proof"]; ok {
		out["recovery_proof"] = proof
	}
	return out, nil
}
