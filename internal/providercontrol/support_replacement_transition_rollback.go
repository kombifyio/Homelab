package providercontrol

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

func (a *NativeAdmission) TransitionSupportReplacement(
	ctx context.Context,
	req SupportReplacementTransitionRequest,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID := strings.TrimSpace(req.TenantID)
	replacementID := strings.TrimSpace(req.ReplacementID)
	nextPhase := strings.TrimSpace(req.Phase)
	if tenantID == "" || replacementID == "" || nextPhase == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id, and phase are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin support replacement transition: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	rec, err := lockSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	writesObserved := rec.DestinationWritesObserved
	if req.DestinationWritesObserved != nil {
		if rec.DestinationWritesObserved && !*req.DestinationWritesObserved {
			return SupportReplacementRecord{}, fmt.Errorf("%w: destination_writes_observed cannot be cleared", ErrNativeAdmissionConflict)
		}
		writesObserved = *req.DestinationWritesObserved
	}
	if nextPhase == SupportReplacementPhaseRolledBack && writesObserved && rec.Phase != SupportReplacementPhaseFencedConflict {
		return SupportReplacementRecord{}, fmt.Errorf("%w: cannot roll back support replacement after destination writes were observed", ErrNativeAdmissionConflict)
	}
	cutoverAt := rec.CutoverVerifiedAt
	if req.CutoverVerifiedAt != nil {
		utc := req.CutoverVerifiedAt.UTC()
		cutoverAt = &utc
	}
	teardownOpID := rec.SourceTeardownOperationID
	if v := strings.TrimSpace(req.SourceTeardownOperationID); v != "" {
		teardownOpID = v
	}
	rollbackReason := rec.RollbackReason
	if v := strings.TrimSpace(req.RollbackReason); v != "" {
		rollbackReason = v
	}
	fencedReason := rec.FencedConflictReason
	if v := strings.TrimSpace(req.FencedConflictReason); v != "" {
		fencedReason = v
	}
	checkpointPatch := "{}"
	if len(req.CheckpointPatchJSON) > 0 {
		canonicalPatch, err := canonicalJSON(req.CheckpointPatchJSON)
		if err != nil {
			return SupportReplacementRecord{}, fmt.Errorf("%w: invalid checkpoint_json patch: %v", ErrInvalidRequest, err)
		}
		checkpointPatch = string(canonicalPatch)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE managed_runtime_support_replacements
		SET phase = $3,
		    destination_writes_observed = $4,
		    cutover_verified_at = $5,
		    source_teardown_operation_id = NULLIF($6, ''),
		    rollback_reason = NULLIF($7, ''),
		    fenced_conflict_reason = NULLIF($8, ''),
		    checkpoint_json = COALESCE(checkpoint_json, '{}'::jsonb) || $9::jsonb
		WHERE tenant_id = $1 AND replacement_id = $2
	`, tenantID, replacementID, nextPhase, writesObserved, cutoverAt, teardownOpID, rollbackReason, fencedReason, checkpointPatch); err != nil {
		return SupportReplacementRecord{}, mapSupportReplacementWriteErr("transition support replacement", err)
	}
	updated, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit support replacement transition: %w", err)
	}
	committed = true
	return updated, nil
}

// ValidateSupportReplacementCLIRollback verifies pre-write CLI rollback
// preconditions without mutating or locking the row in an immutable terminal phase.
func (a *NativeAdmission) ValidateSupportReplacementCLIRollback(
	ctx context.Context,
	tenantID, replacementID, reason string,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	replacementID = strings.TrimSpace(replacementID)
	reason = strings.TrimSpace(reason)
	if tenantID == "" || replacementID == "" || reason == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id, and reason are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin validate cli rollback: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	rec, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := validateSupportReplacementCLIRollbackTx(ctx, tx, tenantID, rec); err != nil {
		return SupportReplacementRecord{}, err
	}
	return rec, nil
}

func validateSupportReplacementCLIRollbackTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	rec SupportReplacementRecord,
) error {
	if rec.Phase == SupportReplacementPhaseRolledBack {
		return nil
	}
	if rec.DestinationWritesObserved {
		return fmt.Errorf("%w: cannot roll back after destination writes were observed", ErrNativeAdmissionConflict)
	}
	switch rec.Phase {
	case SupportReplacementPhaseAuthorized, SupportReplacementPhaseAccepted,
		SupportReplacementPhaseDestinationAdmitted, SupportReplacementPhaseStaging,
		SupportReplacementPhaseRollingBack:
	default:
		return fmt.Errorf("%w: phase %q is not eligible for pre-write CLI rollback; run workflow or conflict reconciliation", ErrNativeAdmissionConflict, rec.Phase)
	}
	sourceReleased, err := leaseCapacityReleasedTx(ctx, tx, tenantID, rec.SourceLeaseID, rec.SourceResourceGenerationID)
	if err != nil {
		return err
	}
	if sourceReleased {
		return fmt.Errorf("%w: cannot mark pre-write rollback when source lease %q is already released", ErrNativeAdmissionConflict, rec.SourceLeaseID)
	}
	if rec.DestinationLeaseID != "" {
		absent, released, err := leaseAbsenceAndReleaseTx(ctx, tx, tenantID, rec.DestinationLeaseID, rec.DestinationResourceGeneration)
		if err != nil {
			return err
		}
		if !absent || !released {
			return fmt.Errorf("%w: destination lease %q requires verified provider absence (%v) and capacity release (%v) before CLI rollback", ErrNativeAdmissionConflict, rec.DestinationLeaseID, absent, released)
		}
	}
	return nil
}

// RollbackSupportReplacementFromCLI records a manual pre-write rollback only
// after proving no destination writes occurred and any admitted destination
// lease has both provider-absence and capacity-release custody on record.
func (a *NativeAdmission) RollbackSupportReplacementFromCLI(
	ctx context.Context,
	tenantID, replacementID, reason string,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	replacementID = strings.TrimSpace(replacementID)
	reason = strings.TrimSpace(reason)
	if tenantID == "" || replacementID == "" || reason == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id, and reason are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin cli rollback: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	rec, err := lockSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := validateSupportReplacementCLIRollbackTx(ctx, tx, tenantID, rec); err != nil {
		return SupportReplacementRecord{}, err
	}
	if rec.Phase == SupportReplacementPhaseRolledBack {
		if err := tx.Commit(); err != nil {
			return SupportReplacementRecord{}, err
		}
		committed = true
		return rec, nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE managed_runtime_support_replacements
		SET phase = 'rolled_back',
		    rollback_reason = $3
		WHERE tenant_id = $1 AND replacement_id = $2
	`, tenantID, replacementID, reason); err != nil {
		return SupportReplacementRecord{}, mapSupportReplacementWriteErr("cli rollback support replacement", err)
	}
	updated, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit cli rollback: %w", err)
	}
	committed = true
	return updated, nil
}
