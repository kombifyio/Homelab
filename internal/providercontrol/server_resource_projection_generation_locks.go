package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

func lockProviderResourceGenerationTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) error {
	_, err := tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		command.TenantID,
		command.LeaseID+":"+command.ResourceGenerationID,
	)
	if err != nil {
		return fmt.Errorf("providercontrol: lock provider resource generation: %w", err)
	}
	return nil
}

func bindReceiptResourcesTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	next providerexecutor.Receipt,
) error {
	for _, resource := range next.Resources {
		if _, insertErr := tx.ExecContext(ctx, `
			INSERT INTO server_provider_resource_bindings (
				tenant_id, server_id, server_generation, lease_id,
				resource_generation_id, operation_id, binding_id, bound_at
			) VALUES ($1,$2,$3,$4,$5::uuid,$6,$7,clock_timestamp())
			ON CONFLICT (tenant_id, operation_id, binding_id) DO NOTHING
		`, record.Command.TenantID, record.Command.RuntimeServerID,
			record.RuntimeServerGeneration, record.Command.LeaseID,
			record.Command.ResourceGenerationID, record.Command.OperationID,
			resource.BindingID); insertErr != nil {
			return fmt.Errorf("providercontrol: bind provider resource to runtime server: %w", insertErr)
		}
		var serverID, leaseID, generationID string
		var serverGeneration int64
		if validateErr := tx.QueryRowContext(ctx, `
			SELECT server_id, server_generation, lease_id, resource_generation_id::text
			FROM server_provider_resource_bindings
			WHERE tenant_id = $1 AND operation_id = $2 AND binding_id = $3
		`, record.Command.TenantID, record.Command.OperationID, resource.BindingID).Scan(
			&serverID,
			&serverGeneration,
			&leaseID,
			&generationID,
		); validateErr != nil {
			return fmt.Errorf("providercontrol: validate provider resource runtime binding: %w", validateErr)
		}
		if serverID != record.Command.RuntimeServerID ||
			serverGeneration != record.RuntimeServerGeneration ||
			leaseID != record.Command.LeaseID ||
			generationID != record.Command.ResourceGenerationID {
			return fmt.Errorf(
				"%w: provider resource %q is already bound to another runtime generation",
				ErrLedgerConflict,
				resource.BindingID,
			)
		}
	}
	return nil
}

func loadReceiptRuntimeServerHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	serverID string,
) (receiptRuntimeServerHead, error) {
	var head receiptRuntimeServerHead
	var leaseID, providerRef sql.NullString
	var decommissionedAt sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT revision, generation, lease_id, provider_ref,
		       lifecycle_state, desired_state, decommissioned_at
		FROM servers
		WHERE tenant_id = current_setting('app.tenant_id', true) AND id = $1
		FOR UPDATE
	`, serverID).Scan(
		&head.Revision,
		&head.Generation,
		&leaseID,
		&providerRef,
		&head.LifecycleState,
		&head.DesiredState,
		&decommissionedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return receiptRuntimeServerHead{}, fmt.Errorf(
			"%w: runtime server %q no longer exists",
			ErrLeaseFence,
			serverID,
		)
	}
	if err != nil {
		return receiptRuntimeServerHead{}, fmt.Errorf(
			"providercontrol: lock runtime server receipt projection: %w",
			err,
		)
	}
	head.LeaseID = leaseID.String
	head.ProviderRef = providerRef.String
	if decommissionedAt.Valid {
		at := decommissionedAt.Time.UTC()
		head.DecommissionedAt = &at
	}
	return head, nil
}

func loadReceiptRuntimeLeaseHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	command providerexecutor.Command,
) (receiptRuntimeLeaseHead, error) {
	var head receiptRuntimeLeaseHead
	var cancelledAt sql.NullTime
	var runtimeServerID, resourceGenerationID sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT desired_state, cancelled_at, server_id, resource_generation_id
		FROM provider_control_lock_runtime_lease_projection($1)
	`, command.LeaseID).Scan(
		&head.DesiredState,
		&cancelledAt,
		&runtimeServerID,
		&resourceGenerationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return receiptRuntimeLeaseHead{}, fmt.Errorf(
			"%w: runtime lease %q no longer exists",
			ErrLeaseFence,
			command.LeaseID,
		)
	}
	if err != nil {
		return receiptRuntimeLeaseHead{}, fmt.Errorf(
			"providercontrol: read runtime lease receipt projection: %w",
			err,
		)
	}
	if !runtimeServerID.Valid || runtimeServerID.String != command.RuntimeServerID ||
		!resourceGenerationID.Valid ||
		resourceGenerationID.String != command.ResourceGenerationID {
		return receiptRuntimeLeaseHead{}, fmt.Errorf(
			"%w: runtime lease %q changed server or resource generation",
			ErrLeaseFence,
			command.LeaseID,
		)
	}
	if cancelledAt.Valid {
		at := cancelledAt.Time.UTC()
		head.CancelledAt = &at
	}
	return head, nil
}

func providerReceiptServerEvent(
	record OperationRecord,
	next providerexecutor.Receipt,
	head receiptRuntimeServerHead,
	lifecycle string,
	reason string,
	decommissionedAt *time.Time,
) *controlplane.ServerEvent {
	event := &controlplane.ServerEvent{
		TenantID: record.Command.TenantID, ServerID: record.Command.RuntimeServerID,
		ExpectedRevision: head.Revision, Generation: head.Generation,
		Authority: controlplane.ServerEventAuthorityControlPlane,
		Source:    providerReceiptFinalizerSource, SourceID: record.Command.OperationID,
		ObservedAt: next.IssuedAt.UTC(),
		Runtime: controlplane.ServerRuntime{
			LifecycleState: lifecycle, LifecycleReasonCode: reason,
			DecommissionedAt: decommissionedAt,
		},
		Evidence: map[string]any{
			"operation_id":           record.Command.OperationID,
			"operation":              string(record.Command.Operation),
			"receipt_sequence":       next.Sequence,
			"receipt_digest":         next.ReceiptDigest,
			"receipt_phase":          string(next.Phase),
			"lease_id":               record.Command.LeaseID,
			"lease_revision":         record.Command.LeaseRevision,
			"resource_generation_id": record.Command.ResourceGenerationID,
		},
	}
	supportContext := map[string]any{
		"operation_id":     record.Command.OperationID,
		"lease_id":         record.Command.LeaseID,
		"receipt_sequence": next.Sequence,
	}
	switch serverregistry.LifecycleState(lifecycle) {
	case serverregistry.LifecycleEnrolling:
		event.Outcome = providerEnrollmentOutcome(record.Command.ProviderID, supportContext)
	case serverregistry.LifecycleFailed:
		event.Outcome = providerFailedOutcome(record.Command.ProviderID, supportContext)
	case serverregistry.LifecycleDecommissioned:
		event.ClearOutcome = true
		event.OutcomeResetReason = "provider_absence_confirmed"
	}
	return event
}

// providerReceiptRuntimeTargetServerEvent writes only the classification that
// the provider receipt has proven. It intentionally leaves lifecycle, desired
// state and Guard-owned observations untouched.
func providerReceiptRuntimeTargetServerEvent(
	record OperationRecord,
	next providerexecutor.Receipt,
	head receiptRuntimeServerHead,
	target *providerRuntimeTargetProjection,
) *controlplane.ServerEvent {
	classification := serverregistry.UnknownRuntimeTarget()
	var metadata map[string]any
	if target != nil {
		classification = serverregistry.ManagedVPSRuntimeTarget(
			target.ProviderID, target.EngineVMID, target.LeaseID, target.ObservedAt,
		)
		if record.ExecutionProfile.CredentialMode == CredentialModeWorkerHeld {
			classification = serverregistry.SubstrateVMRuntimeTarget(target.EngineVMID, target.LeaseID, target.ObservedAt)
		}
		metadata = map[string]any{
			"engine_vm_id": target.EngineVMID, "runtime_public_ip": target.PublicIP,
			"runtime_ssh_host": target.PublicIP, "runtime_ssh_user": "kombify", "runtime_ssh_port": 22,
		}
	}
	event := &controlplane.ServerEvent{
		TenantID: record.Command.TenantID, ServerID: record.Command.RuntimeServerID,
		ExpectedRevision: head.Revision, Generation: head.Generation,
		Authority: controlplane.ServerEventAuthorityControlPlane,
		Source:    providerReceiptFinalizerSource, SourceID: record.Command.OperationID,
		ObservedAt: next.IssuedAt.UTC(),
		Runtime: controlplane.ServerRuntime{
			RuntimeTarget: classification,
			Metadata:      metadata,
		},
		Evidence: map[string]any{
			"operation_id": record.Command.OperationID, "receipt_sequence": next.Sequence,
			"receipt_digest": next.ReceiptDigest, "lease_id": record.Command.LeaseID,
			"resource_generation_id": record.Command.ResourceGenerationID,
		},
	}
	if serverregistry.LifecycleState(head.LifecycleState) == serverregistry.LifecycleEnrolling {
		event.Outcome = providerEnrollmentOutcome(record.Command.ProviderID, map[string]any{
			"operation_id":     record.Command.OperationID,
			"lease_id":         record.Command.LeaseID,
			"receipt_sequence": next.Sequence,
		})
	}
	return event
}
