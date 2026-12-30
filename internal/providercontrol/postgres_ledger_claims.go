package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"strings"
	"time"
)

// AcquireExecutionClaim atomically acquires the sole adapter-execution
// capability for the operation's exact current head. Expired and explicitly
// released claims are recoverable only for retry-safe heads; AMO provision
// dispatch requires AcquireProvisionDispatchClaim and is never rearmed.
func (l *PostgresLedger) AcquireExecutionClaim(
	ctx context.Context,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	access ExecutionClaimAccess,
	owner, token string,
	ttl time.Duration,
) (ExecutionClaim, error) {
	if access == ExecutionClaimSideEffecting && !releasechannel.OwnsTenant(command.TenantID) {
		return ExecutionClaim{}, releasechannel.ErrTenantNotOwned
	}
	if l == nil || l.db == nil {
		return ExecutionClaim{}, fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	claim, normalizedTTL, validationErr := prepareExecutionClaim(ctx, command, head, access, owner, token, ttl, l.verifier)
	if validationErr != nil {
		return ExecutionClaim{}, validationErr
	}
	transactionErr := l.withTenant(ctx, command.TenantID, func(tx *sql.Tx) error {
		return l.acquireExecutionClaimTx(ctx, tx, command, head, &claim, normalizedTTL)
	})
	if transactionErr != nil {
		return ExecutionClaim{}, transactionErr
	}
	return claim, nil
}

// AcquireProvisionDispatchClaim atomically inserts the immutable AMO dispatch
// guard and acquires its first accepted-head claim. Only the transaction which
// creates both records receives an in-memory execute permit. Any existing
// operation- or generation-bound guard requires manual reconciliation.
func (l *PostgresLedger) AcquireProvisionDispatchClaim(
	ctx context.Context,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	binding PreparedProvisionBinding,
	owner, token string,
	ttl time.Duration,
) (ProvisionDispatchGrant, error) {
	if !releasechannel.OwnsTenant(command.TenantID) {
		return ProvisionDispatchGrant{}, releasechannel.ErrTenantNotOwned
	}
	if l == nil || l.db == nil {
		return ProvisionDispatchGrant{}, fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	claim, normalizedTTL, validationErr := prepareExecutionClaim(
		ctx, command, head, ExecutionClaimSideEffecting, owner, token, ttl, l.verifier,
	)
	if validationErr != nil {
		return ProvisionDispatchGrant{}, validationErr
	}
	if !isResourceFreePendingProvisionAcceptedHead(command, head) {
		return ProvisionDispatchGrant{}, fmt.Errorf("%w: AMO dispatch requires a resource-free pending provision accepted head", ErrDispatchPermitNeeded)
	}
	invocation, invocationErr := newAdapterInvocation(providerexecutor.ExecutionRequest{Command: command, Previous: head})
	if invocationErr != nil {
		return ProvisionDispatchGrant{}, invocationErr
	}
	transactionErr := l.withTenant(ctx, command.TenantID, func(tx *sql.Tx) error {
		return l.acquireProvisionDispatchClaimTx(
			ctx, tx, command, head, binding, invocation, &claim, normalizedTTL,
		)
	})
	if transactionErr != nil {
		return ProvisionDispatchGrant{}, transactionErr
	}
	return ProvisionDispatchGrant{Claim: claim, Permit: newExecutePermit(claim, binding)}, nil
}

func isResourceFreePendingProvisionAcceptedHead(
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) bool {
	return command.Operation == providerexecutor.OperationProvision &&
		head.Status == providerexecutor.StatusPending && head.Phase == providerexecutor.PhaseAccepted &&
		len(head.Resources) == 0
}

func (l *PostgresLedger) acquireProvisionDispatchClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	binding PreparedProvisionBinding,
	invocation AdapterInvocation,
	claim *ExecutionClaim,
	ttl time.Duration,
) error {
	current, err := l.loadProvisionDispatchClaimHeadTx(ctx, tx, command, head, binding, invocation, claim.Access)
	if err != nil {
		return err
	}
	if err := l.authorizeProvisionDispatchClaimTx(ctx, tx, current, *claim); err != nil {
		return err
	}
	return insertProvisionDispatchGuardTx(ctx, tx, command, head, binding, claim, ttl)
}

func (l *PostgresLedger) loadProvisionDispatchClaimHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	binding PreparedProvisionBinding,
	invocation AdapterInvocation,
	access ExecutionClaimAccess,
) (OperationRecord, error) {
	current, err := loadOperationTx(ctx, tx, command.TenantID, command.OperationID, true)
	if err != nil {
		return OperationRecord{}, err
	}
	if err := providerexecutor.ValidateReplay(current.Command, command); err != nil {
		return OperationRecord{}, err
	}
	if err := validateOperationRecord(ctx, current, l.verifier); err != nil {
		return OperationRecord{}, err
	}
	if err := validatePreparedProvisionBinding(
		binding, invocation, current.ExecutionProfile.AdapterManifestHash,
	); err != nil {
		return OperationRecord{}, err
	}
	if current.Head.Sequence != head.Sequence || current.Head.ReceiptDigest != head.ReceiptDigest {
		return OperationRecord{}, fmt.Errorf("%w: provision dispatch head changed", ErrLedgerConflict)
	}
	if current.ProvisionDispatch != ProvisionDispatchAtMostOnceManualReconcile ||
		!isResourceFreePendingProvisionAcceptedHead(current.Command, current.Head) {
		return OperationRecord{}, fmt.Errorf("%w: operation is not an executable AMO provision accepted head", ErrDispatchPermitNeeded)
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

func (l *PostgresLedger) authorizeProvisionDispatchClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	claim ExecutionClaim,
) error {
	if err := l.authorizeClaimCredentialTx(ctx, tx, current, claim.Access); err != nil {
		return err
	}
	if err := setExecutionClaimContextTx(ctx, tx, claim); err != nil {
		return err
	}
	if err := lockProvisionGenerationCustodyTx(ctx, tx, current.Command); err != nil {
		return err
	}
	_, _, exists, err := loadProvisionGenerationCustodyTx(ctx, tx, current.Command)
	if err != nil {
		return err
	}
	if exists {
		return ErrProvisionManualReconcile
	}
	return nil
}

func insertProvisionDispatchGuardTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	binding PreparedProvisionBinding,
	claim *ExecutionClaim,
	ttl time.Duration,
) error {
	var guardedAt time.Time
	err := tx.QueryRowContext(ctx, `
			INSERT INTO provider_provision_dispatch_guards (
				tenant_id, operation_id, lease_id, lease_revision, server_id,
				resource_generation_id, head_sequence, head_receipt_digest,
				capability_snapshot_hash, execution_profile_hash, dispatch_mode,
				prepared_request_digest, credential_version_hash,
				provider_scope_hash, correlation_hash, adapter_manifest_hash,
				guard_origin, first_claim_token_digest, first_claim_owner, guarded_at
			) VALUES (
				$1,$2,$3,$4,$5,$6::uuid,$7,$8,$9,$10,$11,
				$12,$13,$14,$15,$16,'first_claim',$17,$18,clock_timestamp()
			)
			ON CONFLICT DO NOTHING
			RETURNING guarded_at
		`, command.TenantID, command.OperationID, command.LeaseID, int64(command.LeaseRevision), // #nosec G115 -- prepareExecutionClaim validates the sealed command's JSON-safe revision.
		command.RuntimeServerID, command.ResourceGenerationID, int64(head.Sequence), head.ReceiptDigest, // #nosec G115 -- prepareExecutionClaim validates the receipt's JSON-safe sequence.
		command.CapabilitySnapshotHash, command.ExecutionProfileHash,
		ProvisionDispatchAtMostOnceManualReconcile,
		binding.RequestDigest, binding.CredentialVersionHash, binding.ProviderScopeHash,
		binding.CorrelationHash, binding.AdapterManifestHash,
		executionClaimTokenDigest(claim.Token), claim.Owner,
	).Scan(&guardedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrProvisionManualReconcile
	}
	if err != nil {
		return fmt.Errorf("providercontrol: create provision dispatch guard: %w", err)
	}
	return upsertExecutionClaimTx(ctx, tx, claim, ttl)
}

func prepareExecutionClaim(
	ctx context.Context,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	access ExecutionClaimAccess,
	owner string,
	token string,
	ttl time.Duration,
	verifier providerexecutor.EvidenceVerifier,
) (ExecutionClaim, time.Duration, error) {
	if validationErr := command.Validate(); validationErr != nil {
		return ExecutionClaim{}, 0, validationErr
	}
	if validationErr := head.ValidateFor(ctx, command, verifier); validationErr != nil {
		return ExecutionClaim{}, 0, validationErr
	}
	if head.Sequence > providerexecutor.MaxJSONSafeInteger {
		return ExecutionClaim{}, 0, fmt.Errorf("%w: receipt sequence must fit the JSON-safe integer range", ErrInvalidRequest)
	}
	if !validExecutionClaimAccess(access) {
		return ExecutionClaim{}, 0, fmt.Errorf("%w: execution claim access is invalid", ErrInvalidRequest)
	}
	normalizedTTL, ttlErr := normalizeClaimTTL(ttl)
	if ttlErr != nil {
		return ExecutionClaim{}, 0, ttlErr
	}
	owner = strings.TrimSpace(owner)
	token = strings.TrimSpace(token)
	if owner == "" || token == "" {
		return ExecutionClaim{}, 0, fmt.Errorf("%w: claim owner and token are required", ErrInvalidRequest)
	}
	if head.Phase == providerexecutor.PhaseRequested {
		return ExecutionClaim{}, 0, fmt.Errorf("%w: requested to accepted is coordinator-owned", ErrInvalidRequest)
	}
	return ExecutionClaim{
		TenantID: command.TenantID, OperationID: command.OperationID,
		ResourceGenerationID: command.ResourceGenerationID,
		HeadSequence:         head.Sequence, HeadReceiptDigest: head.ReceiptDigest,
		Access: access, Owner: owner, Token: token,
	}, normalizedTTL, nil
}

func (l *PostgresLedger) acquireExecutionClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	claim *ExecutionClaim,
	ttl time.Duration,
) error {
	current, err := l.loadExecutionClaimHeadTx(ctx, tx, command, head, claim.Access)
	if err != nil {
		return err
	}
	if err := validateExecutionClaimLeaseFenceTx(ctx, tx, current, *claim); err != nil {
		return err
	}
	if credentialErr := l.authorizeClaimCredentialTx(ctx, tx, current, claim.Access); credentialErr != nil {
		return credentialErr
	}
	if contextErr := setExecutionClaimContextTx(ctx, tx, *claim); contextErr != nil {
		return contextErr
	}
	if current.Command.Operation == providerexecutor.OperationProvision &&
		current.Head.Status == providerexecutor.StatusPending &&
		current.Head.Phase == providerexecutor.PhaseAccepted {
		if custodyErr := ensureCrashRecoverableProvisionCustodyTx(ctx, tx, current, *claim); custodyErr != nil {
			return custodyErr
		}
	}
	return upsertExecutionClaimTx(ctx, tx, claim, ttl)
}
