package providercontrol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

type executionProfileResolveFunc func(context.Context, ProfileRequest) (ExecutionProfile, error)

func (c *Coordinator) prepareStartTx(ctx context.Context, tx *sql.Tx, req StartRequest) (preparedStart, error) {
	if c == nil || tx == nil {
		return preparedStart{}, fmt.Errorf("%w: coordinator and transaction are required", ErrInvalidRequest)
	}
	resolver, ok := c.profiles.(transactionalExecutionProfileResolver)
	if !ok || nilProviderControlInterface(resolver) {
		return preparedStart{}, fmt.Errorf("%w: execution profile resolver is not transaction-aware", ErrProfileUnavailable)
	}
	normalized, requestedAt, err := normalizeStartRequest(req)
	if err != nil {
		return preparedStart{}, err
	}
	desiredSpec, err := normalizeDesiredSpec(normalized, requestedAt)
	if err != nil {
		return preparedStart{}, err
	}
	return c.prepareNormalizedStart(
		ctx,
		normalized,
		requestedAt,
		desiredSpec,
		func(ctx context.Context, request ProfileRequest) (ExecutionProfile, error) {
			return resolver.ResolveExecutionProfileTx(ctx, tx, request)
		},
	)
}

func (c *Coordinator) prepareNormalizedStart(
	ctx context.Context,
	req StartRequest,
	requestedAt time.Time,
	desiredSpec *DesiredSpecRevision,
	resolve executionProfileResolveFunc,
) (preparedStart, error) {
	profile, err := resolve(ctx, ProfileRequest{
		TenantID: req.TenantID, LeaseID: req.LeaseID,
		LeaseRevision: req.LeaseRevision, RuntimeServerID: req.RuntimeServerID,
		ResourceGenerationID: req.ResourceGenerationID, Operation: req.Operation,
	})
	if err != nil {
		return preparedStart{}, fmt.Errorf("providercontrol: resolve profile: %w", err)
	}
	profile, profileSnapshot, err := normalizeExecutionProfile(profile)
	if err != nil {
		return preparedStart{}, fmt.Errorf("providercontrol: resolve profile: %w", err)
	}
	// Adapter admission precedes every durable operation write. Missing or
	// uncertified adapters must roll the surrounding native admission back.
	adapter, resolveErr := c.registry.resolveAdapter(profile.AdapterID)
	if resolveErr != nil {
		return preparedStart{}, resolveErr
	}
	if dispatchErr := adapter.validateProvisionDispatchPin(
		req.Operation, profile.ProvisionDispatchMode, profile.AdapterManifestHash,
	); dispatchErr != nil {
		return preparedStart{}, dispatchErr
	}
	provisionDispatch := profile.ProvisionDispatchMode
	desiredRef, desiredHash := "", ""
	if desiredSpec != nil {
		desiredRef, desiredHash = desiredSpec.Ref, desiredSpec.Digest
	}
	command, err := providerexecutor.SealCommand(providerexecutor.Command{
		Operation:              req.Operation,
		TenantID:               req.TenantID,
		LeaseID:                req.LeaseID,
		LeaseRevision:          req.LeaseRevision,
		RuntimeServerID:        req.RuntimeServerID,
		ResourceGenerationID:   req.ResourceGenerationID,
		IdempotencyKey:         req.IdempotencyKey,
		ProviderID:             profile.ProviderID,
		AdapterID:              profile.AdapterID,
		CustodyRef:             profile.CustodyRef,
		CustodyHash:            profile.CustodyHash,
		ConnectionRef:          profile.ConnectionRef,
		ConnectionHash:         profile.ConnectionHash,
		CapabilitySnapshotHash: profile.CapabilitySnapshotHash,
		ExecutionProfileHash:   profile.ExecutionProfileHash,
		LedgerRevision:         req.LedgerRevision,
		DesiredSpecRef:         desiredRef,
		DesiredSpecHash:        desiredHash,
		Targets:                req.Targets,
		RequestedAt:            requestedAt,
	})
	if err != nil {
		return preparedStart{}, err
	}
	initial, err := providerexecutor.InitialReceipt(command, requestedAt)
	if err != nil {
		return preparedStart{}, err
	}
	return preparedStart{
		request: req, desiredSpec: desiredSpec, profileSnapshot: profileSnapshot,
		provisionDispatch: provisionDispatch, command: command, initial: initial,
	}, nil
}

func (c *Coordinator) validateStartReplay(
	ctx context.Context,
	record OperationRecord,
	req StartRequest,
	desiredSpec *DesiredSpecRevision,
) (OperationRecord, bool, error) {
	if err := validateOperationRecord(ctx, record, c.verifier); err != nil {
		return OperationRecord{}, false, err
	}
	adapter, err := c.registry.resolveAdapter(record.Command.AdapterID)
	if err != nil {
		return OperationRecord{}, false, err
	}
	if record.ProvisionDispatch != record.ExecutionProfile.ProvisionDispatchMode {
		return OperationRecord{}, false, fmt.Errorf("%w: operation and execution-profile dispatch pins differ", ErrLedgerConflict)
	}
	if err := adapter.validateProvisionContinuationPin(
		req.Operation, record.ProvisionDispatch, record.ExecutionProfile.AdapterManifestHash,
		record.Head.Phase,
	); err != nil {
		return OperationRecord{}, false, err
	}
	desiredRef, desiredHash := "", ""
	if desiredSpec != nil {
		desiredRef, desiredHash = desiredSpec.Ref, desiredSpec.Digest
	}
	replay, err := providerexecutor.SealCommand(providerexecutor.Command{
		Operation:              req.Operation,
		TenantID:               req.TenantID,
		LeaseID:                req.LeaseID,
		LeaseRevision:          req.LeaseRevision,
		RuntimeServerID:        req.RuntimeServerID,
		ResourceGenerationID:   req.ResourceGenerationID,
		IdempotencyKey:         req.IdempotencyKey,
		ProviderID:             record.Command.ProviderID,
		AdapterID:              record.Command.AdapterID,
		CustodyRef:             record.Command.CustodyRef,
		CustodyHash:            record.Command.CustodyHash,
		ConnectionRef:          record.Command.ConnectionRef,
		ConnectionHash:         record.Command.ConnectionHash,
		CapabilitySnapshotHash: record.Command.CapabilitySnapshotHash,
		ExecutionProfileHash:   record.Command.ExecutionProfileHash,
		LedgerRevision:         req.LedgerRevision,
		DesiredSpecRef:         desiredRef,
		DesiredSpecHash:        desiredHash,
		Targets:                req.Targets,
		RequestedAt:            req.RequestedAt,
	})
	if err != nil {
		return OperationRecord{}, false, err
	}
	if err := providerexecutor.ValidateReplay(record.Command, replay); err != nil {
		return OperationRecord{}, false, err
	}
	return record, false, nil
}

func normalizeStartRequest(req StartRequest) (StartRequest, time.Time, error) {
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	req.RuntimeServerID = strings.TrimSpace(req.RuntimeServerID)
	req.ResourceGenerationID = strings.TrimSpace(req.ResourceGenerationID)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	if req.TenantID == "" || req.LeaseID == "" || req.RuntimeServerID == "" || req.IdempotencyKey == "" {
		return StartRequest{}, time.Time{}, fmt.Errorf("%w: tenant, lease, runtime server, and idempotency key are required", ErrInvalidRequest)
	}
	generationID, generationErr := uuid.Parse(req.ResourceGenerationID)
	if generationErr != nil || generationID == uuid.Nil || generationID.String() != req.ResourceGenerationID {
		return StartRequest{}, time.Time{}, fmt.Errorf("%w: resource_generation_id must be a canonical lowercase UUID", ErrInvalidRequest)
	}
	if !validOperation(req.Operation) {
		return StartRequest{}, time.Time{}, fmt.Errorf("%w: unsupported operation %q", ErrInvalidRequest, req.Operation)
	}
	if req.RequestedAt.IsZero() {
		return StartRequest{}, time.Time{}, fmt.Errorf("%w: requested_at is required for stable idempotent retries", ErrInvalidRequest)
	}
	if req.LeaseRevision == 0 || req.LeaseRevision > providerexecutor.MaxJSONSafeInteger {
		return StartRequest{}, time.Time{}, fmt.Errorf("%w: lease revision must fit the JSON-safe integer range", ErrInvalidRequest)
	}
	if req.LedgerRevision == 0 || req.LedgerRevision > providerexecutor.MaxJSONSafeInteger {
		return StartRequest{}, time.Time{}, fmt.Errorf("%w: ledger revision must fit the JSON-safe integer range", ErrInvalidRequest)
	}
	return req, req.RequestedAt.UTC(), nil
}

func normalizeDesiredSpec(req StartRequest, requestedAt time.Time) (*DesiredSpecRevision, error) {
	needsSpec := req.Operation == providerexecutor.OperationPlan ||
		req.Operation == providerexecutor.OperationProvision ||
		req.Operation == providerexecutor.OperationReconcile
	if !needsSpec {
		if req.DesiredSpec != nil {
			return nil, fmt.Errorf("%w: desired spec is not allowed for %s", ErrInvalidRequest, req.Operation)
		}
		return nil, nil
	}
	if req.DesiredSpec == nil {
		return nil, fmt.Errorf("%w: desired spec required for %s", ErrInvalidRequest, req.Operation)
	}
	spec := *req.DesiredSpec
	spec.TenantID = strings.TrimSpace(spec.TenantID)
	spec.LeaseID = strings.TrimSpace(spec.LeaseID)
	spec.Ref = strings.TrimSpace(spec.Ref)
	spec.Digest = strings.ToLower(strings.TrimSpace(spec.Digest))
	if spec.TenantID != req.TenantID || spec.LeaseID != req.LeaseID ||
		spec.Revision == 0 || spec.Revision > providerexecutor.MaxJSONSafeInteger {
		return nil, fmt.Errorf("%w: desired spec authority does not match operation", ErrInvalidRequest)
	}
	canonical, err := canonicalJSON(spec.Payload)
	if err != nil {
		return nil, fmt.Errorf("%w: desired spec payload must be valid JSON: %v", ErrInvalidRequest, err)
	}
	expected := sha256Digest(canonical)
	if spec.Digest != expected {
		return nil, fmt.Errorf("%w: desired spec digest does not match canonical payload", ErrInvalidRequest)
	}
	spec.Payload = canonical
	if spec.CreatedAt.IsZero() {
		spec.CreatedAt = requestedAt
	} else {
		spec.CreatedAt = spec.CreatedAt.UTC()
	}
	if spec.CreatedAt.After(requestedAt) {
		return nil, fmt.Errorf("%w: desired spec cannot be newer than its operation", ErrInvalidRequest)
	}
	return &spec, nil
}

func canonicalJSON(payload []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	return json.Marshal(value)
}

func sha256Digest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("sha256:%x", sum[:])
}

func validOperation(operation providerexecutor.Operation) bool {
	switch operation {
	case providerexecutor.OperationPlan,
		providerexecutor.OperationProvision,
		providerexecutor.OperationObserve,
		providerexecutor.OperationReconcile,
		providerexecutor.OperationDecommission:
		return true
	default:
		return false
	}
}
