package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// proveSubstrateGuestAbsenceAuthorityTx finds the authority that closes a
// failed customer-substrate provision: a definitive Proxmox absence
// observation of its exact reserved guest, recorded under an operation of the
// same lease and resource generation after the failure. A failed provision
// alone proves nothing, because the adapter may have started creating that
// guest. Without the observation the teardown is not admitted yet. The insert
// validator of migration 190 re-proves the same set.
func proveSubstrateGuestAbsenceAuthorityTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) (resourceFreeTeardownAuthority, bool, error) {
	authority := resourceFreeTeardownAuthority{name: resourceFreeSubstrateGuestAbsentAuthority}
	err := tx.QueryRowContext(ctx, `
		SELECT observation.evidence_ref
		FROM provider_operations AS operation
		JOIN substrate_guest_leases AS guest
		  ON guest.tenant_id = operation.tenant_id
		 AND guest.lease_id = operation.lease_id
		 AND guest.operation_id = operation.operation_id
		 AND guest.resource_generation_id::text =
		     operation.command_json #>> '{command,resource_generation_id}'
		 AND guest.server_id = operation.command_json #>> '{command,runtime_server_id}'
		JOIN provider_operation_receipts AS failed_receipt
		  ON failed_receipt.tenant_id = operation.tenant_id
		 AND failed_receipt.operation_id = operation.operation_id
		 AND failed_receipt.sequence = operation.head_sequence
		 AND failed_receipt.receipt_digest = operation.head_receipt_digest
		JOIN provider_operations AS observer
		  ON observer.tenant_id = operation.tenant_id
		 AND observer.lease_id = operation.lease_id
		 AND observer.command_json #>> '{command,resource_generation_id}' =
		     operation.command_json #>> '{command,resource_generation_id}'
		JOIN provider_absence_observations AS observation
		  ON observation.tenant_id = observer.tenant_id
		 AND observation.operation_id = observer.operation_id
		WHERE operation.tenant_id = $1
		  AND operation.operation_id = $2
		  AND operation.head_sequence = $3
		  AND operation.head_receipt_digest = $4
		  AND operation.status = 'failed'
		  AND operation.phase = 'failed'
		  AND observation.provider_id = 'proxmox'
		  AND observation.observation = 'absent'
		  AND observation.source = 'provider_api'
		  AND observation.binding_id = 'guest-' || guest.resource_generation_id::text
		  AND observation.native_ref_hash = 'sha256:' || encode(
		      sha256(convert_to(guest.substrate_server_id || '/' || guest.guest_id::text, 'UTF8')),
		      'hex'
		  )
		  AND observation.document_json @> jsonb_build_array(jsonb_build_array(
		      'authoritative_list_absent',
		      guest.substrate_server_id || '/' || guest.guest_id::text
		  ))
		  AND observation.collected_at > failed_receipt.issued_at
		ORDER BY observation.collected_at, observation.evidence_ref
		LIMIT 1
	`, command.TenantID, command.OperationID,
		int64(head.Sequence), head.ReceiptDigest).Scan( // #nosec G115 -- FinalizeResourceFreeTeardown validates the sealed receipt.
		&authority.absenceEvidenceRef,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return resourceFreeTeardownAuthority{}, false, nil
	}
	if err != nil {
		return resourceFreeTeardownAuthority{}, false,
			fmt.Errorf("providercontrol: load substrate guest absence authority: %w", err)
	}
	var liveClaim bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM provider_operation_execution_claims AS claim
			WHERE claim.tenant_id = $1
			  AND claim.operation_id = $2
			  AND claim.state = 'active'
			  AND claim.lease_expires_at > clock_timestamp()
		)
	`, command.TenantID, command.OperationID).Scan(&liveClaim); err != nil {
		return resourceFreeTeardownAuthority{}, false,
			fmt.Errorf("providercontrol: inspect substrate guest absence claim quiescence: %w", err)
	}
	if liveClaim {
		// Not quiescent yet; a later cycle re-proves the authority.
		return resourceFreeTeardownAuthority{}, false, nil
	}
	return authority, true, nil
}

func requireNoCandidateClaimQuiescenceTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) error {
	var liveClaim bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM provider_operation_execution_claims AS claim
			WHERE claim.tenant_id = $1
			  AND claim.operation_id = $2
			  AND claim.head_sequence = $3
			  AND claim.head_receipt_digest = $4
			  AND claim.state = 'active'
			  AND claim.lease_expires_at > clock_timestamp()
		)
	`, command.TenantID, command.OperationID,
		int64(head.Sequence), head.ReceiptDigest).Scan(&liveClaim); err != nil { // #nosec G115 -- FinalizeResourceFreeTeardown validates the sealed receipt.
		return fmt.Errorf("providercontrol: inspect no-candidate claim quiescence: %w", err)
	}
	if liveClaim {
		return fmt.Errorf("%w: no-candidate decision still has a live claim", ErrLeaseFence)
	}
	return nil
}

func proveNoDispatchTeardownAuthorityTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) (bool, error) {
	var noDispatchCustody bool
	if err := tx.QueryRowContext(ctx, `
		SELECT
			NOT EXISTS (
				SELECT 1 FROM provider_operation_execution_claims AS claim
				WHERE claim.tenant_id = $1 AND claim.operation_id = $2
				  AND claim.claim_access = 'side_effecting'
			)
			AND NOT EXISTS (
				SELECT 1 FROM provider_provision_dispatch_guards AS dispatch_guard
				WHERE dispatch_guard.tenant_id = $1 AND dispatch_guard.operation_id = $2
			)
			AND NOT EXISTS (
				SELECT 1 FROM provider_operation_resources AS resource
				WHERE resource.tenant_id = $1 AND resource.operation_id = $2
			)
			AND NOT EXISTS (
				SELECT 1 FROM server_provider_resource_bindings AS binding
				WHERE binding.tenant_id = $1
				  AND binding.lease_id = $3
				  AND binding.resource_generation_id = $4::uuid
			)
			AND NOT EXISTS (
				SELECT 1 FROM provider_provision_resolution_decisions AS decision
				WHERE decision.tenant_id = $1 AND decision.operation_id = $2
			)
	`, command.TenantID, command.OperationID,
		command.LeaseID, command.ResourceGenerationID).Scan(&noDispatchCustody); err != nil {
		return false, fmt.Errorf("providercontrol: prove no-dispatch teardown authority: %w", err)
	}
	return noDispatchCustody, nil
}

func persistResourceFreeTerminalizationTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	terminalGeneration int64,
	authority resourceFreeTeardownAuthority,
) (time.Time, error) {
	var terminalizedAt time.Time
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO provider_operation_resource_free_terminalizations (
			tenant_id, operation_id, lease_id, lease_revision,
			server_id, server_generation, resource_generation_id,
			head_sequence, head_receipt_digest, authority,
			resolution_revision, decision_digest, absence_evidence_ref, terminalized_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7::uuid,$8,$9,$10,$11,$12,$13,clock_timestamp()
		)
		RETURNING terminalized_at
	`, command.TenantID, command.OperationID, command.LeaseID,
		int64(command.LeaseRevision), command.RuntimeServerID, // #nosec G115 -- FinalizeResourceFreeTeardown validates the sealed command.
		terminalGeneration, command.ResourceGenerationID,
		int64(head.Sequence), head.ReceiptDigest, authority.name, // #nosec G115 -- FinalizeResourceFreeTeardown validates the sealed receipt.
		authority.resolutionRevision, authority.decisionDigest,
		authority.absenceEvidenceRef).Scan(&terminalizedAt); err != nil {
		return time.Time{}, fmt.Errorf("providercontrol: persist resource-free teardown fact: %w", err)
	}
	return terminalizedAt.UTC(), nil
}

func projectResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	projectionRecord OperationRecord,
	serverHead receiptRuntimeServerHead,
	projector *postgresProviderReceiptRuntimeProjector,
	authority string,
	custody decommissionReleaseCustody,
	terminalizedAt time.Time,
) error {
	reason := "provider_dispatch_not_started"
	switch authority {
	case resourceFreeNoCandidateAuthority:
		reason = "provider_no_candidate"
	case resourceFreeSubstrateGuestAbsentAuthority:
		reason = "provider_guest_absent"
	}
	if serverHead.LifecycleState != string(serverregistry.LifecycleDecommissioning) {
		decommissioning, err := projector.servers.ApplyServerEventTx(
			ctx,
			tx,
			resourceFreeTeardownServerEvent(
				projectionRecord,
				serverHead,
				string(serverregistry.LifecycleDecommissioning),
				reason,
				nil,
				terminalizedAt,
			),
		)
		if err != nil {
			return fmt.Errorf("providercontrol: project resource-free decommissioning: %w", err)
		}
		if decommissioning == nil || !decommissioning.Applied || decommissioning.Server == nil {
			return fmt.Errorf("%w: resource-free decommissioning projection was not applied", ErrLedgerConflict)
		}
		serverHead.Revision = decommissioning.Server.Revision
		serverHead.Generation = decommissioning.Server.Generation
		serverHead.LifecycleState = decommissioning.Server.LifecycleState
		serverHead.DesiredState = decommissioning.Server.DesiredState
	}
	decommissionedAt := terminalizedAt
	decommissioned, err := projector.servers.ApplyServerEventTx(
		ctx,
		tx,
		resourceFreeTeardownServerEvent(
			projectionRecord,
			serverHead,
			string(serverregistry.LifecycleDecommissioned),
			reason,
			&decommissionedAt,
			terminalizedAt,
		),
	)
	if err != nil {
		return fmt.Errorf("providercontrol: project resource-free tombstone: %w", err)
	}
	if decommissioned == nil || !decommissioned.Applied || decommissioned.Server == nil ||
		decommissioned.Server.LifecycleState != string(serverregistry.LifecycleDecommissioned) {
		return fmt.Errorf("%w: resource-free tombstone projection was not applied", ErrLedgerConflict)
	}
	switch custody {
	case decommissionReleaseCustomerSubstrate:
		// Nothing was reserved, so nothing is released (migration 189).
		return nil
	case decommissionReleaseManagedCapacity:
	default:
		return fmt.Errorf("%w: resource-free teardown has no release custody", ErrLeaseFence)
	}
	return insertManagedRuntimeCapacityReleaseTx(
		ctx,
		tx,
		managedRuntimeCapacityReleaseFact{
			TenantID: command.TenantID, LeaseID: command.LeaseID,
			ResourceGenerationID: command.ResourceGenerationID,
			ServerID:             command.RuntimeServerID,
			ServerGeneration:     projectionRecord.RuntimeServerGeneration,
			OperationID:          command.OperationID,
			Authority:            resourceFreeCapacityReleaseAuthority,
			ReceiptSequence:      head.Sequence,
			ReceiptDigest:        head.ReceiptDigest,
			ReleasedAt:           terminalizedAt,
		},
	)
}

// finalizeFailedAMOResourceFreeTeardownTx settles only an exact terminal AMO
// failure whose provider absence was certified by the decision inserted in the
// same transaction. A failed receipt alone never proves absence.
func (l *PostgresLedger) finalizeFailedAMOResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	decision ProvisionResolutionDecision,
) (bool, error) {
	if l == nil || tx == nil || !isTerminalHandleFreeAMOProvisionHead(current) ||
		decision.TenantID != current.Command.TenantID ||
		decision.OperationID != current.Command.OperationID ||
		decision.ExpectedHeadSequence != current.Head.Sequence ||
		decision.ExpectedHeadReceiptDigest != current.Head.ReceiptDigest ||
		decision.Outcome != ProvisionResolutionNoCandidateObserved {
		return false, ErrProvisionResolutionConflict
	}
	prepared, err := l.prepareFailedAMOResourceFreeTeardownTx(ctx, tx, current)
	if err != nil {
		return false, err
	}
	proof, err := proveFailedAMOResourceFreeTeardownTx(ctx, tx, current, decision)
	if err != nil {
		return false, err
	}
	terminalizedAt, err := persistFailedAMOResourceFreeTerminalizationTx(
		ctx, tx, current, prepared.terminalGeneration, proof,
	)
	if err != nil {
		return false, err
	}
	if err := projectFailedAMOResourceFreeTeardownTx(ctx, tx, current, prepared, terminalizedAt); err != nil {
		return false, err
	}
	return true, nil
}
