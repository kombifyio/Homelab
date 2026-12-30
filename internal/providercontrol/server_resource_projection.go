package providercontrol

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

const (
	providerReceiptFinalizerSource            = "provider-control-finalizer"
	providerResourceFreeTeardownSource        = "provider-control-resource-free-teardown"
	resourceFreeNoDispatchAuthority           = "no_dispatch_custody"
	resourceFreeNoCandidateAuthority          = "no_candidate_observed"
	resourceFreeSubstrateGuestAbsentAuthority = "substrate_guest_absent"
	resourceFreeCapacityReleaseAuthority      = "resource_free_teardown"
	providerAbsenceCapacityReleaseAuthority   = "provider_absence"
	// Managed runtime adapters keep provider-native Kind values for custody,
	// but these graph-stable BindingIDs are the executable receipt roles used
	// by the provider-neutral enrollment projection. Each present receipt must
	// carry exactly one of each role and pass the shared NativeRef validators.
	runtimeServerBindingID   = "server"
	runtimePublicIPBindingID = "public-ip"
)

var sharedIPv4AddressSpace = netip.MustParsePrefix("100.64.0.0/10")

type providerReceiptRuntimeProjector interface {
	ValidateMutationStartTx(
		context.Context,
		*sql.Tx,
		providerexecutor.Command,
		int64,
	) error
	PrepareTx(
		context.Context,
		*sql.Tx,
		OperationRecord,
		providerexecutor.Receipt,
		providerexecutor.Receipt,
	) (preparedProviderReceiptRuntimeProjection, error)
	ApplyTx(context.Context, *sql.Tx, preparedProviderReceiptRuntimeProjection) error
}

type preparedProviderReceiptRuntimeProjection struct {
	serverEvent     *controlplane.ServerEvent
	capacityRelease *managedRuntimeCapacityReleaseFact
	runtimeTarget   *providerRuntimeTargetProjection
}

type providerRuntimeTargetProjection struct {
	TenantID             string
	LeaseID              string
	RuntimeServerID      string
	ResourceGenerationID string
	ProviderID           string
	EngineVMID           string
	PublicIP             string
	ObservedAt           time.Time
}

type managedRuntimeCapacityReleaseFact struct {
	TenantID             string
	LeaseID              string
	ResourceGenerationID string
	ServerID             string
	ServerGeneration     int64
	OperationID          string
	Authority            string
	ReceiptSequence      uint64
	ReceiptDigest        string
	ReleasedAt           time.Time
}

type postgresProviderReceiptRuntimeProjector struct {
	servers *controlplane.PostgresStore
}

func newPostgresProviderReceiptRuntimeProjector(db *sql.DB) providerReceiptRuntimeProjector {
	return &postgresProviderReceiptRuntimeProjector{servers: controlplane.NewPostgresStore(db)}
}

func (p *postgresProviderReceiptRuntimeProjector) ValidateMutationStartTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
	serverGeneration int64,
) error {
	if p == nil || p.servers == nil || tx == nil ||
		(command.Operation != providerexecutor.OperationReconcile &&
			command.Operation != providerexecutor.OperationDecommission) ||
		serverGeneration < 1 {
		return fmt.Errorf("%w: mutation resource projection is not configured", ErrInvalidRequest)
	}
	if lockErr := lockProviderResourceGenerationTx(ctx, tx, command); lockErr != nil {
		return lockErr
	}
	if claimErr := requireNoUnsettledGenerationSideEffectsTx(ctx, tx, command); claimErr != nil {
		return claimErr
	}
	return requireExactMutationTargetsTx(ctx, tx, command)
}

type receiptRuntimeServerHead struct {
	Revision         int64
	Generation       int64
	LeaseID          string
	ProviderRef      string
	LifecycleState   string
	DesiredState     string
	DecommissionedAt *time.Time
}

type receiptRuntimeLeaseHead struct {
	DesiredState string
	CancelledAt  *time.Time
}

// resourceFreeTeardownServerGeneration preserves the immutable generation on
// the provision operation while allowing the later control-plane decommission
// intent to advance the RuntimeServer aggregate. The current generation may
// only move forward and only after teardown intent is durably visible; lease,
// provider, and resource-generation custody are validated by the caller.
func resourceFreeTeardownServerGeneration(
	operationGeneration int64,
	currentGeneration int64,
	teardownRequested bool,
) (int64, error) {
	if operationGeneration < 1 || currentGeneration < operationGeneration ||
		(currentGeneration != operationGeneration && !teardownRequested) {
		return 0, fmt.Errorf("%w: resource-free teardown lost runtime server generation custody", ErrLeaseFence)
	}
	return currentGeneration, nil
}

func (p *postgresProviderReceiptRuntimeProjector) PrepareTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
) (preparedProviderReceiptRuntimeProjection, error) {
	if p == nil || p.servers == nil || tx == nil {
		return preparedProviderReceiptRuntimeProjection{}, fmt.Errorf(
			"%w: provider receipt runtime projector is not configured",
			ErrInvalidRequest,
		)
	}
	if len(next.Resources) == 0 && !receiptProjectsRuntimeLifecycle(record.Command, next) {
		return preparedProviderReceiptRuntimeProjection{}, nil
	}
	if record.RuntimeServerGeneration < 1 {
		return preparedProviderReceiptRuntimeProjection{}, fmt.Errorf(
			"%w: provider operation has no immutable runtime server generation pin",
			ErrLeaseFence,
		)
	}
	if lockErr := lockProviderResourceGenerationTx(ctx, tx, record.Command); lockErr != nil {
		return preparedProviderReceiptRuntimeProjection{}, lockErr
	}
	if bindingErr := bindReceiptResourcesTx(
		ctx,
		tx,
		record,
		next,
	); bindingErr != nil {
		return preparedProviderReceiptRuntimeProjection{}, bindingErr
	}

	head, eligible, err := loadProviderReceiptProjectionHeadTx(ctx, tx, record)
	if err != nil || !eligible {
		return preparedProviderReceiptRuntimeProjection{}, err
	}
	return prepareProviderReceiptLifecycleProjectionTx(ctx, tx, record, previous, next, head)
}

func loadProviderReceiptProjectionHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
) (receiptRuntimeServerHead, bool, error) {
	leaseHead, err := loadReceiptRuntimeLeaseHeadTx(ctx, tx, record.Command)
	if err != nil {
		return receiptRuntimeServerHead{}, false, err
	}
	head, err := loadReceiptRuntimeServerHeadTx(ctx, tx, record.Command.RuntimeServerID)
	if err != nil {
		return receiptRuntimeServerHead{}, false, err
	}
	if head.Generation < record.RuntimeServerGeneration || head.LeaseID != record.Command.LeaseID {
		// RuntimeServer generation fences Guard bindings; provider resource
		// generation is the immutable UUID already checked on the lease above.
		// Enrollment may legitimately advance the Guard generation while an
		// asynchronous provider receipt is still pending. That receipt remains
		// current for the same lease/resource UUID, but may never target an older
		// server generation or another lease.
		return receiptRuntimeServerHead{}, false, nil
	}
	if !strings.EqualFold(strings.TrimSpace(head.ProviderRef), strings.TrimSpace(record.Command.ProviderID)) {
		return receiptRuntimeServerHead{}, false, fmt.Errorf(
			"%w: runtime server provider %q does not match operation provider %q",
			ErrLeaseFence,
			head.ProviderRef,
			record.Command.ProviderID,
		)
	}
	teardownRequested := leaseHead.CancelledAt != nil ||
		leaseHead.DesiredState == string(serverregistry.DesiredAbsent) ||
		head.DesiredState == string(serverregistry.DesiredAbsent) ||
		head.LifecycleState == string(serverregistry.LifecycleDecommissioning)
	if record.Command.Operation != providerexecutor.OperationDecommission && teardownRequested {
		// An exact late result still binds provider-resource custody, but
		// teardown intent always wins over provision/reconcile lifecycle
		// projection. This also covers lease-only cancellation before the
		// RuntimeServer desired/lifecycle projection catches up.
		return receiptRuntimeServerHead{}, false, nil
	}
	return head, true, nil
}

func prepareProviderReceiptLifecycleProjectionTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	previous providerexecutor.Receipt,
	next providerexecutor.Receipt,
	head receiptRuntimeServerHead,
) (preparedProviderReceiptRuntimeProjection, error) {
	switch {
	case record.Command.Operation == providerexecutor.OperationProvision &&
		next.Status == providerexecutor.StatusSucceeded &&
		next.Phase == providerexecutor.PhasePresent:
		return preparePresentProviderReceiptProjection(record, next, head)
	case record.Command.Operation == providerexecutor.OperationProvision &&
		next.Status == providerexecutor.StatusFailed &&
		next.Phase == providerexecutor.PhaseFailed:
		return prepareFailedProviderReceiptProjection(record, next, head), nil
	case record.Command.Operation == providerexecutor.OperationDecommission &&
		previous.Phase == providerexecutor.PhaseAbsencePending &&
		next.Status == providerexecutor.StatusSucceeded &&
		next.Phase == providerexecutor.PhaseAbsent:
		return prepareAbsentProviderReceiptProjectionTx(ctx, tx, record, next, head)
	default:
		return preparedProviderReceiptRuntimeProjection{}, nil
	}
}

func preparePresentProviderReceiptProjection(
	record OperationRecord,
	next providerexecutor.Receipt,
	head receiptRuntimeServerHead,
) (preparedProviderReceiptRuntimeProjection, error) {
	runtimeTarget, err := runtimeTargetFromProviderReceipt(record, next)
	if err != nil {
		return preparedProviderReceiptRuntimeProjection{}, err
	}
	switch serverregistry.LifecycleState(head.LifecycleState) {
	case serverregistry.LifecyclePlanned, serverregistry.LifecycleProvisioning:
		serverEvent := providerReceiptServerEvent(
			record,
			next,
			head,
			string(serverregistry.LifecycleEnrolling),
			"provider_present",
			nil,
		)
		serverEvent.Runtime.Metadata = map[string]any{
			"engine_vm_id":      runtimeTarget.EngineVMID,
			"runtime_public_ip": runtimeTarget.PublicIP,
			"runtime_ssh_host":  runtimeTarget.PublicIP,
			"runtime_ssh_user":  "kombify",
			"runtime_ssh_port":  22,
		}
		serverEvent.Runtime.RuntimeTarget = serverregistry.ManagedVPSRuntimeTarget(
			runtimeTarget.ProviderID, runtimeTarget.EngineVMID, runtimeTarget.LeaseID, runtimeTarget.ObservedAt,
		)
		if record.ExecutionProfile.CredentialMode == CredentialModeWorkerHeld {
			serverEvent.Runtime.RuntimeTarget = serverregistry.SubstrateVMRuntimeTarget(runtimeTarget.EngineVMID, runtimeTarget.LeaseID, runtimeTarget.ObservedAt)
		}
		return preparedProviderReceiptRuntimeProjection{
			serverEvent:   serverEvent,
			runtimeTarget: runtimeTarget,
		}, nil
	case serverregistry.LifecycleEnrolling, serverregistry.LifecycleActive:
		return preparedProviderReceiptRuntimeProjection{
			serverEvent:   providerReceiptRuntimeTargetServerEvent(record, next, head, runtimeTarget),
			runtimeTarget: runtimeTarget,
		}, nil
	case serverregistry.LifecycleFailed,
		serverregistry.LifecycleDecommissioning,
		serverregistry.LifecycleDecommissioned:
		return preparedProviderReceiptRuntimeProjection{}, nil
	default:
		return preparedProviderReceiptRuntimeProjection{}, fmt.Errorf(
			"%w: unsupported runtime server lifecycle %q",
			ErrLeaseFence,
			head.LifecycleState,
		)
	}
}

func prepareFailedProviderReceiptProjection(
	record OperationRecord,
	next providerexecutor.Receipt,
	head receiptRuntimeServerHead,
) preparedProviderReceiptRuntimeProjection {
	switch serverregistry.LifecycleState(head.LifecycleState) {
	case serverregistry.LifecyclePlanned,
		serverregistry.LifecycleProvisioning,
		serverregistry.LifecycleEnrolling:
		return preparedProviderReceiptRuntimeProjection{
			serverEvent: providerReceiptServerEvent(
				record,
				next,
				head,
				string(serverregistry.LifecycleFailed),
				"provider_failed",
				nil,
			),
		}
	default:
		return preparedProviderReceiptRuntimeProjection{}
	}
}

func prepareAbsentProviderReceiptProjectionTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	next providerexecutor.Receipt,
	head receiptRuntimeServerHead,
) (preparedProviderReceiptRuntimeProjection, error) {
	projectServerEvent, err := decommissionFinalizationServerEventRequired(head)
	if err != nil {
		return preparedProviderReceiptRuntimeProjection{}, fmt.Errorf(
			"%w: definitive provider absence requires an exact terminal RuntimeServer head: %v",
			ErrLeaseFence, err,
		)
	}
	if err := requireNoUnsettledGenerationSideEffectsTx(ctx, tx, record.Command); err != nil {
		return preparedProviderReceiptRuntimeProjection{}, err
	}
	if err := requireDefinitiveGenerationAbsenceTx(ctx, tx, record, next); err != nil {
		return preparedProviderReceiptRuntimeProjection{}, err
	}
	var databaseNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		return preparedProviderReceiptRuntimeProjection{}, fmt.Errorf(
			"providercontrol: read decommission finalization database time: %w",
			err,
		)
	}
	databaseNow = databaseNow.UTC()
	custody, err := loadDecommissionReleaseCustodyTx(ctx, tx, record)
	if err != nil {
		return preparedProviderReceiptRuntimeProjection{}, err
	}
	var prepared preparedProviderReceiptRuntimeProjection
	if custody == decommissionReleaseManagedCapacity {
		if err := lockManagedRuntimeCapacityReservationTx(
			ctx,
			tx,
			record.Command.TenantID,
			record.Command.LeaseID,
			record.Command.ResourceGenerationID,
		); err != nil {
			return preparedProviderReceiptRuntimeProjection{}, err
		}
		prepared.capacityRelease = &managedRuntimeCapacityReleaseFact{
			TenantID: record.Command.TenantID, LeaseID: record.Command.LeaseID,
			ResourceGenerationID: record.Command.ResourceGenerationID,
			ServerID:             record.Command.RuntimeServerID, ServerGeneration: record.RuntimeServerGeneration,
			OperationID: record.Command.OperationID, Authority: providerAbsenceCapacityReleaseAuthority, ReceiptSequence: next.Sequence,
			ReceiptDigest: next.ReceiptDigest, ReleasedAt: databaseNow,
		}
	}
	if projectServerEvent {
		prepared.serverEvent = providerReceiptServerEvent(
			record,
			next,
			head,
			string(serverregistry.LifecycleDecommissioned),
			"provider_absent",
			&databaseNow,
		)
		// The same transaction holds the definitive absence observation and,
		// for commercial capacity, its release, so the server records verified
		// cleanup the owner can see instead of an unverified tombstone.
		prepared.serverEvent.Runtime.Metadata = map[string]any{
			"cleanup_state":                "absent",
			"provider_absence_verified":    true,
			"provider_absence_verified_at": databaseNow.UTC().Format(time.RFC3339Nano),
			"cleanup_complete":             true,
		}
	}
	return prepared, nil
}
