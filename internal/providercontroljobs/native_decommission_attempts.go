package providercontroljobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/jobs"
	providerexecutor "github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// loadNativeDecommissionFailedAttemptsTx counts the terminally failed
// decommission operations already recorded for this generation: all of them,
// which numbers the next attempt's key, and those that failed inside
// nativeDecommissionAttemptWindow, which are charged against the budget.
//
// Only failed operations count. A pending or succeeded operation must still
// replay onto its own key, so it must not shift the attempt number out from
// under an operation that is mid-flight.
//
// It also reads what an owner needs once the budget is spent: the provider
// reason of the newest failure, the time the budget re-arms (the
// maxNativeDecommissionAttempts-th newest charged failure leaving the window)
// and the time it would re-arm if the next attempt failed too.
func loadNativeDecommissionFailedAttemptsTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	leaseID string,
	resourceGeneration string,
) (nativeDecommissionAttemptBudget, error) {
	base := nativeDecommissionBaseIdempotencyKey(leaseID, resourceGeneration)
	var budget nativeDecommissionAttemptBudget
	var rearmBasis, rearmBasisAfterNext, lastFailedAt sql.NullTime
	var lastCharged sql.NullBool
	if err := tx.QueryRowContext(ctx, `
		WITH failed AS (
		    SELECT operation.updated_at,
		           COALESCE(receipt.receipt_json #>> '{reason,code}', '') AS reason_code,
		           operation.updated_at > now() - make_interval(secs => $4) AS charged
		    FROM provider_operations AS operation
		    LEFT JOIN provider_operation_receipts AS receipt
		      ON receipt.tenant_id = operation.tenant_id
		     AND receipt.operation_id = operation.operation_id
		     AND receipt.sequence = operation.head_sequence
		    WHERE operation.tenant_id = $1
		      AND operation.lease_id = $2
		      AND operation.operation = 'decommission'
		      AND operation.status = 'failed'
		      AND (operation.idempotency_key = $3 OR operation.idempotency_key LIKE $3 || ':retry-%')
		)
		SELECT count(*),
		       count(*) FILTER (WHERE charged),
		       COALESCE((SELECT reason_code FROM failed ORDER BY updated_at DESC LIMIT 1), ''),
		       (SELECT updated_at FROM failed ORDER BY updated_at DESC LIMIT 1),
		       (SELECT charged FROM failed ORDER BY updated_at DESC LIMIT 1),
		       (SELECT updated_at FROM failed WHERE charged ORDER BY updated_at DESC OFFSET GREATEST($5::int - 1, 0) LIMIT 1),
		       (SELECT updated_at FROM failed WHERE charged ORDER BY updated_at DESC OFFSET GREATEST($5::int - 2, 0) LIMIT 1)
		FROM failed
	`, tenantID, leaseID, base, nativeDecommissionAttemptWindow.Seconds(), maxNativeDecommissionAttempts).Scan(
		&budget.Total, &budget.Recent, &budget.LastReasonCode, &lastFailedAt, &lastCharged,
		&rearmBasis, &rearmBasisAfterNext,
	); err != nil {
		return nativeDecommissionAttemptBudget{}, fmt.Errorf("providercontroljobs: count native decommission attempts: %w", err)
	}
	if lastFailedAt.Valid {
		budget.LastFailedAt = lastFailedAt.Time.UTC()
	}
	budget.LastCharged = lastCharged.Valid && lastCharged.Bool
	if rearmBasis.Valid {
		budget.RearmsAt = rearmBasis.Time.Add(nativeDecommissionAttemptWindow).UTC()
	}
	if rearmBasisAfterNext.Valid {
		budget.RearmBasisAfterNextFailure = rearmBasisAfterNext.Time.UTC()
	}
	return budget, nil
}

// nativeDecommissionAttemptBudget is one generation's failed decommission
// history as loadNativeDecommissionFailedAttemptsTx reads it.
type nativeDecommissionAttemptBudget struct {
	Total, Recent  int
	LastReasonCode string
	// LastFailedAt and LastCharged describe the newest failure.
	LastFailedAt time.Time
	LastCharged  bool
	// RearmsAt is set once Recent reaches the budget.
	RearmsAt time.Time
	// RearmBasisAfterNextFailure is the charged failure whose expiry re-arms
	// the budget if the attempt about to start fails as well.
	RearmBasisAfterNextFailure time.Time
}

// nativeDecommissionTerminal reports the one outcome that proves provider
// absence: a succeeded decommission whose head is absent.
func nativeDecommissionTerminal(record providercontrol.OperationRecord) bool {
	return record.Command.Operation == providerexecutor.OperationDecommission &&
		record.Head.Status == providerexecutor.StatusSucceeded &&
		record.Head.Phase == providerexecutor.PhaseAbsent
}

// nativeDecommissionTerminallyFailed reports a decommission that has stopped
// for good without proving absence.
//
// This distinction is the difference between a job that ends and a job that
// runs forever. Success is not the only terminal state, but it was the only one
// treated as terminal, so a failed decommission fell through to "not yet
// converged", the caller returned a JobWaitError, and the retry re-entered
// Start with the same at-most-once idempotency key, which returned the same
// failed record. Observed in production on 2026-07-26: destroy job
// job-1785067836867531686 polled waiting_provider_decommission every five
// seconds against op_fc6df3a12e69cefdb69ef175aeab36ca, already failed/failed,
// and blocked every other stack execution behind it with
// waiting_stack_execution.
func nativeDecommissionTerminallyFailed(record providercontrol.OperationRecord) bool {
	return record.Command.Operation == providerexecutor.OperationDecommission &&
		record.Head.Status == providerexecutor.StatusFailed
}

func (d *NativeDecommissioner) loadTerminalProof(
	ctx context.Context,
	candidate nativeDecommissionCandidate,
) (jobs.ManagedLeaseDecommissionProof, bool, error) {
	tenantID := strings.TrimSpace(candidate.TenantID)
	if tenantID == "" {
		return jobs.ManagedLeaseDecommissionProof{}, false, fmt.Errorf("%w: terminal candidate lost tenant identity", errNativeDecommissionCustody)
	}
	tx, err := d.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return jobs.ManagedLeaseDecommissionProof{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return jobs.ManagedLeaseDecommissionProof{}, false, err
	}
	substrate, err := loadNativeTerminalCustodyTx(ctx, tx, tenantID, candidate)
	if err != nil {
		return jobs.ManagedLeaseDecommissionProof{}, false, err
	}
	var operationID, receiptDigest, releaseAuthority string
	var receiptSequence uint64
	var releasedAt time.Time
	resourceFreeSubstrate := substrate && candidate.ResourceFree
	if resourceFreeSubstrate {
		// A substrate provision that ended without any bound resource is closed
		// by resource-free teardown. Migration 189 commits its terminalization
		// with the RuntimeServer tombstone and the exact guest custody of this
		// provision instead of a capacity release; the proof reads that same set
		// back. Without one, a succeeded absent decommission below still proves.
		err = tx.QueryRowContext(ctx, `
			SELECT terminalization.operation_id,
			       terminalization.head_sequence,
			       terminalization.head_receipt_digest,
			       terminalization.terminalized_at
			FROM provider_operation_resource_free_terminalizations AS terminalization
			JOIN substrate_guest_leases AS guest
			  ON guest.tenant_id = terminalization.tenant_id
			 AND guest.lease_id = terminalization.lease_id
			 AND guest.server_id = terminalization.server_id
			 AND guest.resource_generation_id = terminalization.resource_generation_id
			 AND guest.operation_id = terminalization.operation_id
			JOIN servers AS server
			  ON server.tenant_id = terminalization.tenant_id
			 AND server.id = terminalization.server_id
			 AND server.lease_id = terminalization.lease_id
			 AND server.generation = terminalization.server_generation
			WHERE terminalization.tenant_id = $1
			  AND terminalization.lease_id = $2
			  AND terminalization.resource_generation_id = $3::uuid
			  AND terminalization.server_id = $4
			  AND server.desired_state = 'absent'
			  AND server.lifecycle_state = 'decommissioned'
			  AND server.decommissioned_at IS NOT NULL
		`, tenantID, candidate.LeaseID, candidate.ResourceGeneration, candidate.ServerID).Scan(
			&operationID, &receiptSequence, &receiptDigest, &releasedAt,
		)
	}
	if substrate && (!resourceFreeSubstrate || errors.Is(err, sql.ErrNoRows)) {
		// Customer-owned hypervisor guests hold no managed-runtime capacity, so
		// nothing is released. The proof is the succeeded absent receipt of a
		// decommission on this lease and generation, the RuntimeServer
		// tombstone it projected, and the exact guest custody row.
		err = tx.QueryRowContext(ctx, `
			SELECT operation.operation_id,
			       receipt.sequence,
			       receipt.receipt_digest,
			       receipt.issued_at
			FROM provider_operations AS operation
			JOIN provider_operation_receipts AS receipt
			  ON receipt.tenant_id = operation.tenant_id
			 AND receipt.operation_id = operation.operation_id
			 AND receipt.sequence = operation.head_sequence
			 AND receipt.receipt_digest = operation.head_receipt_digest
			JOIN substrate_guest_leases AS guest
			  ON guest.tenant_id = operation.tenant_id
			 AND guest.lease_id = operation.lease_id
			JOIN servers AS server
			  ON server.tenant_id = guest.tenant_id
			 AND server.id = guest.server_id
			 AND server.lease_id = guest.lease_id
			WHERE operation.tenant_id = $1
			  AND operation.lease_id = $2
			  AND operation.operation = 'decommission'
			  AND operation.status = 'succeeded'
			  AND operation.phase = 'absent'
			  AND receipt.status = 'succeeded'
			  AND receipt.phase = 'absent'
			  AND operation.command_json->>'schema_version' IN ('techstack.provider-control-operation/v1', 'homelab.provider-control-operation/v1')
			  AND operation.command_json->>'execution_authority' IN ('techstack_provider_control', 'homelab_provider_control')
			  AND operation.command_json #>> '{execution_profile,credential_mode}' = 'worker_held'
			  AND operation.command_json #>> '{command,provider_id}' = 'proxmox'
			  AND operation.command_json #>> '{command,resource_generation_id}' = $3
			  AND operation.command_json #>> '{command,runtime_server_id}' = $4
			  AND guest.resource_generation_id::text = $3
			  AND guest.server_id = $4
			  AND server.lifecycle_state = 'decommissioned'
			  AND server.decommissioned_at IS NOT NULL
			ORDER BY receipt.issued_at, operation.operation_id
			LIMIT 1
		`, tenantID, candidate.LeaseID, candidate.ResourceGeneration, candidate.ServerID).Scan(
			&operationID, &receiptSequence, &receiptDigest, &releasedAt,
		)
	} else if !substrate {
		err = tx.QueryRowContext(ctx, `
			SELECT release.release_operation_id,
			       release.receipt_sequence,
			       release.receipt_digest,
			       release.released_at,
			       release.release_authority
			FROM managed_runtime_capacity_release_facts AS release
			JOIN servers AS server
			  ON server.tenant_id = release.tenant_id
			 AND server.id = release.server_id
			WHERE release.tenant_id = $1
			  AND release.lease_id = $2
			  AND release.resource_generation_id = $3::uuid
			  AND server.id = $4
			  AND server.lifecycle_state = 'decommissioned'
			  AND server.decommissioned_at IS NOT NULL
		`, tenantID, candidate.LeaseID, candidate.ResourceGeneration, candidate.ServerID).Scan(
			&operationID, &receiptSequence, &receiptDigest, &releasedAt, &releaseAuthority,
		)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.ManagedLeaseDecommissionProof{}, false, nil
	}
	if err != nil {
		return jobs.ManagedLeaseDecommissionProof{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return jobs.ManagedLeaseDecommissionProof{}, false, err
	}
	receiptProofDigest := strings.TrimPrefix(strings.TrimSpace(receiptDigest), "sha256:")
	if len(receiptProofDigest) != 64 {
		return jobs.ManagedLeaseDecommissionProof{}, false, fmt.Errorf(
			"%w: terminal decommission proof has an invalid receipt digest",
			errNativeDecommissionCustody,
		)
	}
	observed := jobs.ManagedLeaseDecommissionObservedDecommissioned
	if candidate.ResourceFree || releaseAuthority == "resource_free_teardown" {
		observed = jobs.ManagedLeaseDecommissionObservedNotFound
	}
	return jobs.ManagedLeaseDecommissionProof{
		StackID:                  candidate.StackID,
		TenantID:                 tenantID,
		LeaseID:                  candidate.LeaseID,
		ProviderID:               candidate.ProviderID,
		ResourceGenerationID:     candidate.ResourceGeneration,
		ResourceGenerationDigest: candidate.ResourceDigest,
		ObservedState:            observed,
		ReceiptRef: fmt.Sprintf(
			"provider-receipt://%s/%s/%d",
			tenantID,
			operationID,
			receiptSequence,
		),
		ReceiptDigest: receiptProofDigest,
		VerifiedAt:    releasedAt.UTC(),
	}, true, nil
}

// loadNativeTerminalCustodyTx reports whether the candidate is a customer
// substrate guest (true) or a commercial managed-runtime lease (false). It
// mirrors the release authority the absent-receipt projection chose: a
// commercial lease holds a capacity reservation and no substrate custody; a
// substrate guest holds its exact substrate_guest_leases row and no
// reservation. Any other combination fails closed.
func loadNativeTerminalCustodyTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	candidate nativeDecommissionCandidate,
) (bool, error) {
	var custodyClass string
	var reserved, guest bool
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(lease.lease_json->>'custody_class', ''),
		       EXISTS (
		           SELECT 1 FROM managed_runtime_capacity_reservations AS reservation
		           WHERE reservation.tenant_id = lease.tenant_id
		             AND reservation.lease_id = lease.id
		             AND reservation.resource_generation_id = $3::uuid
		       ),
		       EXISTS (
		           SELECT 1 FROM substrate_guest_leases AS guest
		           WHERE guest.tenant_id = lease.tenant_id
		             AND guest.lease_id = lease.id
		             AND guest.server_id = $4
		             AND guest.resource_generation_id = $3::uuid
		       )
		FROM techstack_vm_leases AS lease
		WHERE lease.tenant_id = $1 AND lease.id = $2
	`, tenantID, candidate.LeaseID, candidate.ResourceGeneration, candidate.ServerID).Scan(
		&custodyClass, &reserved, &guest,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: lease %s no longer exists", errNativeDecommissionCustody, candidate.LeaseID)
	}
	if err != nil {
		return false, fmt.Errorf("providercontroljobs: load native decommission release custody: %w", err)
	}
	substrateClass := custodyClass == string(vmlease.CustodyCustomerSubstrate)
	switch {
	case reserved && !substrateClass && !guest:
		return false, nil
	case !reserved && substrateClass && guest && candidate.ProviderID == "proxmox":
		return true, nil
	default:
		return false, fmt.Errorf(
			"%w: lease %s has ambiguous release custody (capacity reservation %t, custody class %q, substrate guest %t)",
			errNativeDecommissionCustody, candidate.LeaseID, reserved, custodyClass, guest,
		)
	}
}

var _ jobs.ManagedLeaseDecommissioner = (*NativeDecommissioner)(nil)
