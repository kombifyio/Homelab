package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"time"
)

func (l *PostgresLedger) loadExecutionClaimHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	access ExecutionClaimAccess,
) (OperationRecord, error) {
	current, err := loadOperationProjectionTx(
		ctx, tx, command.TenantID, command.OperationID, true, false,
	)
	if err != nil {
		return OperationRecord{}, err
	}
	if err := providerexecutor.ValidateReplay(current.Command, command); err != nil {
		return OperationRecord{}, err
	}
	if err := validateOperationRecord(ctx, current, l.verifier); err != nil {
		return OperationRecord{}, err
	}
	if current.Head.Sequence != head.Sequence || current.Head.ReceiptDigest != head.ReceiptDigest {
		return OperationRecord{}, fmt.Errorf("%w: claim head changed", ErrLedgerConflict)
	}
	expectedAccess, err := classifyExecutionClaimAccess(current.Command.Operation, current.Head.Phase)
	if err != nil {
		return OperationRecord{}, err
	}
	if expectedAccess != access {
		return OperationRecord{}, fmt.Errorf("%w: execution claim access does not match the current head", ErrAdapterSafety)
	}
	return current, nil
}

func validateExecutionClaimLeaseFenceTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	claim ExecutionClaim,
) error {
	recoveringUnsettled, err := isExactUnsettledClaimRecoveryTx(ctx, tx, current, claim)
	if err != nil {
		return err
	}
	allowTeardownContinuation := recoveringUnsettled ||
		(claim.Access == ExecutionClaimReadOnly &&
			current.Command.Operation == providerexecutor.OperationProvision &&
			current.Head.Phase == providerexecutor.PhaseResourcesBound)
	fence, err := loadLeaseExecutionFenceTx(ctx, tx, current.Command, allowTeardownContinuation)
	if err != nil {
		return err
	}
	allowHistoricalGeneration := claim.Access == ExecutionClaimReadOnly || recoveringUnsettled
	if current.RuntimeServerGeneration < 1 ||
		fence.ServerGeneration < current.RuntimeServerGeneration ||
		(current.RuntimeServerGeneration != fence.ServerGeneration && !allowHistoricalGeneration) {
		return fmt.Errorf(
			"%w: operation runtime server generation %d is not admitted against live generation %d",
			ErrLeaseFence,
			current.RuntimeServerGeneration,
			fence.ServerGeneration,
		)
	}
	if current.AutomationState == OperationAutomationManualReconcileRequired {
		return ErrProvisionManualReconcile
	}
	if current.Command.Operation == providerexecutor.OperationProvision &&
		current.ProvisionDispatch == ProvisionDispatchAtMostOnceManualReconcile &&
		current.Head.Phase == providerexecutor.PhaseAccepted {
		return ErrDispatchPermitNeeded
	}
	return nil
}

// isExactUnsettledClaimRecoveryTx recognizes only a takeover which preserves
// the same immutable operation head and side-effect access. A released claim,
// or an active claim whose execution capability expired, is still durable
// ambiguity. The exact crash-recovery invocation may reacquire that head even
// after teardown intent so it can correlate and journal the provider result;
// no new operation receives that exception.
func isExactUnsettledClaimRecoveryTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	claim ExecutionClaim,
) (bool, error) {
	if claim.Access != ExecutionClaimSideEffecting {
		return false, nil
	}
	var recoverable bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM provider_operation_execution_claims AS prior
			WHERE prior.tenant_id = $1
			  AND prior.operation_id = $2
			  AND prior.head_sequence = $3
			  AND prior.head_receipt_digest = $4
			  AND prior.claim_access = 'side_effecting'
			  AND (
			      prior.state = 'released'
			      OR (
			          prior.state = 'active'
			          AND prior.lease_expires_at <= clock_timestamp()
			      )
			  )
		)
	`, record.Command.TenantID, record.Command.OperationID,
		int64(record.Head.Sequence), record.Head.ReceiptDigest).Scan(&recoverable); err != nil { // #nosec G115 -- validateOperationRecord bounds the stored receipt sequence.
		return false, fmt.Errorf("providercontrol: inspect unsettled claim recovery: %w", err)
	}
	return recoverable, nil
}

func ensureCrashRecoverableProvisionCustodyTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	claim ExecutionClaim,
) error {
	if record.ProvisionDispatch != ProvisionDispatchNativeIdempotency &&
		record.ProvisionDispatch != ProvisionDispatchProviderCorrelation {
		return fmt.Errorf("%w: provision mode is not crash recoverable", ErrCrashRecovery)
	}
	if lockErr := lockProvisionGenerationCustodyTx(ctx, tx, record.Command); lockErr != nil {
		return lockErr
	}
	operationID, dispatchMode, exists, loadErr := loadProvisionGenerationCustodyTx(ctx, tx, record.Command)
	if loadErr != nil {
		return loadErr
	}
	if exists {
		if operationID == record.Command.OperationID && dispatchMode == record.ProvisionDispatch {
			return nil
		}
		return ErrProvisionManualReconcile
	}
	_, insertErr := tx.ExecContext(ctx, `
		INSERT INTO provider_provision_dispatch_guards (
			tenant_id, operation_id, lease_id, lease_revision, server_id,
			resource_generation_id, head_sequence, head_receipt_digest,
			capability_snapshot_hash, execution_profile_hash, dispatch_mode,
			adapter_manifest_hash, guard_origin,
			first_claim_token_digest, first_claim_owner, guarded_at
		) VALUES (
			$1,$2,$3,$4,$5,$6::uuid,$7,$8,$9,$10,$11,$12,
			'first_claim',$13,$14,clock_timestamp()
		)
	`, record.Command.TenantID, record.Command.OperationID, record.Command.LeaseID,
		int64(record.Command.LeaseRevision), record.Command.RuntimeServerID, // #nosec G115 -- validateOperationRecord validates the sealed command revision.
		record.Command.ResourceGenerationID, int64(record.Head.Sequence), record.Head.ReceiptDigest, // #nosec G115 -- validateOperationRecord validates the sealed receipt sequence.
		record.Command.CapabilitySnapshotHash, record.Command.ExecutionProfileHash,
		record.ProvisionDispatch, record.ExecutionProfile.AdapterManifestHash,
		executionClaimTokenDigest(claim.Token), claim.Owner,
	)
	if insertErr != nil {
		return fmt.Errorf("providercontrol: create crash-recoverable provision custody: %w", insertErr)
	}
	return nil
}

func lockProvisionGenerationCustodyTx(ctx context.Context, tx *sql.Tx, command providerexecutor.Command) error {
	_, err := tx.ExecContext(ctx, `
		SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))
	`, command.TenantID, command.LeaseID+":"+command.ResourceGenerationID)
	if err != nil {
		return fmt.Errorf("providercontrol: lock provision generation custody: %w", err)
	}
	return nil
}

func loadProvisionGenerationCustodyTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) (string, ProvisionDispatchMode, bool, error) {
	// Every caller holds lockProvisionGenerationCustodyTx for this exact
	// tenant/lease/generation. The guard row is immutable, so an additional row
	// lock would add no serialization and would wrongly require UPDATE rights.
	var operationID string
	var dispatchMode ProvisionDispatchMode
	err := tx.QueryRowContext(ctx, `
		SELECT operation_id, dispatch_mode
		FROM provider_provision_dispatch_guards
		WHERE tenant_id = $1 AND lease_id = $2 AND resource_generation_id = $3::uuid
	`, command.TenantID, command.LeaseID, command.ResourceGenerationID).Scan(&operationID, &dispatchMode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("providercontrol: load provision generation custody: %w", err)
	}
	return operationID, dispatchMode, true, nil
}

func upsertExecutionClaimTx(ctx context.Context, tx *sql.Tx, claim *ExecutionClaim, ttl time.Duration) error {
	tokenDigest := executionClaimTokenDigest(claim.Token)
	takeoverErr := tx.QueryRowContext(ctx, `
		WITH db_time AS (SELECT clock_timestamp() AS at)
		UPDATE provider_operation_execution_claims AS claim
		SET claim_token_digest = $5,
			claim_owner = $6,
			claim_access = $7,
			state = 'active',
			claimed_at = db_time.at,
			lease_expires_at = db_time.at + $8::interval,
			released_at = NULL
		FROM db_time
		WHERE claim.tenant_id = $1
		  AND claim.operation_id = $2
		  AND claim.head_sequence = $3
		  AND claim.head_receipt_digest = $4
		  AND (
		      claim.state = 'released'
		      OR (
		          claim.state = 'active'
		          AND claim.lease_expires_at <= db_time.at
		      )
		  )
		RETURNING claim.lease_expires_at
	`, claim.TenantID, claim.OperationID, claim.HeadSequence, claim.HeadReceiptDigest,
		tokenDigest, claim.Owner, claim.Access, ttl.String()).Scan(&claim.ExpiresAt)
	if takeoverErr == nil {
		return nil
	}
	if !errors.Is(takeoverErr, sql.ErrNoRows) {
		return fmt.Errorf(
			"providercontrol: recover execution claim: %w",
			normalizeLeaseFenceDatabaseError(takeoverErr),
		)
	}

	insertErr := tx.QueryRowContext(ctx, `
		WITH db_time AS (SELECT clock_timestamp() AS at)
		INSERT INTO provider_operation_execution_claims (
			tenant_id, operation_id, head_sequence, head_receipt_digest,
			claim_token_digest, claim_owner, claim_access, state, claimed_at, lease_expires_at
		)
		SELECT $1,$2,$3,$4,$5,$6,$7,'active',db_time.at,db_time.at + $8::interval
		FROM db_time
		ON CONFLICT (tenant_id, operation_id, head_receipt_digest) DO NOTHING
		RETURNING lease_expires_at
	`, claim.TenantID, claim.OperationID, claim.HeadSequence, claim.HeadReceiptDigest,
		tokenDigest, claim.Owner, claim.Access, ttl.String()).Scan(&claim.ExpiresAt)
	if errors.Is(insertErr, sql.ErrNoRows) {
		return ErrExecutionClaimHeld
	}
	if insertErr != nil {
		return fmt.Errorf(
			"providercontrol: acquire execution claim: %w",
			normalizeLeaseFenceDatabaseError(insertErr),
		)
	}
	return nil
}
