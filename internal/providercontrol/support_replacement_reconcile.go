package providercontrol

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"strings"
	"time"
)

type supportReplacementReconcilePlan struct {
	writesObserved       bool
	cutoverVerifiedAt    *time.Time
	fencedConflictReason string
	rollbackReason       string
}

// ValidateSupportReplacementConflictReconcile checks conflict reconciliation
// preconditions without mutating or locking the row in an immutable terminal phase.
func (a *NativeAdmission) ValidateSupportReplacementConflictReconcile(
	ctx context.Context,
	tenantID, replacementID, targetPhase, reason string,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	replacementID = strings.TrimSpace(replacementID)
	targetPhase = strings.TrimSpace(targetPhase)
	reason = strings.TrimSpace(reason)
	if tenantID == "" || replacementID == "" || reason == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id, and reason are required", ErrInvalidRequest)
	}
	if !isValidSupportReplacementReconcileTarget(targetPhase) {
		return SupportReplacementRecord{}, fmt.Errorf("%w: conflict reconcile target must be completed, rolled_back, cutover_in_progress, or rolling_back", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin validate conflict reconcile: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	rec, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if _, err := buildSupportReplacementReconcilePlanTx(ctx, tx, tenantID, rec, targetPhase, reason); err != nil {
		return SupportReplacementRecord{}, err
	}
	return rec, nil
}

func isValidSupportReplacementReconcileTarget(targetPhase string) bool {
	switch targetPhase {
	case SupportReplacementPhaseCompleted,
		SupportReplacementPhaseRolledBack,
		SupportReplacementPhaseCutoverInProgress,
		SupportReplacementPhaseRollingBack:
		return true
	default:
		return false
	}
}

func buildSupportReplacementReconcilePlanTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	rec SupportReplacementRecord,
	targetPhase, reason string,
) (supportReplacementReconcilePlan, error) {
	if rec.Phase != SupportReplacementPhaseFencedConflict {
		return supportReplacementReconcilePlan{}, fmt.Errorf("%w: conflict reconciliation requires phase fenced_conflict (got %q)", ErrNativeAdmissionConflict, rec.Phase)
	}
	sourceAbsent, sourceReleased, err := leaseAbsenceAndReleaseTx(ctx, tx, tenantID, rec.SourceLeaseID, rec.SourceResourceGenerationID)
	if err != nil {
		return supportReplacementReconcilePlan{}, err
	}
	destAbsent, destReleased := true, true
	if rec.DestinationLeaseID != "" {
		destAbsent, destReleased, err = leaseAbsenceAndReleaseTx(ctx, tx, tenantID, rec.DestinationLeaseID, rec.DestinationResourceGeneration)
		if err != nil {
			return supportReplacementReconcilePlan{}, err
		}
	}
	requireActiveServer := func(serverID, label string) error {
		if strings.TrimSpace(serverID) == "" {
			return fmt.Errorf("%w: %s server id is missing", ErrNativeAdmissionConflict, label)
		}
		var lifecycle string
		var decomm bool
		if qErr := tx.QueryRowContext(ctx, `
			SELECT lifecycle_state, decommissioned_at IS NOT NULL
			FROM servers
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, serverID).Scan(&lifecycle, &decomm); qErr != nil {
			return fmt.Errorf("providercontrol: verify %s server active during conflict reconcile: %w", label, qErr)
		}
		if lifecycle != string(serverregistry.LifecycleActive) || decomm {
			return fmt.Errorf("%w: %s server %q must be active and not decommissioned (got %q, decommissioned=%v)", ErrNativeAdmissionConflict, label, serverID, lifecycle, decomm)
		}
		return nil
	}
	plan := supportReplacementReconcilePlan{
		fencedConflictReason: "reconciled:" + reason,
		writesObserved:       rec.DestinationWritesObserved,
		cutoverVerifiedAt:    rec.CutoverVerifiedAt,
	}
	switch targetPhase {
	case SupportReplacementPhaseRolledBack:
		if rec.DestinationLeaseID != "" && (!destAbsent || !destReleased) {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot reconcile conflict to rolled_back until destination absence (%v) and release (%v) are verified", ErrNativeAdmissionConflict, destAbsent, destReleased)
		}
		if sourceReleased {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot reconcile conflict to rolled_back after source lease %q was released", ErrNativeAdmissionConflict, rec.SourceLeaseID)
		}
		if err := requireActiveServer(rec.SourceServerID, "source"); err != nil {
			return supportReplacementReconcilePlan{}, err
		}
		plan.rollbackReason = reason
	case SupportReplacementPhaseRollingBack:
		if rec.DestinationWritesObserved || rec.CutoverVerifiedAt != nil {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot resume rolling_back after destination writes (%v) or cutover verification", ErrNativeAdmissionConflict, rec.DestinationWritesObserved)
		}
		if sourceReleased {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot resume rolling_back after source lease %q was released", ErrNativeAdmissionConflict, rec.SourceLeaseID)
		}
		if err := requireActiveServer(rec.SourceServerID, "source"); err != nil {
			return supportReplacementReconcilePlan{}, err
		}
		plan.fencedConflictReason = "reconciled_rollback:" + reason
		plan.rollbackReason = reason
	case SupportReplacementPhaseCutoverInProgress:
		if !rec.DestinationWritesObserved {
			// The source may have written after the final copy.
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: before the switch a conflict can only be taken back (rolling_back)", ErrNativeAdmissionConflict)
		}
		if rec.DestinationLeaseID == "" {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot resume cutover_in_progress without an admitted destination lease", ErrNativeAdmissionConflict)
		}
		if sourceReleased {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot resume cutover_in_progress after source lease %q was released", ErrNativeAdmissionConflict, rec.SourceLeaseID)
		}
		if destReleased {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot resume cutover_in_progress after destination lease %q was released", ErrNativeAdmissionConflict, rec.DestinationLeaseID)
		}
		if err := requireActiveServer(rec.DestinationServerID, "destination"); err != nil {
			return supportReplacementReconcilePlan{}, err
		}
		plan.fencedConflictReason = "reconciled_resume:" + reason
	case SupportReplacementPhaseCompleted:
		if rec.DestinationLeaseID == "" {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot reconcile conflict to completed without a destination lease", ErrNativeAdmissionConflict)
		}
		if !sourceAbsent || !sourceReleased {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot reconcile conflict to completed until source absence (%v) and release (%v) are verified", ErrNativeAdmissionConflict, sourceAbsent, sourceReleased)
		}
		if destReleased {
			return supportReplacementReconcilePlan{}, fmt.Errorf("%w: cannot reconcile conflict to completed when destination lease %q is already released", ErrNativeAdmissionConflict, rec.DestinationLeaseID)
		}
		if err := requireActiveServer(rec.DestinationServerID, "destination"); err != nil {
			return supportReplacementReconcilePlan{}, err
		}
		plan.writesObserved = true
		if plan.cutoverVerifiedAt == nil {
			now := time.Now().UTC()
			plan.cutoverVerifiedAt = &now
		}
	}
	return plan, nil
}

// ReconcileSupportReplacementConflict settles a fenced_conflict replacement
// strictly after verifying provider absence + capacity release readback for the
// retired cube and confirming the surviving cube remains active and unreleased.
func (a *NativeAdmission) ReconcileSupportReplacementConflict(
	ctx context.Context,
	tenantID, replacementID, targetPhase, reason string,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	replacementID = strings.TrimSpace(replacementID)
	targetPhase = strings.TrimSpace(targetPhase)
	reason = strings.TrimSpace(reason)
	if tenantID == "" || replacementID == "" || reason == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id, and reason are required", ErrInvalidRequest)
	}
	if !isValidSupportReplacementReconcileTarget(targetPhase) {
		return SupportReplacementRecord{}, fmt.Errorf("%w: conflict reconcile target must be completed, rolled_back, cutover_in_progress, or rolling_back", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin conflict reconcile: %w", err)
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
	plan, err := buildSupportReplacementReconcilePlanTx(ctx, tx, tenantID, rec, targetPhase, reason)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE managed_runtime_support_replacements
		SET phase = $3,
		    destination_writes_observed = $4,
		    cutover_verified_at = COALESCE(cutover_verified_at, $5),
		    fenced_conflict_reason = $6,
		    rollback_reason = COALESCE(NULLIF(rollback_reason, ''), NULLIF($7, ''))
		WHERE tenant_id = $1 AND replacement_id = $2
	`, tenantID, replacementID, targetPhase, plan.writesObserved, plan.cutoverVerifiedAt, plan.fencedConflictReason, plan.rollbackReason); err != nil {
		return SupportReplacementRecord{}, mapSupportReplacementWriteErr("reconcile support replacement conflict", err)
	}
	updated, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit conflict reconcile: %w", err)
	}
	committed = true
	return updated, nil
}

func leaseCapacityReleasedTx(ctx context.Context, tx *sql.Tx, tenantID, leaseID, generationID string) (bool, error) {
	var released bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM managed_runtime_capacity_release_facts
			WHERE tenant_id = $1
			  AND lease_id = $2
			  AND resource_generation_id::text = $3
		)
	`, tenantID, leaseID, generationID).Scan(&released)
	if err != nil {
		return false, fmt.Errorf("providercontrol: check capacity release fact: %w", err)
	}
	return released, nil
}

func leaseAbsenceAndReleaseTx(ctx context.Context, tx *sql.Tx, tenantID, leaseID, generationID string) (absent bool, released bool, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT
			(
				EXISTS (
					SELECT 1
					FROM provider_absence_observations AS obs
					JOIN provider_operations AS op
					  ON op.tenant_id = obs.tenant_id
					 AND op.operation_id = obs.operation_id
					WHERE obs.tenant_id = $1
					  AND op.lease_id = $2
					  AND (op.command_json #>> '{command,resource_generation_id}')::uuid = $3::uuid
					  AND obs.observation = 'absent'
					  AND obs.source = 'provider_api'
				)
				OR EXISTS (
					SELECT 1
					FROM managed_runtime_capacity_release_facts AS fact
					WHERE fact.tenant_id = $1
					  AND fact.lease_id = $2
					  AND fact.resource_generation_id = $3::uuid
					  AND fact.release_authority = 'resource_free_teardown'
				)
			),
			EXISTS (
				SELECT 1
				FROM managed_runtime_capacity_release_facts
				WHERE tenant_id = $1
				  AND lease_id = $2
				  AND resource_generation_id = $3::uuid
			)
	`, tenantID, leaseID, generationID).Scan(&absent, &released)
	if err != nil {
		return false, false, fmt.Errorf("providercontrol: check absence and release evidence: %w", err)
	}
	return absent, released, nil
}
