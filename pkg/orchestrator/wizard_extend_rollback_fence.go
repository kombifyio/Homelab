package orchestrator

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// recordWizardExtendRollbackFence writes runID into stack.Config's rolled-back
// tombstone list without yet modifying stack_spec_v2. Paired with the
// post-CreateJob read in EnqueueStackKitLifecycle / deployStackWithOptionsLocked,
// this forms a linearizable cross-replica fence ensuring rollback and job
// reservation can never both proceed.
func (o *Orchestrator) recordWizardExtendRollbackFence(ctx context.Context, tenantID, ownerID, stackID, runID string) error {
	store := o.effectiveStackStore()
	if store == nil || runID == "" {
		return nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) || stack == nil || stack.OwnerSubjectID != ownerID {
			return nil
		}
		if err != nil {
			return err
		}
		if jobs.IsWizardExtendRunRolledBack(stack.Config, runID) {
			return nil
		}
		config := cloneProvisionSpec(stack.Config)
		jobs.RecordWizardExtendRunRolledBack(config, runID)
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID:          tenantID,
			StackID:           stackID,
			ExpectedUpdatedAt: stack.UpdatedAt,
			Config:            config,
		})
		if errors.Is(err, controlplane.ErrConflict) {
			continue
		}
		return err
	}
	return controlplane.ErrConflict
}

// RollbackWizardExtendIfUnenqueued reverts an Advanced add-use-cases write
// when enqueueing failed before any durable job in the group was reserved.
// It uses a two-step tombstone-first fence (record tombstone -> verify every
// expected job is still ErrNotFound -> revert stack_spec_v2 -> revert intent)
// so a concurrent same-Idempotency-Key retry cannot slip a job past rollback.
func (o *Orchestrator) RollbackWizardExtendIfUnenqueued(ctx context.Context, tenantID, ownerID, stackID, homelabID, runID string, expectedJobIDs []string) error {
	if o == nil || o.jobStore == nil || len(expectedJobIDs) == 0 || runID == "" {
		return nil
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()

	for _, jobID := range expectedJobIDs {
		_, err := o.jobStore.GetJob(ctx, tenantID, jobID)
		if !errors.Is(err, controlplane.ErrNotFound) {
			return nil
		}
	}
	store := o.effectiveStackStore()
	if store == nil {
		return nil
	}
	stack, err := store.GetStack(ctx, tenantID, stackID)
	if err != nil || stack == nil || stack.OwnerSubjectID != ownerID {
		return nil
	}
	record, err := jobs.DecodeWizardExtendRollback(stack.Config[jobs.WizardExtendRollbackConfigKey])
	if err != nil || record == nil || record.RunID != runID || record.StackID != stackID || record.TenantID != tenantID || record.OwnerID != ownerID {
		return nil
	}
	if err := o.recordWizardExtendRollbackFence(ctx, tenantID, ownerID, stackID, runID); err != nil {
		return err
	}
	// Re-verify after writing the durable tombstone: if a concurrent replica
	// reserved a job before the tombstone landed, abort without reverting.
	for _, jobID := range expectedJobIDs {
		_, err := o.jobStore.GetJob(ctx, tenantID, jobID)
		if !errors.Is(err, controlplane.ErrNotFound) {
			return nil
		}
	}
	return o.rollbackWizardExtend(ctx, tenantID, ownerID, stackID, firstNonEmptyString(homelabID, record.HomelabID, stack.HomelabID), runID, record.SpecDigest, record.CandidateDigest)
}

// RollbackModernExtendIfUnenqueued reverts a Modern add-use-cases write only
// when DispatchModernChange failed before reserving its durable deploy job.
// Once a Modern deploy job exists, ModernChangeUnfinished and RetryRollout own
// the unfinished change and this helper leaves it intact.
func (o *Orchestrator) RollbackModernExtendIfUnenqueued(ctx context.Context, tenantID, ownerID, stackID, homelabID, runID, expectedSpecDigest string, baseSpec map[string]any, expectedJobID string) error {
	if o == nil || o.jobStore == nil || expectedJobID == "" || runID == "" || baseSpec == nil || specv2.RequireCanonicalV2(baseSpec) != nil {
		return nil
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()

	if _, err := o.jobStore.GetJob(ctx, tenantID, expectedJobID); !errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	if err := o.recordWizardExtendRollbackFence(ctx, tenantID, ownerID, stackID, runID); err != nil {
		return err
	}
	if _, err := o.jobStore.GetJob(ctx, tenantID, expectedJobID); !errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	store := o.effectiveStackStore()
	if store == nil {
		return nil
	}
	stackReverted := false
	casDone := false
	baseDigest := jobs.WizardExtendDocumentDigest(baseSpec)
	for attempt := 0; attempt < 3; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) || stack == nil || stack.OwnerSubjectID != ownerID {
			return nil
		}
		if err != nil {
			return err
		}
		if openErr := controlplane.RequireNoOpenChange(stack.Config); openErr != nil {
			return openErr
		}
		currentSpec, _ := stack.Config["stack_spec_v2"].(map[string]any)
		currentDigest := jobs.WizardExtendDocumentDigest(currentSpec)
		if currentSpec == nil || currentDigest != expectedSpecDigest {
			if currentDigest == baseDigest {
				stackReverted = true
			}
			casDone = true
			break
		}
		proof, err := wizardExtendRevertWikiProof(ctx, tenantID, ownerID, stackID, currentSpec, baseSpec)
		if err != nil {
			return err
		}
		config := cloneProvisionSpec(stack.Config)
		config["stack_spec_v2"] = cloneProvisionSpec(baseSpec)
		jobs.RecordWizardExtendRunRolledBack(config, runID)
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID:          tenantID,
			StackID:           stackID,
			ExpectedUpdatedAt: stack.UpdatedAt,
			Config:            config,
			ManagedWikiCommit: proof,
		})
		if errors.Is(err, controlplane.ErrConflict) {
			continue
		}
		if err != nil {
			return err
		}
		stackReverted = true
		casDone = true
		break
	}
	if !casDone {
		return controlplane.ErrConflict
	}
	if !stackReverted {
		// Another change already replaced stack_spec_v2; never revert homelab.Intent.
		return o.ClearWizardExtendIntentRollback(ctx, tenantID, homelabID, stackID, runID)
	}
	return o.rollbackWizardExtendIntent(ctx, tenantID, homelabID, stackID, runID)
}

func wizardExtendRevertWikiProof(ctx context.Context, tenantID, ownerID, stackID string, currentSpec, baseSpec map[string]any) (controlplane.ManagedWikiCommitProof, error) {
	currentRaw, err := registrySpecJSON(currentSpec)
	if err != nil {
		return controlplane.ManagedWikiCommitProof{}, err
	}
	baseRaw, err := registrySpecJSON(baseSpec)
	if err != nil {
		return controlplane.ManagedWikiCommitProof{}, err
	}
	currentWiki, err := jobs.ManagedWikiSelectionPresent(currentRaw)
	if err != nil {
		return controlplane.ManagedWikiCommitProof{}, err
	}
	baseWiki, err := jobs.ManagedWikiSelectionPresent(baseRaw)
	if err != nil {
		return controlplane.ManagedWikiCommitProof{}, err
	}
	if !currentWiki || baseWiki {
		return controlplane.ManagedWikiCommitProof{}, nil
	}
	admission, err := jobs.PrepareManagedWikiChange(ctx, tenantID, ownerID, stackID, currentRaw, baseRaw, true)
	if err != nil {
		return controlplane.ManagedWikiCommitProof{}, err
	}
	return controlplane.ManagedWikiCommitProof{Admission: admission, ExplicitRemoval: true}, nil
}
