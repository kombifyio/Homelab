package providercontrol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// admittedBefore reports whether this exact order already has its operation.
func (a *NativeAdmission) admittedBefore(
	ctx context.Context, request NativeProvisionAdmissionRequest, digest [sha256.Size]byte, digestText string,
) (bool, error) {
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return false, fmt.Errorf("providercontrol: begin native admission replay check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, request.TenantID); err != nil {
		return false, fmt.Errorf("providercontrol: set native admission replay check tenant context: %w", err)
	}
	_, found, err := a.loadNativeAdmissionReplayTx(ctx, tx, request, digest, digestText)
	return found, err
}

func (a *NativeAdmission) loadNativeAdmissionReplayTx(
	ctx context.Context,
	tx *sql.Tx,
	request NativeProvisionAdmissionRequest,
	requestDigest [sha256.Size]byte,
	requestDigestText string,
) (NativeProvisionAdmissionResult, bool, error) {
	var storedDigest []byte
	var leaseID, operationID string
	err := tx.QueryRowContext(ctx, `
		SELECT request_digest, lease_id, operation_id
		FROM runtime_lease_idempotency_records
		WHERE tenant_id = $1 AND operation_scope = $2 AND idempotency_key = $3
	`, request.TenantID, nativeProvisionOperationScope, request.IdempotencyKey).Scan(
		&storedDigest, &leaseID, &operationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return NativeProvisionAdmissionResult{}, false, nil
	}
	if err != nil {
		return NativeProvisionAdmissionResult{}, false, fmt.Errorf("providercontrol: load native admission replay: %w", err)
	}
	if !nativeAdmissionReplayIdentityMatches(storedDigest, requestDigest, leaseID, operationID, request) {
		return NativeProvisionAdmissionResult{}, false, fmt.Errorf(
			"%w: idempotency key %q was admitted with a different request",
			ErrNativeAdmissionConflict, request.IdempotencyKey,
		)
	}
	record, err := loadOperationAdmissionReplayTx(ctx, tx, request.TenantID, operationID)
	if err != nil {
		return NativeProvisionAdmissionResult{}, false, err
	}
	if validationErr := validateOperationRecord(ctx, record, a.ledger.verifier); validationErr != nil {
		return NativeProvisionAdmissionResult{}, false, validationErr
	}
	var executionAuthority string
	if err := tx.QueryRowContext(ctx, `
		SELECT execution_authority
		FROM runtime_lease_execution_authorities
		WHERE tenant_id = $1 AND lease_id = $2
	`, request.TenantID, leaseID).Scan(&executionAuthority); err != nil {
		return NativeProvisionAdmissionResult{}, false, fmt.Errorf("providercontrol: load native admission authority: %w", err)
	}
	if !nativeAdmissionReplayCustodyMatches(executionAuthority, record, leaseID, request) {
		return NativeProvisionAdmissionResult{}, false, fmt.Errorf("%w: replay custody projection mismatch", ErrNativeAdmissionConflict)
	}
	result := NativeProvisionAdmissionResult{
		RuntimeSlotKey: request.RuntimeSlotKey, RuntimeSlotID: request.RuntimeSlotID,
		RuntimeSlotGeneration: request.RuntimeSlotGeneration,
		LeaseID:               leaseID, LeaseRevision: record.Command.LeaseRevision,
		RuntimeServerID:      record.Command.RuntimeServerID,
		ResourceGenerationID: record.Command.ResourceGenerationID, Operation: record,
		RequestDigest: requestDigestText, Created: false,
	}
	if request.Lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		return result, true, validateSubstrateGuestReplayTx(ctx, tx, request, result)
	}
	if capacityErr := validateManagedRuntimeCapacityReplayTx(ctx, tx, request, result); capacityErr != nil {
		return NativeProvisionAdmissionResult{}, false, capacityErr
	}
	if slotErr := validateManagedRuntimeServerSlotReplayTx(ctx, tx, request, result); slotErr != nil {
		return NativeProvisionAdmissionResult{}, false, slotErr
	}
	return result, true, nil
}

func nativeAdmissionReplayIdentityMatches(
	storedDigest []byte,
	requestDigest [sha256.Size]byte,
	leaseID string,
	operationID string,
	request NativeProvisionAdmissionRequest,
) bool {
	return bytes.Equal(storedDigest, requestDigest[:]) &&
		leaseID == string(request.Lease.ID) && strings.TrimSpace(operationID) != ""
}

func nativeAdmissionReplayCustodyMatches(
	executionAuthority string,
	record OperationRecord,
	leaseID string,
	request NativeProvisionAdmissionRequest,
) bool {
	return isHomelabProviderControlAuthority(ExecutionAuthority(executionAuthority)) &&
		record.Command.LeaseRevision == vmleases.NativeAdmissionLeaseRevision &&
		record.Command.RuntimeServerID == request.RuntimeServerID && record.Command.LeaseID == leaseID &&
		record.Command.Operation == providerexecutor.OperationProvision &&
		record.Command.IdempotencyKey == request.IdempotencyKey
}

func insertNativeIdempotencyTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	idempotencyKey string,
	requestDigest []byte,
	leaseID string,
	operationID string,
) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO runtime_lease_idempotency_records (
			tenant_id, operation_scope, idempotency_key, request_digest, lease_id, operation_id
		) VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT DO NOTHING
	`, tenantID, nativeProvisionOperationScope, idempotencyKey, requestDigest, leaseID, operationID)
	if err != nil {
		return fmt.Errorf("providercontrol: persist native admission idempotency: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return fmt.Errorf("%w: native admission idempotency custody already exists", ErrNativeAdmissionConflict)
	}
	return nil
}

func lockNativeAdmissionTx(ctx context.Context, tx *sql.Tx, tenantID, idempotencyKey string) error {
	_, err := tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		tenantID,
		nativeProvisionOperationScope+":"+idempotencyKey,
	)
	if err != nil {
		return fmt.Errorf("providercontrol: lock native admission idempotency: %w", err)
	}
	return nil
}
