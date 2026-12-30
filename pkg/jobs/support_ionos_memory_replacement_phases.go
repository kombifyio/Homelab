package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// runStagingPhase waits for the destination and leaves it empty: a home comes
// back only onto a server without one.
func (w *SupportReplacementWorkflow) runStagingPhase(
	ctx context.Context,
	state SupportReplacementState,
) (SupportReplacementState, string, error) {
	agentID, err := w.Ops.EnsureDestinationGuardEnrolled(ctx, state)
	if err != nil {
		if isJobWaitError(err) {
			return state, "", err
		}
		rolled, cause := w.takeBack(ctx, state, "destination Guard enrollment failed", err)
		return rolled, "", cause
	}
	if err = w.Ops.InspectSource(ctx, state); err != nil {
		rolled, cause := w.takeBack(ctx, state, "source inspection failed", err)
		return rolled, "", cause
	}
	next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
		TenantID:      state.TenantID,
		ReplacementID: state.ReplacementID,
		Phase:         "cutover_in_progress",
	})
	if tErr != nil {
		return state, agentID, tErr
	}
	return next, agentID, nil
}

// takeBack rolls the move back and reports what made it necessary.
func (w *SupportReplacementWorkflow) takeBack(ctx context.Context, state SupportReplacementState, reason string, cause error) (SupportReplacementState, error) {
	rolled, err := w.rollbackPreWrite(ctx, state, reason+": "+cause.Error())
	if err != nil {
		return rolled, err
	}
	return rolled, cause
}

// moveHome stops the source, copies it and starts the copy on the destination,
// which nobody can reach yet. Until this ends the source holds everything the
// home has, so every failure in it is taken back.
func (w *SupportReplacementWorkflow) moveHome(ctx context.Context, state SupportReplacementState, destAgentID string) (string, error) {
	steps := []struct {
		failed string
		run    func() error
	}{
		{"source writer fence failed", func() error { return w.Ops.FenceSourceWriters(ctx, state) }},
		{"copy of the stopped home failed", func() error { return w.Ops.CopyFencedHome(ctx, state) }},
		{"restore on the destination failed", func() error { return w.Ops.RestoreHomeOnDestination(ctx, state, destAgentID) }},
		{"isolated destination apply failed", func() error { return w.Ops.ApplyIsolatedDestination(ctx, state, destAgentID) }},
		// The copy brought along that the applications are stopped, and an
		// earlier conflict may have stopped them too.
		{"destination writer resume failed", func() error { return w.Ops.ResumeDestinationWriters(ctx, state) }},
		{"isolated destination verification failed", func() error { return w.Ops.VerifyIsolatedDestination(ctx, state, destAgentID) }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			return step.failed, err
		}
	}
	return "", nil
}

func (w *SupportReplacementWorkflow) runCutoverPhase(
	ctx context.Context,
	state SupportReplacementState,
	destAgentID string,
) (SupportReplacementState, error) {
	if strings.TrimSpace(destAgentID) == "" {
		var err error
		destAgentID, err = w.Ops.EnsureDestinationGuardEnrolled(ctx, state)
		if err != nil {
			if isJobWaitError(err) {
				// It is away for a moment only: EnsureDestinationGuardEnrolled ends
				// the wait by itself.
				return state, err
			}
			if state.DestinationWritesObserved {
				return w.enterFencedConflict(ctx, state, "destination Guard unreachable after writes observed: "+err.Error())
			}
			return w.rollbackPreWrite(ctx, state, "destination Guard unreachable before cutover writes: "+err.Error())
		}
	}

	if state.DestinationWritesObserved {
		// Resuming after writes were observed (operator reconcile from
		// fenced_conflict or a restarted job): FenceBothCubes may have stopped
		// the destination writers, so restart them before routes move to it.
		// The source stays fenced.
		if err := w.Ops.ResumeDestinationWriters(ctx, state); err != nil {
			return w.enterFencedConflict(ctx, state, "destination writer resume failed after writes observed: "+err.Error())
		}
	} else {
		if failed, err := w.moveHome(ctx, state, destAgentID); err != nil {
			if isJobWaitError(err) {
				return state, err
			}
			return w.takeBack(ctx, state, failed, err)
		}
		// From the switch on people write on the destination, and no way back
		// keeps what they write. That is recorded before the first address moves,
		// so no interruption can make a later run go back.
		writes := true
		next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
			TenantID:                  state.TenantID,
			ReplacementID:             state.ReplacementID,
			Phase:                     "cutover_in_progress",
			DestinationWritesObserved: &writes,
		})
		if tErr != nil {
			// When it was recorded all the same, the way back finds that out and
			// fences both servers.
			return w.takeBack(ctx, state, "the switch to the destination could not be recorded", tErr)
		}
		state = next
	}

	if err := w.Ops.SwitchAddressesAndIdentityAuthority(ctx, state); err != nil {
		return w.enterFencedConflict(ctx, state, "address/identity switch failed after destination writes: "+err.Error())
	}
	if err := w.Ops.VerifyLiveCutover(ctx, state, destAgentID); err != nil {
		return w.enterFencedConflict(ctx, state, "live cutover verification failed after destination writes: "+err.Error())
	}
	if err := w.Ops.FinalizeCutoverCustody(ctx, state); err != nil {
		return w.enterFencedConflict(ctx, state, "cutover custody finalization failed after live verification: "+err.Error())
	}
	now := time.Now().UTC()
	if w.Now != nil {
		now = w.Now().UTC()
	}
	next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
		TenantID:          state.TenantID,
		ReplacementID:     state.ReplacementID,
		Phase:             "cutover_verified",
		CutoverVerifiedAt: &now,
	})
	if tErr != nil {
		return w.enterFencedConflict(ctx, state, "cutover verified on live nodes but failed to persist cutover_verified: "+tErr.Error())
	}
	return next, nil
}

func (w *SupportReplacementWorkflow) rollbackPreWrite(
	ctx context.Context,
	state SupportReplacementState,
	reason string,
) (SupportReplacementState, error) {
	if err := stoppedRun(ctx, state, reason); err != nil {
		return state, err
	}
	if state.DestinationWritesObserved {
		return w.enterFencedConflict(ctx, state, "rollback forbidden after destination_writes_observed: "+reason)
	}
	if state.DestinationLeaseID != "" {
		clean, err := w.Ops.VerifyNoDestinationWrites(ctx, state)
		if err != nil || !clean {
			msg := "unable to verify absence of destination writes before rollback"
			if err != nil {
				msg += ": " + err.Error()
			}
			return w.enterFencedConflict(ctx, state, msg)
		}
	}
	if state.DestinationLeaseID == "" {
		if err := w.Ops.ResumeSourceWriters(ctx, state); err != nil {
			return w.enterFencedConflict(ctx, state, "failed to resume source writers during rollback: "+err.Error())
		}
		if err := w.Ops.SettleHome(ctx, state, SupportReplacementGoneServer{}); err != nil {
			return state, fmt.Errorf("rollback: %w", err)
		}
		if err := w.Ops.RevokeStagedOriginCertificate(ctx, state); err != nil {
			return state, fmt.Errorf("rollback staged origin certificate revocation failed: %w", err)
		}
		next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
			TenantID:       state.TenantID,
			ReplacementID:  state.ReplacementID,
			Phase:          "rolled_back",
			RollbackReason: reason,
		})
		if tErr != nil {
			return state, tErr
		}
		return next, nil
	}
	// Recorded before the source runs again. From then on it writes, so no later
	// run may go on with the final copy.
	if state.Phase != "rolling_back" {
		next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
			TenantID:       state.TenantID,
			ReplacementID:  state.ReplacementID,
			Phase:          "rolling_back",
			RollbackReason: reason,
		})
		if tErr != nil {
			return state, tErr
		}
		state = next
	}
	return w.runRollingBackPhase(ctx, state)
}

// resumeReconciledRollback drives an operator reconcile from fenced_conflict to
// rolling_back. FenceBothCubes stopped both Cubes and the conflict may stem
// from an uncertain activation, so destination write absence is proved again
// and the source writers are restarted before the destination is destroyed.
func (w *SupportReplacementWorkflow) resumeReconciledRollback(
	ctx context.Context,
	state SupportReplacementState,
) (SupportReplacementState, error) {
	if state.DestinationWritesObserved {
		return w.enterFencedConflict(ctx, state, "destination writes observed while rolling_back")
	}
	if state.DestinationLeaseID != "" {
		clean, err := w.Ops.VerifyNoDestinationWrites(ctx, state)
		if err != nil || !clean {
			msg := "unable to verify absence of destination writes before reconciled rollback"
			if err != nil {
				msg += ": " + err.Error()
			}
			return w.enterFencedConflict(ctx, state, msg)
		}
	}
	return w.runRollingBackPhase(ctx, state)
}

func (w *SupportReplacementWorkflow) runRollingBackPhase(
	ctx context.Context,
	state SupportReplacementState,
) (SupportReplacementState, error) {
	if state.DestinationWritesObserved {
		return w.enterFencedConflict(ctx, state, "destination writes observed while rolling_back")
	}
	if err := w.Ops.ResumeSourceWriters(ctx, state); err != nil {
		return w.enterFencedConflict(ctx, state, "failed to resume source writers during rollback: "+err.Error())
	}
	if state.DestinationLeaseID != "" {
		if _, err := w.Ops.DecommissionCube(
			ctx, state.TenantID, state.OwnerSubjectID, state.StackID,
			state.DestinationLeaseID, state.DestinationResourceGeneration,
		); err != nil {
			return state, fmt.Errorf("rollback destination decommission failed: %w", err)
		}
		if err := w.Ops.VerifyAbsenceAndRelease(ctx, state.TenantID, state.DestinationLeaseID, state.DestinationResourceGeneration); err != nil {
			return state, &JobWaitError{
				Reason:      WaitReasonManagedRuntimeProvider,
				Message:     fmt.Sprintf("rollback destination absence verification pending: %v", err),
				ResumeAfter: 5 * time.Second,
				Cause:       err,
			}
		}
	}
	if err := w.Ops.SettleHome(ctx, state, SupportReplacementGoneServer{ServerID: state.DestinationServerID, LeaseID: state.DestinationLeaseID}); err != nil {
		return state, fmt.Errorf("rollback: %w", err)
	}
	if err := w.Ops.RevokeStagedOriginCertificate(ctx, state); err != nil {
		return state, fmt.Errorf("rollback staged origin certificate revocation failed: %w", err)
	}
	next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
		TenantID:       state.TenantID,
		ReplacementID:  state.ReplacementID,
		Phase:          "rolled_back",
		RollbackReason: state.RollbackReason,
	})
	if tErr != nil {
		return state, tErr
	}
	return next, nil
}

func (w *SupportReplacementWorkflow) enterFencedConflict(
	ctx context.Context,
	state SupportReplacementState,
	reason string,
) (SupportReplacementState, error) {
	if err := stoppedRun(ctx, state, reason); err != nil {
		return state, err
	}
	fenceErr := w.Ops.FenceBothCubes(ctx, state, reason)
	fullReason := reason
	if fenceErr != nil {
		fullReason = fmt.Sprintf("%s [fence_incomplete: %v]", reason, fenceErr)
	}
	patchPayload := map[string]any{
		"fence_verified": fenceErr == nil,
		"source_resumed": false,
	}
	if fenceErr != nil {
		patchPayload["fence_error"] = fenceErr.Error()
	}
	patchBytes, _ := json.Marshal(patchPayload)
	updated, err := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
		TenantID:             state.TenantID,
		ReplacementID:        state.ReplacementID,
		Phase:                "fenced_conflict",
		FencedConflictReason: fullReason,
		CheckpointPatchJSON:  patchBytes,
	})
	if err != nil {
		return state, NewPermanentError(fmt.Errorf("%w: %s (persist failed: %v)", ErrSupportReplacementFencedConflict, fullReason, errors.Join(fenceErr, err)))
	}
	return updated, NewPermanentError(fmt.Errorf("%w: %s", ErrSupportReplacementFencedConflict, fullReason))
}

// stoppedRun tells a run that this process ended from a step that failed. The
// step may still go on at the server, so nothing is taken back and nobody is
// fenced: the next run goes on from the same step.
func stoppedRun(ctx context.Context, state SupportReplacementState, during string) error {
	if ctx.Err() == nil {
		return nil
	}
	return fmt.Errorf("support replacement %s stopped in phase %s and goes on from there (%s): %w", state.ReplacementID, state.Phase, during, context.Cause(ctx))
}
