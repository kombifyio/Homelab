package providercontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// CoordinatorConfig supplies Homelab-owned adapter, profile, ledger, and
// evidence-verification dependencies.
type CoordinatorConfig struct {
	Registry                *Registry
	Profiles                ExecutionProfileResolver
	Ledger                  Ledger
	ActivationGate          MutationActivationGate
	EvidenceVerifier        providerexecutor.EvidenceVerifier
	Now                     func() time.Time
	ClaimOwner              string
	ClaimTTL                time.Duration
	TerminalFailureObserver TerminalFailureObserver
}

// Coordinator is Homelab's provider-operation authority. Start persists the
// immutable command and requested receipt before any adapter runs. Advance
// moves exactly one ledger step and exposes intermediate cleanup state. Every
// adapter-bearing advance holds a durable claim for the exact current head.
type Coordinator struct {
	registry                *Registry
	profiles                ExecutionProfileResolver
	ledger                  Ledger
	activation              MutationActivationGate
	verifier                providerexecutor.EvidenceVerifier
	now                     func() time.Time
	claimOwner              string
	claimTTL                time.Duration
	terminalFailureObserver TerminalFailureObserver
}

type preparedStart struct {
	request           StartRequest
	desiredSpec       *DesiredSpecRevision
	profileSnapshot   ExecutionProfileSnapshot
	provisionDispatch ProvisionDispatchMode
	command           providerexecutor.Command
	initial           providerexecutor.Receipt
}

// NewCoordinator creates a provider-operation authority without requiring any
// particular adapter to be registered.
func NewCoordinator(cfg CoordinatorConfig) (*Coordinator, error) {
	if cfg.Registry == nil || cfg.Profiles == nil || cfg.Ledger == nil {
		return nil, fmt.Errorf("%w: registry, profile resolver, and ledger are required", ErrInvalidRequest)
	}
	if nilMutationActivationGate(cfg.ActivationGate) {
		cfg.ActivationGate = ProductionBlockedGate{}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	claimTTL, err := normalizeClaimTTL(cfg.ClaimTTL)
	if err != nil {
		return nil, err
	}
	claimOwner := strings.TrimSpace(cfg.ClaimOwner)
	if claimOwner == "" {
		claimOwner, err = executionClaimToken()
		if err != nil {
			return nil, err
		}
		claimOwner = "coordinator-" + claimOwner
	}
	terminalFailureObserver := cfg.TerminalFailureObserver
	if ledger, ok := cfg.Ledger.(*PostgresLedger); ok {
		ledger.createRegions = cfg.Registry
	}
	if terminalFailureObserver == nil {
		terminalFailureObserver = func(record OperationRecord, next providerexecutor.Receipt) {
			logTerminalFailureObservation(record.Command, record.Head, next)
		}
	}
	return &Coordinator{
		registry:                cfg.Registry,
		profiles:                cfg.Profiles,
		ledger:                  cfg.Ledger,
		activation:              cfg.ActivationGate,
		verifier:                cfg.EvidenceVerifier,
		now:                     cfg.Now,
		claimOwner:              claimOwner,
		claimTTL:                claimTTL,
		terminalFailureObserver: terminalFailureObserver,
	}, nil
}

// Start resolves the execution profile, seals the command, and atomically
// persists its initial requested receipt. It never invokes an adapter.
//
//nolint:gocyclo // Keep admission, replay, and atomic ledger validation in one fail-closed path.
func (c *Coordinator) Start(ctx context.Context, req StartRequest) (OperationRecord, bool, error) {
	if c == nil {
		return OperationRecord{}, false, fmt.Errorf("%w: coordinator is nil", ErrInvalidRequest)
	}
	normalizedRequest, requestedAt, err := normalizeStartRequest(req)
	if err != nil {
		return OperationRecord{}, false, err
	}
	req = normalizedRequest
	if activationErr := c.activation.Require(ctx); activationErr != nil {
		return OperationRecord{}, false, activationErr
	}
	desiredSpec, err := normalizeDesiredSpec(req, requestedAt)
	if err != nil {
		return OperationRecord{}, false, err
	}
	operationID := providerexecutor.ComputeOperationID(
		req.TenantID,
		req.LeaseID,
		req.ResourceGenerationID,
		req.Operation,
		req.IdempotencyKey,
	)
	if existing, loadErr := c.ledger.LoadOperation(ctx, req.TenantID, operationID); loadErr == nil {
		return c.validateStartReplay(ctx, existing, req, desiredSpec)
	} else if !errors.Is(loadErr, ErrOperationNotFound) {
		return OperationRecord{}, false, loadErr
	}
	prepared, err := c.prepareNormalizedStart(
		ctx,
		req,
		requestedAt,
		desiredSpec,
		c.profiles.ResolveExecutionProfile,
	)
	if err != nil {
		return OperationRecord{}, false, err
	}
	record, created, err := c.ledger.BeginOperation(
		ctx,
		ExecutionAuthorityHomelabProviderControl,
		prepared.profileSnapshot,
		prepared.provisionDispatch,
		prepared.command,
		prepared.initial,
		prepared.desiredSpec,
	)
	if err != nil {
		// Another replica may have won creation after the preflight lookup.
		if existing, loadErr := c.ledger.LoadOperation(ctx, req.TenantID, operationID); loadErr == nil {
			return c.validateStartReplay(ctx, existing, req, desiredSpec)
		}
		return OperationRecord{}, false, err
	}
	if !created {
		return c.validateStartReplay(ctx, record, req, desiredSpec)
	}
	if record.ExecutionProfile != prepared.profileSnapshot {
		return OperationRecord{}, false, fmt.Errorf("%w: execution profile changed while creating operation", ErrLedgerConflict)
	}
	if record.ProvisionDispatch != prepared.provisionDispatch {
		return OperationRecord{}, false, fmt.Errorf("%w: provision dispatch mode changed while creating operation", ErrLedgerConflict)
	}
	if replayErr := providerexecutor.ValidateReplay(prepared.command, record.Command); replayErr != nil {
		return OperationRecord{}, false, replayErr
	}
	if validationErr := validateOperationRecord(ctx, record, c.verifier); validationErr != nil {
		return OperationRecord{}, false, validationErr
	}
	return record, created, nil
}

// Advance moves one operation one legal receipt step. The requested->accepted
// transition is coordinator-owned; all later results come from the selected
// adapter and are sealed against the current ledger head before persistence.
func (c *Coordinator) Advance(ctx context.Context, tenantID, operationID string) (OperationRecord, bool, error) {
	if c == nil {
		return OperationRecord{}, false, fmt.Errorf("%w: coordinator is nil", ErrInvalidRequest)
	}
	tenantID = strings.TrimSpace(tenantID)
	operationID = strings.TrimSpace(operationID)
	if tenantID == "" || operationID == "" {
		return OperationRecord{}, false, fmt.Errorf("%w: tenant and operation id are required", ErrInvalidRequest)
	}
	record, err := c.ledger.LoadOperation(ctx, tenantID, operationID)
	if err != nil {
		return OperationRecord{}, false, err
	}
	if validationErr := validateOperationRecord(ctx, record, c.verifier); validationErr != nil {
		return OperationRecord{}, false, validationErr
	}
	// Terminal is checked before AutomationComplete: deriveOperationAutomationState
	// reports Complete for every terminal head, so an earlier Complete return
	// would make the teardown below unreachable.
	if isTerminal(record.Head) {
		// A terminally failed provision still holds its managed-runtime capacity
		// reservation. The reservation is released only by a decommission (which
		// needs a provisioned server) or by resource-free teardown, so a provision
		// that failed before binding any resource had neither path and leaked its
		// slot permanently -- after `limit` such failures the owner can never
		// create another managed server.
		//
		// Offering a terminal head to the teardown finalizer is safe: its
		// transaction commits only when the database proves no provider resource
		// can exist for this generation (dispatch custody never existed, or
		// Operator Reconcile verified an exact zero-candidate observation). It
		// refuses otherwise, so a real partial create is never released.
		//
		// Deliberately before the activation gate: reclaiming a slot for work the
		// provider never received must not depend on provider activation.
		return c.tryFinalizeResourceFreeTeardown(ctx, record)
	}
	if record.AutomationState == OperationAutomationComplete {
		return record, false, nil
	}
	if err := c.activation.Require(ctx); err != nil {
		return OperationRecord{}, false, err
	}
	finalized, changed, finalizeErr := c.tryFinalizeResourceFreeTeardown(ctx, record)
	if finalizeErr != nil {
		return OperationRecord{}, false, finalizeErr
	}
	if changed {
		return finalized, true, nil
	}
	if record.AutomationState == OperationAutomationManualReconcileRequired {
		return record, false, ErrProvisionManualReconcile
	}

	if record.Head.Phase == providerexecutor.PhaseRequested {
		result := providerexecutor.ExecutionResult{
			Status: providerexecutor.StatusPending,
			Phase:  providerexecutor.PhaseAccepted,
		}
		next, err := providerexecutor.AssembleReceipt(
			ctx,
			providerexecutor.ExecutionRequest{Command: record.Command, Previous: record.Head},
			result, c.now(), c.verifier,
		)
		if err != nil {
			return OperationRecord{}, false, err
		}
		if err := c.ledger.AppendReceipt(ctx, record.Command, record.Head, next); err != nil {
			return OperationRecord{}, false, err
		}
		return OperationRecord{
			ExecutionAuthority:      record.ExecutionAuthority,
			ExecutionProfile:        record.ExecutionProfile,
			ProvisionDispatch:       record.ProvisionDispatch,
			AutomationState:         OperationAutomationRunnable,
			RuntimeServerGeneration: record.RuntimeServerGeneration,
			CreateRegion:            record.CreateRegion,
			Command:                 record.Command,
			Head:                    next,
		}, true, nil
	}

	return c.advanceClaimed(ctx, record)
}

func (c *Coordinator) tryFinalizeResourceFreeTeardown(
	ctx context.Context,
	record OperationRecord,
) (OperationRecord, bool, error) {
	finalizer, ok := c.ledger.(ResourceFreeTeardownFinalizer)
	if !ok || nilProviderControlInterface(finalizer) {
		return record, false, nil
	}
	finalized, changed, err := finalizer.FinalizeResourceFreeTeardown(ctx, record.Command, record.Head)
	if err != nil {
		return OperationRecord{}, false, err
	}
	if changed {
		return finalized, true, nil
	}
	return record, false, nil
}
