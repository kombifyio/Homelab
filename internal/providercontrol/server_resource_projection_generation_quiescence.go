package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// requireNoUnsettledGenerationSideEffectsTx treats TTL only as execution
// capability expiry. A side-effecting claim remains ambiguous while its exact
// operation head has not advanced, even if the claim was released or expired.
// A consumed receipt, a later durable head, or an exact operator-verified
// no-candidate decision is the settlement authority.
func requireNoUnsettledGenerationSideEffectsTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) error {
	var unsettled int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*)
		FROM provider_operation_execution_claims AS claim
		JOIN provider_operations AS operation
		  ON operation.tenant_id = claim.tenant_id
		 AND operation.operation_id = claim.operation_id
		WHERE operation.tenant_id = $1
		  AND operation.lease_id = $2
		  AND operation.command_json #>> '{command,resource_generation_id}' = $3
		  AND claim.claim_access = 'side_effecting'
		  AND claim.state IN ('active', 'released')
		  AND operation.head_sequence = claim.head_sequence
		  AND operation.head_receipt_digest = claim.head_receipt_digest
		  AND NOT EXISTS (
		      SELECT 1
		      FROM provider_provision_resolution_decisions AS decision
		      WHERE decision.tenant_id = claim.tenant_id
		        AND decision.operation_id = claim.operation_id
		        AND decision.expected_head_sequence = claim.head_sequence
		        AND decision.expected_head_receipt_digest = claim.head_receipt_digest
		        AND decision.outcome = 'no_candidate_observed'
		  )
	`, command.TenantID, command.LeaseID, command.ResourceGenerationID).Scan(&unsettled); err != nil {
		return fmt.Errorf("providercontrol: inspect generation side-effect settlement: %w", err)
	}
	if unsettled != 0 {
		return fmt.Errorf(
			"%w: resource generation still has %d unsettled side-effecting operation head(s)",
			ErrLeaseFence,
			unsettled,
		)
	}
	return nil
}

func requireResourceFreeGenerationQuiescenceTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) error {
	if err := requireNoUnsettledGenerationSideEffectsTx(ctx, tx, command); err != nil {
		return err
	}
	var unsettledGuards int64
	if err := tx.QueryRowContext(ctx, `
		SELECT provider_control_count_unsettled_generation_dispatch_guards(
		    $1,
		    $2::uuid
		)
	`, command.LeaseID, command.ResourceGenerationID).Scan(
		&unsettledGuards,
	); err != nil {
		return fmt.Errorf("providercontrol: inspect generation dispatch settlement: %w", err)
	}
	if unsettledGuards != 0 {
		return fmt.Errorf(
			"%w: resource generation still has %d unsettled provision dispatch guard(s)",
			ErrLeaseFence,
			unsettledGuards,
		)
	}
	return nil
}

type boundProviderResource struct {
	BindingID       string
	Kind            string
	NativeRef       string
	ParentBindingID string
	OwnershipHash   string
	Disposition     providerexecutor.ResourceDisposition
}

func requireDefinitiveGenerationAbsenceTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	next providerexecutor.Receipt,
) error {
	// Guard enrollment may advance the RuntimeServer's numeric projection
	// generation without replacing the provider resource. Resource identity
	// therefore follows the exact tenant/server/lease/UUID generation graph;
	// the decommission operation and lifecycle write remain independently
	// pinned to the current numeric RuntimeServer generation.
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT resource.binding_id, resource.kind, resource.native_ref,
		       coalesce(resource.parent_binding_id, ''), resource.ownership_hash,
		       resource.disposition
		FROM server_provider_resource_bindings AS binding
		JOIN provider_operation_resources AS resource
		  ON resource.tenant_id = binding.tenant_id
		 AND resource.operation_id = binding.operation_id
		 AND resource.binding_id = binding.binding_id
		JOIN provider_operations AS source_operation
		  ON source_operation.tenant_id = binding.tenant_id
		 AND source_operation.operation_id = binding.operation_id
		WHERE binding.tenant_id = $1
		  AND binding.server_id = $2
		  AND binding.lease_id = $3
		  AND binding.resource_generation_id = $4::uuid
		  AND source_operation.operation = 'provision'
		  AND (
		      (
		          source_operation.status = 'succeeded'
		          AND source_operation.phase = 'present'
		      )
		      OR (
		          source_operation.status = 'failed'
		          AND source_operation.phase = 'failed'
		      )
		      OR EXISTS (
		          SELECT 1
		          FROM provider_provision_resolution_decisions AS decision
		          WHERE decision.tenant_id = source_operation.tenant_id
		            AND decision.operation_id = source_operation.operation_id
		            AND decision.outcome = 'adopted_exact_candidate'
		            AND decision.selected_candidate_digest IS NOT NULL
		            AND decision.result_receipt_sequence = source_operation.head_sequence
		            AND decision.result_receipt_digest = source_operation.head_receipt_digest
		      )
		  )
		ORDER BY resource.binding_id, resource.kind, resource.native_ref
	`, record.Command.TenantID, record.Command.RuntimeServerID,
		record.Command.LeaseID, record.Command.ResourceGenerationID)
	if err != nil {
		return fmt.Errorf("providercontrol: load generation resource graph: %w", err)
	}
	defer rows.Close()

	bound := make(map[string]boundProviderResource)
	for rows.Next() {
		var resource boundProviderResource
		if scanErr := rows.Scan(
			&resource.BindingID,
			&resource.Kind,
			&resource.NativeRef,
			&resource.ParentBindingID,
			&resource.OwnershipHash,
			&resource.Disposition,
		); scanErr != nil {
			return fmt.Errorf("providercontrol: scan generation resource graph: %w", scanErr)
		}
		if previous, exists := bound[resource.BindingID]; exists && previous != resource {
			return fmt.Errorf(
				"%w: generation contains conflicting identities for binding %q",
				ErrCleanupCustody,
				resource.BindingID,
			)
		}
		bound[resource.BindingID] = resource
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("providercontrol: iterate generation resource graph: %w", rowsErr)
	}

	absent := make(map[string]boundProviderResource, len(next.Resources))
	for _, resource := range next.Resources {
		if resource.Observation != providerexecutor.ObservationAbsent ||
			resource.Cleanup != providerexecutor.CleanupComplete {
			return fmt.Errorf(
				"%w: resource %q has no complete definitive absence",
				ErrCleanupCustody,
				resource.BindingID,
			)
		}
		absent[resource.BindingID] = boundProviderResource{
			BindingID: resource.BindingID, Kind: resource.Kind, NativeRef: resource.NativeRef,
			ParentBindingID: resource.ParentBindingID, OwnershipHash: resource.OwnershipHash,
			Disposition: resource.Disposition,
		}
	}
	if len(bound) == 0 || len(bound) != len(absent) {
		return fmt.Errorf(
			"%w: decommission receipt covers %d of %d generation resources",
			ErrCleanupCustody,
			len(absent),
			len(bound),
		)
	}
	for bindingID, expected := range bound {
		if actual, exists := absent[bindingID]; !exists || actual != expected {
			return fmt.Errorf(
				"%w: decommission receipt does not exactly cover generation resource %q",
				ErrCleanupCustody,
				bindingID,
			)
		}
	}
	return nil
}

func requireExactMutationTargetsTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) error {
	// The Lease Authority UUID is stable across Guard-owned enrollment
	// generations. Only a new UUID may establish a replacement provider graph.
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT resource.binding_id, resource.kind, resource.native_ref,
		       coalesce(resource.parent_binding_id, ''), resource.ownership_hash,
		       resource.disposition
		FROM server_provider_resource_bindings AS binding
		JOIN provider_operation_resources AS resource
		  ON resource.tenant_id = binding.tenant_id
		 AND resource.operation_id = binding.operation_id
		 AND resource.binding_id = binding.binding_id
		JOIN provider_operations AS source_operation
		  ON source_operation.tenant_id = binding.tenant_id
		 AND source_operation.operation_id = binding.operation_id
		WHERE binding.tenant_id = $1
		  AND binding.server_id = $2
		  AND binding.lease_id = $3
		  AND binding.resource_generation_id = $4::uuid
		  AND source_operation.operation = 'provision'
		  AND (
		      (
		          $5 = 'reconcile'
		          AND source_operation.status = 'succeeded'
		          AND source_operation.phase = 'present'
		      )
		      OR (
		          $5 = 'decommission'
		          AND (
		              (
		                  source_operation.status = 'succeeded'
		                  AND source_operation.phase = 'present'
		              )
		              OR (
		                  source_operation.status = 'failed'
		                  AND source_operation.phase = 'failed'
		              )
		              OR EXISTS (
		                  SELECT 1
		                  FROM provider_provision_resolution_decisions AS decision
		                  WHERE decision.tenant_id = source_operation.tenant_id
		                    AND decision.operation_id = source_operation.operation_id
		                    AND decision.outcome = 'adopted_exact_candidate'
		                    AND decision.selected_candidate_digest IS NOT NULL
		                    AND decision.result_receipt_sequence = source_operation.head_sequence
		                    AND decision.result_receipt_digest = source_operation.head_receipt_digest
		              )
		          )
		      )
		  )
		ORDER BY resource.binding_id, resource.kind, resource.native_ref
	`, command.TenantID, command.RuntimeServerID,
		command.LeaseID, command.ResourceGenerationID, command.Operation)
	if err != nil {
		return fmt.Errorf("providercontrol: load mutation target authority: %w", err)
	}
	defer rows.Close()

	authoritative := make(map[string]boundProviderResource)
	for rows.Next() {
		var resource boundProviderResource
		if scanErr := rows.Scan(
			&resource.BindingID,
			&resource.Kind,
			&resource.NativeRef,
			&resource.ParentBindingID,
			&resource.OwnershipHash,
			&resource.Disposition,
		); scanErr != nil {
			return fmt.Errorf("providercontrol: scan mutation target authority: %w", scanErr)
		}
		if previous, exists := authoritative[resource.BindingID]; exists && previous != resource {
			return fmt.Errorf(
				"%w: generation contains conflicting identities for binding %q",
				ErrCleanupCustody,
				resource.BindingID,
			)
		}
		authoritative[resource.BindingID] = resource
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("providercontrol: iterate mutation target authority: %w", rowsErr)
	}

	targets := make(map[string]boundProviderResource, len(command.Targets))
	for _, target := range command.Targets {
		identity := boundProviderResource{
			BindingID: target.BindingID, Kind: target.Kind, NativeRef: target.NativeRef,
			ParentBindingID: target.ParentBindingID, OwnershipHash: target.OwnershipHash,
			Disposition: target.Disposition,
		}
		if previous, exists := targets[target.BindingID]; exists && previous != identity {
			return fmt.Errorf(
				"%w: %s command has conflicting target %q",
				ErrCleanupCustody,
				command.Operation,
				target.BindingID,
			)
		}
		targets[target.BindingID] = identity
	}
	if len(authoritative) == 0 || len(authoritative) != len(targets) {
		return fmt.Errorf(
			"%w: %s command covers %d of %d authoritative generation resources",
			ErrCleanupCustody,
			command.Operation,
			len(targets),
			len(authoritative),
		)
	}
	for bindingID, expected := range authoritative {
		if actual, exists := targets[bindingID]; !exists || actual != expected {
			return fmt.Errorf(
				"%w: %s command does not exactly target generation resource %q",
				ErrCleanupCustody,
				command.Operation,
				bindingID,
			)
		}
	}
	return nil
}

func lockManagedRuntimeCapacityReservationTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	leaseID string,
	resourceGenerationID string,
) error {
	var ownerID string
	err := tx.QueryRowContext(ctx, `
		SELECT owner_subject_id
		FROM managed_runtime_capacity_reservations
		WHERE tenant_id = $1 AND lease_id = $2 AND resource_generation_id = $3::uuid
	`, tenantID, leaseID, resourceGenerationID).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf(
			"%w: generation has no managed runtime capacity reservation",
			ErrLeaseFence,
		)
	}
	if err != nil {
		return fmt.Errorf("providercontrol: load managed runtime capacity reservation: %w", err)
	}
	_, err = tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		tenantID,
		"providercontrol.capacity:"+managedRuntimeCapacityScopeOwner+":"+strings.TrimSpace(ownerID),
	)
	if err != nil {
		return fmt.Errorf("providercontrol: lock managed runtime capacity release: %w", err)
	}
	return nil
}

func insertManagedRuntimeCapacityReleaseTx(
	ctx context.Context,
	tx *sql.Tx,
	release managedRuntimeCapacityReleaseFact,
) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO managed_runtime_capacity_release_facts (
			tenant_id, lease_id, resource_generation_id, server_id,
			server_generation, release_operation_id, release_authority,
			receipt_sequence, receipt_digest, released_at
		) VALUES ($1,$2,$3::uuid,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT DO NOTHING
	`, release.TenantID, release.LeaseID, release.ResourceGenerationID,
		release.ServerID, release.ServerGeneration, release.OperationID,
		release.Authority, release.ReceiptSequence, release.ReceiptDigest, release.ReleasedAt)
	if err != nil {
		return fmt.Errorf("providercontrol: persist managed runtime capacity release: %w", err)
	}
	rows, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		return fmt.Errorf("providercontrol: inspect managed runtime capacity release: %w", rowsErr)
	}
	if rows != 1 {
		var operationID, authority, receiptDigest string
		var receiptSequence uint64
		if loadErr := tx.QueryRowContext(ctx, `
			SELECT release_operation_id, release_authority, receipt_sequence, receipt_digest
			FROM managed_runtime_capacity_release_facts
			WHERE tenant_id = $1 AND lease_id = $2 AND resource_generation_id = $3::uuid
		`, release.TenantID, release.LeaseID, release.ResourceGenerationID).Scan(
			&operationID,
			&authority,
			&receiptSequence,
			&receiptDigest,
		); loadErr != nil {
			return fmt.Errorf("providercontrol: validate managed runtime capacity release replay: %w", loadErr)
		}
		if operationID != release.OperationID ||
			authority != release.Authority ||
			receiptSequence != release.ReceiptSequence ||
			receiptDigest != release.ReceiptDigest {
			return fmt.Errorf("%w: managed runtime capacity release conflicts", ErrLedgerConflict)
		}
	}
	return nil
}
