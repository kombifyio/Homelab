package providercontrol

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

type decommissionReleaseCustody int

const (
	decommissionReleaseManagedCapacity decommissionReleaseCustody = iota + 1
	decommissionReleaseCustomerSubstrate
)

// substrateGuestProviderID is the only provider whose guests are released
// under customer-substrate custody.
const substrateGuestProviderID = "proxmox"

// loadDecommissionReleaseCustodyTx decides which release authority closes a
// definitive absence or, for the provision record itself, a resource-free
// teardown. Commercial leases hold a managed-runtime capacity reservation and
// release it. Customer-owned hypervisor guests never enter commercial capacity
// (migration 107): their exact substrate_guest_leases custody is the
// authority, and nothing is released (migration 189 admits that for
// resource-free teardown). Anything else, including a lease that claims both
// or neither, fails closed.
func loadDecommissionReleaseCustodyTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
) (decommissionReleaseCustody, error) {
	var reserved, guestCustody bool
	var custodyClass string
	err := tx.QueryRowContext(ctx, `
		SELECT
		    EXISTS (
		        SELECT 1 FROM managed_runtime_capacity_reservations
		        WHERE tenant_id = $1 AND lease_id = $2 AND resource_generation_id::text = $3
		    ),
		    COALESCE((
		        SELECT lease_json->>'custody_class' FROM techstack_vm_leases
		        WHERE tenant_id = $1 AND id = $2
		    ), ''),
		    COALESCE(substrate_guest_custody_valid($1, $2, $3, $4), false)
	`, record.Command.TenantID, record.Command.LeaseID,
		record.Command.ResourceGenerationID, record.Command.OperationID).Scan(
		&reserved, &custodyClass, &guestCustody,
	)
	if err != nil {
		return 0, fmt.Errorf("providercontrol: load decommission release custody: %w", err)
	}
	substrateClass := custodyClass == string(vmlease.CustodyCustomerSubstrate)
	switch {
	case reserved && !substrateClass && !guestCustody:
		return decommissionReleaseManagedCapacity, nil
	case !reserved && substrateClass && guestCustody &&
		record.Command.ProviderID == substrateGuestProviderID &&
		record.ExecutionProfile.CredentialMode == CredentialModeWorkerHeld:
		return decommissionReleaseCustomerSubstrate, nil
	case !reserved && !substrateClass:
		return 0, fmt.Errorf(
			"%w: generation has no managed runtime capacity reservation",
			ErrLeaseFence,
		)
	default:
		return 0, fmt.Errorf(
			"%w: generation has ambiguous release custody (capacity reservation %t, custody class %q, substrate guest custody %t)",
			ErrLeaseFence, reserved, custodyClass, guestCustody,
		)
	}
}

func decommissionFinalizationServerEventRequired(head receiptRuntimeServerHead) (bool, error) {
	if head.DesiredState != string(serverregistry.DesiredAbsent) {
		return false, fmt.Errorf("runtime server desired state is %q", head.DesiredState)
	}
	switch serverregistry.LifecycleState(head.LifecycleState) {
	case serverregistry.LifecycleDecommissioning:
		if head.DecommissionedAt != nil {
			return false, fmt.Errorf("decommissioning runtime server already has a tombstone time")
		}
		return true, nil
	case serverregistry.LifecycleDecommissioned:
		if head.DecommissionedAt == nil {
			return false, fmt.Errorf("decommissioned runtime server has no tombstone time")
		}
		return false, nil
	default:
		return false, fmt.Errorf("runtime server lifecycle is %q", head.LifecycleState)
	}
}

// FinalizeResourceFreeTeardown closes a canceled provision without contacting
// the provider. The transaction succeeds only when the database proves either
// that dispatch custody never existed or that Operator Reconcile verified an
// exact zero-candidate observation after dispatch authority ended.
func (l *PostgresLedger) FinalizeResourceFreeTeardown(
	ctx context.Context,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) (OperationRecord, bool, error) {
	if validationErr := l.validateResourceFreeTeardownRequest(ctx, command, head); validationErr != nil {
		return OperationRecord{}, false, validationErr
	}

	handled := false
	err := l.withTenant(ctx, command.TenantID, func(tx *sql.Tx) error {
		var finalizeErr error
		handled, finalizeErr = l.finalizeResourceFreeTeardownTx(ctx, tx, command, head)
		return finalizeErr
	})
	if err != nil {
		return OperationRecord{}, false, err
	}
	if !handled {
		return OperationRecord{}, false, nil
	}
	record, loadErr := l.LoadOperation(ctx, command.TenantID, command.OperationID)
	if loadErr != nil {
		return OperationRecord{}, false, loadErr
	}
	return record, true, nil
}

func (l *PostgresLedger) validateResourceFreeTeardownRequest(
	ctx context.Context,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) error {
	if l == nil || l.db == nil {
		return fmt.Errorf("%w: ledger is not configured", ErrInvalidRequest)
	}
	if validationErr := command.Validate(); validationErr != nil {
		return validationErr
	}
	return head.ValidateFor(ctx, command, l.verifier)
}

// finalizeResourceFreeTeardownTx reports handled when this transaction, or an
// earlier one it replays, closed the provision. A head that is not eligible or
// not yet proven is left unhandled without an error.
func (l *PostgresLedger) finalizeResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
) (bool, error) {
	prepared, eligible, prepareErr := l.prepareResourceFreeTeardownTx(ctx, tx, command, head)
	if prepareErr != nil || !eligible {
		return false, prepareErr
	}
	replayed, replayErr := loadResourceFreeTeardownReplayTx(ctx, tx, command, prepared.projectionRecord)
	if replayErr != nil {
		return false, replayErr
	}
	if replayed {
		return true, nil
	}
	authority, authorized, admitErr := admitResourceFreeTeardownTx(ctx, tx, command, head, prepared)
	if admitErr != nil || !authorized {
		return false, admitErr
	}
	if settleErr := settleResourceFreeTeardownTx(ctx, tx, command, head, prepared, authority); settleErr != nil {
		return false, settleErr
	}
	return true, nil
}

// admitResourceFreeTeardownTx proves the generation quiescent, the server head
// admissible and the authority to tombstone it, in that order.
func admitResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	prepared resourceFreeTeardownContext,
) (resourceFreeTeardownAuthority, bool, error) {
	// A failed customer-substrate head proves its authority first: until
	// its reserved guest is observed absent, its dispatch guard is still
	// unsettled custody and the teardown is not admitted yet (migration
	// 190).
	var authority resourceFreeTeardownAuthority
	if prepared.failedSubstrate {
		proven, authorized, authorityErr := proveSubstrateGuestAbsenceAuthorityTx(ctx, tx, command, head)
		if authorityErr != nil || !authorized {
			return resourceFreeTeardownAuthority{}, false, authorityErr
		}
		authority = proven
	}

	if quiescenceErr := requireResourceFreeGenerationQuiescenceTx(
		ctx,
		tx,
		command,
	); quiescenceErr != nil {
		return resourceFreeTeardownAuthority{}, false, quiescenceErr
	}

	if lifecycleErr := admitResourceFreeTeardownServerHead(prepared.serverHead); lifecycleErr != nil {
		return resourceFreeTeardownAuthority{}, false, lifecycleErr
	}

	if !prepared.failedSubstrate {
		proven, authorized, authorityErr := proveResourceFreeTeardownAuthorityTx(ctx, tx, command, head)
		if authorityErr != nil || !authorized {
			return resourceFreeTeardownAuthority{}, false, authorityErr
		}
		authority = proven
	}
	return authority, true, nil
}

// settleResourceFreeTeardownTx records the terminalization and projects the
// tombstone and capacity release for an admitted teardown.
func settleResourceFreeTeardownTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	head providerexecutor.Receipt,
	prepared resourceFreeTeardownContext,
	authority resourceFreeTeardownAuthority,
) error {
	// A customer substrate guest holds no capacity reservation, so there is
	// nothing to lock or release; its exact guest custody is the authority
	// the commit fence checks instead.
	custody, custodyErr := loadDecommissionReleaseCustodyTx(ctx, tx, prepared.projectionRecord)
	if custodyErr != nil {
		return custodyErr
	}
	if custody == decommissionReleaseManagedCapacity {
		if capacityErr := lockManagedRuntimeCapacityReservationTx(
			ctx,
			tx,
			command.TenantID,
			command.LeaseID,
			command.ResourceGenerationID,
		); capacityErr != nil {
			return capacityErr
		}
	}

	terminalizedAt, terminalizeErr := persistResourceFreeTerminalizationTx(
		ctx, tx, command, head, prepared.terminalGeneration, authority,
	)
	if terminalizeErr != nil {
		return terminalizeErr
	}
	return projectResourceFreeTeardownTx(
		ctx, tx, command, head, prepared.projectionRecord, prepared.serverHead,
		prepared.projector, authority.name, custody, terminalizedAt,
	)
}
