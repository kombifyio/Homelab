package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

const provisionResolutionTokenContextKey = "app.provider_resolution_token"

// ProvisionResolutionStore is the durable internal seam used by a future
// admin-authorized Operator Reconcile application. It performs no discovery
// network call and exposes no dispatch or retry capability.
type ProvisionResolutionStore interface {
	LoadProvisionResolutionRevision(context.Context, string, string) (uint64, error)
	LoadProvisionDiscovery(context.Context, string, string, string) (ProvisionDiscoveryObservation, bool, error)
	RecordProvisionDiscovery(context.Context, RecordProvisionDiscoveryRequest) (ProvisionDiscoveryObservation, bool, error)
	CommitProvisionResolution(context.Context, ProvisionResolutionRequest) (ProvisionResolutionDecision, OperationRecord, bool, error)
}

// LoadProvisionResolutionRevision returns the durable revision that selects
// the next immutable discovery/decision replay keys.
func (s *PostgresProvisionResolutionStore) LoadProvisionResolutionRevision(
	ctx context.Context,
	tenantID, operationID string,
) (uint64, error) {
	if s == nil || s.ledger == nil || s.verifier == nil {
		return 0, fmt.Errorf("%w: provision resolution store is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	operationID = strings.TrimSpace(operationID)
	if err := validateResolutionID("tenant_id", tenantID); err != nil {
		return 0, err
	}
	if err := validateResolutionID("operation_id", operationID); err != nil {
		return 0, err
	}
	var revision uint64
	err := s.ledger.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		resolutionContext, loadErr := loadProvisionResolutionContextTx(ctx, tx, tenantID, operationID)
		if loadErr == nil {
			revision = resolutionContext.binding.ResolutionRevision
		}
		return loadErr
	})
	return revision, err
}

// PostgresProvisionResolutionStore persists immutable discovery evidence and
// atomically adopts an exact candidate into the provider-control ledger.
type PostgresProvisionResolutionStore struct {
	ledger   *PostgresLedger
	verifier ProvisionResolutionVerifier
}

// NewPostgresProvisionResolutionStore creates a fail-closed store. A verifier
// is mandatory even for a zero-candidate observation because resource-less
// provider searches cannot be represented by providerexecutor evidence.
func NewPostgresProvisionResolutionStore(
	ledger *PostgresLedger,
	verifier ProvisionResolutionVerifier,
) (*PostgresProvisionResolutionStore, error) {
	if ledger == nil || ledger.db == nil || verifier == nil {
		return nil, fmt.Errorf("%w: ledger and provision resolution verifier are required", ErrInvalidRequest)
	}
	return &PostgresProvisionResolutionStore{ledger: ledger, verifier: verifier}, nil
}

type provisionResolutionContext struct {
	record  OperationRecord
	binding provisionDiscoveryBinding
}

// LoadProvisionDiscovery returns the immutable observation for an exact
// operation/idempotency tuple. Operator tooling uses this only to resume a
// decision after discovery was durably recorded but the subsequent CAS did
// not commit. The caller must reverify the provider state before deciding.
func (s *PostgresProvisionResolutionStore) LoadProvisionDiscovery(
	ctx context.Context,
	tenantID, operationID, idempotencyKey string,
) (ProvisionDiscoveryObservation, bool, error) {
	if s == nil || s.ledger == nil || s.verifier == nil {
		return ProvisionDiscoveryObservation{}, false, fmt.Errorf("%w: provision resolution store is not configured", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	operationID = strings.TrimSpace(operationID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	for name, value := range map[string]string{
		"tenant_id": tenantID, "operation_id": operationID, "idempotency_key": idempotencyKey,
	} {
		if err := validateResolutionID(name, value); err != nil {
			return ProvisionDiscoveryObservation{}, false, err
		}
	}
	var observation ProvisionDiscoveryObservation
	var found bool
	err := s.ledger.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var loadErr error
		observation, found, loadErr = loadProvisionDiscoveryByIdempotencyTx(
			ctx, tx, tenantID, operationID, idempotencyKey,
		)
		return loadErr
	})
	return observation, found, err
}

// RecordProvisionDiscovery appends one certified, read-only discovery
// snapshot. It never mutates an operation, claim, guard, or provider resource.
func (s *PostgresProvisionResolutionStore) RecordProvisionDiscovery(
	ctx context.Context,
	req RecordProvisionDiscoveryRequest,
) (ProvisionDiscoveryObservation, bool, error) {
	if s == nil || s.ledger == nil || s.verifier == nil {
		return ProvisionDiscoveryObservation{}, false, fmt.Errorf("%w: provision resolution store is not configured", ErrInvalidRequest)
	}
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OperationID = strings.TrimSpace(req.OperationID)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)

	var existing ProvisionDiscoveryObservation
	var found bool
	if err := s.ledger.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var loadErr error
		existing, found, loadErr = loadProvisionDiscoveryByIdempotencyTx(ctx, tx, req.TenantID, req.OperationID, req.IdempotencyKey)
		return loadErr
	}); err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	if found {
		if !provisionDiscoveryRequestMatches(existing, req) {
			return ProvisionDiscoveryObservation{}, false, ErrProvisionResolutionConflict
		}
		return existing, false, nil
	}

	var resolutionContext provisionResolutionContext
	if err := s.ledger.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var loadErr error
		resolutionContext, loadErr = loadProvisionResolutionContextTx(ctx, tx, req.TenantID, req.OperationID)
		return loadErr
	}); err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	resolutionContext.binding.ObservationID = deterministicProvisionObservationID(req)
	observation, err := sealProvisionDiscoveryObservation(
		ctx, resolutionContext.record, resolutionContext.binding, req, s.verifier,
	)
	if err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	candidateJSON, err := json.Marshal(observation.Candidates)
	if err != nil {
		return ProvisionDiscoveryObservation{}, false, fmt.Errorf("providercontrol: encode provision candidates: %w", err)
	}

	created := false
	err = s.ledger.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var recordErr error
		observation, created, recordErr = recordProvisionDiscoveryTx(
			ctx, tx, req, resolutionContext, observation, candidateJSON,
		)
		return recordErr
	})
	if err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	return observation, created, nil
}

func recordProvisionDiscoveryTx(
	ctx context.Context,
	tx *sql.Tx,
	req RecordProvisionDiscoveryRequest,
	resolutionContext provisionResolutionContext,
	observation ProvisionDiscoveryObservation,
	candidateJSON []byte,
) (ProvisionDiscoveryObservation, bool, error) {
	if err := lockProvisionResolutionOperationTx(ctx, tx, req.TenantID, req.OperationID); err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	replay, found, err := loadProvisionDiscoveryByIdempotencyTx(
		ctx, tx, req.TenantID, req.OperationID, req.IdempotencyKey,
	)
	if err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	if found {
		if replay.RequestDigest != observation.RequestDigest {
			return ProvisionDiscoveryObservation{}, false, ErrProvisionResolutionConflict
		}
		return replay, false, nil
	}
	current, err := loadProvisionResolutionContextTx(ctx, tx, req.TenantID, req.OperationID)
	if err != nil {
		return ProvisionDiscoveryObservation{}, false, err
	}
	if !sameProvisionResolutionContext(current, resolutionContext) {
		return ProvisionDiscoveryObservation{}, false, ErrProvisionResolutionConflict
	}
	err = tx.QueryRowContext(ctx, `
			INSERT INTO provider_provision_discovery_observations (
				tenant_id, operation_id, observation_id, lease_id, lease_revision,
				server_id, resource_generation_id, head_sequence, head_receipt_digest,
				observed_resolution_revision, adapter_manifest_hash,
				prepared_request_digest, credential_version_hash, provider_scope_hash,
				correlation_hash, guarded_at, candidate_count, candidate_graphs_json,
				observation_ref, observation_digest, attestation_ref, attestation_digest,
				collected_at, requested_by_subject_id, idempotency_key, request_digest,
				snapshot_digest, recorded_at
			) VALUES (
				$1,$2,$3::uuid,$4,$5,$6,$7::uuid,$8,$9,$10,$11,
				$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,
				clock_timestamp()
			)
			ON CONFLICT (tenant_id, operation_id, idempotency_key) DO NOTHING
			RETURNING recorded_at
		`, observation.TenantID, observation.OperationID, observation.ObservationID,
		observation.LeaseID, int64(observation.LeaseRevision), observation.RuntimeServerID, // #nosec G115 -- the sealed command bounds lease revisions to MaxJSONSafeInteger.
		observation.ResourceGenerationID, int64(observation.HeadSequence), observation.HeadReceiptDigest, // #nosec G115 -- the sealed receipt and resolution guard bound the head sequence.
		int64(observation.ObservedResolutionRevision), observation.AdapterManifestHash, // #nosec G115 -- validateProvisionResolutionGuard reserves room below MaxJSONSafeInteger.
		observation.PreparedBinding.RequestDigest, observation.PreparedBinding.CredentialVersionHash,
		observation.PreparedBinding.ProviderScopeHash, observation.PreparedBinding.CorrelationHash,
		observation.GuardedAt, len(observation.Candidates), candidateJSON, observation.ObservationRef, observation.ObservationDigest,
		observation.AttestationRef, observation.AttestationDigest, observation.CollectedAt,
		observation.RequestedBySubjectID, observation.IdempotencyKey, observation.RequestDigest,
		observation.SnapshotDigest,
	).Scan(&observation.RecordedAt)
	if errors.Is(err, sql.ErrNoRows) {
		replay, found, replayErr := loadProvisionDiscoveryByIdempotencyTx(
			ctx, tx, req.TenantID, req.OperationID, req.IdempotencyKey,
		)
		if replayErr != nil {
			return ProvisionDiscoveryObservation{}, false, replayErr
		}
		if !found || replay.RequestDigest != observation.RequestDigest {
			return ProvisionDiscoveryObservation{}, false, ErrProvisionResolutionConflict
		}
		return replay, false, nil
	}
	if err != nil {
		return ProvisionDiscoveryObservation{}, false, fmt.Errorf("providercontrol: record provision discovery: %w", err)
	}
	return observation, true, nil
}

// CommitProvisionResolution derives the outcome from the immutable discovery
// snapshot. Exact-one adoption, its receipt/resource/evidence custody, and the
// operation-head CAS commit atomically; the other outcomes append only the
// decision and keep the accepted head blocked.
func (s *PostgresProvisionResolutionStore) CommitProvisionResolution(
	ctx context.Context,
	req ProvisionResolutionRequest,
) (ProvisionResolutionDecision, OperationRecord, bool, error) {
	if s == nil || s.ledger == nil || s.verifier == nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, fmt.Errorf("%w: provision resolution store is not configured", ErrInvalidRequest)
	}
	sealedRequest, err := sealProvisionResolutionRequest(req)
	if err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}

	existing, existingFound, err := s.loadProvisionResolutionReplay(ctx, sealedRequest)
	if err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}
	if existingFound {
		return existing.decision, existing.record, false, nil
	}

	resolutionContext, observation, err := s.loadProvisionResolutionInputs(ctx, sealedRequest)
	if err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}
	if err := verifyProvisionResolutionOperatorAttestation(observation, sealedRequest); err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}
	if err := s.verifier.VerifyProvisionDecision(ctx, resolutionContext.record, observation, sealedRequest); err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false,
			provisionResolutionVerificationError(ctx, err)
	}
	token, err := executionClaimToken()
	if err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}

	result, err := s.commitProvisionResolution(ctx, sealedRequest, resolutionContext, token)
	if err != nil {
		return ProvisionResolutionDecision{}, OperationRecord{}, false, err
	}
	return result.decision, result.record, result.created, nil
}

type provisionResolutionCommitResult struct {
	decision ProvisionResolutionDecision
	record   OperationRecord
	created  bool
}

func (s *PostgresProvisionResolutionStore) loadProvisionResolutionReplay(
	ctx context.Context,
	req ProvisionResolutionRequest,
) (provisionResolutionCommitResult, bool, error) {
	var result provisionResolutionCommitResult
	var found bool
	err := s.ledger.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var loadErr error
		result.decision, found, loadErr = loadProvisionDecisionByIdempotencyTx(
			ctx, tx, req.TenantID, req.OperationID, req.IdempotencyKey,
		)
		if loadErr != nil || !found {
			return loadErr
		}
		result.record, loadErr = loadOperationProjectionTx(
			ctx, tx, req.TenantID, req.OperationID, false, false,
		)
		return loadErr
	})
	if err != nil {
		return provisionResolutionCommitResult{}, false, err
	}
	if found && result.decision.RequestDigest != req.RequestDigest {
		return provisionResolutionCommitResult{}, false, ErrProvisionResolutionConflict
	}
	return result, found, nil
}

func (s *PostgresProvisionResolutionStore) loadProvisionResolutionInputs(
	ctx context.Context,
	req ProvisionResolutionRequest,
) (provisionResolutionContext, ProvisionDiscoveryObservation, error) {
	var resolutionContext provisionResolutionContext
	var observation ProvisionDiscoveryObservation
	err := s.ledger.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var loadErr error
		resolutionContext, loadErr = loadProvisionResolutionContextTx(
			ctx, tx, req.TenantID, req.OperationID,
		)
		if loadErr != nil {
			return loadErr
		}
		observation, loadErr = loadProvisionDiscoveryTx(
			ctx, tx, req.TenantID, req.OperationID,
			req.ObservationID, req.ObservationSnapshotDigest,
		)
		return loadErr
	})
	return resolutionContext, observation, err
}

func (s *PostgresProvisionResolutionStore) commitProvisionResolution(
	ctx context.Context,
	req ProvisionResolutionRequest,
	expected provisionResolutionContext,
	token string,
) (provisionResolutionCommitResult, error) {
	var result provisionResolutionCommitResult
	err := s.ledger.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var commitErr error
		result, commitErr = s.commitProvisionResolutionTx(ctx, tx, req, expected, token)
		return commitErr
	})
	return result, err
}

func (s *PostgresProvisionResolutionStore) commitProvisionResolutionTx(
	ctx context.Context,
	tx *sql.Tx,
	req ProvisionResolutionRequest,
	expected provisionResolutionContext,
	token string,
) (provisionResolutionCommitResult, error) {
	if err := lockProvisionResolutionOperationTx(ctx, tx, req.TenantID, req.OperationID); err != nil {
		return provisionResolutionCommitResult{}, err
	}
	if replay, found, err := loadProvisionResolutionReplayTx(ctx, tx, req); err != nil || found {
		return replay, err
	}

	current, decision, next, err := s.prepareProvisionResolutionDecisionTx(ctx, tx, req, expected)
	if err != nil {
		return provisionResolutionCommitResult{}, err
	}
	result, inserted, err := appendProvisionResolutionDecisionTx(ctx, tx, req, decision, token)
	if err != nil || !inserted {
		return result, err
	}
	result.record, err = s.finalizeProvisionResolutionDecisionTx(ctx, tx, current.record, result.decision, next)
	if err != nil {
		return provisionResolutionCommitResult{}, err
	}
	result.created = true
	return result, nil
}

func loadProvisionResolutionReplayTx(
	ctx context.Context,
	tx *sql.Tx,
	req ProvisionResolutionRequest,
) (provisionResolutionCommitResult, bool, error) {
	decision, found, err := loadProvisionDecisionByIdempotencyTx(
		ctx, tx, req.TenantID, req.OperationID, req.IdempotencyKey,
	)
	if err != nil || !found {
		return provisionResolutionCommitResult{}, found, err
	}
	if decision.RequestDigest != req.RequestDigest {
		return provisionResolutionCommitResult{}, false, ErrProvisionResolutionConflict
	}
	record, err := loadOperationProjectionTx(ctx, tx, req.TenantID, req.OperationID, false, false)
	if err != nil {
		return provisionResolutionCommitResult{}, false, err
	}
	return provisionResolutionCommitResult{decision: decision, record: record}, true, nil
}

func (s *PostgresProvisionResolutionStore) prepareProvisionResolutionDecisionTx(
	ctx context.Context,
	tx *sql.Tx,
	req ProvisionResolutionRequest,
	expected provisionResolutionContext,
) (provisionResolutionContext, ProvisionResolutionDecision, *providerexecutor.Receipt, error) {
	current, err := loadProvisionResolutionContextTx(ctx, tx, req.TenantID, req.OperationID)
	if err != nil {
		return provisionResolutionContext{}, ProvisionResolutionDecision{}, nil, err
	}
	if !sameProvisionResolutionContext(current, expected) {
		return provisionResolutionContext{}, ProvisionResolutionDecision{}, nil, ErrProvisionResolutionConflict
	}
	observation, err := loadProvisionDiscoveryTx(
		ctx, tx, req.TenantID, req.OperationID, req.ObservationID, req.ObservationSnapshotDigest,
	)
	if err != nil {
		return provisionResolutionContext{}, ProvisionResolutionDecision{}, nil, err
	}
	if observation.ObservedResolutionRevision != current.binding.ResolutionRevision {
		return provisionResolutionContext{}, ProvisionResolutionDecision{}, nil, ErrProvisionResolutionConflict
	}
	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return provisionResolutionContext{}, ProvisionResolutionDecision{}, nil,
			fmt.Errorf("providercontrol: read provision resolution database time: %w", err)
	}
	decision, err := deriveProvisionResolutionDecision(current.record, req, observation, dbNow)
	if err != nil {
		return provisionResolutionContext{}, ProvisionResolutionDecision{}, nil, err
	}
	decision, next, err := s.assembleProvisionResolutionReceipt(ctx, current.record, observation, decision, dbNow)
	return current, decision, next, err
}

func (s *PostgresProvisionResolutionStore) assembleProvisionResolutionReceipt(
	ctx context.Context,
	record OperationRecord,
	observation ProvisionDiscoveryObservation,
	decision ProvisionResolutionDecision,
	dbNow time.Time,
) (ProvisionResolutionDecision, *providerexecutor.Receipt, error) {
	if decision.Outcome != ProvisionResolutionAdoptedExactCandidate {
		return decision, nil, nil
	}
	assembled, err := providerexecutor.AssembleReceipt(ctx, providerexecutor.ExecutionRequest{
		Command: record.Command, Previous: record.Head,
	}, providerexecutor.ExecutionResult{
		Status: providerexecutor.StatusPending, Phase: providerexecutor.PhaseResourcesBound,
		Resources: observation.Candidates[0].Resources,
	}, dbNow, s.ledger.verifier)
	if err != nil {
		return ProvisionResolutionDecision{}, nil, err
	}
	decision.ResultReceiptSequence = assembled.Sequence
	decision.ResultReceiptDigest = assembled.ReceiptDigest
	decision.DecisionDigest = provisionResolutionDecisionDigest(decision)
	return decision, &assembled, nil
}

func appendProvisionResolutionDecisionTx(
	ctx context.Context,
	tx *sql.Tx,
	req ProvisionResolutionRequest,
	decision ProvisionResolutionDecision,
	token string,
) (provisionResolutionCommitResult, bool, error) {
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, provisionResolutionTokenContextKey, token); err != nil {
		return provisionResolutionCommitResult{}, false,
			fmt.Errorf("providercontrol: bind provision resolution transaction: %w", err)
	}
	var decidedAt time.Time
	insertErr := tx.QueryRowContext(ctx, `
		INSERT INTO provider_provision_resolution_decisions (
			tenant_id, operation_id, resolution_revision, observation_id,
			observation_snapshot_digest, expected_head_sequence, expected_head_receipt_digest,
			outcome, selected_candidate_digest, operator_subject_id,
			operator_attestation_ref, operator_attestation_digest, idempotency_key,
			request_digest, decision_digest, result_receipt_sequence,
			result_receipt_digest, decision_token_digest, decided_at
		) VALUES (
			$1,$2,$3,$4::uuid,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,
			clock_timestamp()
		)
		ON CONFLICT (tenant_id, operation_id, idempotency_key) DO NOTHING
		RETURNING decided_at
	`, decision.TenantID, decision.OperationID, int64(decision.ResolutionRevision), // #nosec G115 -- sealProvisionResolutionRequest reserves the bounded increment.
		decision.ObservationID, decision.ObservationSnapshotDigest, int64(decision.ExpectedHeadSequence), // #nosec G115 -- the sealed request bounds the sequence to MaxJSONSafeInteger.
		decision.ExpectedHeadReceiptDigest, decision.Outcome, nullableString(decision.SelectedCandidateDigest),
		decision.OperatorSubjectID, decision.OperatorAttestationRef, decision.OperatorAttestationDigest,
		decision.IdempotencyKey, decision.RequestDigest, decision.DecisionDigest,
		nullableUint64(decision.ResultReceiptSequence), nullableString(decision.ResultReceiptDigest),
		executionClaimTokenDigest(token),
	).Scan(&decidedAt)
	if errors.Is(insertErr, sql.ErrNoRows) {
		replay, found, err := loadProvisionResolutionReplayTx(ctx, tx, req)
		if err != nil {
			return provisionResolutionCommitResult{}, false, err
		}
		if !found {
			return provisionResolutionCommitResult{}, false, ErrProvisionResolutionConflict
		}
		return replay, false, nil
	}
	if insertErr != nil {
		return provisionResolutionCommitResult{}, false,
			fmt.Errorf("providercontrol: append provision resolution decision: %w", insertErr)
	}
	decision.DecidedAt = decidedAt
	return provisionResolutionCommitResult{decision: decision}, true, nil
}

func (s *PostgresProvisionResolutionStore) finalizeProvisionResolutionDecisionTx(
	ctx context.Context,
	tx *sql.Tx,
	record OperationRecord,
	decision ProvisionResolutionDecision,
	next *providerexecutor.Receipt,
) (OperationRecord, error) {
	if isTerminalHandleFreeAMOProvisionHead(record) {
		handled, err := s.ledger.finalizeFailedAMOResourceFreeTeardownTx(ctx, tx, record, decision)
		if err != nil {
			return OperationRecord{}, err
		}
		if !handled {
			return OperationRecord{}, fmt.Errorf(
				"%w: failed AMO zero-candidate decision did not terminalize its exact custody",
				ErrLedgerConflict,
			)
		}
	}
	result := record
	if next != nil {
		nextJSON, err := json.Marshal(next)
		if err != nil {
			return OperationRecord{}, fmt.Errorf("providercontrol: encode adopted provision receipt: %w", err)
		}
		if err := s.ledger.persistAcceptedReceiptTx(
			ctx,
			tx,
			record,
			record.Head,
			*next,
			nextJSON,
			"adopt operator-verified provision candidate",
		); err != nil {
			return OperationRecord{}, err
		}
		result.Head = *next
		result.AutomationState = OperationAutomationRunnable
		result.AutomationReasonCode = ""
	}
	if _, err := tx.ExecContext(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return OperationRecord{}, fmt.Errorf("providercontrol: validate provision resolution constraints: %w", err)
	}
	return result, nil
}

var _ ProvisionResolutionStore = (*PostgresProvisionResolutionStore)(nil)
