package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
	"strings"
)

const (
	tenantContextKey                = "app.tenant_id"
	claimCapabilityContextKey       = "app.provider_execution_claim_token"
	claimOwnerContextKey            = "app.provider_execution_claim_owner"
	operationEnvelopeVersion        = "techstack.provider-control-operation/v1"
	operationEnvelopeVersionForward = "homelab.provider-control-operation/v1"
)

func isSupportedOperationEnvelopeVersion(version string) bool {
	return version == operationEnvelopeVersion || version == operationEnvelopeVersionForward
}

type operationEnvelope struct {
	SchemaVersion           string                   `json:"schema_version"`
	ExecutionAuthority      ExecutionAuthority       `json:"execution_authority"`
	ExecutionProfile        ExecutionProfileSnapshot `json:"execution_profile"`
	RuntimeServerGeneration int64                    `json:"runtime_server_generation,omitempty"`
	Command                 providerexecutor.Command `json:"command"`
	CreateRegion            *string                  `json:"create_region,omitempty"`
}

// PostgresLedger persists commands, the append-only receipt chain, resource
// custody, and immutable evidence in tenant-RLS-scoped tables.
type PostgresLedger struct {
	createRegions     *Registry
	db                *sql.DB
	verifier          providerexecutor.EvidenceVerifier
	claimCredentials  claimCredentialAuthorizer
	runtimeProjection providerReceiptRuntimeProjector
}

// NewPostgresLedger creates a tenant-RLS-scoped provider execution ledger.
func NewPostgresLedger(db *sql.DB, verifier providerexecutor.EvidenceVerifier) (*PostgresLedger, error) {
	if db == nil {
		return nil, fmt.Errorf("%w: database is required", ErrInvalidRequest)
	}
	return &PostgresLedger{
		db: db, verifier: verifier, claimCredentials: postgresClaimCredentialAuthorizer{},
		runtimeProjection: newPostgresProviderReceiptRuntimeProjector(db),
	}, nil
}

// BeginOperation atomically persists an immutable command, optional desired
// spec revision, and its coordinator-owned initial receipt.
func (l *PostgresLedger) BeginOperation(
	ctx context.Context,
	authority ExecutionAuthority,
	profile ExecutionProfileSnapshot,
	provisionDispatch ProvisionDispatchMode,
	command providerexecutor.Command,
	initial providerexecutor.Receipt,
	desiredSpec *DesiredSpecRevision,
) (OperationRecord, bool, error) {
	if l == nil || l.db == nil {
		return OperationRecord{}, false, fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	var record OperationRecord
	var created bool
	err := l.withTenant(ctx, command.TenantID, func(tx *sql.Tx) error {
		var txErr error
		record, created, txErr = l.beginOperationInTx(
			ctx, tx, authority, profile, provisionDispatch, command, initial, desiredSpec,
		)
		return txErr
	})
	if err != nil {
		return OperationRecord{}, false, err
	}
	return record, created, nil
}

func (l *PostgresLedger) beginOperationInTx(
	ctx context.Context,
	tx *sql.Tx,
	authority ExecutionAuthority,
	profile ExecutionProfileSnapshot,
	provisionDispatch ProvisionDispatchMode,
	command providerexecutor.Command,
	initial providerexecutor.Receipt,
	desiredSpec *DesiredSpecRevision,
) (OperationRecord, bool, error) {
	if l == nil || l.db == nil || tx == nil {
		return OperationRecord{}, false, fmt.Errorf("%w: ledger database and transaction are required", ErrInvalidRequest)
	}
	if validationErr := validateBeginOperation(ctx, authority, profile, provisionDispatch, command, initial, desiredSpec); validationErr != nil {
		return OperationRecord{}, false, validationErr
	}
	var createRegion *string
	if command.Operation == providerexecutor.OperationProvision {
		var region, custodyClass string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(lease_json->'resource'->>'region',''),COALESCE(lease_json->>'custody_class','') FROM techstack_vm_leases WHERE tenant_id=$1 AND id=$2`, command.TenantID, command.LeaseID).Scan(&region, &custodyClass); err != nil {
			return OperationRecord{}, false, err
		}
		if custodyClass != "customer_substrate" && l.createRegions != nil {
			var err error
			region, err = l.createRegions.CanonicalCreateRegion(command.ProviderID, profile.OfferingID, region)
			if err != nil {
				return OperationRecord{}, false, err
			}
		}
		region = strings.ToLower(strings.TrimSpace(region))
		createRegion = &region
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provider_operations WHERE tenant_id=$1 AND operation_id=$2)`, command.TenantID, command.OperationID).Scan(&exists); err != nil {
			return OperationRecord{}, false, err
		}
		if !exists && custodyClass != "customer_substrate" {
			if err := requireCreateProtectionTx(ctx, tx, command.TenantID, command.ProviderID, region); err != nil {
				return OperationRecord{}, false, err
			}
		}
	}
	fence, fenceErr := loadLeaseExecutionFenceTx(ctx, tx, command)
	if fenceErr != nil {
		return OperationRecord{}, false, fenceErr
	}
	if command.Operation == providerexecutor.OperationReconcile ||
		command.Operation == providerexecutor.OperationDecommission {
		if l.runtimeProjection == nil {
			return OperationRecord{}, false, fmt.Errorf(
				"%w: mutation resource projection is not configured",
				ErrInvalidRequest,
			)
		}
		if validationErr := l.runtimeProjection.ValidateMutationStartTx(
			ctx, tx, command, fence.ServerGeneration,
		); validationErr != nil {
			return OperationRecord{}, false, validationErr
		}
	}
	envelope := operationEnvelope{
		SchemaVersion: operationEnvelopeVersion, ExecutionAuthority: authority,
		ExecutionProfile: profile, RuntimeServerGeneration: fence.ServerGeneration,
		Command:      command,
		CreateRegion: createRegion,
	}
	commandJSON, err := json.Marshal(envelope)
	if err != nil {
		return OperationRecord{}, false, fmt.Errorf("providercontrol: encode operation envelope: %w", err)
	}
	receiptJSON, err := json.Marshal(initial)
	if err != nil {
		return OperationRecord{}, false, fmt.Errorf("providercontrol: encode initial receipt: %w", err)
	}
	return l.beginOperationTx(
		ctx, tx, authority, profile, provisionDispatch, command, initial, desiredSpec,
		fence.ServerGeneration, createRegion, commandJSON, receiptJSON,
	)
}

func validateBeginOperation(
	ctx context.Context,
	authority ExecutionAuthority,
	profile ExecutionProfileSnapshot,
	provisionDispatch ProvisionDispatchMode,
	command providerexecutor.Command,
	initial providerexecutor.Receipt,
	desiredSpec *DesiredSpecRevision,
) error {
	if err := validateExecutionAuthority(authority); err != nil {
		return err
	}
	if validationErr := command.Validate(); validationErr != nil {
		return validationErr
	}
	if validationErr := validateExecutionProfileSnapshot(profile, command); validationErr != nil {
		return validationErr
	}
	if validationErr := validateProvisionDispatchMode(command.Operation, provisionDispatch); validationErr != nil {
		return validationErr
	}
	if profile.ProvisionDispatchMode != provisionDispatch {
		return fmt.Errorf("%w: operation dispatch mode must copy its execution-profile pin", ErrLedgerConflict)
	}
	if command.LedgerRevision > providerexecutor.MaxJSONSafeInteger {
		return fmt.Errorf("%w: ledger revision must fit the JSON-safe integer range", ErrInvalidRequest)
	}
	if validationErr := initial.ValidateFor(ctx, command, nil); validationErr != nil {
		return validationErr
	}
	return validateDesiredSpecCustody(command, desiredSpec)
}

func (l *PostgresLedger) beginOperationTx(
	ctx context.Context,
	tx *sql.Tx,
	authority ExecutionAuthority,
	profile ExecutionProfileSnapshot,
	provisionDispatch ProvisionDispatchMode,
	command providerexecutor.Command,
	initial providerexecutor.Receipt,
	desiredSpec *DesiredSpecRevision,
	runtimeServerGeneration int64,
	createRegion *string,
	commandJSON []byte,
	receiptJSON []byte,
) (OperationRecord, bool, error) {
	if runtimeServerGeneration < 1 {
		return OperationRecord{}, false, fmt.Errorf("%w: runtime server generation pin is required", ErrLeaseFence)
	}
	if desiredSpec != nil {
		if insertErr := insertDesiredSpecTx(ctx, tx, *desiredSpec); insertErr != nil {
			return OperationRecord{}, false, insertErr
		}
	}
	desiredRevision := desiredSpecRevision(desiredSpec)
	result, insertErr := tx.ExecContext(ctx, `
		INSERT INTO provider_operations (
			tenant_id, operation_id, lease_id, operation, idempotency_key,
			adapter_id, command_digest, command_json, ledger_revision,
			desired_spec_revision, provision_dispatch_mode, status, phase, head_sequence,
			head_receipt_digest, requested_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10,$11,$12,$13,$14,$15,$16,now(),now())
		ON CONFLICT DO NOTHING
	`,
		command.TenantID, command.OperationID, command.LeaseID, command.Operation,
		command.IdempotencyKey, command.AdapterID, command.CommandDigest, commandJSON,
		command.LedgerRevision, desiredRevision, provisionDispatch, initial.Status, initial.Phase,
		initial.Sequence, initial.ReceiptDigest, command.RequestedAt,
	)
	if insertErr != nil {
		return OperationRecord{}, false, fmt.Errorf("providercontrol: insert operation: %w", insertErr)
	}
	rows, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		return OperationRecord{}, false, fmt.Errorf("providercontrol: inspect operation insert: %w", rowsErr)
	}
	if rows == 1 {
		if receiptErr := insertReceiptTx(ctx, tx, command.TenantID, initial, receiptJSON); receiptErr != nil {
			return OperationRecord{}, false, receiptErr
		}
		record := OperationRecord{
			ExecutionAuthority: authority, ExecutionProfile: profile,
			ProvisionDispatch: provisionDispatch, AutomationState: OperationAutomationRunnable,
			RuntimeServerGeneration: runtimeServerGeneration,
			Command:                 command, Head: initial,
		}
		if createRegion != nil {
			record.CreateRegion = *createRegion
		}
		return record, true, nil
	}

	existing, loadErr := loadOperationTx(ctx, tx, command.TenantID, command.OperationID, false)
	if errors.Is(loadErr, ErrOperationNotFound) {
		existing, loadErr = loadOperationByScopeTx(ctx, tx, command)
	}
	if loadErr != nil {
		return OperationRecord{}, false, loadErr
	}
	if err := requireExecutionAuthority(existing, authority); err != nil {
		return OperationRecord{}, false, err
	}
	if existing.ExecutionProfile != profile {
		return OperationRecord{}, false, fmt.Errorf("%w: execution profile changed across replay", ErrLedgerConflict)
	}
	if existing.ProvisionDispatch != provisionDispatch {
		return OperationRecord{}, false, fmt.Errorf("%w: provision dispatch mode changed across replay", ErrLedgerConflict)
	}
	if replayErr := providerexecutor.ValidateReplay(existing.Command, command); replayErr != nil {
		return OperationRecord{}, false, replayErr
	}
	if validationErr := existing.Head.ValidateFor(ctx, existing.Command, l.verifier); validationErr != nil {
		return OperationRecord{}, false, fmt.Errorf("providercontrol: invalid stored ledger head: %w", validationErr)
	}
	return existing, false, nil
}

func loadOperationByScopeTx(ctx context.Context, tx *sql.Tx, command providerexecutor.Command) (OperationRecord, error) {
	var operationID string
	err := tx.QueryRowContext(ctx, `
		SELECT operation_id
		FROM provider_operations
		WHERE tenant_id = $1 AND lease_id = $2 AND operation = $3 AND idempotency_key = $4
	`, command.TenantID, command.LeaseID, command.Operation, command.IdempotencyKey).Scan(&operationID)
	if errors.Is(err, sql.ErrNoRows) {
		return OperationRecord{}, ErrOperationNotFound
	}
	if err != nil {
		return OperationRecord{}, fmt.Errorf("providercontrol: load operation by idempotency scope: %w", err)
	}
	return loadOperationTx(ctx, tx, command.TenantID, operationID, false)
}

func desiredSpecRevision(spec *DesiredSpecRevision) any {
	if spec == nil {
		return nil
	}
	return spec.Revision
}

// LoadOperation loads the validated current ledger head for one tenant.
func (l *PostgresLedger) LoadOperation(ctx context.Context, tenantID, operationID string) (OperationRecord, error) {
	if l == nil || l.db == nil {
		return OperationRecord{}, fmt.Errorf("%w: ledger database is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	operationID = strings.TrimSpace(operationID)
	if tenantID == "" || operationID == "" {
		return OperationRecord{}, fmt.Errorf("%w: tenant and operation id are required", ErrInvalidRequest)
	}
	var record OperationRecord
	err := l.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		// Read projections remain available after an exact terminal
		// decommission tombstone. Every write/claim path independently reloads
		// the strict live lease fence before an adapter or mutation can run.
		loaded, loadErr := loadOperationProjectionTx(
			ctx, tx, tenantID, operationID, false, false,
		)
		if loadErr != nil {
			return loadErr
		}
		if validationErr := validateOperationRecord(ctx, loaded, l.verifier); validationErr != nil {
			return validationErr
		}
		record = loaded
		return nil
	})
	return record, err
}
