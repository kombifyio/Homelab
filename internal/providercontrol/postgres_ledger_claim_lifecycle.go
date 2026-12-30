package providercontrol

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"strings"
	"time"
)

// RenewExecutionClaim extends a live claim. A missing, stale, expired, or
// superseded token is reported as a fail-closed loss of execution authority.
func (l *PostgresLedger) RenewExecutionClaim(ctx context.Context, claim ExecutionClaim, ttl time.Duration) (ExecutionClaim, error) {
	if l == nil || l.db == nil || !validClaim(claim) {
		return ExecutionClaim{}, fmt.Errorf("%w: execution claim is invalid", ErrInvalidRequest)
	}
	ttl, err := normalizeClaimTTL(ttl)
	if err != nil {
		return ExecutionClaim{}, err
	}
	renewed := claim
	err = l.withTenant(ctx, claim.TenantID, func(tx *sql.Tx) error {
		if generationErr := validateClaimGenerationTx(ctx, tx, claim); generationErr != nil {
			return generationErr
		}
		if contextErr := setExecutionClaimContextTx(ctx, tx, claim); contextErr != nil {
			return contextErr
		}
		renewErr := tx.QueryRowContext(ctx, `
			WITH db_time AS (SELECT clock_timestamp() AS at)
			UPDATE provider_operation_execution_claims
			SET lease_expires_at = db_time.at + $6::interval
			FROM db_time
			WHERE tenant_id = $1 AND operation_id = $2 AND head_receipt_digest = $3
			  AND claim_token_digest = $4 AND claim_owner = $5
			  AND state = 'active' AND lease_expires_at > db_time.at
			RETURNING lease_expires_at
		`, claim.TenantID, claim.OperationID, claim.HeadReceiptDigest,
			executionClaimTokenDigest(claim.Token), claim.Owner, ttl.String()).Scan(&renewed.ExpiresAt)
		if errors.Is(renewErr, sql.ErrNoRows) {
			return ErrExecutionClaimLost
		}
		if renewErr != nil {
			return fmt.Errorf(
				"providercontrol: renew execution claim: %w",
				normalizeLeaseFenceDatabaseError(renewErr),
			)
		}
		return nil
	})
	if err != nil {
		return ExecutionClaim{}, err
	}
	return renewed, nil
}

// ReleaseExecutionClaim abandons a live head capability after validation or
// adapter result failure. It never removes an AMO dispatch guard; that head
// remains manual-reconcile-only and cannot be rearmed by claim release.
func (l *PostgresLedger) ReleaseExecutionClaim(ctx context.Context, claim ExecutionClaim) error {
	if l == nil || l.db == nil || !validClaim(claim) {
		return fmt.Errorf("%w: execution claim is invalid", ErrInvalidRequest)
	}
	return l.withTenant(ctx, claim.TenantID, func(tx *sql.Tx) error {
		if generationErr := validateClaimGenerationTx(ctx, tx, claim); generationErr != nil {
			return generationErr
		}
		if contextErr := setExecutionClaimContextTx(ctx, tx, claim); contextErr != nil {
			return contextErr
		}
		var releasedAt time.Time
		err := tx.QueryRowContext(ctx, `
			WITH db_time AS (SELECT clock_timestamp() AS at)
			UPDATE provider_operation_execution_claims
			SET state = 'released', released_at = db_time.at
			FROM db_time
			WHERE tenant_id = $1 AND operation_id = $2 AND head_receipt_digest = $3
			  AND claim_token_digest = $4 AND claim_owner = $5
			  AND state = 'active' AND lease_expires_at > db_time.at
			RETURNING released_at
		`, claim.TenantID, claim.OperationID, claim.HeadReceiptDigest,
			executionClaimTokenDigest(claim.Token), claim.Owner).Scan(&releasedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrExecutionClaimLost
		}
		if err != nil {
			return fmt.Errorf(
				"providercontrol: release execution claim: %w",
				normalizeLeaseFenceDatabaseError(err),
			)
		}
		return nil
	})
}

func validateClaimGenerationTx(ctx context.Context, tx *sql.Tx, claim ExecutionClaim) error {
	record, err := loadOperationCustodyTx(ctx, tx, claim.TenantID, claim.OperationID, false)
	if err != nil {
		return err
	}
	if record.Command.ResourceGenerationID != claim.ResourceGenerationID ||
		record.Head.Sequence != claim.HeadSequence ||
		record.Head.ReceiptDigest != claim.HeadReceiptDigest {
		return ErrExecutionClaimLost
	}
	return nil
}

// loadOperationCustodyTx admits only the immutable operation/server generation
// that still owns an in-flight result. Cancellation or absent intent may begin
// while a provider call is running, so the exact claim may be renewed,
// released, or journalled; a terminal tombstone or identity drift still wins.
func loadOperationCustodyTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, operationID string,
	forUpdate bool,
) (OperationRecord, error) {
	record, err := loadOperationProjectionTx(
		ctx, tx, tenantID, operationID, forUpdate, false,
	)
	if err != nil {
		return OperationRecord{}, err
	}
	fence, err := loadLeaseExecutionFenceTx(ctx, tx, record.Command, true)
	if err != nil {
		return OperationRecord{}, err
	}
	if record.RuntimeServerGeneration < 1 ||
		fence.ServerGeneration < record.RuntimeServerGeneration {
		return OperationRecord{}, fmt.Errorf(
			"%w: operation runtime server generation %d is newer than custody generation %d",
			ErrLeaseFence,
			record.RuntimeServerGeneration,
			fence.ServerGeneration,
		)
	}
	return record, nil
}

// AppendClaimedReceipt appends an adapter result only while its exact claim is
// live. Releasing the claim and the receipt-head compare-and-swap are one
// transaction, so a competing worker cannot execute the next head early.
func (l *PostgresLedger) AppendClaimedReceipt(
	ctx context.Context,
	command providerexecutor.Command,
	previous, next providerexecutor.Receipt,
	claim ExecutionClaim,
) error {
	if l == nil || l.db == nil {
		return fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	if !validClaim(claim) || claim.TenantID != command.TenantID || claim.OperationID != command.OperationID ||
		claim.ResourceGenerationID != command.ResourceGenerationID ||
		claim.HeadSequence != previous.Sequence || claim.HeadReceiptDigest != previous.ReceiptDigest {
		return fmt.Errorf("%w: execution claim does not bind the append head", ErrInvalidRequest)
	}
	if validationErr := providerexecutor.ValidateAppend(ctx, command, previous, next, l.verifier); validationErr != nil {
		return validationErr
	}
	nextJSON, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("providercontrol: encode receipt: %w", err)
	}
	return l.withTenant(ctx, command.TenantID, func(tx *sql.Tx) error {
		return l.appendClaimedReceiptTx(ctx, tx, command, previous, next, claim, nextJSON)
	})
}

func (l *PostgresLedger) appendClaimedReceiptTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
	claim ExecutionClaim,
	nextJSON []byte,
) error {
	current, loadErr := loadOperationProjectionTx(
		ctx,
		tx,
		command.TenantID,
		command.OperationID,
		true,
		false,
	)
	if loadErr != nil {
		return loadErr
	}
	if replayErr := providerexecutor.ValidateReplay(current.Command, command); replayErr != nil {
		return replayErr
	}
	if validationErr := validateOperationRecord(ctx, current, l.verifier); validationErr != nil {
		return validationErr
	}
	if current.Head.Sequence != previous.Sequence || current.Head.ReceiptDigest != previous.ReceiptDigest {
		return fmt.Errorf("%w: receipt head changed", ErrLedgerConflict)
	}
	if fenceErr := requireClaimedReceiptCustodyFenceTx(ctx, tx, current, claim); fenceErr != nil {
		return fenceErr
	}
	if consumeErr := consumeExecutionClaimTx(ctx, tx, claim); consumeErr != nil {
		return consumeErr
	}
	return l.persistAcceptedReceiptTx(
		ctx, tx, current, previous, next, nextJSON, "advance claimed operation head",
	)
}

func (l *PostgresLedger) persistAcceptedReceiptTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
	nextJSON []byte,
	operation string,
) error {
	if l.runtimeProjection == nil {
		return fmt.Errorf("%w: provider receipt runtime projection is not configured", ErrInvalidRequest)
	}
	command := current.Command
	if receiptErr := insertReceiptTx(ctx, tx, command.TenantID, next, nextJSON); receiptErr != nil {
		return receiptErr
	}
	if resourceErr := persistReceiptResourcesTx(ctx, tx, command, next); resourceErr != nil {
		return resourceErr
	}
	prepared, prepareErr := l.runtimeProjection.PrepareTx(ctx, tx, current, previous, next)
	if prepareErr != nil {
		return prepareErr
	}
	if headErr := advanceOperationHeadTx(ctx, tx, command, previous, next, operation); headErr != nil {
		return headErr
	}
	return l.runtimeProjection.ApplyTx(ctx, tx, prepared)
}

func consumeExecutionClaimTx(ctx context.Context, tx *sql.Tx, claim ExecutionClaim) error {
	if contextErr := setExecutionClaimContextTx(ctx, tx, claim); contextErr != nil {
		return contextErr
	}
	var consumedAt time.Time
	consumeErr := tx.QueryRowContext(ctx, `
		WITH db_time AS (SELECT clock_timestamp() AS at)
		UPDATE provider_operation_execution_claims
		SET state = 'consumed', released_at = db_time.at
		FROM db_time
		WHERE tenant_id = $1 AND operation_id = $2 AND head_receipt_digest = $3
		  AND claim_token_digest = $4 AND claim_owner = $5
		  AND state = 'active' AND lease_expires_at > db_time.at
		RETURNING released_at
	`, claim.TenantID, claim.OperationID, claim.HeadReceiptDigest,
		executionClaimTokenDigest(claim.Token), claim.Owner).Scan(&consumedAt)
	if errors.Is(consumeErr, sql.ErrNoRows) {
		return ErrExecutionClaimLost
	}
	if consumeErr != nil {
		return fmt.Errorf("providercontrol: consume execution claim: %w", consumeErr)
	}
	return nil
}

func setExecutionClaimContextTx(ctx context.Context, tx *sql.Tx, claim ExecutionClaim) error {
	if !validClaimCapability(claim) {
		return fmt.Errorf("%w: execution claim is invalid", ErrInvalidRequest)
	}
	_, contextErr := tx.ExecContext(ctx, `
		SELECT set_config($1, $2, true), set_config($3, $4, true)
	`, claimCapabilityContextKey, claim.Token, claimOwnerContextKey, claim.Owner)
	if contextErr != nil {
		return fmt.Errorf("providercontrol: bind execution claim transaction context: %w", contextErr)
	}
	return nil
}

func executionClaimTokenDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func (l *PostgresLedger) withTenant(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	return withTenantDatabase(ctx, l.db, tenantID, fn)
}

func withTenantDatabase(ctx context.Context, database *sql.DB, tenantID string, fn func(*sql.Tx) error) error {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("%w: tenant id required", ErrInvalidRequest)
	}
	if database == nil {
		return fmt.Errorf("%w: database is required", ErrInvalidRequest)
	}
	tx, err := database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, tenantID); err != nil {
		return fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}
