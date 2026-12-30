package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/auth/stackkitdecision"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// advancedCapabilityMargin is the least time a capability must have left for
// the step that follows a create to start with it.
const advancedCapabilityMargin = time.Minute

// createdChangeSet is a stored change set with the capability it is bound to.
type createdChangeSet struct {
	capability advancedissuer.Capability
	result     stackkitcommand.AdvancedOperationResult
	normalized map[string]interface{}
}

// advancedCreateRepeatable reports a create that a new capability can repeat:
// it succeeded, or StackKits refused it only for its expired capability.
func advancedCreateRepeatable(err error) bool {
	var denied *AdvancedOperationDeniedError
	return err == nil || errors.As(err, &denied) && denied.ReasonCode == "advanced_capability_expired"
}

// runAdvancedStackKitLifecycle runs one operator Advanced operation:
// advanced_change_set creates and applies a change set for the candidate
// StackSpec; drift_reconcile creates a change set for the candidate (the
// workspace StackSpec when none is given) and reconciles through it;
// rollback and restore_drill are one step each.
func runAdvancedStackKitLifecycle(ctx context.Context, cfg StackKitLifecycleConfig, release stackkitrelease.Release, jobID string, request StackKitLifecycleRequest) (map[string]interface{}, error) {
	if request.RILOperation != nil && request.Operation == StackKitLifecycleRollback {
		// Once this job is no longer running, no process can queue its command
		// any more. ReadRollbackRecord relies on that.
		ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: request.TenantID, JobID: jobID, OwnerID: controlplane.ProcessExecutionOwnerID()})
	}
	dispatcher, err := newAdvancedDispatcher(ctx, cfg.Sender, cfg.AdvancedIssuer, release, request)
	if err != nil {
		return nil, err
	}
	dispatcher.cfg = cfg
	if err := revalidateWizardExecutionBinding(ctx, cfg.Sender, release, request, dispatcher.binding.OwnerRef, jobID+"-binding-plan"); err != nil {
		return nil, err
	}
	if request.Operation == StackKitLifecyclePublicTLSRepair {
		return repairPublicTLS(ctx, cfg, dispatcher, jobID, request, release)
	}
	if dispatcher.request.CandidateSpecJSON, err = withHomeSignInKey(ctx, cfg, request, ""); err != nil {
		return nil, err
	}
	steps := map[string][]string{
		StackKitLifecycleAdvancedChangeSet: {stackKitStepChangeSetCreate, stackKitStepChangeSetApply},
		StackKitLifecycleDriftReconcile:    {stackKitStepChangeSetCreate, stackKitStepDriftReconcile},
		StackKitLifecycleRollback:          {stackKitStepRollback},
		StackKitLifecycleRestoreDrill:      {stackKitStepRestoreDrill},
	}[request.Operation]
	if len(steps) == 0 {
		return nil, fmt.Errorf("unsupported Advanced lifecycle operation %q", request.Operation)
	}
	operations, err := dispatcher.require(steps...)
	if err != nil {
		return nil, err
	}
	capability, err := dispatcher.issue(ctx, operations)
	if err != nil {
		return nil, err
	}
	summary := map[string]interface{}{
		"schema_version": "homelab.stackkit-lifecycle-result/v1", "kit_deployment_id": request.StackID,
		stackKitInstanceIDField: request.StackKitInstanceID, advancedOperationField: request.Operation, "agent_id": request.AgentID,
		StackKitModeField: StackKitModeAdvanced,
		"capability_id":   capability.ID,
		"dry_run":         request.DryRun, "offline": request.Offline,
	}
	canProveApplyNotDispatched := request.Operation == StackKitLifecycleAdvancedChangeSet && !AfterRestart(ctx)
	if request.Operation == StackKitLifecycleAdvancedChangeSet {
		reconciliation, err := reconcileManagedChangeSetAddresses(ctx, cfg.ManagedAddressAuthority, release, request)
		if err != nil {
			summary["success"] = false
			if canProveApplyNotDispatched {
				summary[WizardExtendApplyNotDispatchedKey] = true
			}
			return summary, err
		}
		summary[ManagedAddressReconciliationResultField] = reconciliation
		// A changed route set needs a certificate for the new hostnames before
		// apply verifies TLS; the old certificate is revoked after the swap.
		certificate, certErr := reissueOriginCertificateForRoutes(ctx, cfg.OriginCertificates, dispatcher, jobID, reconciliation)
		if certificate != nil {
			summary[OriginCertificateResultField] = certificate
		}
		if certErr != nil {
			summary["success"] = false
			if canProveApplyNotDispatched {
				summary[WizardExtendApplyNotDispatchedKey] = true
			}
			return summary, certErr
		}
	}
	applyDispatched := false
	markNotDispatched := func() {
		if canProveApplyNotDispatched && !applyDispatched {
			summary[WizardExtendApplyNotDispatchedKey] = true
		}
	}
	var created stackkitcommand.AdvancedOperationResult
	stepResults := make([]interface{}, 0, len(steps))
	for index, step := range steps {
		commandID := jobID
		if len(steps) > 1 {
			commandID = jobID + "-" + step
		}
		receipt := ""
		if step == stackKitStepChangeSetApply && request.Operation == StackKitLifecycleAdvancedChangeSet && decisionReceiptRequired(request) {
			// The apply is the destructive step: nothing reaches it before a
			// checked allowed receipt binds exactly the change set the create
			// stored, its digest, the revision and the acting principal.
			track := cfg.decisionTrack
			if track.jobID == "" {
				track = decisionTracker{jobID: jobID}
			}
			if capability.ExpiresAt.IsZero() {
				summary["success"] = false
				markNotDispatched()
				return summary, decisionRefused("refused", "stackkit_decision_window_too_short", "", "the Advanced capability names no expiry, so the wait for the Owner cannot be bounded")
			}
			track.notAfter = capability.ExpiresAt
			admittedReceipt, decisionErr := requireDecisionReceipt(ctx, cfg, track, request, release, func(serverID string, principal stackkitdecision.Principal) (stackkitdecision.Facts, error) {
				return changeSetApplyDecisionFacts(serverID, created.ChangeSetID, created.ChangeSetSHA256, created.WorkspaceRevision, principal)
			})
			if decisionErr != nil {
				summary["success"] = false
				markNotDispatched()
				return summary, decisionErr
			}
			receipt = admittedReceipt.Compact
		}
		if step == stackKitStepChangeSetApply || step == stackKitStepDriftReconcile || step == stackKitStepRollback {
			outcome := map[string]interface{}{}
			if err := renewCustomerRegistryPull(ctx, cfg, commandID, request, release, outcome); err != nil {
				summary["success"] = false
				markNotDispatched()
				copyRegistryOutcomes(summary, outcome)
				return summary, err
			}
		}
		var admitted stackkitcommand.AdvancedOperationResult
		var normalized map[string]interface{}
		prepare := func(command *agentpb.StackKitCommand) {
			if index > 0 {
				command.ChangeSetId, command.ChangeSetSha256 = created.ChangeSetID, created.ChangeSetSHA256
			}
			if receipt != "" && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY {
				command.DecisionReceipt, command.DecisionPrincipal = receipt, request.DecisionPrincipal
			}
		}
		attempts, started := 0, time.Now()
		attempt := func(number int) error {
			id := commandID
			normalized = nil
			attempts, started = number, time.Now()
			if number > 1 {
				// The refused create did nothing. The capability of the wait's
				// start may end before the later steps, so a new one is issued.
				renewed, issueErr := dispatcher.issue(ctx, operations)
				if issueErr != nil {
					return issueErr
				}
				capability, id = renewed, fmt.Sprintf("%s-%d", commandID, number)
				summary["capability_id"] = capability.ID
			}
			if step == stackKitStepChangeSetApply {
				applyDispatched = true
				delete(summary, WizardExtendApplyNotDispatchedKey)
			}
			var dispatchErr error
			admitted, normalized, dispatchErr = dispatcher.dispatch(ctx, id, step, capability, prepare)
			return dispatchErr
		}
		var stepErr error
		if step == stackKitStepChangeSetCreate && cfg.serverBusy != nil {
			stepErr = whenServerIdle(ctx, cfg.serverBusy, attempt)
		} else {
			stepErr = attempt(1)
		}
		if step == stackKitStepChangeSetCreate && time.Since(started) > advancedissuer.DefaultTTL/2 && advancedCreateRepeatable(stepErr) {
			// This create first took back an interrupted earlier change. Its
			// capability is used up or too old for the next step, and a set
			// only runs with the capability that created it.
			first, firstErr := createdChangeSet{capability, admitted, normalized}, stepErr
			previous := attempts
			repeat := func(number int) error { return attempt(previous + number) }
			if cfg.serverBusy != nil {
				stepErr = whenServerIdle(ctx, cfg.serverBusy, repeat)
			} else {
				stepErr = repeat(1)
			}
			if stepErr != nil && firstErr == nil && ctx.Err() == nil && time.Until(first.capability.ExpiresAt) > advancedCapabilityMargin {
				// The first set is stored and its capability still opens it.
				capability, admitted, normalized, stepErr = first.capability, first.result, first.normalized, nil
				summary["capability_id"] = capability.ID
			}
		}
		if normalized != nil {
			stepResults = append(stepResults, normalized)
			summary["steps"] = stepResults
			for _, key := range []string{advancedResultField, advancedDenialField, "capability_id", "command_result", "events", "release", "stderr", "exit_code", "recovery_proof", ApplicationSetupResultField} {
				if value, ok := normalized[key]; ok {
					summary[key] = value
				}
			}
		}
		if stepErr != nil {
			if step == stackKitStepRollback {
				summary[SavedSetupResultField] = savedSetupOutcome(SavedSetupNotVerified)
			}
			summary["success"] = false
			markNotDispatched()
			return summary, stepErr
		}
		if step == stackKitStepRollback && cfg.RestoreRolledBackSetup != nil {
			// Only a converged rollback comes here: dispatch admits nothing else.
			undone := request
			undone.DurableJobID = jobID
			kept, err := cfg.RestoreRolledBackSetup(ctx, undone)
			if err != nil {
				summary["success"] = false
				return summary, fmt.Errorf("the server is back at the earlier state, but the saved setup could not be updated; run the rollback again before the next rollout: %w", err)
			}
			summary[SavedSetupResultField] = savedSetupOutcome(kept)
		}
		if (step == stackKitStepChangeSetApply || step == stackKitStepDriftReconcile) && cfg.CommitSpecCanonical != nil && len(request.CandidateSpecJSON) > 0 {
			if err := cfg.CommitSpecCanonical(ctx, request, admitted.CommittedBaselineSpecJSON); err != nil {
				summary["success"] = false
				return summary, err
			}
		}
		if step == stackKitStepChangeSetCreate {
			if cfg.CommitRollbackTarget != nil {
				if err := cfg.CommitRollbackTarget(ctx, request, admitted.ChangeSetID, admitted.CommittedBaselineSpecJSON); err != nil {
					summary["success"] = false
					markNotDispatched()
					return summary, err
				}
			}
			created = admitted
			summary["change_set_id"], summary["change_set_sha256"] = admitted.ChangeSetID, admitted.ChangeSetSHA256
		}
	}
	summary["success"] = true
	if request.Operation == StackKitLifecycleAdvancedChangeSet && !request.DryRun {
		if evidence := verifyAdvancedChangeSet(ctx, dispatcher, jobID, summary); evidence != nil {
			summary[advancedChangeSetVerificationField] = evidence
		}
	}
	return summary, nil
}
