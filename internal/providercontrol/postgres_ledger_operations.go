package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"strings"
)

// ListRunnableOperations returns a bounded tenant-scoped projection. The JSON
// predicate accepts only the immutable native authority envelope; Advance
// revalidates the full envelope, lease authority, command, and receipt before
// any adapter can be resolved.
func (l *PostgresLedger) ListRunnableOperations(ctx context.Context, tenantID string, limit int) ([]OperationRef, error) {
	if l == nil || l.db == nil {
		return nil, fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" || limit < 1 || limit > 100 {
		return nil, fmt.Errorf("%w: tenant id and runnable-operation limit from 1 to 100 are required", ErrInvalidRequest)
	}
	operations := make([]OperationRef, 0, limit)
	err := l.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(ctx, `
			SELECT runnable.tenant_id, runnable.operation_id FROM (
			SELECT tenant_id, operation_id, updated_at, head_sequence, head_receipt_digest
			FROM provider_operations
			WHERE tenant_id = $1
			  AND command_json->>'schema_version' IN ($2, $3)
			  AND command_json->>'execution_authority' IN ($4, $5)
			  AND CASE
			      WHEN jsonb_typeof(command_json->'runtime_server_generation') = 'number'
			       AND command_json->>'runtime_server_generation' ~ '^[1-9][0-9]{0,18}$'
			      THEN (command_json->>'runtime_server_generation')::numeric <= 9223372036854775807
			      ELSE false
			  END
			  AND provision_dispatch_mode <> 'blocked'
			  AND status = 'pending'
			  AND phase NOT IN ('planned', 'present', 'absent', 'failed', 'denied')
			  AND NOT EXISTS (
			      SELECT 1
			      FROM provider_operation_resource_free_terminalizations AS terminalization
			      WHERE terminalization.tenant_id = provider_operations.tenant_id
			        AND terminalization.operation_id = provider_operations.operation_id
			        AND terminalization.head_sequence = provider_operations.head_sequence
			        AND terminalization.head_receipt_digest =
			              provider_operations.head_receipt_digest
			  )
			  -- Superseded by teardown: once the lease is cancelled or absent or
			  -- the server is being or has been decommissioned, the lease fence
			  -- and the receipt and claim triggers refuse every further step of
			  -- an operation other than provision or decommission (for example
			  -- a power reconcile still converging when the owner decommissions).
			  -- Such an operation can never advance, so it is not runnable;
			  -- listing it made every sweep fail on it forever and, ordered
			  -- first, it took a batch slot. The one exception mirrors the claim
			  -- trigger: an unsettled side-effecting claim at the current head
			  -- may still be recovered until the server is tombstoned, so that
			  -- head stays runnable to settle its provider custody.
			  AND NOT (
				operation NOT IN ('provision', 'decommission')
				AND EXISTS (
					SELECT 1
					FROM techstack_vm_leases AS lease
					JOIN servers AS server
					  ON server.tenant_id = lease.tenant_id
					 AND server.id = lease.server_id
					WHERE lease.tenant_id = provider_operations.tenant_id
					  AND lease.id = provider_operations.lease_id
					  AND (
					      server.lifecycle_state = 'decommissioned'
					      OR server.decommissioned_at IS NOT NULL
					      OR (
					          (
					              lease.cancelled_at IS NOT NULL
					              OR lease.desired_state = 'absent'
					              OR server.desired_state = 'absent'
					              OR server.lifecycle_state = 'decommissioning'
					          )
					          AND NOT EXISTS (
					              SELECT 1
					              FROM provider_operation_execution_claims AS claim
					              WHERE claim.tenant_id = provider_operations.tenant_id
					                AND claim.operation_id = provider_operations.operation_id
					                AND claim.head_sequence = provider_operations.head_sequence
					                AND claim.head_receipt_digest =
					                      provider_operations.head_receipt_digest
					                AND claim.claim_access = 'side_effecting'
					                AND claim.state IN ('active', 'released')
					          )
					      )
					  )
				)
			  )
			  AND NOT (
				operation = 'provision'
				AND phase = 'accepted'
				AND EXISTS (
					SELECT 1 FROM provider_provision_dispatch_guards AS dispatch_guard
					WHERE dispatch_guard.tenant_id = provider_operations.tenant_id
					  AND dispatch_guard.lease_id = provider_operations.lease_id
					  AND dispatch_guard.resource_generation_id =
					      (provider_operations.command_json #>> '{command,resource_generation_id}')::uuid
					  AND (
						dispatch_guard.operation_id <> provider_operations.operation_id
						OR dispatch_guard.dispatch_mode = 'at_most_once_dispatch_manual_reconcile'
						OR dispatch_guard.guard_origin = 'migration_quarantine'
					  )
				)
				AND NOT (
					EXISTS (
						SELECT 1
						FROM provider_provision_resolution_decisions AS decision
						WHERE decision.tenant_id = provider_operations.tenant_id
						  AND decision.operation_id = provider_operations.operation_id
						  AND decision.expected_head_sequence = provider_operations.head_sequence
						  AND decision.expected_head_receipt_digest =
						        provider_operations.head_receipt_digest
						  AND decision.outcome = 'no_candidate_observed'
					)
					AND EXISTS (
						SELECT 1
						FROM techstack_vm_leases AS lease
						JOIN servers AS server
						  ON server.tenant_id = lease.tenant_id
						 AND server.id = lease.server_id
						WHERE lease.tenant_id = provider_operations.tenant_id
						  AND lease.id = provider_operations.lease_id
						  AND (
						      lease.cancelled_at IS NOT NULL
						      OR lease.desired_state = 'absent'
						      OR server.desired_state = 'absent'
						      OR server.lifecycle_state = 'decommissioning'
						  )
					)
				)
			  )

			UNION

			-- Leaked capacity: a provision that failed before binding any
			-- resource still holds its managed-runtime slot. The slot is
			-- released only by a decommission (which needs a provisioned
			-- server) or by resource-free teardown, so without this arm the
			-- reconciler never revisits the operation and the slot is lost
			-- permanently -- after the limit is reached the owner can never
			-- create another managed server.
			--
			-- Advancing a terminal head performs no provider work: the
			-- coordinator only offers it to the teardown finalizer, whose
			-- transaction commits solely when the database proves no provider
			-- resource can exist for that generation.
			SELECT tenant_id, operation_id, updated_at, head_sequence, head_receipt_digest
			FROM provider_operations
			WHERE tenant_id = $1
			  AND command_json->>'schema_version' IN ($2, $3)
			  AND command_json->>'execution_authority' IN ($4, $5)
			  AND operation = 'provision'
			  AND status = 'failed'
			  AND NOT EXISTS (
			      SELECT 1
			      FROM provider_operation_resource_free_terminalizations AS terminalization
			      WHERE terminalization.tenant_id = provider_operations.tenant_id
			        AND terminalization.operation_id = provider_operations.operation_id
			        AND terminalization.head_sequence = provider_operations.head_sequence
			        AND terminalization.head_receipt_digest =
			              provider_operations.head_receipt_digest
			  )
			  AND EXISTS (
			      SELECT 1
			      FROM managed_runtime_capacity_reservations AS reservation
			      WHERE reservation.tenant_id = provider_operations.tenant_id
			        AND reservation.lease_id = provider_operations.lease_id
			        AND reservation.resource_generation_id =
			            (provider_operations.command_json #>> '{command,resource_generation_id}')::uuid
			        AND NOT EXISTS (
			            SELECT 1
			            FROM managed_runtime_capacity_release_facts AS release
			            WHERE release.tenant_id = reservation.tenant_id
			              AND release.lease_id = reservation.lease_id
			              AND release.resource_generation_id = reservation.resource_generation_id
			        )
			  )
			) AS runnable
			-- Only the current receipt's claim affects scheduling. A release
			-- without an append is a durable attempt, even across restarts.
			-- Skip live claims and allow one polling cycle for recovery, then
			-- serve the least recently attempted heads first.
			LEFT JOIN provider_operation_execution_claims AS attempt
			  ON attempt.tenant_id = runnable.tenant_id
			 AND attempt.operation_id = runnable.operation_id
			 AND attempt.head_sequence = runnable.head_sequence
			 AND attempt.head_receipt_digest = runnable.head_receipt_digest
			WHERE attempt.operation_id IS NULL
			   OR (attempt.state = 'active' AND attempt.lease_expires_at <= statement_timestamp())
			   OR (attempt.state = 'released' AND attempt.released_at <= statement_timestamp() - $7::interval)
			ORDER BY GREATEST(runnable.updated_at, attempt.released_at, attempt.claimed_at), runnable.operation_id
			LIMIT $6
		`, tenantID, operationEnvelopeVersion, operationEnvelopeVersionForward, ExecutionAuthorityHomelabProviderControl, executionAuthorityHomelabLegacy, limit, (2 * defaultReconcileInterval).String())
		if queryErr != nil {
			return fmt.Errorf("providercontrol: list runnable operations: %w", queryErr)
		}
		defer func() {
			_ = rows.Close()
		}()
		for rows.Next() {
			var operation OperationRef
			if scanErr := rows.Scan(&operation.TenantID, &operation.OperationID); scanErr != nil {
				return fmt.Errorf("providercontrol: scan runnable operation: %w", scanErr)
			}
			operations = append(operations, operation)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return fmt.Errorf("providercontrol: iterate runnable operations: %w", rowsErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return operations, nil
}

// AppendReceipt validates and atomically compare-and-swaps one receipt while
// retaining every resource handle and immutable evidence envelope it carries.
func (l *PostgresLedger) AppendReceipt(
	ctx context.Context,
	command providerexecutor.Command,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
) error {
	if l == nil || l.db == nil {
		return fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	if previous.Phase != providerexecutor.PhaseRequested || next.Phase != providerexecutor.PhaseAccepted {
		return ErrExecutionClaimNeeded
	}
	if validationErr := providerexecutor.ValidateAppend(ctx, command, previous, next, l.verifier); validationErr != nil {
		return validationErr
	}
	nextJSON, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("providercontrol: encode receipt: %w", err)
	}
	return l.withTenant(ctx, command.TenantID, func(tx *sql.Tx) error {
		return l.appendReceiptTx(ctx, tx, command, previous, next, nextJSON)
	})
}

func (l *PostgresLedger) appendReceiptTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
	nextJSON []byte,
) error {
	current, loadErr := loadOperationTx(ctx, tx, command.TenantID, command.OperationID, true)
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
	return l.persistAcceptedReceiptTx(
		ctx, tx, current, previous, next, nextJSON, "advance operation head",
	)
}

func persistReceiptResourcesTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	next providerexecutor.Receipt,
) error {
	for _, resource := range next.Resources {
		if resourceErr := upsertResourceTx(ctx, tx, command.TenantID, command.OperationID, next.Sequence, resource); resourceErr != nil {
			return resourceErr
		}
		for _, evidence := range resource.Evidence {
			if evidenceErr := insertEvidenceTx(ctx, tx, command.TenantID, command.OperationID, resource.BindingID, next.Sequence, evidence); evidenceErr != nil {
				return evidenceErr
			}
		}
	}
	return nil
}

func advanceOperationHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
	operation string,
) error {
	result, updateErr := tx.ExecContext(ctx, `
		UPDATE provider_operations
		SET status = $4,
			phase = $5,
			head_sequence = $6,
			head_receipt_digest = $7,
			updated_at = GREATEST(updated_at, $8)
		WHERE tenant_id = $1
		  AND operation_id = $2
		  AND head_sequence = $3
		  AND head_receipt_digest = $9
	`, command.TenantID, command.OperationID, previous.Sequence, next.Status,
		next.Phase, next.Sequence, next.ReceiptDigest, next.IssuedAt,
		previous.ReceiptDigest)
	if updateErr != nil {
		return fmt.Errorf(
			"providercontrol: %s: %w",
			operation,
			normalizeLeaseFenceDatabaseError(updateErr),
		)
	}
	rows, rowsErr := result.RowsAffected()
	if rowsErr != nil || rows != 1 {
		return fmt.Errorf("%w: operation head compare-and-swap failed", ErrLedgerConflict)
	}
	return nil
}

func normalizeLeaseFenceDatabaseError(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"provider operation head is stale against the live typed runtime lease",
		"provider operation head is stale against the live typed runtime generation",
		"provider operation head is fenced by cancellation or teardown intent",
		"provider decommission head has no teardown intent",
		"provider execution claim is fenced by cancellation or teardown intent",
		"provider execution claim is fenced by a terminal server decommission tombstone",
		"new provider execution claim is fenced by teardown intent",
		"provider execution claim is stale against the runtime generation",
		"provider decommission claim has no teardown intent",
	} {
		if strings.Contains(message, marker) {
			return fmt.Errorf("%w: %v", ErrLeaseFence, err)
		}
	}
	return err
}
