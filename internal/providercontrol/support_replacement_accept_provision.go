package providercontrol

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"github.com/kombifyio/homelab/internal/safeconv"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"math"
	"strings"
)

func (a *NativeAdmission) AcceptSupportReplacement(
	ctx context.Context,
	req AcceptSupportReplacementRequest,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID := strings.TrimSpace(req.TenantID)
	replacementID := strings.TrimSpace(req.ReplacementID)
	acceptedBy := strings.TrimSpace(req.AcceptedBy)
	ownerSubjectID := strings.TrimSpace(req.OwnerSubjectID)
	if tenantID == "" || replacementID == "" || ownerSubjectID == "" || acceptedBy == "" {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id, owner_subject_id, and accepted_by are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin support replacement accept: %w", err)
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
	if rec.OwnerSubjectID != ownerSubjectID || acceptedBy != rec.OwnerSubjectID {
		return SupportReplacementRecord{}, fmt.Errorf("%w: customer acceptance must match replacement owner %q", ErrNativeAdmissionConflict, rec.OwnerSubjectID)
	}
	if !rec.NoChargeConfirmed {
		return SupportReplacementRecord{}, fmt.Errorf("%w: support replacement requires confirmed zero-charge authorization", ErrNativeAdmissionConflict)
	}
	if rec.ClosedReason == SupportReplacementClosedExpired {
		return SupportReplacementRecord{}, &SupportReplacementRefusal{Code: SupportReplacementRefusalExpired, Detail: "the offer has expired"}
	}
	if rec.Phase != SupportReplacementPhaseAuthorized {
		if rec.CustomerAcceptedAt != nil && rec.Phase != SupportReplacementPhaseCancelled && rec.Phase != SupportReplacementPhaseRolledBack {
			if err := tx.Commit(); err != nil {
				return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit accept replay: %w", err)
			}
			committed = true
			return rec, nil
		}
		return SupportReplacementRecord{}, &SupportReplacementRefusal{
			Code: SupportReplacementRefusalNotOffered, Detail: "support replacement in phase " + rec.Phase + " cannot be accepted",
		}
	}
	if strings.TrimSpace(req.ConsentVersion) != SupportReplacementConsentVersion {
		return SupportReplacementRecord{}, &SupportReplacementRefusal{
			Code: SupportReplacementRefusalConsentOutdated, Detail: "the consent text changed; current version is " + SupportReplacementConsentVersion,
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE managed_runtime_support_replacements
		SET phase = 'accepted',
		    customer_accepted_at = now(),
		    customer_accepted_by = $3,
		    consent_version = $4
		WHERE tenant_id = $1 AND replacement_id = $2
	`, tenantID, replacementID, acceptedBy, SupportReplacementConsentVersion); err != nil {
		return SupportReplacementRecord{}, mapSupportReplacementWriteErr("accept support replacement", err)
	}
	updated, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit support replacement accept: %w", err)
	}
	committed = true
	return updated, nil
}

// AdmitSupportReplacementProvision admits the free company-funded Memory Cube S
// destination cube for an already authorized and customer-accepted support
// replacement. It bypasses customer cloud.runtime.credits capacity budgets and
// customer-facing ionos_standard_photo_memory flags while keeping customer
// quota slots intact until cutover and source teardown.
func (a *NativeAdmission) AdmitSupportReplacementProvision(
	ctx context.Context,
	req SupportReplacementProvisionRequest,
) (NativeProvisionAdmissionResult, SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	if err := a.providerCreates.RequireProviderCreate(ctx, SupportReplacementTargetProvider); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if err := a.activation.Require(ctx); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if err := a.IONOSStandardMemoryAvailable(ctx); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}

	tenantID := strings.TrimSpace(req.TenantID)
	replacementID := strings.TrimSpace(req.ReplacementID)
	if tenantID == "" || replacementID == "" {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id and replacement_id are required", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin support replacement provision: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	sr, err := lockSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if err := validateSupportReplacementReadyForProvisionTx(ctx, tx, sr); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))
	`, tenantID, "managed-runtime-slot:"+sr.RuntimeSlotID); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("providercontrol: lock support replacement slot: %w", err)
	}
	slotKey, destOrdinal, sourceMeta, err := resolveSupportReplacementProvisionInputsTx(ctx, tx, req, sr)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}

	nativeReq, err := buildSupportReplacementNativeRequest(req, sr, slotKey, destOrdinal, sourceMeta)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	norm, digest, digestText, err := normalizeSupportReplacementProvision(nativeReq)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if err := lockNativeAdmissionTx(ctx, tx, norm.TenantID, norm.IdempotencyKey); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if replay, found, err := a.loadNativeAdmissionReplayTx(ctx, tx, norm, digest, digestText); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	} else if found {
		if err := tx.Commit(); err != nil {
			return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit support replacement provision replay: %w", err)
		}
		committed = true
		return replay, sr, nil
	}
	// The panic switch stops a new server here as it does every managed create;
	// the replay above keeps an already admitted destination recoverable.
	if a.guardrails.CreateDisabled {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, &ManagedRuntimeAbuseGuardrailError{
			Guardrail: abuseGuardrailKillSwitch, TenantID: tenantID, OwnerSubjectID: sr.OwnerSubjectID,
		}
	}
	if sr.Phase != SupportReplacementPhaseAccepted {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("%w: support replacement phase %q cannot admit new destination", ErrNativeAdmissionConflict, sr.Phase)
	}

	if err := a.requireNativeExecutionOfferingTx(ctx, tx, norm.Lease); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	region, err := a.coordinator.registry.CanonicalCreateRegion(norm.Lease.Resource.ProviderID, norm.Lease.Metadata[runtimeOfferingMetadataKey], norm.Lease.Resource.Region)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	norm.Lease.Resource.Region = region

	result, err := a.insertSupportReplacementAdmissionTx(ctx, tx, sr, norm, digest, digestText)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	updatedSR, err := loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
	if err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return NativeProvisionAdmissionResult{}, SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit support replacement provision: %w", err)
	}
	committed = true
	return result, updatedSR, nil
}

func (a *NativeAdmission) insertSupportReplacementAdmissionTx(
	ctx context.Context,
	tx *sql.Tx,
	sr SupportReplacementRecord,
	request NativeProvisionAdmissionRequest,
	requestDigest [sha256.Size]byte,
	requestDigestText string,
) (NativeProvisionAdmissionResult, error) {
	admittedLease, err := a.leases.AdmitNativeLeaseTx(ctx, tx, vmleases.NativeAdmissionRequest{
		Lease: request.Lease, OwnerSubjectID: request.OwnerSubjectID,
		ServerID: request.RuntimeServerID, IdempotencyKey: request.IdempotencyKey,
		ValidFor: request.ValidFor,
	})
	if err != nil {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: admit support replacement lease: %w", err)
	}
	lease := admittedLease.Lease
	generationID := admittedLease.ResourceGenerationID
	databaseNow := admittedLease.DatabaseTime
	leaseRevision := admittedLease.LeaseRevision
	serverDesired, err := nativeServerDesiredState(lease.DesiredState)
	if err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	target := serverregistry.ManagedVPSRuntimeTarget(lease.Resource.ProviderID, lease.Resource.EngineVMID, string(lease.ID), databaseNow)
	serverEvent := controlplane.ServerEvent{
		TenantID: request.TenantID, ServerID: request.RuntimeServerID,
		ExpectedRevision: 0, Generation: 1,
		Authority: controlplane.ServerEventAuthorityControlPlane,
		Source:    nativeAdmissionSource, SourceID: "admission:" + hex.EncodeToString(requestDigest[:16]),
		ObservedAt: databaseNow,
		Outcome: providerProvisioningOutcome(lease.Resource.ProviderID, map[string]any{
			"runtime_server_id":   request.RuntimeServerID,
			"lease_id":            string(lease.ID),
			"support_replacement": sr.ReplacementID,
		}),
		Runtime: controlplane.ServerRuntime{
			ID: request.RuntimeServerID, TenantID: request.TenantID,
			InstanceID: request.Server.InstanceID, StackID: request.Server.StackID,
			OwnerSubjectID: request.OwnerSubjectID, LeaseID: string(lease.ID),
			ProviderRef: lease.Resource.ProviderID, RuntimeTarget: target,
			Name: request.Server.Name, LifecycleState: string(serverregistry.LifecyclePlanned),
			DesiredState: string(serverDesired), ConnectionState: string(serverregistry.ConnectionPending),
			HealthState: string(serverregistry.HealthUnknown), Metadata: request.Server.Metadata,
		},
		Evidence: map[string]any{
			"operation_scope":     nativeProvisionOperationScope,
			"request_digest":      requestDigestText,
			"support_replacement": sr.ReplacementID,
		},
	}
	serverResult, err := a.servers.ApplyServerEventTx(ctx, tx, serverEvent)
	if err != nil {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: create support replacement runtime server: %w", err)
	}
	if !nativeServerAdmissionMatches(serverResult, string(lease.ID)) {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: runtime server admission projection mismatch", ErrNativeAdmissionConflict)
	}
	if err := ensureManagedCredentialAuthorityTx(ctx, tx, request.TenantID, lease, databaseNow, a.managedCredentialAuthorities); err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	desiredSpec := &DesiredSpecRevision{
		TenantID: request.TenantID, LeaseID: string(lease.ID), Revision: leaseRevision,
		Ref: request.DesiredSpecRef, Digest: sha256Digest(request.DesiredSpec),
		Payload: request.DesiredSpec, CreatedAt: databaseNow,
	}
	prepared, err := a.coordinator.prepareStartTx(ctx, tx, StartRequest{
		TenantID: request.TenantID, LeaseID: string(lease.ID),
		LeaseRevision: leaseRevision, RuntimeServerID: request.RuntimeServerID,
		ResourceGenerationID: generationID, Operation: providerexecutor.OperationProvision,
		IdempotencyKey: request.IdempotencyKey, LedgerRevision: nativeInitialLedgerRevision,
		DesiredSpec: desiredSpec, RequestedAt: databaseNow,
	})
	if err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	if err := insertNativeExecutionAuthorityTx(ctx, tx, request.TenantID, string(lease.ID), databaseNow); err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	record, created, err := a.ledger.beginOperationInTx(
		ctx, tx, ExecutionAuthorityHomelabProviderControl, prepared.profileSnapshot,
		prepared.provisionDispatch, prepared.command, prepared.initial, prepared.desiredSpec,
	)
	if err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	if !created {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: provider operation already exists without admission custody", ErrNativeAdmissionConflict)
	}
	if err := insertNativeIdempotencyTx(
		ctx, tx, request.TenantID, request.IdempotencyKey, requestDigest[:], string(lease.ID), record.Command.OperationID,
	); err != nil {
		return NativeProvisionAdmissionResult{}, err
	}

	if request.RuntimeSlotGeneration > math.MaxInt64 {
		// The column is a signed bigint; a larger generation is refused rather
		// than saturated to a different number.
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: runtime slot generation %d exceeds the supported range", ErrNativeAdmissionConflict, request.RuntimeSlotGeneration)
	}
	destOrdinal := safeconv.Uint64ToInt64(request.RuntimeSlotGeneration)
	if _, err := tx.ExecContext(ctx, `
		UPDATE managed_runtime_support_replacements
		SET destination_lease_id = $3,
		    destination_server_id = $4,
		    destination_resource_generation_id = $5,
		    destination_generation_ordinal = $6,
		    destination_operation_id = $7,
		    phase = 'destination_admitted'
		WHERE tenant_id = $1 AND replacement_id = $2
	`, request.TenantID, sr.ReplacementID, string(lease.ID), request.RuntimeServerID,
		generationID, destOrdinal, record.Command.OperationID,
	); err != nil {
		return NativeProvisionAdmissionResult{}, mapSupportReplacementWriteErr("bind destination to support replacement", err)
	}

	result := NativeProvisionAdmissionResult{
		RuntimeSlotKey: request.RuntimeSlotKey, RuntimeSlotID: request.RuntimeSlotID,
		RuntimeSlotGeneration: request.RuntimeSlotGeneration,
		LeaseID:               string(lease.ID), LeaseRevision: leaseRevision,
		RuntimeServerID: request.RuntimeServerID, ResourceGenerationID: generationID,
		Operation: record, RequestDigest: requestDigestText, Created: true,
	}
	tempGrant := normalizedCapacityGrant{
		ScopeKind:      managedRuntimeCapacityScopeOwner,
		ScopeID:        request.OwnerSubjectID,
		Mode:           CapacityModeLimited,
		Limit:          1,
		DecisionSource: CapacityDecisionSourceSupportReplacementMemoryCubeS,
		PolicyDigest: managedRuntimeCapacityPolicyDigest(
			request.TenantID, SupportReplacementTargetProvider, managedRuntimeCapacityScopeOwner,
			request.OwnerSubjectID, CapacityModeLimited, 1, CapacityDecisionSourceSupportReplacementMemoryCubeS,
		),
	}
	if err := insertManagedRuntimeCapacityReservationTx(ctx, tx, request, result, tempGrant, databaseNow); err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	if err := insertManagedRuntimeServerSlotTx(ctx, tx, request, result, databaseNow); err != nil {
		return NativeProvisionAdmissionResult{}, err
	}
	return result, nil
}
