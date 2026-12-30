package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"strings"
	"time"
)

const supportReplacementSelectColumns = `
	SELECT
		tenant_id, replacement_id, owner_subject_id, stack_id, runtime_slot_id,
		source_lease_id, source_server_id, source_resource_generation_id, source_generation_ordinal,
		source_provider, source_package_id, source_product_slug, source_execution_profile,
		target_provider, target_package_id, target_variant_name, target_product_slug,
		target_execution_profile, target_provider_profile, no_charge_confirmed,
		case_ref, reason, authorized_by, authorized_at, evidence_ref,
		customer_accepted_at, COALESCE(customer_accepted_by, ''),
		idempotency_key, request_digest,
		COALESCE(destination_lease_id, ''), COALESCE(destination_server_id, ''),
		COALESCE(destination_resource_generation_id, ''), destination_generation_ordinal,
		COALESCE(destination_operation_id, ''), destination_writes_observed,
		cutover_verified_at, COALESCE(source_teardown_operation_id, ''),
		COALESCE(rollback_reason, ''), COALESCE(fenced_conflict_reason, ''),
		COALESCE(checkpoint_json, '{}'::jsonb),
		phase, settled_at, created_at, updated_at,
		reason_category, COALESCE(owner_decision_ref, ''), COALESCE(consent_version, ''), COALESCE(closed_reason, '')
	FROM managed_runtime_support_replacements
`

type supportReplacementScanner interface {
	Scan(dest ...any) error
}

func scanSupportReplacementRow(row supportReplacementScanner) (SupportReplacementRecord, error) {
	var rec SupportReplacementRecord
	var acceptedAt, cutoverAt, settledAt sql.NullTime
	var destOrdinal sql.NullInt64
	var checkpointRaw []byte
	err := row.Scan(
		&rec.TenantID, &rec.ReplacementID, &rec.OwnerSubjectID, &rec.StackID, &rec.RuntimeSlotID,
		&rec.SourceLeaseID, &rec.SourceServerID, &rec.SourceResourceGenerationID, &rec.SourceGenerationOrdinal,
		&rec.SourceProvider, &rec.SourcePackageID, &rec.SourceProductSlug, &rec.SourceExecutionProfile,
		&rec.TargetProvider, &rec.TargetPackageID, &rec.TargetVariantName, &rec.TargetProductSlug,
		&rec.TargetExecutionProfile, &rec.TargetProviderProfile, &rec.NoChargeConfirmed,
		&rec.CaseRef, &rec.Reason, &rec.AuthorizedBy, &rec.AuthorizedAt, &rec.EvidenceRef,
		&acceptedAt, &rec.CustomerAcceptedBy,
		&rec.IdempotencyKey, &rec.RequestDigest,
		&rec.DestinationLeaseID, &rec.DestinationServerID,
		&rec.DestinationResourceGeneration, &destOrdinal,
		&rec.DestinationOperationID, &rec.DestinationWritesObserved,
		&cutoverAt, &rec.SourceTeardownOperationID,
		&rec.RollbackReason, &rec.FencedConflictReason,
		&checkpointRaw,
		&rec.Phase, &settledAt, &rec.CreatedAt, &rec.UpdatedAt,
		&rec.ReasonCategory, &rec.OwnerDecisionRef, &rec.ConsentVersion, &rec.ClosedReason,
	)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if len(checkpointRaw) > 0 {
		rec.CheckpointJSON = json.RawMessage(checkpointRaw)
	}
	if acceptedAt.Valid {
		t := acceptedAt.Time
		rec.CustomerAcceptedAt = &t
	}
	if cutoverAt.Valid {
		t := cutoverAt.Time
		rec.CutoverVerifiedAt = &t
	}
	if settledAt.Valid {
		t := settledAt.Time
		rec.SettledAt = &t
	}
	if destOrdinal.Valid {
		v := destOrdinal.Int64
		rec.DestinationGenerationOrdinal = &v
	}
	rec.expireOffer(time.Now())
	return rec, nil
}

func loadSupportReplacementByIDTx(ctx context.Context, tx *sql.Tx, tenantID, replacementID string) (SupportReplacementRecord, error) {
	rec, err := scanSupportReplacementRow(tx.QueryRowContext(ctx, supportReplacementSelectColumns+`
		WHERE tenant_id = $1 AND replacement_id = $2
	`, tenantID, replacementID))
	if errors.Is(err, sql.ErrNoRows) {
		return SupportReplacementRecord{}, fmt.Errorf("%w: support replacement %q not found", ErrOperationNotFound, replacementID)
	}
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: load support replacement: %w", err)
	}
	return rec, nil
}

func lockSupportReplacementByIDTx(ctx context.Context, tx *sql.Tx, tenantID, replacementID string) (SupportReplacementRecord, error) {
	rec, err := scanSupportReplacementRow(tx.QueryRowContext(ctx, supportReplacementSelectColumns+`
		WHERE tenant_id = $1 AND replacement_id = $2
		FOR UPDATE
	`, tenantID, replacementID))
	if errors.Is(err, sql.ErrNoRows) {
		return SupportReplacementRecord{}, fmt.Errorf("%w: support replacement %q not found", ErrOperationNotFound, replacementID)
	}
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: lock support replacement: %w", err)
	}
	return rec, nil
}

func loadSupportReplacementByIdempotencyTx(ctx context.Context, tx *sql.Tx, tenantID, idempotencyKey string) (SupportReplacementRecord, bool, error) {
	rec, err := scanSupportReplacementRow(tx.QueryRowContext(ctx, supportReplacementSelectColumns+`
		WHERE tenant_id = $1 AND idempotency_key = $2
	`, tenantID, idempotencyKey))
	if errors.Is(err, sql.ErrNoRows) {
		return SupportReplacementRecord{}, false, nil
	}
	if err != nil {
		return SupportReplacementRecord{}, false, fmt.Errorf("providercontrol: load support replacement by idempotency: %w", err)
	}
	return rec, true, nil
}

func mapSupportReplacementWriteErr(action string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == supportReplacementOwnerDecisionIndex {
		return &SupportReplacementRefusal{
			Code: SupportReplacementRefusalOwnerDecisionUsed, Detail: "this owner decision already admits another move",
		}
	}
	if errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "P0001" || pgErr.Code == "55000") {
		return fmt.Errorf("%w: %s: %v", ErrNativeAdmissionConflict, action, err)
	}
	if strings.Contains(err.Error(), "transition") || strings.Contains(err.Error(), "immutable") {
		return fmt.Errorf("%w: %s: %v", ErrNativeAdmissionConflict, action, err)
	}
	return fmt.Errorf("providercontrol: %s: %w", action, err)
}

// CheckSupportReplacementLeaseFence enforces P1-7 runtime fences against
// deletion, decommission, or writer restart on either lease held by an active
// or fenced_conflict support replacement.
func (a *NativeAdmission) CheckSupportReplacementLeaseFence(ctx context.Context, tenantID, leaseID string, action serverruntime.RuntimeAction) error {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return nil
	}
	tenantID = strings.TrimSpace(tenantID)
	leaseID = strings.TrimSpace(leaseID)
	if tenantID == "" || leaseID == "" {
		return nil
	}
	if action != serverruntime.RuntimeActionDecommission && action != serverruntime.RuntimeActionStart {
		return nil
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("providercontrol: check support replacement lease fence: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return fmt.Errorf("providercontrol: set tenant context for lease fence check: %w", err)
	}
	var replacementID, phase string
	err = tx.QueryRowContext(ctx, `
		SELECT replacement_id, phase
		FROM managed_runtime_support_replacements
		WHERE tenant_id = $1
		  AND (source_lease_id = $2 OR destination_lease_id = $2)
		  AND phase IN (
		      'destination_admitted',
		      'staging',
		      'cutover_in_progress',
		      'cutover_verified',
		      'source_decommissioning',
		      'rolling_back',
		      'fenced_conflict'
		  )
		ORDER BY updated_at DESC
		LIMIT 1
	`, tenantID, leaseID).Scan(&replacementID, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("providercontrol: inspect support replacement lease fence: %w", err)
	}
	return fmt.Errorf("%w: lease %q is fenced by support replacement %q in phase %q", ErrNativeAdmissionConflict, leaseID, replacementID, phase)
}

// EnsureNoActiveSupportReplacementForStack fails closed if the stack has any
// active or fenced_conflict support replacement that forbids stack destroy.
func (a *NativeAdmission) EnsureNoActiveSupportReplacementForStack(ctx context.Context, tenantID, stackID string) error {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return nil
	}
	tenantID = strings.TrimSpace(tenantID)
	stackID = strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return nil
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("providercontrol: check support replacement stack fence: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return fmt.Errorf("providercontrol: set tenant context for stack fence check: %w", err)
	}
	var replacementID, phase string
	err = tx.QueryRowContext(ctx, `
		SELECT replacement_id, phase
		FROM managed_runtime_support_replacements
		WHERE tenant_id = $1
		  AND stack_id = $2
		  AND phase IN (
		      'destination_admitted',
		      'staging',
		      'cutover_in_progress',
		      'cutover_verified',
		      'source_decommissioning',
		      'rolling_back',
		      'fenced_conflict'
		  )
		ORDER BY updated_at DESC
		LIMIT 1
	`, tenantID, stackID).Scan(&replacementID, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("providercontrol: inspect support replacement stack fence: %w", err)
	}
	return fmt.Errorf("%w: stack %q is fenced by support replacement %q in phase %q", ErrNativeAdmissionConflict, stackID, replacementID, phase)
}
