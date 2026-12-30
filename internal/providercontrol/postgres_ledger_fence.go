package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"strings"
	"time"
)

type leaseExecutionFence struct {
	LeaseRevision        uint64
	RuntimeServerID      string
	ResourceGenerationID string
	LeaseDesiredState    string
	LeaseCancelledAt     *time.Time
	ServerLeaseID        string
	ServerRevision       int64
	ServerGeneration     int64
	ServerProviderRef    string
	ServerDesiredState   string
	ServerLifecycleState string
	ServerDecommissioned *time.Time
}

type leaseExecutionFenceRow struct {
	leaseRevision        sql.NullInt64
	runtimeServerID      sql.NullString
	resourceGenerationID sql.NullString
	leaseDesiredState    string
	cancelledAt          sql.NullTime
	serverLeaseID        sql.NullString
	serverRevision       sql.NullInt64
	serverGeneration     sql.NullInt64
	serverProviderRef    sql.NullString
	serverDesiredState   string
	serverLifecycleState string
	decommissionedAt     sql.NullTime
}

func loadLeaseExecutionFenceTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	allowClaimedResultAfterTeardown ...bool,
) (leaseExecutionFence, error) {
	if authorityErr := requireLeaseExecutionAuthorityTx(ctx, tx, command); authorityErr != nil {
		return leaseExecutionFence{}, authorityErr
	}
	row, rowErr := loadLeaseExecutionFenceRowTx(ctx, tx, command)
	if rowErr != nil {
		return leaseExecutionFence{}, rowErr
	}
	fence, bindingErr := row.validatedFence(command)
	if bindingErr != nil {
		return leaseExecutionFence{}, bindingErr
	}
	if operationErr := validateLeaseExecutionFenceOperation(command, allowClaimedResultAfterTeardown, fence); operationErr != nil {
		return leaseExecutionFence{}, operationErr
	}
	return fence, nil
}

func requireLeaseExecutionAuthorityTx(ctx context.Context, tx *sql.Tx, command providerexecutor.Command) error {
	// Execution authority is immutable after binding. A row lock adds no
	// protection and would make the SELECT-only authority privilege unusable.
	var authority ExecutionAuthority
	err := tx.QueryRowContext(ctx, `
		SELECT execution_authority
		FROM runtime_lease_execution_authorities
		WHERE tenant_id = $1 AND lease_id = $2
	`, command.TenantID, command.LeaseID).Scan(&authority)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf(
			"%w: lease %q has no native execution authority",
			ErrExecutionAuthority,
			command.LeaseID,
		)
	}
	if err != nil {
		return fmt.Errorf("providercontrol: load lease execution authority: %w", err)
	}
	return validateExecutionAuthority(authority)
}

func loadLeaseExecutionFenceRowTx(ctx context.Context, tx *sql.Tx, command providerexecutor.Command) (leaseExecutionFenceRow, error) {
	// BeginOperation persists a requested command but performs no provider side
	// effect. Keep the mutable canonical server/tombstone row locked through the
	// insert. Lease teardown is checked again by the fail-closed claim gate
	// before any adapter can run, while immutable lease identity needs no lock.
	var row leaseExecutionFenceRow
	err := tx.QueryRowContext(ctx, `
		SELECT
			runtime_lease.lease_revision,
			runtime_lease.server_id,
			runtime_lease.resource_generation_id::text,
			runtime_lease.desired_state,
			runtime_lease.cancelled_at,
			server.lease_id,
			server.revision,
			server.generation,
			server.provider_ref,
			server.desired_state,
			server.lifecycle_state,
			server.decommissioned_at
		FROM techstack_vm_leases AS runtime_lease
		JOIN servers AS server
		  ON server.tenant_id = runtime_lease.tenant_id
		 AND server.id = runtime_lease.server_id
		WHERE runtime_lease.tenant_id = $1 AND runtime_lease.id = $2
		FOR SHARE OF server
	`, command.TenantID, command.LeaseID).Scan(
		&row.leaseRevision,
		&row.runtimeServerID,
		&row.resourceGenerationID,
		&row.leaseDesiredState,
		&row.cancelledAt,
		&row.serverLeaseID,
		&row.serverRevision,
		&row.serverGeneration,
		&row.serverProviderRef,
		&row.serverDesiredState,
		&row.serverLifecycleState,
		&row.decommissionedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return leaseExecutionFenceRow{}, fmt.Errorf(
			"%w: lease %q has no canonical runtime binding",
			ErrLeaseFence,
			command.LeaseID,
		)
	}
	if err != nil {
		return leaseExecutionFenceRow{}, fmt.Errorf("providercontrol: load runtime lease fence: %w", err)
	}
	return row, nil
}

func (row leaseExecutionFenceRow) validatedFence(command providerexecutor.Command) (leaseExecutionFence, error) {
	commandProviderID := strings.ToLower(strings.TrimSpace(command.ProviderID))
	liveProviderID := strings.ToLower(strings.TrimSpace(row.serverProviderRef.String))
	if !row.leaseRevision.Valid || row.leaseRevision.Int64 < 1 || uint64(row.leaseRevision.Int64) != command.LeaseRevision ||
		!row.runtimeServerID.Valid || row.runtimeServerID.String != command.RuntimeServerID ||
		!row.resourceGenerationID.Valid || row.resourceGenerationID.String != command.ResourceGenerationID ||
		!row.serverLeaseID.Valid || row.serverLeaseID.String != command.LeaseID ||
		!row.serverRevision.Valid || row.serverRevision.Int64 < 1 ||
		!row.serverGeneration.Valid || row.serverGeneration.Int64 < 1 ||
		!row.serverProviderRef.Valid || liveProviderID == "" ||
		commandProviderID == "" || liveProviderID != commandProviderID {
		return leaseExecutionFence{}, fmt.Errorf(
			"%w: lease %q revision, server, provider, resource generation, or server binding changed",
			ErrLeaseFence,
			command.LeaseID,
		)
	}
	return leaseExecutionFence{
		LeaseRevision: command.LeaseRevision, RuntimeServerID: row.runtimeServerID.String,
		ResourceGenerationID: row.resourceGenerationID.String,
		LeaseDesiredState:    row.leaseDesiredState, LeaseCancelledAt: nullableFenceTime(row.cancelledAt),
		ServerLeaseID: row.serverLeaseID.String, ServerRevision: row.serverRevision.Int64,
		ServerGeneration: row.serverGeneration.Int64, ServerProviderRef: row.serverProviderRef.String,
		ServerDesiredState: row.serverDesiredState, ServerLifecycleState: row.serverLifecycleState,
		ServerDecommissioned: nullableFenceTime(row.decommissionedAt),
	}, nil
}

func validateLeaseExecutionFenceOperation(
	command providerexecutor.Command,
	allowClaimedResultAfterTeardown []bool,
	fence leaseExecutionFence,
) error {
	terminalTombstone := fence.ServerLifecycleState == "decommissioned" || fence.ServerDecommissioned != nil
	if terminalTombstone && !allowsTerminalOperationContinuation(command, allowClaimedResultAfterTeardown) {
		return fmt.Errorf(
			"%w: server %q has a terminal decommission tombstone",
			ErrLeaseFence,
			command.RuntimeServerID,
		)
	}
	teardownRequested := fence.LeaseCancelledAt != nil || fence.LeaseDesiredState == "absent" ||
		fence.ServerDesiredState == "absent" || fence.ServerLifecycleState == "decommissioning"
	if command.Operation == providerexecutor.OperationDecommission {
		if !teardownRequested {
			return fmt.Errorf(
				"%w: lease %q has no cancellation, absent intent, or server tombstone for decommission",
				ErrLeaseFence,
				command.LeaseID,
			)
		}
		return nil
	}
	if teardownRequested && !(len(allowClaimedResultAfterTeardown) == 1 && allowClaimedResultAfterTeardown[0]) {
		return fmt.Errorf(
			"%w: lease %q is cancelled, absent, or server-decommissioned for %s",
			ErrLeaseFence,
			command.LeaseID,
			command.Operation,
		)
	}
	return nil
}

func allowsTerminalOperationContinuation(
	command providerexecutor.Command,
	allowClaimedResultAfterTeardown []bool,
) bool {
	// A decommission command can only mutate the immutable target graph sealed
	// into its operation. Keeping that exact operation runnable after a local
	// tombstone lets it prove provider absence and seal the missing capacity
	// release; it cannot prepare, create, or discover an unbound resource.
	if command.Operation == providerexecutor.OperationDecommission {
		return true
	}
	return command.Operation == providerexecutor.OperationProvision &&
		len(allowClaimedResultAfterTeardown) == 1 &&
		allowClaimedResultAfterTeardown[0]
}

func requireClaimedReceiptCustodyFenceTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	claim ExecutionClaim,
) error {
	if contextErr := setExecutionClaimContextTx(ctx, tx, claim); contextErr != nil {
		return contextErr
	}
	var live bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM provider_operation_execution_claims
			WHERE tenant_id = $1
			  AND operation_id = $2
			  AND head_sequence = $3
			  AND head_receipt_digest = $4
			  AND claim_token_digest = $5
			  AND claim_owner = $6
			  AND state = 'active'
			  AND lease_expires_at > clock_timestamp()
		)
	`, claim.TenantID, claim.OperationID, int64(claim.HeadSequence), // #nosec G115 -- AppendClaimedReceipt validates claim capability against MaxJSONSafeInteger.
		claim.HeadReceiptDigest, executionClaimTokenDigest(claim.Token),
		claim.Owner).Scan(&live); err != nil {
		return fmt.Errorf("providercontrol: validate claimed receipt custody: %w", err)
	}
	if !live {
		return ErrExecutionClaimLost
	}
	fence, fenceErr := loadLeaseExecutionFenceTx(ctx, tx, record.Command, true)
	if fenceErr != nil {
		return fenceErr
	}
	if record.RuntimeServerGeneration < 1 ||
		fence.ServerGeneration < record.RuntimeServerGeneration {
		return fmt.Errorf(
			"%w: claimed receipt runtime server generation %d is newer than live generation %d",
			ErrLeaseFence,
			record.RuntimeServerGeneration,
			fence.ServerGeneration,
		)
	}
	return nil
}

func nullableFenceTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	at := value.Time.UTC()
	return &at
}
