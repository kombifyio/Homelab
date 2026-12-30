package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// lockProvisionResolutionOperationTx is the first mutation lock for every
// discovery and decision transaction. Taking it before the operation row lock
// preserves one global lock order across Go and the Migration 031 triggers.
func lockProvisionResolutionOperationTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, operationID string,
) error {
	if _, err := tx.ExecContext(ctx, `
		SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))
	`, tenantID, operationID); err != nil {
		return fmt.Errorf("providercontrol: lock provision resolution operation: %w", err)
	}
	return nil
}

func loadProvisionResolutionContextTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, operationID string,
) (provisionResolutionContext, error) {
	record, err := loadOperationCustodyTx(ctx, tx, tenantID, operationID, true)
	if err != nil {
		return provisionResolutionContext{}, err
	}
	if err := validateProvisionResolutionHead(record); err != nil {
		return provisionResolutionContext{}, err
	}
	binding := provisionDiscoveryBinding{
		LeaseID: record.Command.LeaseID, LeaseRevision: record.Command.LeaseRevision,
		RuntimeServerID: record.Command.RuntimeServerID, ResourceGenerationID: record.Command.ResourceGenerationID,
	}
	// The operation advisory lock above already serializes resolution, and guard
	// rows are immutable. A row-locking SELECT would additionally require table
	// UPDATE authority and break the dedicated read/insert-only runtime role.
	if err := tx.QueryRowContext(ctx, `
		SELECT head_sequence, head_receipt_digest,
		       adapter_manifest_hash, prepared_request_digest,
		       credential_version_hash, provider_scope_hash, correlation_hash, guarded_at
		FROM provider_provision_dispatch_guards
		WHERE tenant_id = $1 AND operation_id = $2
		  AND dispatch_mode = 'at_most_once_dispatch_manual_reconcile'
		  AND guard_origin = 'first_claim'
	`, tenantID, operationID).Scan(
		&binding.HeadSequence,
		&binding.HeadReceiptDigest,
		&binding.AdapterManifestHash, &binding.PreparedBinding.RequestDigest,
		&binding.PreparedBinding.CredentialVersionHash, &binding.PreparedBinding.ProviderScopeHash,
		&binding.PreparedBinding.CorrelationHash, &binding.GuardedAt,
	); errors.Is(err, sql.ErrNoRows) {
		return provisionResolutionContext{}, ErrProvisionManualReconcile
	} else if err != nil {
		return provisionResolutionContext{}, fmt.Errorf("providercontrol: load provision resolution guard: %w", err)
	}
	if err := validateProvisionResolutionGuard(record, binding); err != nil {
		return provisionResolutionContext{}, err
	}
	binding.PreparedBinding.AdapterManifestHash = binding.AdapterManifestHash
	var terminal bool
	if err := tx.QueryRowContext(ctx, `
		SELECT coalesce(max(resolution_revision), 0),
		       coalesce(bool_or(outcome IN (
		           'adopted_exact_candidate', 'multiple_candidates_quarantined'
		       )), false)
		FROM provider_provision_resolution_decisions
		WHERE tenant_id = $1 AND operation_id = $2
	`, tenantID, operationID).Scan(&binding.ResolutionRevision, &terminal); err != nil {
		return provisionResolutionContext{}, fmt.Errorf("providercontrol: load provision resolution revision: %w", err)
	}
	if terminal {
		return provisionResolutionContext{}, ErrProvisionResolutionConflict
	}
	return provisionResolutionContext{record: record, binding: binding}, nil
}

func loadProvisionDiscoveryTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, operationID, observationID, snapshotDigest string,
) (ProvisionDiscoveryObservation, error) {
	query := `
		SELECT observation_id::text, lease_id, lease_revision, server_id,
		       resource_generation_id::text, head_sequence, head_receipt_digest,
		       observed_resolution_revision, adapter_manifest_hash,
		       prepared_request_digest, credential_version_hash, provider_scope_hash,
		       correlation_hash, guarded_at, candidate_graphs_json, observation_ref,
		       observation_digest, attestation_ref, attestation_digest, collected_at,
		       requested_by_subject_id, idempotency_key, request_digest,
		       snapshot_digest, recorded_at
		FROM provider_provision_discovery_observations
		WHERE tenant_id = $1 AND operation_id = $2 AND observation_id = $3::uuid`
	args := []any{tenantID, operationID, observationID}
	if snapshotDigest != "" {
		query += ` AND snapshot_digest = $4`
		args = append(args, snapshotDigest)
	}
	return scanProvisionDiscovery(tx.QueryRowContext(ctx, query, args...), tenantID, operationID)
}

func loadProvisionDiscoveryByIdempotencyTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, operationID, idempotencyKey string,
) (ProvisionDiscoveryObservation, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT observation_id::text, lease_id, lease_revision, server_id,
		       resource_generation_id::text, head_sequence, head_receipt_digest,
		       observed_resolution_revision, adapter_manifest_hash,
		       prepared_request_digest, credential_version_hash, provider_scope_hash,
		       correlation_hash, guarded_at, candidate_graphs_json, observation_ref,
		       observation_digest, attestation_ref, attestation_digest, collected_at,
		       requested_by_subject_id, idempotency_key, request_digest,
		       snapshot_digest, recorded_at
		FROM provider_provision_discovery_observations
		WHERE tenant_id = $1 AND operation_id = $2 AND idempotency_key = $3
	`, tenantID, operationID, idempotencyKey)
	observation, err := scanProvisionDiscovery(row, tenantID, operationID)
	if errors.Is(err, ErrOperationNotFound) {
		return ProvisionDiscoveryObservation{}, false, nil
	}
	return observation, err == nil, err
}

type rowScanner interface{ Scan(...any) error }

func scanProvisionDiscovery(row rowScanner, tenantID, operationID string) (ProvisionDiscoveryObservation, error) {
	observation := ProvisionDiscoveryObservation{TenantID: tenantID, OperationID: operationID}
	var leaseRevision, headSequence, resolutionRevision int64
	var candidatesJSON []byte
	err := row.Scan(
		&observation.ObservationID, &observation.LeaseID, &leaseRevision, &observation.RuntimeServerID,
		&observation.ResourceGenerationID, &headSequence, &observation.HeadReceiptDigest,
		&resolutionRevision, &observation.AdapterManifestHash,
		&observation.PreparedBinding.RequestDigest, &observation.PreparedBinding.CredentialVersionHash,
		&observation.PreparedBinding.ProviderScopeHash, &observation.PreparedBinding.CorrelationHash,
		&observation.GuardedAt, &candidatesJSON, &observation.ObservationRef, &observation.ObservationDigest,
		&observation.AttestationRef, &observation.AttestationDigest, &observation.CollectedAt,
		&observation.RequestedBySubjectID, &observation.IdempotencyKey, &observation.RequestDigest,
		&observation.SnapshotDigest, &observation.RecordedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ProvisionDiscoveryObservation{}, ErrOperationNotFound
	}
	if err != nil {
		return ProvisionDiscoveryObservation{}, fmt.Errorf("providercontrol: load provision discovery: %w", err)
	}
	if leaseRevision <= 0 || headSequence <= 0 || resolutionRevision < 0 {
		return ProvisionDiscoveryObservation{}, ErrProvisionResolutionConflict
	}
	observation.LeaseRevision = uint64(leaseRevision)
	observation.HeadSequence = uint64(headSequence)
	observation.ObservedResolutionRevision = uint64(resolutionRevision)
	observation.PreparedBinding.AdapterManifestHash = observation.AdapterManifestHash
	if err := json.Unmarshal(candidatesJSON, &observation.Candidates); err != nil {
		return ProvisionDiscoveryObservation{}, fmt.Errorf("providercontrol: decode provision candidates: %w", err)
	}
	return observation, nil
}

func loadProvisionDecisionByIdempotencyTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, operationID, idempotencyKey string,
) (ProvisionResolutionDecision, bool, error) {
	decision := ProvisionResolutionDecision{TenantID: tenantID, OperationID: operationID}
	var revision, headSequence int64
	var selected, resultDigest sql.NullString
	var resultSequence sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT resolution_revision, observation_id::text, observation_snapshot_digest,
		       expected_head_sequence, expected_head_receipt_digest, outcome,
		       selected_candidate_digest, operator_subject_id, operator_attestation_ref,
		       operator_attestation_digest, idempotency_key, request_digest,
		       decision_digest, result_receipt_sequence, result_receipt_digest, decided_at
		FROM provider_provision_resolution_decisions
		WHERE tenant_id = $1 AND operation_id = $2 AND idempotency_key = $3
	`, tenantID, operationID, idempotencyKey).Scan(
		&revision, &decision.ObservationID, &decision.ObservationSnapshotDigest,
		&headSequence, &decision.ExpectedHeadReceiptDigest, &decision.Outcome,
		&selected, &decision.OperatorSubjectID, &decision.OperatorAttestationRef,
		&decision.OperatorAttestationDigest, &decision.IdempotencyKey, &decision.RequestDigest,
		&decision.DecisionDigest, &resultSequence, &resultDigest, &decision.DecidedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ProvisionResolutionDecision{}, false, nil
	}
	if err != nil {
		return ProvisionResolutionDecision{}, false, fmt.Errorf("providercontrol: load provision resolution decision: %w", err)
	}
	if revision <= 0 || revision > int64(providerexecutor.MaxJSONSafeInteger) ||
		headSequence <= 0 || headSequence > int64(providerexecutor.MaxJSONSafeInteger) ||
		(resultSequence.Valid && (resultSequence.Int64 <= 0 ||
			resultSequence.Int64 > int64(providerexecutor.MaxJSONSafeInteger))) {
		return ProvisionResolutionDecision{}, false, ErrProvisionResolutionConflict
	}
	decision.ResolutionRevision = uint64(revision)
	decision.ExpectedHeadSequence = uint64(headSequence)
	if selected.Valid {
		decision.SelectedCandidateDigest = selected.String
	}
	if resultSequence.Valid {
		// #nosec G115 -- the compound check above bounds a present result sequence to the positive JSON-safe range.
		decision.ResultReceiptSequence = uint64(resultSequence.Int64)
	}
	if resultDigest.Valid {
		decision.ResultReceiptDigest = resultDigest.String
	}
	return decision, true, nil
}

func deterministicProvisionObservationID(req RecordProvisionDiscoveryRequest) string {
	name := strings.Join([]string{req.TenantID, req.OperationID, req.IdempotencyKey}, "\x00")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

func sameProvisionResolutionContext(left, right provisionResolutionContext) bool {
	return left.record.Command.CommandDigest == right.record.Command.CommandDigest &&
		left.record.Head.Sequence == right.record.Head.Sequence &&
		left.record.Head.ReceiptDigest == right.record.Head.ReceiptDigest &&
		left.binding.LeaseID == right.binding.LeaseID &&
		left.binding.LeaseRevision == right.binding.LeaseRevision &&
		left.binding.RuntimeServerID == right.binding.RuntimeServerID &&
		left.binding.ResourceGenerationID == right.binding.ResourceGenerationID &&
		left.binding.HeadSequence == right.binding.HeadSequence &&
		left.binding.HeadReceiptDigest == right.binding.HeadReceiptDigest &&
		left.binding.AdapterManifestHash == right.binding.AdapterManifestHash &&
		left.binding.PreparedBinding == right.binding.PreparedBinding &&
		left.binding.GuardedAt.Equal(right.binding.GuardedAt) &&
		left.binding.ResolutionRevision == right.binding.ResolutionRevision
}

func provisionDiscoveryRequestMatches(stored ProvisionDiscoveryObservation, req RecordProvisionDiscoveryRequest) bool {
	return stored.TenantID == strings.TrimSpace(req.TenantID) &&
		stored.OperationID == strings.TrimSpace(req.OperationID) &&
		stored.IdempotencyKey == strings.TrimSpace(req.IdempotencyKey) &&
		stored.RequestDigest == provisionDiscoveryRequestDigest(req)
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableUint64(value uint64) any {
	if value == 0 {
		return nil
	}
	// #nosec G115 -- the only caller passes zero or AssembleReceipt's JSON-safe sequence.
	return int64(value)
}
