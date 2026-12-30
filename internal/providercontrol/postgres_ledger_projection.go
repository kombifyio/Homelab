package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"time"
)

func insertDesiredSpecTx(ctx context.Context, tx *sql.Tx, spec DesiredSpecRevision) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO provider_desired_spec_revisions (
			tenant_id, lease_id, revision, spec_ref, spec_digest, spec_json, created_at
		) VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7)
		ON CONFLICT (tenant_id, lease_id, revision) DO UPDATE
		SET spec_ref = EXCLUDED.spec_ref
		WHERE provider_desired_spec_revisions.spec_ref = EXCLUDED.spec_ref
		  AND provider_desired_spec_revisions.spec_digest = EXCLUDED.spec_digest
		  AND provider_desired_spec_revisions.spec_json = EXCLUDED.spec_json
		  AND provider_desired_spec_revisions.created_at = EXCLUDED.created_at
	`, spec.TenantID, spec.LeaseID, spec.Revision, spec.Ref, spec.Digest, []byte(spec.Payload), spec.CreatedAt)
	if err != nil {
		return fmt.Errorf("providercontrol: persist desired spec revision: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return fmt.Errorf("%w: desired spec revision is immutable", ErrLedgerConflict)
	}
	return nil
}

func insertReceiptTx(ctx context.Context, tx *sql.Tx, tenantID string, receipt providerexecutor.Receipt, payload []byte) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO provider_operation_receipts (
			tenant_id, operation_id, sequence, previous_receipt_digest,
			receipt_digest, status, phase, receipt_json, issued_at
		) VALUES ($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8::jsonb,$9)
	`, tenantID, receipt.OperationID, receipt.Sequence, receipt.PreviousReceiptDigest,
		receipt.ReceiptDigest, receipt.Status, receipt.Phase, payload, receipt.IssuedAt)
	if err != nil {
		return fmt.Errorf("providercontrol: persist receipt: %w", err)
	}
	return nil
}

func upsertResourceTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	operationID string,
	sequence uint64,
	resource providerexecutor.ResourceBinding,
) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO provider_operation_resources (
			tenant_id, operation_id, binding_id, kind, native_ref,
			parent_binding_id, ownership_hash, disposition, observation,
			cleanup_state, first_receipt_sequence, last_receipt_sequence
		) VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10,$11,$11)
		ON CONFLICT (tenant_id, operation_id, binding_id) DO UPDATE
		SET observation = EXCLUDED.observation,
			cleanup_state = EXCLUDED.cleanup_state,
			last_receipt_sequence = EXCLUDED.last_receipt_sequence
		WHERE provider_operation_resources.kind = EXCLUDED.kind
		  AND provider_operation_resources.native_ref = EXCLUDED.native_ref
		  AND provider_operation_resources.parent_binding_id IS NOT DISTINCT FROM EXCLUDED.parent_binding_id
		  AND provider_operation_resources.ownership_hash = EXCLUDED.ownership_hash
		  AND provider_operation_resources.disposition = EXCLUDED.disposition
	`, tenantID, operationID, resource.BindingID, resource.Kind, resource.NativeRef,
		resource.ParentBindingID, resource.OwnershipHash, resource.Disposition,
		resource.Observation, resource.Cleanup, sequence)
	if err != nil {
		return fmt.Errorf("providercontrol: persist resource %s: %w", resource.BindingID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return fmt.Errorf("%w: resource identity changed for %s", ErrLedgerConflict, resource.BindingID)
	}
	return nil
}

func insertEvidenceTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	operationID string,
	bindingID string,
	sequence uint64,
	evidence providerexecutor.Evidence,
) error {
	payload, err := json.Marshal(evidence)
	if err != nil {
		return fmt.Errorf("providercontrol: encode evidence: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO provider_operation_evidence (
			tenant_id, operation_id, binding_id, evidence_ref, evidence_digest,
			attestation_ref, attestation_digest, observation, source,
			definitive, collected_at, first_receipt_sequence, evidence_json
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb)
		ON CONFLICT (tenant_id, operation_id, evidence_ref) DO UPDATE
		SET evidence_ref = EXCLUDED.evidence_ref
		WHERE provider_operation_evidence.binding_id = EXCLUDED.binding_id
		  AND provider_operation_evidence.evidence_digest = EXCLUDED.evidence_digest
		  AND provider_operation_evidence.attestation_ref = EXCLUDED.attestation_ref
		  AND provider_operation_evidence.attestation_digest = EXCLUDED.attestation_digest
		  AND provider_operation_evidence.evidence_json = EXCLUDED.evidence_json
	`, tenantID, operationID, bindingID, evidence.Ref, evidence.Digest,
		evidence.AttestationRef, evidence.AttestationDigest, evidence.Observation,
		evidence.Source, evidence.Definitive, evidence.CollectedAt, sequence, payload)
	if err != nil {
		return fmt.Errorf("providercontrol: persist evidence %s: %w", evidence.Ref, err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return fmt.Errorf("%w: evidence envelope changed for %s", ErrLedgerConflict, evidence.Ref)
	}
	return nil
}

func validateDesiredSpecCustody(command providerexecutor.Command, spec *DesiredSpecRevision) error {
	if command.DesiredSpecHash == "" {
		if spec != nil {
			return fmt.Errorf("%w: unexpected desired spec custody record", ErrInvalidRequest)
		}
		return nil
	}
	if spec == nil || spec.TenantID != command.TenantID || spec.LeaseID != command.LeaseID ||
		spec.Ref != command.DesiredSpecRef || spec.Digest != command.DesiredSpecHash ||
		spec.Revision == 0 || spec.Revision > providerexecutor.MaxJSONSafeInteger || spec.CreatedAt.IsZero() {
		return fmt.Errorf("%w: desired spec custody does not match command", ErrInvalidRequest)
	}
	canonical, err := canonicalJSON(spec.Payload)
	if err != nil || string(canonical) != string(spec.Payload) ||
		sha256Digest(canonical) != spec.Digest {
		return fmt.Errorf("%w: desired spec custody payload or digest is invalid", ErrInvalidRequest)
	}
	return nil
}

func loadOperationTx(ctx context.Context, tx *sql.Tx, tenantID, operationID string, forUpdate bool) (OperationRecord, error) {
	return loadOperationProjectionTx(ctx, tx, tenantID, operationID, forUpdate, true)
}

// loadOperationAdmissionReplayTx validates the immutable operation envelope
// and durable projections without treating the current mutable lease head as
// execution admission. Claims and appends continue to use loadOperationTx and
// therefore retain the live lease/cancellation/tombstone fence.
func loadOperationAdmissionReplayTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	operationID string,
) (OperationRecord, error) {
	return loadOperationProjectionTx(ctx, tx, tenantID, operationID, false, false)
}

func loadOperationProjectionTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	operationID string,
	forUpdate bool,
	requireLiveLeaseFence bool,
) (OperationRecord, error) {
	query := `
		SELECT o.tenant_id, o.operation_id, o.lease_id, o.operation,
		       o.idempotency_key, o.adapter_id, o.command_digest, o.ledger_revision,
		       o.provision_dispatch_mode, o.requested_at,
		       o.head_sequence, o.head_receipt_digest, o.status, o.phase,
		       r.sequence, r.receipt_digest, r.status, r.phase,
		       o.command_json::text, r.receipt_json::text,
		       EXISTS (
		           SELECT 1 FROM provider_provision_dispatch_guards AS dispatch_guard
		           WHERE dispatch_guard.tenant_id = o.tenant_id
		             AND dispatch_guard.lease_id = o.lease_id
		             AND dispatch_guard.resource_generation_id =
		                 (o.command_json #>> '{command,resource_generation_id}')::uuid
		             AND (
		                dispatch_guard.operation_id <> o.operation_id
		                OR dispatch_guard.dispatch_mode = 'at_most_once_dispatch_manual_reconcile'
		                OR dispatch_guard.guard_origin = 'migration_quarantine'
		             )
		       ) AS dispatch_guarded,
		       EXISTS (
		           SELECT 1
		           FROM provider_operation_resource_free_terminalizations AS terminalization
		           WHERE terminalization.tenant_id = o.tenant_id
		             AND terminalization.operation_id = o.operation_id
		             AND terminalization.head_sequence = o.head_sequence
		             AND terminalization.head_receipt_digest = o.head_receipt_digest
		       ) AS resource_free_terminalized
		FROM provider_operations o
		JOIN provider_operation_receipts r
		  ON r.tenant_id = o.tenant_id
		 AND r.operation_id = o.operation_id
		 AND r.sequence = o.head_sequence
		WHERE o.tenant_id = $1 AND o.operation_id = $2
	`
	if forUpdate {
		query += " FOR UPDATE OF o"
	}
	stored, commandPayload, receiptPayload, scanErr := scanStoredOperation(
		tx.QueryRowContext(ctx, query, tenantID, operationID),
	)
	if scanErr != nil {
		return OperationRecord{}, scanErr
	}
	var envelope operationEnvelope
	if decodeErr := json.Unmarshal(commandPayload, &envelope); decodeErr != nil {
		return OperationRecord{}, fmt.Errorf("providercontrol: decode operation envelope: %w", decodeErr)
	}
	if !isSupportedOperationEnvelopeVersion(envelope.SchemaVersion) {
		return OperationRecord{}, fmt.Errorf("%w: unsupported or legacy operation envelope %q", ErrExecutionAuthority, envelope.SchemaVersion)
	}
	record := OperationRecord{
		ExecutionAuthority:      envelope.ExecutionAuthority,
		ExecutionProfile:        envelope.ExecutionProfile,
		ProvisionDispatch:       ProvisionDispatchMode(stored.provisionDispatch),
		RuntimeServerGeneration: envelope.RuntimeServerGeneration,
		Command:                 envelope.Command,
	}
	if envelope.CreateRegion != nil {
		record.CreateRegion = *envelope.CreateRegion
	}
	if decodeErr := json.Unmarshal(receiptPayload, &record.Head); decodeErr != nil {
		return OperationRecord{}, fmt.Errorf("providercontrol: decode receipt: %w", decodeErr)
	}
	record.AutomationState = deriveOperationAutomationState(record, stored.dispatchGuarded)
	record.AutomationReasonCode = deriveOperationAutomationReasonCode(record, stored.dispatchGuarded)
	if stored.resourceFreeTerminalized {
		record.AutomationState = OperationAutomationComplete
		record.AutomationReasonCode = ""
	}
	if requireLiveLeaseFence {
		fence, err := loadLeaseExecutionFenceTx(ctx, tx, record.Command)
		if err != nil {
			return OperationRecord{}, err
		}
		if record.RuntimeServerGeneration < 1 ||
			record.RuntimeServerGeneration != fence.ServerGeneration {
			return OperationRecord{}, fmt.Errorf(
				"%w: operation runtime server generation %d does not match live generation %d",
				ErrLeaseFence,
				record.RuntimeServerGeneration,
				fence.ServerGeneration,
			)
		}
	}
	if projectionErr := validateStoredOperationProjection(stored, tenantID, operationID, record); projectionErr != nil {
		return OperationRecord{}, projectionErr
	}
	return record, nil
}

type storedOperationProjection struct {
	tenantID                 string
	operationID              string
	leaseID                  string
	operation                string
	idempotencyKey           string
	adapterID                string
	commandDigest            string
	ledgerRevision           int64
	provisionDispatch        string
	requestedAt              time.Time
	headSequence             int64
	headDigest               string
	operationStatus          string
	operationPhase           string
	receiptSequence          int64
	receiptDigest            string
	receiptStatus            string
	receiptPhase             string
	dispatchGuarded          bool
	resourceFreeTerminalized bool
}

func scanStoredOperation(row *sql.Row) (storedOperationProjection, []byte, []byte, error) {
	var stored storedOperationProjection
	var commandPayload, receiptPayload []byte
	scanErr := row.Scan(
		&stored.tenantID,
		&stored.operationID,
		&stored.leaseID,
		&stored.operation,
		&stored.idempotencyKey,
		&stored.adapterID,
		&stored.commandDigest,
		&stored.ledgerRevision,
		&stored.provisionDispatch,
		&stored.requestedAt,
		&stored.headSequence,
		&stored.headDigest,
		&stored.operationStatus,
		&stored.operationPhase,
		&stored.receiptSequence,
		&stored.receiptDigest,
		&stored.receiptStatus,
		&stored.receiptPhase,
		&commandPayload,
		&receiptPayload,
		&stored.dispatchGuarded,
		&stored.resourceFreeTerminalized,
	)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return storedOperationProjection{}, nil, nil, ErrOperationNotFound
	}
	if scanErr != nil {
		return storedOperationProjection{}, nil, nil, fmt.Errorf("providercontrol: load operation: %w", scanErr)
	}
	stored.requestedAt = stored.requestedAt.UTC()
	return stored, commandPayload, receiptPayload, nil
}

func validateStoredOperationProjection(
	stored storedOperationProjection,
	tenantID string,
	operationID string,
	record OperationRecord,
) error {
	if err := requireExecutionAuthority(record, ExecutionAuthorityHomelabProviderControl); err != nil {
		return err
	}
	if err := validateExecutionProfileSnapshot(record.ExecutionProfile, record.Command); err != nil {
		return fmt.Errorf("%w: stored execution profile is invalid: %v", ErrLedgerConflict, err)
	}
	if err := validateProvisionDispatchMode(record.Command.Operation, record.ProvisionDispatch); err != nil {
		return fmt.Errorf("%w: stored provision dispatch mode is invalid: %v", ErrLedgerConflict, err)
	}
	if record.Head.Sequence > providerexecutor.MaxJSONSafeInteger ||
		record.Command.LedgerRevision > providerexecutor.MaxJSONSafeInteger {
		return fmt.Errorf("%w: operation head projection does not match immutable payloads", ErrLedgerConflict)
	}
	expected := storedOperationProjection{
		tenantID:                 tenantID,
		operationID:              operationID,
		leaseID:                  record.Command.LeaseID,
		operation:                string(record.Command.Operation),
		idempotencyKey:           record.Command.IdempotencyKey,
		adapterID:                record.Command.AdapterID,
		commandDigest:            record.Command.CommandDigest,
		ledgerRevision:           int64(record.Command.LedgerRevision),
		provisionDispatch:        string(record.ProvisionDispatch),
		requestedAt:              record.Command.RequestedAt,
		headSequence:             int64(record.Head.Sequence),
		headDigest:               record.Head.ReceiptDigest,
		operationStatus:          string(record.Head.Status),
		operationPhase:           string(record.Head.Phase),
		receiptSequence:          int64(record.Head.Sequence),
		receiptDigest:            record.Head.ReceiptDigest,
		receiptStatus:            string(record.Head.Status),
		receiptPhase:             string(record.Head.Phase),
		dispatchGuarded:          stored.dispatchGuarded,
		resourceFreeTerminalized: stored.resourceFreeTerminalized,
	}
	if stored != expected || stored.headSequence <= 0 || stored.receiptSequence <= 0 {
		return fmt.Errorf("%w: operation head projection does not match immutable payloads", ErrLedgerConflict)
	}
	return nil
}

var _ Ledger = (*PostgresLedger)(nil)
