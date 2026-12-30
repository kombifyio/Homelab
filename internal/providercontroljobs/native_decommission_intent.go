package providercontroljobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
	providerexecutor "github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// persistNativeDecommissionIntent writes the lease and RuntimeServer intent in
// the same transaction that still owns both row locks.
func (d *NativeDecommissioner) persistNativeDecommissionIntent(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	candidate nativeDecommissionCandidate,
) (nativeDecommissionCandidate, error) {
	var databaseNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		return candidate, fmt.Errorf("providercontroljobs: read native decommission time: %w", err)
	}
	databaseNow = databaseNow.UTC()
	var cancellationTime time.Time
	var updatedLeaseJSON string
	err := tx.QueryRowContext(ctx, `
		WITH cancellation AS (
		    SELECT clock_timestamp() AS requested_at
		)
		UPDATE techstack_vm_leases AS lease
		SET desired_state = 'absent',
		    cancelled_at = COALESCE(lease.cancelled_at, LEAST(cancellation.requested_at, lease.valid_until)),
		    lease_json = jsonb_set(
		        jsonb_set(
		            jsonb_set(
		                lease.lease_json,
		                '{metadata}',
		                COALESCE(lease.lease_json->'metadata', '{}'::jsonb) ||
		                jsonb_build_object('resource_decommission_claim_digest', $5::text),
		                true
		            ),
		            '{desired_state}',
		            to_jsonb('archived'::text),
		            true
		        ),
		        '{cancelled_at}',
		        to_jsonb(COALESCE(lease.cancelled_at, LEAST(cancellation.requested_at, lease.valid_until))),
		        true
		    ),
		    updated_at = clock_timestamp()
		FROM cancellation
		WHERE lease.tenant_id = $1
		  AND lease.id = $2
		  AND lease.lease_revision = $3
		  AND lease.resource_generation_id = $4::uuid
		  AND (
		      NULLIF(lease.lease_json->'metadata'->>'resource_decommission_claim_digest', '') IS NULL
		      OR lease.lease_json->'metadata'->>'resource_decommission_claim_digest' = $5
		  )
		RETURNING lease.cancelled_at, lease.lease_json::text
	`, tenantID, candidate.LeaseID, candidate.LeaseRevision,
		candidate.ResourceGeneration, candidate.ResourceDigest).Scan(&cancellationTime, &updatedLeaseJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return candidate, vmleases.ErrResourceGenerationSuperseded
	}
	if err != nil {
		return candidate, fmt.Errorf("providercontroljobs: persist native decommission lease intent: %w", err)
	}
	if err := validateNativeDecommissionLeaseProjection(updatedLeaseJSON, cancellationTime, candidate.ResourceDigest); err != nil {
		return candidate, fmt.Errorf("providercontroljobs: validate native decommission lease projection: %w", err)
	}
	candidate.CancelledAt = cancellationTime.UTC()

	if serverregistry.HasDecommissionIntent(serverregistry.LifecycleState(candidate.ServerLifecycle)) {
		return candidate, nil
	}
	event, err := d.servers.ApplyServerEventTx(ctx, tx, controlplane.ServerEvent{
		TenantID: tenantID, ServerID: candidate.ServerID,
		ExpectedRevision: candidate.ServerRevision,
		Generation:       candidate.ServerGeneration,
		Authority:        controlplane.ServerEventAuthorityControlPlane,
		Source:           nativeDecommissionSource,
		SourceID:         nativeDecommissionSource + ":" + candidate.LeaseID,
		ObservedAt:       databaseNow,
		Runtime: controlplane.ServerRuntime{
			LifecycleState:      string(serverregistry.LifecycleDecommissioning),
			LifecycleReasonCode: "provider_cleanup_requested",
			DesiredState:        string(serverregistry.DesiredAbsent),
			DesiredReasonCode:   "owner_requested_absence",
		},
		Evidence: map[string]any{
			"lease_id":                   candidate.LeaseID,
			"lease_revision":             candidate.LeaseRevision,
			"resource_generation_id":     candidate.ResourceGeneration,
			"resource_generation_digest": candidate.ResourceDigest,
			"provider_id":                candidate.ProviderID,
		},
	})
	if err != nil {
		return candidate, fmt.Errorf("providercontroljobs: persist RuntimeServer decommission intent: %w", err)
	}
	if event == nil || event.Server == nil {
		return candidate, fmt.Errorf("%w: RuntimeServer decommission intent produced no aggregate", errNativeDecommissionCustody)
	}
	candidate.ServerRevision = event.Server.Revision
	candidate.ServerGeneration = event.Server.Generation
	candidate.ServerLifecycle = event.Server.LifecycleState
	candidate.ServerDesired = event.Server.DesiredState
	return candidate, nil
}

func loadNativeDecommissionCustody(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	candidate nativeDecommissionCandidate,
) (nativeDecommissionCandidate, error) {
	budget, err := loadNativeDecommissionFailedAttemptsTx(
		ctx, tx, tenantID, candidate.LeaseID, candidate.ResourceGeneration,
	)
	if err != nil {
		return candidate, err
	}
	if budget.Recent >= maxNativeDecommissionAttempts {
		return candidate, &NativeDecommissionExhaustedError{
			LeaseID: candidate.LeaseID, Attempts: budget.Recent,
			LastReasonCode: budget.LastReasonCode, BudgetRearmsAt: budget.RearmsAt,
			RetriesByItself: candidate.retriesByItself(budget.LastReasonCode),
		}
	}
	if budget.LastCharged && budget.LastReasonCode == providerexecutor.ReasonCodeProviderConflict {
		// A conflict is foreign provider state next to the server, which no
		// attempt seconds later can clear. It spends the budget for the
		// window at once; when the window passes, recovery reads the
		// provider once more and converges if the conflict was resolved.
		return candidate, &NativeDecommissionExhaustedError{
			LeaseID: candidate.LeaseID, Attempts: budget.Recent,
			LastReasonCode: budget.LastReasonCode,
			BudgetRearmsAt: budget.LastFailedAt.Add(nativeDecommissionAttemptWindow).UTC(),
		}
	}
	candidate.FailedAttempts = budget.Total
	candidate.RecentFailedAttempts = budget.Recent
	candidate.RearmBasisAfterNextFailure = budget.RearmBasisAfterNextFailure

	provisionOperation, targets, err := loadNativeGenerationTargetsTx(ctx, tx, tenantID, candidate)
	if err != nil {
		return candidate, err
	}
	candidate.ProvisionOperation = provisionOperation
	candidate.Targets = targets
	candidate.ResourceFree = len(targets) == 0
	return candidate, nil
}

func validateNativeDecommissionLeaseProjection(raw string, cancelledAt time.Time, generationDigest string) error {
	var lease vmlease.Lease
	if err := json.Unmarshal([]byte(raw), &lease); err != nil {
		return fmt.Errorf("decode updated lease: %w", err)
	}
	if lease.CancelledAt == nil || !lease.CancelledAt.Equal(cancelledAt) {
		return errors.New("updated lease JSON does not contain the indexed cancellation time")
	}
	if lease.DesiredState != vmlease.DesiredStateArchived {
		return fmt.Errorf("updated lease JSON desired state is %q, want archived", lease.DesiredState)
	}
	if strings.TrimSpace(lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest]) != strings.TrimSpace(generationDigest) {
		return errors.New("updated lease JSON does not contain the exact decommission generation claim")
	}
	return nil
}

func loadNativeGenerationTargetsTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	candidate nativeDecommissionCandidate,
) (string, []providerexecutor.ResourceTarget, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT
		    operation.operation_id,
		    resource.binding_id,
		    resource.kind,
		    resource.native_ref,
		    COALESCE(resource.parent_binding_id, ''),
		    resource.ownership_hash,
		    resource.disposition
		FROM provider_operations AS operation
		LEFT JOIN provider_operation_resources AS resource
		  ON resource.tenant_id = operation.tenant_id
		 AND resource.operation_id = operation.operation_id
		WHERE operation.tenant_id = $1
		  AND operation.lease_id = $2
		  AND operation.operation = 'provision'
		  AND operation.command_json #>> '{command,resource_generation_id}' = $3
		ORDER BY operation.operation_id, resource.binding_id
	`, tenantID, candidate.LeaseID, candidate.ResourceGeneration)
	if err != nil {
		return "", nil, fmt.Errorf("providercontroljobs: load native generation targets: %w", err)
	}
	defer rows.Close()
	operationIDs := map[string]struct{}{}
	targets := make([]providerexecutor.ResourceTarget, 0, 4)
	for rows.Next() {
		var operationID string
		var bindingID, kind, nativeRef, parentBindingID, ownershipHash, disposition sql.NullString
		if err := rows.Scan(
			&operationID, &bindingID, &kind, &nativeRef, &parentBindingID, &ownershipHash, &disposition,
		); err != nil {
			return "", nil, fmt.Errorf("providercontroljobs: scan native generation target: %w", err)
		}
		operationIDs[operationID] = struct{}{}
		if !bindingID.Valid {
			continue
		}
		targets = append(targets, providerexecutor.ResourceTarget{
			BindingID: bindingID.String, Kind: kind.String, NativeRef: nativeRef.String,
			ParentBindingID: parentBindingID.String, OwnershipHash: ownershipHash.String,
			Disposition: providerexecutor.ResourceDisposition(disposition.String),
		})
	}
	if err := rows.Err(); err != nil {
		return "", nil, fmt.Errorf("providercontroljobs: iterate native generation targets: %w", err)
	}
	if len(operationIDs) != 1 {
		return "", nil, fmt.Errorf(
			"%w: generation %s has %d terminal provision authorities",
			errNativeDecommissionCustody,
			candidate.ResourceGeneration,
			len(operationIDs),
		)
	}
	var operationID string
	for id := range operationIDs {
		operationID = id
	}
	return operationID, targets, nil
}
