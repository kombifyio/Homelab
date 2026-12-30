package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

type resourceFreeTeardownContext struct {
	serverHead         receiptRuntimeServerHead
	terminalGeneration int64
	projectionRecord   OperationRecord
	projector          *postgresProviderReceiptRuntimeProjector
	// failedSubstrate marks a failed, resource-free customer-substrate
	// provision. Only a definitive absence observation of its reserved guest
	// can close it.
	failedSubstrate bool
}

type resourceFreeTeardownAuthority struct {
	name               string
	resolutionRevision sql.NullInt64
	decisionDigest     sql.NullString
	absenceEvidenceRef sql.NullString
}

func (l *PostgresLedger) prepareResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) (resourceFreeTeardownContext, bool, error) {
	if _, err := tx.ExecContext(ctx, `
		SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))
	`, command.TenantID, command.OperationID); err != nil {
		return resourceFreeTeardownContext{}, false,
			fmt.Errorf("providercontrol: lock resource-free teardown operation: %w", err)
	}
	if err := lockProviderResourceGenerationTx(ctx, tx, command); err != nil {
		return resourceFreeTeardownContext{}, false, err
	}
	current, err := loadOperationProjectionTx(
		ctx, tx, command.TenantID, command.OperationID, true, false,
	)
	if err != nil {
		return resourceFreeTeardownContext{}, false, err
	}
	eligible, failed, err := admitResourceFreeTeardownOperation(current, command, head)
	if err != nil || !eligible {
		return resourceFreeTeardownContext{}, eligible, err
	}
	// A failed commercial or AMO head keeps its existing path (Operator
	// Reconcile). Only a customer-substrate guest is admitted below.
	if failed && current.Command.ProviderID != "proxmox" {
		return resourceFreeTeardownContext{}, false, nil
	}
	leaseHead, err := loadReceiptRuntimeLeaseHeadTx(ctx, tx, command)
	if err != nil {
		return resourceFreeTeardownContext{}, false, err
	}
	serverHead, err := loadReceiptRuntimeServerHeadTx(ctx, tx, command.RuntimeServerID)
	if err != nil {
		return resourceFreeTeardownContext{}, false, err
	}
	if serverHead.LeaseID != command.LeaseID ||
		!strings.EqualFold(strings.TrimSpace(serverHead.ProviderRef), strings.TrimSpace(command.ProviderID)) {
		return resourceFreeTeardownContext{}, false,
			fmt.Errorf("%w: resource-free teardown lost runtime server custody", ErrLeaseFence)
	}
	teardownRequested := leaseHead.CancelledAt != nil ||
		leaseHead.DesiredState == string(serverregistry.DesiredAbsent) ||
		serverHead.DesiredState == string(serverregistry.DesiredAbsent) ||
		serverHead.LifecycleState == string(serverregistry.LifecycleDecommissioning)
	if !teardownRequested {
		return resourceFreeTeardownContext{}, false, nil
	}
	if failed {
		// Only an exact customer-substrate guest is admitted. Ambiguous
		// custody is not admitted rather than failing every Advance of a
		// terminal head; the insert validator refuses it in any case.
		custody, custodyErr := loadDecommissionReleaseCustodyTx(ctx, tx, current)
		if custodyErr != nil && !errors.Is(custodyErr, ErrLeaseFence) {
			return resourceFreeTeardownContext{}, false, custodyErr
		}
		if custodyErr != nil || custody != decommissionReleaseCustomerSubstrate {
			return resourceFreeTeardownContext{}, false, nil
		}
	}
	terminalGeneration, err := resourceFreeTeardownServerGeneration(
		current.RuntimeServerGeneration, serverHead.Generation, teardownRequested,
	)
	if err != nil {
		return resourceFreeTeardownContext{}, false, err
	}
	projector, ok := l.runtimeProjection.(*postgresProviderReceiptRuntimeProjector)
	if !ok || projector == nil || projector.servers == nil {
		return resourceFreeTeardownContext{}, false, fmt.Errorf(
			"%w: resource-free RuntimeServer projection is not configured",
			ErrInvalidRequest,
		)
	}
	projectionRecord := current
	projectionRecord.RuntimeServerGeneration = terminalGeneration
	return resourceFreeTeardownContext{
		serverHead:         serverHead,
		terminalGeneration: terminalGeneration, projectionRecord: projectionRecord,
		projector: projector, failedSubstrate: failed,
	}, true, nil
}

// admitResourceFreeTeardownOperation admits a resource-free provision head:
// pending before dispatch, or failed. failed reports the latter, which the
// caller admits only for customer substrate.
func admitResourceFreeTeardownOperation(
	current OperationRecord,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) (bool, bool, error) {
	if err := providerexecutor.ValidateReplay(current.Command, command); err != nil {
		return false, false, err
	}
	if current.Head.Sequence != head.Sequence || current.Head.ReceiptDigest != head.ReceiptDigest {
		// Another worker may advance the exact same provision between the
		// decommissioner's read and this transaction (for example while an
		// async provider failure is sealed). That is ordinary durable
		// convergence: leave the newer head for the next cycle instead of
		// terminally failing cleanup with a stale-read conflict.
		if head.Sequence < current.Head.Sequence {
			return false, false, nil
		}
		return false, false, fmt.Errorf("%w: resource-free teardown head changed", ErrLedgerConflict)
	}
	if current.Command.Operation != providerexecutor.OperationProvision ||
		len(current.Head.Resources) != 0 {
		return false, false, nil
	}
	switch {
	case current.Head.Status == providerexecutor.StatusPending &&
		(current.Head.Phase == providerexecutor.PhaseRequested ||
			current.Head.Phase == providerexecutor.PhaseAccepted):
		return true, false, nil
	case current.Head.Status == providerexecutor.StatusFailed &&
		current.Head.Phase == providerexecutor.PhaseFailed:
		return true, true, nil
	default:
		return false, false, nil
	}
}

func loadResourceFreeTeardownReplayTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	record OperationRecord,
) (bool, error) {
	var existingAuthority, existingDigest string
	var existingRevision sql.NullInt64
	var existingTombstone, existingRelease bool
	err := tx.QueryRowContext(ctx, `
		SELECT terminalization.authority,
		       terminalization.resolution_revision,
		       COALESCE(terminalization.decision_digest, ''),
		       EXISTS (
		           SELECT 1
		           FROM servers AS server
		           WHERE server.tenant_id = terminalization.tenant_id
		             AND server.id = terminalization.server_id
		             AND server.lease_id = terminalization.lease_id
		             AND server.generation =
		                 terminalization.server_generation
		             AND server.desired_state = 'absent'
		             AND server.lifecycle_state = 'decommissioned'
		             AND server.decommissioned_at IS NOT NULL
		       ),
		       EXISTS (
		           SELECT 1
		           FROM servers AS server
		           JOIN managed_runtime_capacity_release_facts AS release
		             ON release.tenant_id = terminalization.tenant_id
		            AND release.lease_id = terminalization.lease_id
		            AND release.resource_generation_id =
		                terminalization.resource_generation_id
		            AND release.server_id = terminalization.server_id
		            AND release.server_generation =
		                terminalization.server_generation
		            AND release.release_operation_id =
		                terminalization.operation_id
		            AND release.release_authority =
		                'resource_free_teardown'
		            AND release.receipt_sequence =
		                terminalization.head_sequence
		            AND release.receipt_digest =
		                terminalization.head_receipt_digest
		           WHERE server.tenant_id = terminalization.tenant_id
		             AND server.id = terminalization.server_id
		             AND server.lease_id = terminalization.lease_id
		             AND server.generation =
		                 terminalization.server_generation
		             AND server.desired_state = 'absent'
		             AND server.lifecycle_state = 'decommissioned'
		             AND server.decommissioned_at IS NOT NULL
		       )
		FROM provider_operation_resource_free_terminalizations AS terminalization
		WHERE terminalization.tenant_id = $1
		  AND terminalization.operation_id = $2
	`, command.TenantID, command.OperationID).Scan(
		&existingAuthority,
		&existingRevision,
		&existingDigest,
		&existingTombstone,
		&existingRelease,
	)
	if err == nil {
		if existingTombstone && existingRelease {
			return true, nil
		}
		if existingTombstone {
			// A customer substrate guest commits its terminalization without a
			// release fact; its exact guest custody completes the replay.
			custody, custodyErr := loadDecommissionReleaseCustodyTx(ctx, tx, record)
			if custodyErr != nil {
				return false, custodyErr
			}
			if custody == decommissionReleaseCustomerSubstrate {
				return true, nil
			}
		}
		return false, fmt.Errorf(
			"%w: resource-free teardown fact lacks its exact RuntimeServer tombstone and release custody",
			ErrLedgerConflict,
		)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("providercontrol: load resource-free teardown fact: %w", err)
	}
	return false, nil
}

func admitResourceFreeTeardownServerHead(head receiptRuntimeServerHead) error {
	switch serverregistry.LifecycleState(head.LifecycleState) {
	case serverregistry.LifecyclePlanned,
		serverregistry.LifecycleProvisioning,
		serverregistry.LifecycleFailed,
		serverregistry.LifecycleDecommissioning:
		return nil
	default:
		return fmt.Errorf(
			"%w: resource-free teardown cannot tombstone server lifecycle %q",
			ErrLeaseFence,
			head.LifecycleState,
		)
	}
}

func proveResourceFreeTeardownAuthorityTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) (resourceFreeTeardownAuthority, bool, error) {
	authority := resourceFreeTeardownAuthority{name: resourceFreeNoDispatchAuthority}
	decisionErr := tx.QueryRowContext(ctx, `
			SELECT decision.resolution_revision, decision.decision_digest
			FROM provider_provision_resolution_decisions AS decision
			WHERE decision.tenant_id = $1
			  AND decision.operation_id = $2
			  AND decision.expected_head_sequence = $3
			  AND decision.expected_head_receipt_digest = $4
			  AND decision.outcome = 'no_candidate_observed'
			ORDER BY decision.resolution_revision DESC
			LIMIT 1
		`, command.TenantID, command.OperationID,
		int64(head.Sequence), head.ReceiptDigest).Scan( // #nosec G115 -- FinalizeResourceFreeTeardown validates the sealed receipt.
		&authority.resolutionRevision,
		&authority.decisionDigest,
	)
	if decisionErr == nil {
		authority.name = resourceFreeNoCandidateAuthority
		if err := requireNoCandidateClaimQuiescenceTx(ctx, tx, command, head); err != nil {
			return resourceFreeTeardownAuthority{}, false, err
		}
	} else if !errors.Is(decisionErr, sql.ErrNoRows) {
		return resourceFreeTeardownAuthority{}, false,
			fmt.Errorf("providercontrol: load no-candidate teardown authority: %w", decisionErr)
	} else {
		noDispatchCustody, err := proveNoDispatchTeardownAuthorityTx(ctx, tx, command)
		if err != nil || !noDispatchCustody {
			return resourceFreeTeardownAuthority{}, noDispatchCustody, err
		}
	}
	return authority, true, nil
}
