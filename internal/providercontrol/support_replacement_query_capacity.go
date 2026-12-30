package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"strings"
)

func (a *NativeAdmission) GetSupportReplacement(
	ctx context.Context,
	tenantID, replacementID string,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	replacementID = strings.TrimSpace(replacementID)
	if tenantID == "" || replacementID == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id and replacement_id are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin get support replacement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	return loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
}

func (a *NativeAdmission) GetSupportReplacementByStack(
	ctx context.Context,
	tenantID, ownerSubjectID, stackID string,
) (*SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return nil, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	ownerSubjectID = strings.TrimSpace(ownerSubjectID)
	stackID = strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return nil, fmt.Errorf("%w: tenant_id and stack_id are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("providercontrol: begin get support replacement by stack: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return nil, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	row := tx.QueryRowContext(ctx, supportReplacementSelectColumns+`
		WHERE tenant_id = $1 AND stack_id = $2
		  AND ($3 = '' OR owner_subject_id = $3)
		ORDER BY created_at DESC
		LIMIT 1
	`, tenantID, stackID, ownerSubjectID)
	rec, err := scanSupportReplacementRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("providercontrol: load support replacement by stack: %w", err)
	}
	return &rec, nil
}

func (a *NativeAdmission) ListSupportReplacements(
	ctx context.Context,
	tenantID, phaseFilter string,
) ([]SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return nil, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	phaseFilter = strings.TrimSpace(phaseFilter)
	if tenantID == "" {
		return nil, fmt.Errorf("%w: tenant_id is required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("providercontrol: begin list support replacements: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return nil, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	rows, err := tx.QueryContext(ctx, supportReplacementSelectColumns+`
		WHERE tenant_id = $1
		  AND ($2 = '' OR phase = $2)
		ORDER BY created_at DESC
		LIMIT 200
	`, tenantID, phaseFilter)
	if err != nil {
		return nil, fmt.Errorf("providercontrol: list support replacements: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]SupportReplacementRecord, 0)
	for rows.Next() {
		rec, err := scanSupportReplacementRow(rows)
		if err != nil {
			return nil, fmt.Errorf("providercontrol: scan support replacement: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (a *NativeAdmission) InspectSupportReplacementCapacity(
	ctx context.Context,
	tenantID, replacementID string,
) (SupportReplacementCapacitySnapshot, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementCapacitySnapshot{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SupportReplacementCapacitySnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return SupportReplacementCapacitySnapshot{}, err
	}
	rec, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementCapacitySnapshot{}, err
	}
	held, err := countHeldManagedRuntimeCapacity(ctx, tx, tenantID, rec.OwnerSubjectID, "")
	if err != nil {
		return SupportReplacementCapacitySnapshot{}, err
	}
	var snap SupportReplacementCapacitySnapshot
	snap.HeldCapacity = held
	err = tx.QueryRowContext(ctx, `
		SELECT
			count(g.resource_generation_id) FILTER (WHERE rel.lease_id IS NULL),
			coalesce(max(g.generation_ordinal) FILTER (WHERE rel.lease_id IS NULL), 0),
			EXISTS (
				SELECT 1 FROM managed_runtime_capacity_release_facts srel
				WHERE srel.tenant_id = $1 AND srel.lease_id = $3 AND srel.resource_generation_id::text = $4
			),
			CASE WHEN $5 = '' OR $6 = '' THEN false ELSE EXISTS (
				SELECT 1 FROM managed_runtime_capacity_release_facts drel
				WHERE drel.tenant_id = $1 AND drel.lease_id = $5 AND drel.resource_generation_id::text = $6
			) END
		FROM managed_runtime_server_slot_generations AS g
		LEFT JOIN managed_runtime_capacity_release_facts AS rel
		  ON rel.tenant_id = g.tenant_id AND rel.lease_id = g.lease_id AND rel.resource_generation_id = g.resource_generation_id
		WHERE g.tenant_id = $1 AND g.slot_id = $2
	`, tenantID, rec.RuntimeSlotID, rec.SourceLeaseID, rec.SourceResourceGenerationID,
		rec.DestinationLeaseID, rec.DestinationResourceGeneration).Scan(
		&snap.UnreleasedSlots, &snap.ActiveOrdinal, &snap.SourceReleased, &snap.DestinationReleased,
	)
	if err != nil {
		return SupportReplacementCapacitySnapshot{}, err
	}
	return snap, nil
}

type eligibleSupportReplacementSource struct {
	OwnerSubjectID    string
	StackID           string
	RuntimeSlotID     string
	LeaseID           string
	ServerID          string
	GenerationID      string
	GenerationOrdinal int64
	ProductSlug       string
	ExecutionProfile  string
}

func loadEligibleSupportReplacementSourceTx(
	ctx context.Context,
	tx *sql.Tx,
	norm AuthorizeSupportReplacementRequest,
) (eligibleSupportReplacementSource, error) {
	var src eligibleSupportReplacementSource
	var providerID, runtimeOffering, sku, execOffering, poAdapterID, srcProfileID, poOfferingID string
	var serverLifecycle, poStatus, poPhase string
	var serverDecommissioned, released bool
	err := tx.QueryRowContext(ctx, `
		SELECT
			l.owner_subject_id,
			COALESCE(NULLIF(BTRIM(s.stack_id), ''), COALESCE(l.lease_json->'metadata'->>'stack_id', '')),
			g.slot_id,
			l.id,
			l.server_id,
			l.resource_generation_id::text,
			g.generation_ordinal,
			LOWER(COALESCE(NULLIF(BTRIM(l.provider_id), ''), l.lease_json->'resource'->>'provider_id', '')),
			COALESCE(l.lease_json->'metadata'->>'runtime_offering_id', ''),
			COALESCE(l.lease_json->'metadata'->>'provider_package', ''),
			COALESCE(l.lease_json->'metadata'->>'provider_execution_offering_id', ''),
			COALESCE(po.adapter_id, ''),
			COALESCE(po.command_json #>> '{execution_profile,runtime_profile_id}', ''),
			COALESCE(po.command_json #>> '{execution_profile,offering_id}', ''),
			COALESCE(s.lifecycle_state, ''),
			s.decommissioned_at IS NOT NULL,
			COALESCE(po.status, ''),
			COALESCE(po.phase, ''),
			EXISTS (
				SELECT 1
				FROM managed_runtime_capacity_release_facts rel
				WHERE rel.tenant_id = l.tenant_id
				  AND rel.lease_id = l.id
				  AND rel.resource_generation_id = l.resource_generation_id
			)
		FROM techstack_vm_leases l
		JOIN managed_runtime_server_slot_generations g
		  ON g.tenant_id = l.tenant_id
		 AND g.lease_id = l.id
		 AND g.resource_generation_id = l.resource_generation_id
		JOIN provider_operations po
		  ON po.tenant_id = g.tenant_id
		 AND po.operation_id = g.provision_operation_id
		JOIN servers s
		  ON s.tenant_id = l.tenant_id
		 AND s.id = l.server_id
		WHERE l.tenant_id = $1
		  AND ($2 = '' OR l.id = $2)
		  AND ($3 = '' OR s.stack_id = $3 OR COALESCE(l.lease_json->'metadata'->>'stack_id', '') = $3)
		  AND ($4 = '' OR l.owner_subject_id = $4)
		  AND l.cancelled_at IS NULL
		  AND l.desired_state <> 'absent'
		ORDER BY g.generation_ordinal DESC
		LIMIT 1
	`, norm.TenantID, norm.SourceLeaseID, norm.StackID, norm.OwnerSubjectID).Scan(
		&src.OwnerSubjectID, &src.StackID, &src.RuntimeSlotID,
		&src.LeaseID, &src.ServerID, &src.GenerationID, &src.GenerationOrdinal,
		&providerID, &runtimeOffering, &sku, &execOffering, &poAdapterID, &srcProfileID, &poOfferingID,
		&serverLifecycle, &serverDecommissioned, &poStatus, &poPhase, &released,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: no eligible unreleased IONOS Basic Cube S source runtime found", ErrNativeAdmissionConflict)
	}
	if err != nil {
		return eligibleSupportReplacementSource{}, fmt.Errorf("providercontrol: load support replacement source: %w", err)
	}
	if released {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: source runtime is already released", ErrNativeAdmissionConflict)
	}
	if serverLifecycle != string(serverregistry.LifecycleActive) || serverDecommissioned {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: source server %q must be active and not decommissioned (got %q)", ErrNativeAdmissionConflict, src.ServerID, serverLifecycle)
	}
	if poStatus != "succeeded" || poPhase != "present" {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: source provision operation must be succeeded/present (got %s/%s)", ErrNativeAdmissionConflict, poStatus, poPhase)
	}
	if providerID != SupportReplacementTargetProvider {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: support replacement only supports IONOS source runtimes (got %q)", ErrInvalidRequest, providerID)
	}
	if execOffering == SupportReplacementTargetProductSlug || sku == SupportReplacementTargetVariantName || poAdapterID == SupportReplacementTargetProviderProfile {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: source runtime is already on IONOS Memory Cube S", ErrNativeAdmissionConflict)
	}
	if runtimeOffering != string(serverruntime.RuntimeOfferingStandard) {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: support replacement only supports monthly-runtime-standard Basic Cube S (got offering %q)", ErrNativeAdmissionConflict, runtimeOffering)
	}
	if execOffering != "" || sku != "Basic Cube S" {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: support replacement only supports IONOS Basic Cube S (got package %q, execution offering %q)", ErrNativeAdmissionConflict, sku, execOffering)
	}
	if poAdapterID != "ionos-cloudapi-v6" || srcProfileID != "ionos-basic-cube-standard" ||
		(poOfferingID != "" && poOfferingID != string(serverruntime.RuntimeOfferingStandard)) {
		return eligibleSupportReplacementSource{}, fmt.Errorf("%w: source runtime execution profile %q (%q, %q) is not Basic Cube S", ErrNativeAdmissionConflict, poAdapterID, srcProfileID, poOfferingID)
	}
	src.ProductSlug = "ionos-cube-standard-basic"
	src.ExecutionProfile = "ionos-basic-cube-standard"
	return src, nil
}

func validateSupportReplacementReadyForProvisionTx(ctx context.Context, tx *sql.Tx, sr SupportReplacementRecord) error {
	if !sr.NoChargeConfirmed || sr.CustomerAcceptedAt == nil || strings.TrimSpace(sr.CustomerAcceptedBy) == "" || sr.ConsentVersion == "" {
		return fmt.Errorf("%w: support replacement requires customer acceptance and confirmed zero charge", ErrNativeAdmissionConflict)
	}
	if sr.TargetProvider != SupportReplacementTargetProvider ||
		sr.TargetPackageID != SupportReplacementTargetPackageID ||
		sr.TargetVariantName != SupportReplacementTargetVariantName ||
		sr.TargetProductSlug != SupportReplacementTargetProductSlug ||
		sr.TargetExecutionProfile != SupportReplacementTargetExecutionProfile ||
		sr.TargetProviderProfile != SupportReplacementTargetProviderProfile {
		return fmt.Errorf("%w: support replacement target mismatch", ErrNativeAdmissionConflict)
	}
	var sourceReleased bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM managed_runtime_capacity_release_facts
			WHERE tenant_id = $1
			  AND lease_id = $2
			  AND resource_generation_id::text = $3
		)
	`, sr.TenantID, sr.SourceLeaseID, sr.SourceResourceGenerationID).Scan(&sourceReleased); err != nil {
		return fmt.Errorf("providercontrol: verify source capacity unreleased: %w", err)
	}
	if sourceReleased && sr.Phase == SupportReplacementPhaseAccepted {
		return fmt.Errorf("%w: source cube already released before replacement admission", ErrNativeAdmissionConflict)
	}
	return nil
}
