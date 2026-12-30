package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

type failedAMOResourceFreeTeardownContext struct {
	terminalGeneration    int64
	projectionRecord      OperationRecord
	serverHead            receiptRuntimeServerHead
	projector             *postgresProviderReceiptRuntimeProjector
	alreadyDecommissioned bool
}

type failedAMOResourceFreeTeardownProof struct {
	resolutionRevision int64
	decisionDigest     string
}

func (l *PostgresLedger) prepareFailedAMOResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
) (failedAMOResourceFreeTeardownContext, error) {
	if err := lockProviderResourceGenerationTx(ctx, tx, current.Command); err != nil {
		return failedAMOResourceFreeTeardownContext{}, err
	}
	leaseHead, err := loadReceiptRuntimeLeaseHeadTx(ctx, tx, current.Command)
	if err != nil {
		return failedAMOResourceFreeTeardownContext{}, err
	}
	serverHead, err := loadReceiptRuntimeServerHeadTx(ctx, tx, current.Command.RuntimeServerID)
	if err != nil {
		return failedAMOResourceFreeTeardownContext{}, err
	}
	if serverHead.LeaseID != current.Command.LeaseID ||
		!strings.EqualFold(
			strings.TrimSpace(serverHead.ProviderRef),
			strings.TrimSpace(current.Command.ProviderID),
		) {
		return failedAMOResourceFreeTeardownContext{}, fmt.Errorf(
			"%w: failed AMO settlement lost runtime server custody",
			ErrLeaseFence,
		)
	}
	teardownRequested := leaseHead.CancelledAt != nil ||
		leaseHead.DesiredState == string(serverregistry.DesiredAbsent) ||
		serverHead.DesiredState == string(serverregistry.DesiredAbsent) ||
		serverHead.LifecycleState == string(serverregistry.LifecycleDecommissioning)
	if !teardownRequested {
		return failedAMOResourceFreeTeardownContext{}, fmt.Errorf(
			"%w: failed AMO settlement requires exact teardown intent",
			ErrLeaseFence,
		)
	}
	terminalGeneration, err := resourceFreeTeardownServerGeneration(
		current.RuntimeServerGeneration,
		serverHead.Generation,
		teardownRequested,
	)
	if err != nil {
		return failedAMOResourceFreeTeardownContext{}, err
	}
	projector, ok := l.runtimeProjection.(*postgresProviderReceiptRuntimeProjector)
	if !ok || projector == nil || projector.servers == nil {
		return failedAMOResourceFreeTeardownContext{}, fmt.Errorf(
			"%w: resource-free RuntimeServer projection is not configured",
			ErrInvalidRequest,
		)
	}
	if err := requireResourceFreeGenerationQuiescenceTx(ctx, tx, current.Command); err != nil {
		return failedAMOResourceFreeTeardownContext{}, err
	}
	alreadyDecommissioned, err := admitFailedAMOResourceFreeServerHead(serverHead)
	if err != nil {
		return failedAMOResourceFreeTeardownContext{}, err
	}
	projectionRecord := current
	projectionRecord.RuntimeServerGeneration = terminalGeneration
	return failedAMOResourceFreeTeardownContext{
		terminalGeneration:    terminalGeneration,
		projectionRecord:      projectionRecord,
		serverHead:            serverHead,
		projector:             projector,
		alreadyDecommissioned: alreadyDecommissioned,
	}, nil
}

func admitFailedAMOResourceFreeServerHead(head receiptRuntimeServerHead) (bool, error) {
	switch serverregistry.LifecycleState(head.LifecycleState) {
	case serverregistry.LifecyclePlanned,
		serverregistry.LifecycleProvisioning,
		serverregistry.LifecycleFailed,
		serverregistry.LifecycleDecommissioning:
		return false, nil
	case serverregistry.LifecycleDecommissioned:
		if head.DesiredState != string(serverregistry.DesiredAbsent) || head.DecommissionedAt == nil {
			return false, fmt.Errorf(
				"%w: failed AMO settlement requires an exact server tombstone",
				ErrLeaseFence,
			)
		}
		return true, nil
	default:
		return false, fmt.Errorf(
			"%w: failed AMO settlement cannot tombstone server lifecycle %q",
			ErrLeaseFence,
			head.LifecycleState,
		)
	}
}

func proveFailedAMOResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	decision ProvisionResolutionDecision,
) (failedAMOResourceFreeTeardownProof, error) {
	var proof failedAMOResourceFreeTeardownProof
	var guardSequence int64
	var guardDigest string
	if err := tx.QueryRowContext(ctx, `
		SELECT decision.resolution_revision, decision.decision_digest,
		       observation.head_sequence, observation.head_receipt_digest
		FROM provider_provision_resolution_decisions AS decision
		JOIN provider_provision_discovery_observations AS observation
		  ON observation.tenant_id = decision.tenant_id
		 AND observation.operation_id = decision.operation_id
		 AND observation.observation_id = decision.observation_id
		 AND observation.snapshot_digest = decision.observation_snapshot_digest
		JOIN provider_provision_dispatch_guards AS dispatch_guard
		  ON dispatch_guard.tenant_id = observation.tenant_id
		 AND dispatch_guard.operation_id = observation.operation_id
		 AND dispatch_guard.head_sequence = observation.head_sequence
		 AND dispatch_guard.head_receipt_digest = observation.head_receipt_digest
		WHERE decision.tenant_id = $1
		  AND decision.operation_id = $2
		  AND decision.resolution_revision = $3
		  AND decision.decision_digest = $4
		  AND decision.expected_head_sequence = $5
		  AND decision.expected_head_receipt_digest = $6
		  AND decision.outcome = 'no_candidate_observed'
		  AND observation.candidate_count = 0
		  AND dispatch_guard.dispatch_mode = 'at_most_once_dispatch_manual_reconcile'
		  AND dispatch_guard.guard_origin = 'first_claim'
	`, current.Command.TenantID, current.Command.OperationID,
		int64(decision.ResolutionRevision), decision.DecisionDigest, // #nosec G115 -- the decision is derived from a bounded resolution request.
		int64(current.Head.Sequence), current.Head.ReceiptDigest).Scan( // #nosec G115 -- loadProvisionResolutionContextTx validates the stored receipt.
		&proof.resolutionRevision,
		&proof.decisionDigest,
		&guardSequence,
		&guardDigest,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return failedAMOResourceFreeTeardownProof{}, ErrProvisionResolutionConflict
		}
		return failedAMOResourceFreeTeardownProof{}, fmt.Errorf(
			"providercontrol: prove failed AMO zero-candidate settlement: %w",
			err,
		)
	}
	if !isImmediateJSONSafeSuccessor(guardSequence, current.Head.Sequence) ||
		current.Head.PreviousReceiptDigest != guardDigest {
		return failedAMOResourceFreeTeardownProof{}, ErrProvisionResolutionConflict
	}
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
	`, current.Command.TenantID, current.Command.OperationID,
		guardSequence, guardDigest).Scan(&liveClaim); err != nil {
		return failedAMOResourceFreeTeardownProof{}, fmt.Errorf(
			"providercontrol: inspect failed AMO claim quiescence: %w",
			err,
		)
	} else if liveClaim {
		return failedAMOResourceFreeTeardownProof{}, fmt.Errorf(
			"%w: failed AMO decision still has a live claim",
			ErrLeaseFence,
		)
	}
	return proof, nil
}

func persistFailedAMOResourceFreeTerminalizationTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	terminalGeneration int64,
	proof failedAMOResourceFreeTeardownProof,
) (time.Time, error) {
	if err := lockManagedRuntimeCapacityReservationTx(
		ctx,
		tx,
		current.Command.TenantID,
		current.Command.LeaseID,
		current.Command.ResourceGenerationID,
	); err != nil {
		return time.Time{}, err
	}

	var terminalizedAt time.Time
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO provider_operation_resource_free_terminalizations (
			tenant_id, operation_id, lease_id, lease_revision,
			server_id, server_generation, resource_generation_id,
			head_sequence, head_receipt_digest, authority,
			resolution_revision, decision_digest, terminalized_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7::uuid,$8,$9,
			'no_candidate_observed',$10,$11,clock_timestamp()
		)
		RETURNING terminalized_at
	`, current.Command.TenantID, current.Command.OperationID,
		current.Command.LeaseID, int64(current.Command.LeaseRevision), // #nosec G115 -- loadProvisionResolutionContextTx validates the sealed command.
		current.Command.RuntimeServerID, terminalGeneration,
		current.Command.ResourceGenerationID, int64(current.Head.Sequence), // #nosec G115 -- loadProvisionResolutionContextTx validates the stored receipt.
		current.Head.ReceiptDigest, proof.resolutionRevision, proof.decisionDigest).Scan(
		&terminalizedAt,
	); err != nil {
		return time.Time{}, fmt.Errorf(
			"providercontrol: persist failed AMO terminalization: %w",
			err,
		)
	}
	return terminalizedAt.UTC(), nil
}

func projectFailedAMOResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	current OperationRecord,
	prepared failedAMOResourceFreeTeardownContext,
	terminalizedAt time.Time,
) error {
	serverHead := prepared.serverHead
	if !prepared.alreadyDecommissioned &&
		serverHead.LifecycleState != string(serverregistry.LifecycleDecommissioning) {
		decommissioning, err := prepared.projector.servers.ApplyServerEventTx(
			ctx,
			tx,
			resourceFreeTeardownServerEvent(
				prepared.projectionRecord,
				serverHead,
				string(serverregistry.LifecycleDecommissioning),
				"provider_no_candidate",
				nil,
				terminalizedAt,
			),
		)
		if err != nil {
			return fmt.Errorf(
				"providercontrol: project failed AMO decommissioning: %w",
				err,
			)
		}
		if decommissioning == nil || !decommissioning.Applied ||
			decommissioning.Server == nil {
			return fmt.Errorf(
				"%w: failed AMO decommissioning projection was not applied",
				ErrLedgerConflict,
			)
		}
		serverHead.Revision = decommissioning.Server.Revision
		serverHead.Generation = decommissioning.Server.Generation
		serverHead.LifecycleState = decommissioning.Server.LifecycleState
		serverHead.DesiredState = decommissioning.Server.DesiredState
	}
	if !prepared.alreadyDecommissioned {
		decommissionedAt := terminalizedAt
		decommissioned, err := prepared.projector.servers.ApplyServerEventTx(
			ctx,
			tx,
			resourceFreeTeardownServerEvent(
				prepared.projectionRecord,
				serverHead,
				string(serverregistry.LifecycleDecommissioned),
				"provider_no_candidate",
				&decommissionedAt,
				terminalizedAt,
			),
		)
		if err != nil {
			return fmt.Errorf(
				"providercontrol: project failed AMO tombstone: %w",
				err,
			)
		}
		if decommissioned == nil || !decommissioned.Applied ||
			decommissioned.Server == nil ||
			decommissioned.Server.LifecycleState != string(serverregistry.LifecycleDecommissioned) {
			return fmt.Errorf(
				"%w: failed AMO tombstone projection was not applied",
				ErrLedgerConflict,
			)
		}
	}
	if err := insertManagedRuntimeCapacityReleaseTx(
		ctx,
		tx,
		managedRuntimeCapacityReleaseFact{
			TenantID: current.Command.TenantID, LeaseID: current.Command.LeaseID,
			ResourceGenerationID: current.Command.ResourceGenerationID,
			ServerID:             current.Command.RuntimeServerID,
			ServerGeneration:     prepared.terminalGeneration,
			OperationID:          current.Command.OperationID,
			Authority:            resourceFreeCapacityReleaseAuthority,
			ReceiptSequence:      current.Head.Sequence,
			ReceiptDigest:        current.Head.ReceiptDigest,
			ReleasedAt:           terminalizedAt,
		},
	); err != nil {
		return err
	}
	return nil
}

func isImmediateJSONSafeSuccessor(previous int64, next uint64) bool {
	if previous <= 0 || next > providerexecutor.MaxJSONSafeInteger {
		return false
	}
	// #nosec G115 -- previous is checked positive and next's JSON-safe bound is below MaxInt64.
	return uint64(previous)+1 == next
}

func resourceFreeTeardownServerEvent(
	record OperationRecord,
	head receiptRuntimeServerHead,
	lifecycle string,
	reason string,
	decommissionedAt *time.Time,
	observedAt time.Time,
) controlplane.ServerEvent {
	stage := lifecycle
	return controlplane.ServerEvent{
		TenantID: record.Command.TenantID, ServerID: record.Command.RuntimeServerID,
		ExpectedRevision: head.Revision, Generation: head.Generation,
		Authority:    controlplane.ServerEventAuthorityControlPlane,
		Source:       providerResourceFreeTeardownSource,
		SourceID:     record.Command.OperationID + ":" + stage,
		ObservedAt:   observedAt,
		ClearOutcome: true, OutcomeResetReason: "provider_resources_absent",
		Runtime: controlplane.ServerRuntime{
			LifecycleState:      lifecycle,
			LifecycleReasonCode: reason,
			DesiredState:        string(serverregistry.DesiredAbsent),
			DecommissionedAt:    decommissionedAt,
		},
		Evidence: map[string]any{
			"operation_id":            record.Command.OperationID,
			"operation":               string(record.Command.Operation),
			"head_sequence":           record.Head.Sequence,
			"head_receipt_digest":     record.Head.ReceiptDigest,
			"lease_id":                record.Command.LeaseID,
			"lease_revision":          record.Command.LeaseRevision,
			"resource_generation_id":  record.Command.ResourceGenerationID,
			"provider_resource_state": "absent",
		},
	}
}
