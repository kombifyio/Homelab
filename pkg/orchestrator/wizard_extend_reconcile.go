package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

type wizardExtendGroupState int

const (
	wizardExtendGroupPending wizardExtendGroupState = iota
	wizardExtendGroupKeepSaved
	wizardExtendGroupUnappliedFailed
)

// admitWizardExtendDispatch refuses to reserve or dispatch a job for an
// add-use-cases run that has already been fenced/rolled back or whose candidate
// no longer matches the stack's stored stack_spec_v2.
func (o *Orchestrator) admitWizardExtendDispatch(_ context.Context, _, _, _ string, config map[string]any, runID, candidateDigest string, isModern bool) error {
	if jobs.IsWizardExtendRunRolledBack(config, runID) {
		return fmt.Errorf("%w: wizard extension run %s was already rolled back", controlplane.ErrConflict, runID)
	}
	if candidateDigest == "" {
		return nil
	}
	currentSpec := config["stack_spec_v2"]
	if isModern {
		if jobs.WizardExtendDocumentDigest(currentSpec) != candidateDigest {
			return fmt.Errorf("%w: saved setup no longer matches accepted Modern extension %s", controlplane.ErrConflict, runID)
		}
		return nil
	}
	currentRaw, err := registrySpecJSON(currentSpec)
	if err != nil {
		return err
	}
	currentCommittedDigest, err := controlplane.CommittedStackSpecDigest(currentRaw)
	if err != nil {
		return err
	}
	if currentCommittedDigest != candidateDigest {
		return fmt.Errorf("%w: saved setup no longer matches accepted extension %s", controlplane.ErrConflict, runID)
	}
	return nil
}

// confirmWizardExtendNotRolledBackAfterReserve closes the cross-replica race
// window between job reservation and enqueue: if a concurrent rollback wrote
// its tombstone before this post-reserve read, retire the unstarted durable
// job as failed (not dispatched) without ever queueing it for execution.
func (o *Orchestrator) confirmWizardExtendNotRolledBackAfterReserve(ctx context.Context, stack *orchestratorStack, job *jobs.Job, runID, candidateDigest string, isModern bool) error {
	store := o.effectiveStackStore()
	if store == nil {
		return nil
	}
	fresh, err := store.GetStack(ctx, stack.tenantID, stack.id)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.OwnerSubjectID != stack.ownerID {
		return controlplane.ErrNotFound
	}
	admitErr := o.admitWizardExtendDispatch(ctx, stack.tenantID, stack.ownerID, stack.id, fresh.Config, runID, candidateDigest, isModern)
	if admitErr == nil {
		return nil
	}
	if o.jobStore != nil && job != nil {
		_, _ = o.retireRolledBackExtensionJob(ctx, stack.tenantID, jobs.JobSnapshot{ID: job.ID, Type: job.Type, TargetID: stack.id, Payload: job.Payload, Result: job.Result}, admitErr.Error())
	}
	return admitErr
}

// retireRolledBackExtensionJob ends an unstarted job with the proof that nothing
// was applied, and returns its terminal snapshot.
func (o *Orchestrator) retireRolledBackExtensionJob(ctx context.Context, tenantID string, job jobs.JobSnapshot, reason string) (jobs.JobSnapshot, error) {
	now := time.Now().UTC()
	if o.now != nil {
		now = o.now().UTC()
	}
	result := cloneProvisionSpec(job.Result)
	if result == nil {
		result = map[string]any{}
	}
	result[jobs.WizardExtendApplyNotDispatchedKey] = true
	job.State, job.Result = jobs.JobStateFailed, result
	_, err := o.jobStore.SyncJobSnapshot(ctx, controlplane.SyncJobSnapshotRequest{
		Job: controlplane.UpsertJobRequest{
			ID:           job.ID,
			TenantID:     tenantID,
			StackID:      job.TargetID,
			Type:         string(job.Type),
			State:        string(jobs.JobStateFailed),
			Step:         "fenced_by_rollback",
			Message:      "Extension run was rolled back before dispatch",
			Error:        reason,
			Result:       result,
			Payload:      redactedJobPayloadForRecovery(job.Payload),
			ScheduledFor: now,
		},
		ObservedState: string(jobs.JobStateFailed),
		CompletedAt:   &now,
	})
	return job, err
}

// reconcileWizardExtendOutcome settles the pre-extension rollback record of an
// Advanced add-use-cases lifecycle group once the group reaches a terminal
// outcome. Rollback runs strictly when every existing job in the group failed
// with positive proof that advanced_change_set_apply was never dispatched
// (WizardExtendProvedNotApplied). Any completed, ambiguous, timed-out,
// cancelled-mid-apply, or apply-failed outcome fails closed: the saved setup
// is preserved and only the rollback markers are cleared.
func (o *Orchestrator) reconcileWizardExtendOutcome(ctx context.Context, job jobs.JobSnapshot) error {
	if o == nil || !terminalJobSnapshot(job) || job.Type != jobs.JobTypeStackKitLifecycle {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	receipt, ok := job.Result[jobs.WizardExtendReceiptKey].(map[string]any)
	if !ok || receipt == nil {
		return nil
	}
	if stringFromAny(receipt["configuration_workload_ref"]) != "" || stringFromAny(receipt["removal_selector_kind"]) != "" {
		return nil
	}
	tenantID := firstNonEmptyString(stringFromAny(receipt["tenant_id"]), firstNonEmptyJobString(job, stackTenantIDField))
	ownerID := firstNonEmptyString(stringFromAny(receipt["owner_id"]), firstNonEmptyJobString(job, stackOwnerIDField))
	stackID := firstNonEmptyString(stringFromAny(receipt["stack_id"]), strings.TrimSpace(job.TargetID))
	runID := strings.TrimSpace(stringFromAny(receipt["run_id"]))
	candidateDigest := strings.TrimSpace(stringFromAny(receipt["candidate_digest"]))
	if tenantID == "" || ownerID == "" || stackID == "" || runID == "" || candidateDigest == "" {
		return nil
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()

	store := o.effectiveStackStore()
	if store == nil {
		return nil
	}
	stack, err := store.GetStack(ctx, tenantID, stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if stack == nil || stack.OwnerSubjectID != ownerID {
		return nil
	}
	rollback, err := jobs.DecodeWizardExtendRollback(stack.Config[jobs.WizardExtendRollbackConfigKey])
	if err != nil || rollback == nil || rollback.RunID != runID || rollback.StackID != stackID ||
		rollback.TenantID != tenantID || rollback.OwnerID != ownerID || rollback.CandidateDigest != candidateDigest {
		return nil
	}
	groupIDs := splitWizardExtendGroupIDs(stringFromAny(receipt["group_job_ids"]))
	if len(groupIDs) == 0 {
		groupIDs = rollback.JobIDs
	}
	state, missingIDs, err := o.wizardExtendGroupOutcome(ctx, tenantID, stackID, job, groupIDs)
	if err != nil {
		return err
	}
	homelabID := firstNonEmptyString(rollback.HomelabID, stack.HomelabID)
	switch state {
	case wizardExtendGroupKeepSaved:
		return o.clearWizardExtendRollback(ctx, tenantID, ownerID, stackID, homelabID, runID)
	case wizardExtendGroupUnappliedFailed:
		// If any sibling job was never enqueued (ErrNotFound), fence runID
		// with a tombstone first and re-verify that no missing sibling appeared
		// concurrently before reverting stack_spec_v2.
		if len(missingIDs) > 0 {
			if err := o.recordWizardExtendRollbackFence(ctx, tenantID, ownerID, stackID, runID); err != nil {
				return err
			}
			for _, id := range missingIDs {
				if o.jobStore == nil {
					return nil
				}
				if _, getErr := o.jobStore.GetJob(ctx, tenantID, id); !errors.Is(getErr, controlplane.ErrNotFound) {
					return nil
				}
			}
		}
		return o.rollbackWizardExtend(ctx, tenantID, ownerID, stackID, homelabID, runID, rollback.SpecDigest, rollback.CandidateDigest)
	default:
		return nil
	}
}

func splitWizardExtendGroupIDs(raw string) []string {
	var ids []string
	for _, part := range strings.Split(raw, ",") {
		if id := strings.TrimSpace(part); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (o *Orchestrator) wizardExtendGroupOutcome(ctx context.Context, tenantID, stackID string, current jobs.JobSnapshot, groupIDs []string) (wizardExtendGroupState, []string, error) {
	if len(groupIDs) == 0 {
		groupIDs = []string{current.ID}
	}
	anyInFlight, anyKeepSaved, anyProvedNotApplied := false, false, false
	var missingIDs []string
	for _, id := range groupIDs {
		if id == current.ID {
			if current.State == jobs.JobStateFailed && jobs.WizardExtendProvedNotApplied(current.Result) {
				anyProvedNotApplied = true
			} else if terminalJobSnapshot(current) {
				anyKeepSaved = true
			} else {
				anyInFlight = true
			}
			continue
		}
		if o.jobStore == nil {
			return wizardExtendGroupPending, nil, nil
		}
		member, err := o.jobStore.GetJob(ctx, tenantID, id)
		if errors.Is(err, controlplane.ErrNotFound) {
			missingIDs = append(missingIDs, id)
			continue
		}
		if err != nil {
			return wizardExtendGroupPending, nil, err
		}
		if member == nil || member.StackID != stackID {
			return wizardExtendGroupKeepSaved, nil, nil
		}
		switch jobs.JobState(strings.ToLower(strings.TrimSpace(member.State))) {
		case jobs.JobStateCompleted:
			anyKeepSaved = true
		case jobs.JobStateFailed:
			if jobs.WizardExtendProvedNotApplied(member.Result) {
				anyProvedNotApplied = true
			} else {
				anyKeepSaved = true
			}
		case jobs.JobStateCancelled, "cancelled":
			anyKeepSaved = true
		default:
			anyInFlight = true
		}
	}
	if anyInFlight {
		return wizardExtendGroupPending, nil, nil
	}
	if anyKeepSaved {
		return wizardExtendGroupKeepSaved, nil, nil
	}
	if anyProvedNotApplied {
		return wizardExtendGroupUnappliedFailed, missingIDs, nil
	}
	return wizardExtendGroupKeepSaved, nil, nil
}
