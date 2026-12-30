package providercontroljobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/substrateruntime"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	providerexecutor "github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

func (d *NativeDecommissioner) convergeCandidate(
	ctx context.Context,
	candidate nativeDecommissionCandidate,
) (jobs.ManagedLeaseDecommissionProof, bool, bool, error) {
	if candidate.alreadyDecommissioned() {
		// A tombstoned server used to end here unconditionally. loadTerminalProof
		// only READS terminal facts (managed_runtime_capacity_release_facts, or a
		// substrate guest's absent decommission receipt or resource-free
		// terminalization), so a lease whose
		// server was already decommissioned without a release fact returned
		// not-terminal on every cycle, forever - it waited for a receipt that
		// only this job could have produced, and Start() was never reached.
		// Live effect: the demo tenant's cancelled leases all bound tombstoned
		// servers and held their capacity slots permanently.
		//
		// A receipt that already exists is still the answer. When it does not,
		// fall through and open the operation, so the adapter records its
		// provider-API absence read and the ledger seals a receipt through the
		// existing provider_absence authority. No second release authority and
		// no hand-inserted facts.
		proof, terminal, err := d.loadTerminalProof(ctx, candidate)
		if err != nil || terminal {
			return proof, terminal, terminal, err
		}
	}
	var source providercontrol.OperationRecord
	if candidate.ProvisionOperation != "" {
		var err error
		source, err = d.application.Get(ctx, candidate.TenantID, candidate.ProvisionOperation)
		if err != nil {
			return jobs.ManagedLeaseDecommissionProof{}, false, false, err
		}
	}
	if provisionInFlight(source) {
		// A destroy that overlaps a provision still settling has no
		// authoritative resources to target yet: a decommission opened now
		// fails custody validation ("covers 1 of 0 authoritative generation
		// resources"), terminalizes, and burns the attempt budget. Wait without
		// opening an operation; once the provision settles, the decommission
		// targets exactly what it bound.
		return jobs.ManagedLeaseDecommissionProof{}, false, false, nil
	}
	if candidate.ResourceFree {
		// Only a still-pending resource-free provision can be finalized by
		// adopt-resolution. A terminal failed provision has no in-flight
		// create to adopt; calling Resolve on it 502s the owner decommission
		// and leaves the managed-runtime slot reserved forever. Those heads
		// fall through so a generation-bound decommission can read provider
		// absence and seal the existing capacity-release receipt.
		if resourceFreeProvisionCanFinalize(source) {
			terminal, handled, err := convergeResourceFreeProvision(
				ctx, source, d.ledger, d.resolution, d.subject, d.guests,
			)
			if err != nil {
				return jobs.ManagedLeaseDecommissionProof{}, false, false, err
			}
			if !handled {
				return jobs.ManagedLeaseDecommissionProof{}, false, false, nil
			}
			candidate.ProvisionOperation = terminal.Command.OperationID
			proof, terminalState, proofErr := d.loadTerminalProof(ctx, candidate)
			return proof, terminalState, true, proofErr
		}
	}

	idempotencyKey := nativeDecommissionIdempotencyKey(candidate)
	operationID := providerexecutor.ComputeOperationID(
		candidate.TenantID,
		candidate.LeaseID,
		candidate.ResourceGeneration,
		providerexecutor.OperationDecommission,
		idempotencyKey,
	)
	record, err := d.application.Get(ctx, candidate.TenantID, operationID)
	if errors.Is(err, providercontrol.ErrOperationNotFound) {
		ledgerRevision, valid := positiveRevision(candidate.ServerRevision)
		if !valid {
			return jobs.ManagedLeaseDecommissionProof{}, false, false, fmt.Errorf(
				"%w: RuntimeServer %s has no native revision", errNativeDecommissionCustody, candidate.ServerID,
			)
		}
		record, _, err = d.application.Start(ctx, providercontrol.StartRequest{
			TenantID:             candidate.TenantID,
			LeaseID:              candidate.LeaseID,
			LeaseRevision:        candidate.LeaseRevision,
			RuntimeServerID:      candidate.ServerID,
			ResourceGenerationID: candidate.ResourceGeneration,
			Operation:            providerexecutor.OperationDecommission,
			IdempotencyKey:       idempotencyKey,
			LedgerRevision:       ledgerRevision,
			Targets:              candidate.Targets,
			RequestedAt:          candidate.CancelledAt.UTC().Truncate(time.Microsecond),
		})
	}
	if err != nil {
		return jobs.ManagedLeaseDecommissionProof{}, false, false, err
	}
	if nativeDecommissionTerminal(record) {
		candidate.ProvisionOperation = record.Command.OperationID
		proof, terminalState, proofErr := d.loadTerminalProof(ctx, candidate)
		return proof, terminalState, true, proofErr
	}
	if nativeDecommissionTerminallyFailed(record) {
		return jobs.ManagedLeaseDecommissionProof{}, false, true, nativeDecommissionFailure(candidate, record)
	}
	advanced, _, err := d.application.Advance(ctx, record.Command.TenantID, record.Command.OperationID)
	if err != nil {
		if errors.Is(err, providercontrol.ErrExecutionClaimHeld) {
			return jobs.ManagedLeaseDecommissionProof{}, false, true, nil
		}
		if errors.Is(err, releasechannel.ErrTenantNotOwned) {
			// The exact decommission operation already exists durably. Ordinary
			// Preview admitted it for the owning Stable worker; no local claim was
			// acquired and provider absence remains unproven. Keep the existing
			// pending/recovery result instead of falsely failing accepted cleanup.
			return jobs.ManagedLeaseDecommissionProof{}, false, true, nil
		}
		return jobs.ManagedLeaseDecommissionProof{}, false, true, err
	}
	if nativeDecommissionTerminallyFailed(advanced) {
		return jobs.ManagedLeaseDecommissionProof{}, false, true, nativeDecommissionFailure(candidate, advanced)
	}
	if !nativeDecommissionTerminal(advanced) {
		return jobs.ManagedLeaseDecommissionProof{}, false, true, nil
	}
	candidate.ProvisionOperation = advanced.Command.OperationID
	proof, terminalState, proofErr := d.loadTerminalProof(ctx, candidate)
	return proof, terminalState, true, proofErr
}

func positiveRevision(value int64) (uint64, bool) {
	if value < 1 {
		return 0, false
	}
	// #nosec G115 -- positive int64 revisions are representable by uint64.
	return uint64(value), true
}

// provisionInFlight reports a provision that has not settled and cannot be
// fenced by resource-free finalization. Resource-free requested/accepted
// provisions are not in flight for this purpose: adopt-resolution fences them.
func provisionInFlight(record providercontrol.OperationRecord) bool {
	return record.Command.Operation == providerexecutor.OperationProvision &&
		record.Head.Status == providerexecutor.StatusPending &&
		!(len(record.Head.Resources) == 0 && resourceFreeProvisionCanFinalize(record))
}

func resourceFreeProvisionCanFinalize(record providercontrol.OperationRecord) bool {
	if record.Command.Operation != providerexecutor.OperationProvision ||
		len(record.Head.Resources) != 0 {
		return false
	}
	switch record.Head.Status {
	case providerexecutor.StatusPending:
		return record.Head.Phase == providerexecutor.PhaseRequested ||
			record.Head.Phase == providerexecutor.PhaseAccepted
	case providerexecutor.StatusFailed:
		return true
	default:
		return false
	}
}

func convergeResourceFreeProvision(
	ctx context.Context,
	source providercontrol.OperationRecord,
	finalizer providercontrol.ResourceFreeTeardownFinalizer,
	resolution providercontrol.ProvisionResolutionApplication,
	subject string,
	guests ReservedGuestAbsenceObserver,
) (providercontrol.OperationRecord, bool, error) {
	terminal, handled, err := finalizer.FinalizeResourceFreeTeardown(ctx, source.Command, source.Head)
	if err != nil || handled {
		return terminal, handled, err
	}
	if source.Head.Status == providerexecutor.StatusFailed && source.Command.ProviderID == "proxmox" {
		// A failed customer-substrate provision has no Operator Reconcile
		// (provider_correlation dispatch). It closes only once its reserved
		// guest is definitively observed absent (migration 190): the Guard
		// reads it through the claimless reserved-guest observe fence and the
		// absence is recorded, then the teardown is admitted. A present guest
		// or an unknown answer records nothing and the decommission waits
		// with that reason instead of failing on a manual reconcile.
		if err := guests.ObserveReservedGuestAbsence(ctx, source); err != nil {
			resumeAfter := nativeDecommissionReservedGuestUnknownDelay
			if errors.Is(err, substrateruntime.ErrReservedGuestPresent) {
				resumeAfter = nativeDecommissionReservedGuestPresentDelay
			}
			return providercontrol.OperationRecord{}, false, &jobs.JobWaitError{
				Reason: nativeDecommissionReservedGuestWaitReason,
				Message: fmt.Sprintf(
					"Managed server %s waits for proof that the reserved guest of its failed provision is absent: %v",
					source.Command.RuntimeServerID, err,
				),
				ResumeAfter: resumeAfter,
				Cause:       err,
			}
		}
		return finalizer.FinalizeResourceFreeTeardown(ctx, source.Command, source.Head)
	}
	if _, err := resolution.ResolveProvisionOperation(ctx, providercontrol.ProvisionResolutionWorkflowRequest{
		TenantID: source.Command.TenantID, OperationID: source.Command.OperationID,
		OperatorSubjectID: subject,
		Confirmation:      "adopt-provision:" + source.Command.OperationID,
	}); err != nil {
		var unsettled *providercontrol.ProvisionOutcomeUnsettledError
		if errors.As(err, &unsettled) {
			if unsettled.ReadAgainIn == providercontrol.UnconfirmedCreateReadInterval {
				slog.WarnContext(ctx, "provider_control_manual_reconcile_required",
					"tenant", source.Command.TenantID, "operation", source.Command.OperationID)
			}
			return providercontrol.OperationRecord{}, false, unsettledProvisionWait(
				source.Command.RuntimeServerID, unsettled,
			)
		}
		return providercontrol.OperationRecord{}, false, err
	}
	return finalizer.FinalizeResourceFreeTeardown(ctx, source.Command, source.Head)
}

// unsettledProvisionWait keeps the decommission waiting, and with it the slot
// and the create lock, while the provider may still bring the server up.
func unsettledProvisionWait(
	serverID string, unsettled *providercontrol.ProvisionOutcomeUnsettledError,
) *jobs.JobWaitError {
	release := "until the server appears or support has settled the order with the provider"
	if !unsettled.Until.IsZero() {
		release = "until " + unsettled.Until.UTC().Format(time.RFC3339)
	}
	return &jobs.JobWaitError{
		Reason: nativeDecommissionWaitReason,
		Message: fmt.Sprintf(
			"Managed server %s: the provider never confirmed whether it was created. Its slot stays reserved %s, so that a late server is found and no second one is ordered.",
			serverID, release,
		),
		ResumeAfter: max(nativeDecommissionUnsettledDelay, unsettled.ReadAgainIn),
		Cause:       unsettled,
	}
}

func nativeDecommissionFailure(
	candidate nativeDecommissionCandidate,
	record providercontrol.OperationRecord,
) error {
	cause := fmt.Errorf(
		"%w: operation %s for server %s",
		ErrNativeDecommissionFailed,
		record.Command.OperationID,
		candidate.ServerID,
	)
	completedAttempts := candidate.RecentFailedAttempts + 1
	conflict := record.Head.Reason != nil && record.Head.Reason.Code == providerexecutor.ReasonCodeProviderConflict
	if conflict {
		// No new attempt can clear foreign provider state, so the refusal
		// reaches the caller now and the next attempt waits for the window
		// (see loadNativeDecommissionCustody).
		return &NativeDecommissionExhaustedError{
			LeaseID: candidate.LeaseID, Attempts: completedAttempts, LastFailure: cause.Error(),
			LastReasonCode: record.Head.Reason.Code,
			BudgetRearmsAt: time.Now().UTC().Add(nativeDecommissionAttemptWindow),
		}
	}
	if completedAttempts < maxNativeDecommissionAttempts {
		return &jobs.JobWaitError{
			Reason: nativeDecommissionWaitReason,
			Message: fmt.Sprintf(
				"Managed server %s cleanup attempt %d failed; a new provider-safe attempt will start.",
				candidate.ServerID,
				completedAttempts,
			),
			ResumeAfter: nativeDecommissionResumeDelay,
			Cause:       cause,
		}
	}
	exhausted := &NativeDecommissionExhaustedError{
		LeaseID: candidate.LeaseID, Attempts: completedAttempts, LastFailure: cause.Error(),
	}
	if record.Head.Reason != nil {
		exhausted.LastReasonCode = record.Head.Reason.Code
	}
	if !candidate.RearmBasisAfterNextFailure.IsZero() {
		exhausted.BudgetRearmsAt = candidate.RearmBasisAfterNextFailure.Add(nativeDecommissionAttemptWindow).UTC()
	}
	exhausted.RetriesByItself = candidate.retriesByItself(exhausted.LastReasonCode)
	return exhausted
}

// nativeDecommissionBaseIdempotencyKey is the first attempt's key and the
// prefix every later attempt extends, so counting past attempts is a prefix
// scan rather than a second bookkeeping table.
func nativeDecommissionBaseIdempotencyKey(leaseID, resourceGeneration string) string {
	return "native-decommission:" + leaseID + ":" + resourceGeneration
}

// nativeDecommissionIdempotencyKey derives the key for the attempt this
// candidate is about to make.
//
// The key used to be the base alone. An at-most-once key returns the same
// durable record forever, so the first decommission that terminalized as failed
// made every later destroy replay that verdict: the provider resource stayed
// billing, the RuntimeServer never reached its tombstone, and the managed-server
// capacity slot was reserved permanently. Live consequence on 2026-07-27: the
// demo account held 12 of 12 slots against a single running server and could not
// provision at all, denied with managed_runtime_max_servers_reached.
//
// Attempt zero keeps the historical key so an in-flight decommission still
// replays instead of forking.
func nativeDecommissionIdempotencyKey(candidate nativeDecommissionCandidate) string {
	base := nativeDecommissionBaseIdempotencyKey(candidate.LeaseID, candidate.ResourceGeneration)
	if candidate.FailedAttempts <= 0 {
		return base
	}
	return base + ":retry-" + strconv.Itoa(candidate.FailedAttempts)
}
