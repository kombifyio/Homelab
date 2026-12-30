package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const profileExpansionAttemptsIntentKey = "profile_expansion_attempts"

// ClearWizardExtendIntentRollback removes only the pending wizard intent
// rollback marker for runID without altering the committed wizard intent.
func (o *Orchestrator) ClearWizardExtendIntentRollback(ctx context.Context, tenantID, homelabID, stackID, runID string) error {
	if o == nil || homelabID == "" || runID == "" {
		return nil
	}
	store, ok := o.effectiveStackStore().(controlplane.AtomicHomelabIntentStore)
	if !ok || store == nil {
		return nil
	}
	_, err := store.MutateHomelabIntent(ctx, tenantID, homelabID, func(intentDoc map[string]any) error {
		record, decErr := jobs.DecodeWizardExtendIntentRollback(intentDoc[jobs.WizardExtendIntentRollbackKey])
		if decErr != nil || record == nil || record.RunID != runID || record.StackID != stackID {
			return nil
		}
		delete(intentDoc, jobs.WizardExtendIntentRollbackKey)
		return nil
	})
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	return err
}

func (o *Orchestrator) clearWizardExtendRollback(ctx context.Context, tenantID, ownerID, stackID, homelabID, runID string) error {
	store := o.effectiveStackStore()
	if store != nil {
		casDone := false
		for attempt := 0; attempt < 3; attempt++ {
			stack, err := store.GetStack(ctx, tenantID, stackID)
			if errors.Is(err, controlplane.ErrNotFound) || stack == nil || stack.OwnerSubjectID != ownerID {
				casDone = true
				break
			}
			if err != nil {
				return err
			}
			record, decErr := jobs.DecodeWizardExtendRollback(stack.Config[jobs.WizardExtendRollbackConfigKey])
			if decErr != nil || record == nil || record.RunID != runID || record.StackID != stackID {
				casDone = true
				break
			}
			config := cloneProvisionSpec(stack.Config)
			delete(config, jobs.WizardExtendRollbackConfigKey)
			_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
				TenantID:          tenantID,
				StackID:           stackID,
				ExpectedUpdatedAt: stack.UpdatedAt,
				Config:            config,
			})
			if errors.Is(err, controlplane.ErrConflict) {
				continue
			}
			if err != nil {
				return err
			}
			casDone = true
			break
		}
		if !casDone {
			return controlplane.ErrConflict
		}
	}
	return o.ClearWizardExtendIntentRollback(ctx, tenantID, homelabID, stackID, runID)
}

func (o *Orchestrator) rollbackWizardExtend(ctx context.Context, tenantID, ownerID, stackID, homelabID, runID, expectedSpecDigest, expectedCandidateDigest string) error {
	store := o.effectiveStackStore()
	if store == nil {
		return nil
	}
	stackReverted := false
	casDone := false
	for attempt := 0; attempt < 3; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) || stack == nil || stack.OwnerSubjectID != ownerID {
			return nil
		}
		if err != nil {
			return err
		}
		record, decErr := jobs.DecodeWizardExtendRollback(stack.Config[jobs.WizardExtendRollbackConfigKey])
		if decErr != nil || record == nil || record.RunID != runID || record.StackID != stackID ||
			record.TenantID != tenantID || record.OwnerID != ownerID {
			if jobs.IsWizardExtendRunRolledBack(stack.Config, runID) {
				// Only treat the tombstone as a completed spec revert when the
				// candidate spec is no longer stored on the stack (a fence-only
				// tombstone must never revert intent without a spec revert).
				currentSpec, _ := stack.Config["stack_spec_v2"].(map[string]any)
				stillCandidate := false
				if currentSpec != nil {
					if expectedSpecDigest != "" && jobs.WizardExtendDocumentDigest(currentSpec) == expectedSpecDigest {
						stillCandidate = true
					} else if expectedCandidateDigest != "" {
						if raw, rawErr := registrySpecJSON(currentSpec); rawErr == nil {
							if committed, digErr := controlplane.CommittedStackSpecDigest(raw); digErr == nil && committed == expectedCandidateDigest {
								stillCandidate = true
							}
						}
					}
				}
				if !stillCandidate {
					stackReverted = true
				}
			}
			casDone = true
			break
		}
		if record.BaseSpec == nil || specv2.RequireCanonicalV2(record.BaseSpec) != nil {
			return nil
		}
		if openErr := controlplane.RequireNoOpenChange(stack.Config); openErr != nil {
			return openErr
		}
		currentSpec, _ := stack.Config["stack_spec_v2"].(map[string]any)
		currentRaw, err := registrySpecJSON(currentSpec)
		if err != nil {
			return err
		}
		currentCommittedDigest, err := controlplane.CommittedStackSpecDigest(currentRaw)
		if err != nil {
			return err
		}
		sameCandidate := currentSpec != nil &&
			((expectedSpecDigest != "" && jobs.WizardExtendDocumentDigest(currentSpec) == expectedSpecDigest) ||
				(expectedCandidateDigest != "" && currentCommittedDigest == expectedCandidateDigest))
		config := cloneProvisionSpec(stack.Config)
		delete(config, jobs.WizardExtendRollbackConfigKey)
		jobs.RecordWizardExtendRunRolledBack(config, runID)
		var proof controlplane.ManagedWikiCommitProof
		if sameCandidate {
			proof, err = wizardExtendRevertWikiProof(ctx, tenantID, ownerID, stackID, currentSpec, record.BaseSpec)
			if err != nil {
				return err
			}
			config["stack_spec_v2"] = cloneProvisionSpec(record.BaseSpec)
		}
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
		stackReverted = sameCandidate
		casDone = true
		break
	}
	if !casDone {
		return controlplane.ErrConflict
	}
	if !stackReverted {
		// stack_spec_v2 was already superseded by a newer change; clear only our
		// stale intent rollback marker and never revert homelab.Intent.
		return o.ClearWizardExtendIntentRollback(ctx, tenantID, homelabID, stackID, runID)
	}
	return o.rollbackWizardExtendIntent(ctx, tenantID, homelabID, stackID, runID)
}

func (o *Orchestrator) rollbackWizardExtendIntent(ctx context.Context, tenantID, homelabID, stackID, runID string) error {
	if homelabID == "" || runID == "" {
		return nil
	}
	store, ok := o.effectiveStackStore().(controlplane.AtomicHomelabIntentStore)
	if !ok || store == nil {
		return nil
	}
	_, err := store.MutateHomelabIntent(ctx, tenantID, homelabID, func(intentDoc map[string]any) error {
		record, decErr := jobs.DecodeWizardExtendIntentRollback(intentDoc[jobs.WizardExtendIntentRollbackKey])
		if decErr != nil || record == nil || record.RunID != runID || record.StackID != stackID {
			return nil
		}
		delete(intentDoc, jobs.WizardExtendIntentRollbackKey)
		currentWizard, _ := intentDoc["wizard"].(map[string]any)
		if jobs.WizardExtendDocumentDigest(currentWizard) != record.PostDigest {
			return nil
		}
		if record.Previous == nil {
			delete(intentDoc, "wizard")
			return nil
		}
		restored := cloneProvisionSpec(record.Previous)
		removeProfileExpansionAttemptForRun(restored, runID)
		intentDoc["wizard"] = restored
		return nil
	})
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil
	}
	return err
}

func removeProfileExpansionAttemptForRun(wizard map[string]any, runID string) {
	if wizard == nil || runID == "" || wizard[profileExpansionAttemptsIntentKey] == nil {
		return
	}
	raw, err := json.Marshal(wizard[profileExpansionAttemptsIntentKey])
	if err != nil {
		return
	}
	var attempts []map[string]any
	if json.Unmarshal(raw, &attempts) != nil {
		return
	}
	kept := make([]map[string]any, 0, len(attempts))
	for _, attempt := range attempts {
		if strings.TrimSpace(stringFromAny(attempt["run_id"])) == runID {
			continue
		}
		kept = append(kept, attempt)
	}
	if len(kept) == 0 {
		delete(wizard, profileExpansionAttemptsIntentKey)
		return
	}
	wizard[profileExpansionAttemptsIntentKey] = kept
}
