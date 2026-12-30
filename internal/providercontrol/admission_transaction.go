package providercontrol

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// AdmitProvision persists one native provision intent before any provider call.
// A same-digest replay returns the exact existing operation; a different digest
// under the same tenant/scope/key fails without changing durable state.
func (a *NativeAdmission) AdmitProvision(
	ctx context.Context,
	request NativeProvisionAdmissionRequest,
) (NativeProvisionAdmissionResult, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	if strings.TrimSpace(request.SupportReplacementID) != "" {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: standard native admission cannot bind a support replacement", ErrInvalidRequest)
	}
	normalized, digest, digestText, normalizeErr := normalizeNativeProvisionAdmission(request)
	if normalizeErr != nil {
		return NativeProvisionAdmissionResult{}, normalizeErr
	}
	if !normalized.ReplayOnly && a.needsLocationReserve(normalized) {
		admitted, err := a.admittedBefore(ctx, normalized, digest, digestText)
		if err != nil {
			return NativeProvisionAdmissionResult{}, err
		}
		if !admitted {
			if err := a.requireLocationReserve(ctx, normalized); err != nil {
				return NativeProvisionAdmissionResult{}, err
			}
		}
	}
	// The transaction-scoped advisory lock serializes the exact
	// tenant/scope/idempotency identity. READ COMMITTED is intentional: a
	// replica which began while another holder owned the lock must take a fresh
	// statement snapshot after acquiring it and observe the committed replay.
	tx, beginErr := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if beginErr != nil {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: begin native admission: %w", beginErr)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, setTenantErr := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, normalized.TenantID); setTenantErr != nil {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: set native admission tenant context: %w", setTenantErr)
	}
	if lockErr := lockNativeAdmissionTx(ctx, tx, normalized.TenantID, normalized.IdempotencyKey); lockErr != nil {
		return NativeProvisionAdmissionResult{}, lockErr
	}
	replay, found, replayErr := a.loadNativeAdmissionReplayTx(ctx, tx, normalized, digest, digestText)
	if replayErr != nil {
		return NativeProvisionAdmissionResult{}, replayErr
	}
	if found {
		if commitErr := tx.Commit(); commitErr != nil {
			return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: commit native admission replay: %w", commitErr)
		}
		committed = true
		return replay, nil
	}
	if normalized.ReplayOnly {
		return NativeProvisionAdmissionResult{}, unavailableProfile("new managed runtime admission is disabled", nil)
	}
	// This is the last read-only point. A closed gate therefore performs no
	// writes and does not consume a resource-generation UUID.
	capacity, createErr := a.requireNativeAdmissionCreateTx(ctx, tx, normalized)
	if createErr != nil {
		return NativeProvisionAdmissionResult{}, createErr
	}
	result, insertErr := a.insertNativeAdmissionTx(ctx, tx, normalized, digest, digestText, capacity)
	if insertErr != nil {
		return NativeProvisionAdmissionResult{}, insertErr
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: commit native admission: %w", commitErr)
	}
	committed = true
	return result, nil
}

func (a *NativeAdmission) insertNativeAdmissionTx(
	ctx context.Context,
	tx *sql.Tx,
	request NativeProvisionAdmissionRequest,
	requestDigest [sha256.Size]byte,
	requestDigestText string,
	capacity normalizedCapacityGrant,
) (NativeProvisionAdmissionResult, error) {
	admittedLease, admitLeaseErr := a.leases.AdmitNativeLeaseTx(ctx, tx, vmleases.NativeAdmissionRequest{
		Lease: request.Lease, OwnerSubjectID: request.OwnerSubjectID,
		ServerID: request.RuntimeServerID, IdempotencyKey: request.IdempotencyKey,
		ValidFor: request.ValidFor,
	})
	if admitLeaseErr != nil {
		if errors.Is(admitLeaseErr, vmleases.ErrLeaseIdentityConflict) {
			return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: native lease identity already exists", ErrNativeAdmissionConflict)
		}
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: admit native lease: %w", admitLeaseErr)
	}
	lease := admittedLease.Lease
	generationID := admittedLease.ResourceGenerationID
	databaseNow := admittedLease.DatabaseTime
	leaseRevision := admittedLease.LeaseRevision
	serverDesired, desiredStateErr := nativeServerDesiredState(lease.DesiredState)
	if desiredStateErr != nil {
		return NativeProvisionAdmissionResult{}, desiredStateErr
	}
	target := serverregistry.ManagedVPSRuntimeTarget(lease.Resource.ProviderID, lease.Resource.EngineVMID, string(lease.ID), databaseNow)
	if lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		target = serverregistry.SubstrateVMRuntimeTarget(lease.Resource.EngineVMID, string(lease.ID), databaseNow)
	}
	serverEvent := controlplane.ServerEvent{
		TenantID: request.TenantID, ServerID: request.RuntimeServerID,
		ExpectedRevision: 0, Generation: 1,
		Authority: controlplane.ServerEventAuthorityControlPlane,
		Source:    nativeAdmissionSource, SourceID: "admission:" + hex.EncodeToString(requestDigest[:16]),
		ObservedAt: databaseNow,
		Outcome: providerProvisioningOutcome(lease.Resource.ProviderID, map[string]any{
			"runtime_server_id": request.RuntimeServerID,
			"lease_id":          string(lease.ID),
		}),
		Runtime: controlplane.ServerRuntime{
			ID: request.RuntimeServerID, TenantID: request.TenantID,
			InstanceID: request.Server.InstanceID, StackID: request.Server.StackID,
			OwnerSubjectID: request.OwnerSubjectID, LeaseID: string(lease.ID),
			ProviderRef:   lease.Resource.ProviderID,
			RuntimeTarget: target,
			Name:          request.Server.Name, LifecycleState: string(serverregistry.LifecyclePlanned),
			DesiredState: string(serverDesired), ConnectionState: string(serverregistry.ConnectionPending),
			HealthState: string(serverregistry.HealthUnknown), Metadata: request.Server.Metadata,
		},
		Evidence: map[string]any{
			"operation_scope": nativeProvisionOperationScope,
			"request_digest":  requestDigestText,
		},
	}
	serverResult, applyServerErr := a.servers.ApplyServerEventTx(ctx, tx, serverEvent)
	if applyServerErr != nil {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("providercontrol: create native runtime server: %w", applyServerErr)
	}
	if !nativeServerAdmissionMatches(serverResult, string(lease.ID)) {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: runtime server admission projection mismatch", ErrNativeAdmissionConflict)
	}
	if lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		if err := ensureSubstrateCredentialAuthorityTx(ctx, tx, request.TenantID, request.OwnerSubjectID, lease); err != nil {
			return NativeProvisionAdmissionResult{}, err
		}
	} else if credentialErr := ensureManagedCredentialAuthorityTx(
		ctx, tx, request.TenantID, lease, databaseNow, a.managedCredentialAuthorities,
	); credentialErr != nil {
		return NativeProvisionAdmissionResult{}, credentialErr
	}
	desiredSpec := &DesiredSpecRevision{
		TenantID: request.TenantID, LeaseID: string(lease.ID), Revision: leaseRevision,
		Ref: request.DesiredSpecRef, Digest: sha256Digest(request.DesiredSpec),
		Payload: request.DesiredSpec, CreatedAt: databaseNow,
	}
	prepared, prepareStartErr := a.coordinator.prepareStartTx(ctx, tx, StartRequest{
		TenantID: request.TenantID, LeaseID: string(lease.ID),
		LeaseRevision: leaseRevision, RuntimeServerID: request.RuntimeServerID,
		ResourceGenerationID: generationID, Operation: providerexecutor.OperationProvision,
		IdempotencyKey: request.IdempotencyKey, LedgerRevision: nativeInitialLedgerRevision,
		DesiredSpec: desiredSpec, RequestedAt: databaseNow,
	})
	if prepareStartErr != nil {
		return NativeProvisionAdmissionResult{}, prepareStartErr
	}
	if prepared.command.ProviderID != lease.Resource.ProviderID {
		return NativeProvisionAdmissionResult{}, fmt.Errorf(
			"%w: execution profile provider %q does not match lease provider %q",
			ErrProfileUnavailable, prepared.command.ProviderID, lease.Resource.ProviderID,
		)
	}
	if authorityErr := insertNativeExecutionAuthorityTx(ctx, tx, request.TenantID, string(lease.ID), databaseNow); authorityErr != nil {
		return NativeProvisionAdmissionResult{}, authorityErr
	}
	record, created, beginOperationErr := a.ledger.beginOperationInTx(
		ctx, tx, ExecutionAuthorityHomelabProviderControl, prepared.profileSnapshot,
		prepared.provisionDispatch, prepared.command, prepared.initial, prepared.desiredSpec,
	)
	if beginOperationErr != nil {
		return NativeProvisionAdmissionResult{}, beginOperationErr
	}
	if !created {
		return NativeProvisionAdmissionResult{}, fmt.Errorf("%w: provider operation already exists without admission custody", ErrNativeAdmissionConflict)
	}
	if idempotencyErr := insertNativeIdempotencyTx(
		ctx, tx, request.TenantID, request.IdempotencyKey, requestDigest[:], string(lease.ID), record.Command.OperationID,
	); idempotencyErr != nil {
		return NativeProvisionAdmissionResult{}, idempotencyErr
	}
	result := NativeProvisionAdmissionResult{
		RuntimeSlotKey: request.RuntimeSlotKey, RuntimeSlotID: request.RuntimeSlotID,
		RuntimeSlotGeneration: request.RuntimeSlotGeneration,
		LeaseID:               string(lease.ID), LeaseRevision: leaseRevision,
		RuntimeServerID: request.RuntimeServerID, ResourceGenerationID: generationID,
		Operation: record, RequestDigest: requestDigestText, Created: true,
	}
	if lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		return result, insertSubstrateGuestCustodyTx(ctx, tx, request, result)
	}
	if capacityErr := insertManagedRuntimeCapacityReservationTx(ctx, tx, request, result, capacity, databaseNow); capacityErr != nil {
		return NativeProvisionAdmissionResult{}, capacityErr
	}
	if slotErr := insertManagedRuntimeServerSlotTx(ctx, tx, request, result, databaseNow); slotErr != nil {
		return NativeProvisionAdmissionResult{}, slotErr
	}
	return result, nil
}

func nativeServerAdmissionMatches(result *controlplane.ServerEventResult, leaseID string) bool {
	return result != nil && result.Applied && result.Server != nil &&
		result.Server.Revision == 1 && result.Server.Generation == 1 && result.Server.LeaseID == leaseID
}

func insertNativeExecutionAuthorityTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	leaseID string,
	boundAt time.Time,
) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO runtime_lease_execution_authorities (
			tenant_id, lease_id, execution_authority, bound_at
		) VALUES ($1,$2,$3,$4)
		ON CONFLICT DO NOTHING
	`, tenantID, leaseID, ExecutionAuthorityHomelabProviderControl, boundAt)
	if err != nil {
		return fmt.Errorf("providercontrol: bind native execution authority: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return fmt.Errorf("%w: native execution authority already exists", ErrNativeAdmissionConflict)
	}
	return nil
}
