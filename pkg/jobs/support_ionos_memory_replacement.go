package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// JobTypeSupportIONOSMemoryReplacement orchestrates the free support-authorized
	// replacement from IONOS Basic Cube S to IONOS Memory Cube S.
	JobTypeSupportIONOSMemoryReplacement JobType = "support_ionos_memory_replacement"
)

var (
	// ErrSupportReplacementFencedConflict marks a conflict state requiring manual
	// operator reconciliation before any further mutation.
	ErrSupportReplacementFencedConflict = errors.New("jobs: support replacement entered fenced_conflict")
)

// SupportReplacementCheckpoint is what a move has finished so far. Every step
// reads it first, so a run that goes on after an interruption repeats nothing.
type SupportReplacementCheckpoint struct {
	StackKit                 string   `json:"stackkit,omitempty"`
	StackName                string   `json:"stack_name,omitempty"`
	StackKitInstanceID       string   `json:"stackkit_instance_id,omitempty"`
	SpecPath                 string   `json:"spec_path,omitempty"`
	BoundSpecPath            string   `json:"bound_spec_path,omitempty"`
	LocalSiteRef             string   `json:"local_site_ref,omitempty"`
	LocalNodeRef             string   `json:"local_node_ref,omitempty"`
	LocalExecutionChannelRef string   `json:"local_execution_channel_ref,omitempty"`
	RouteHosts               []string `json:"route_hosts,omitempty"`
	DestOriginCertID         string   `json:"dest_origin_cert_id,omitempty"`
	DestOriginCertHosts      []string `json:"dest_origin_cert_hosts,omitempty"`
	DestOriginCertSHA256     string   `json:"dest_origin_cert_sha256,omitempty"`
	DestOriginCertNotAfter   string   `json:"dest_origin_cert_not_after,omitempty"`
	SourcePlanHash           string   `json:"source_plan_hash,omitempty"`
	// DestinationInventory is the kit's inventory for the destination, built
	// from the plan of the source.
	DestinationInventory json.RawMessage `json:"destination_inventory,omitempty"`
	StoppableServices    []string        `json:"stoppable_services,omitempty"`
	FencedServices       []string        `json:"fenced_services,omitempty"`
	FenceVerified        *bool           `json:"fence_verified,omitempty"`
	FenceError           string          `json:"fence_error,omitempty"`

	// SourceFencedAt is when every application of the source was stopped.
	// Nothing but the final copy happens on the source from then on.
	SourceFencedAt *time.Time `json:"source_fenced_at,omitempty"`
	// CopyAwaitedSince is when the move began to wait for a regular copy.
	CopyAwaitedSince *time.Time `json:"copy_awaited_since,omitempty"`
	// SourceResumed: the applications of the source run again after a move that
	// is taken back. A conflict stops them once more and writes it false.
	SourceResumed bool `json:"source_resumed"`
	// StoreBucket is the store of the home's copies. EarlierRecordAt is the copy
	// it held before the source was stopped.
	StoreBucket     string    `json:"store_bucket,omitempty"`
	EarlierRecordAt time.Time `json:"earlier_record_at,omitzero"`
	// CopyWritingSince is when the server began to write the final copy.
	CopyWritingSince *time.Time `json:"copy_writing_since,omitempty"`
	// FinalCopy is the complete copy of the stopped home.
	FinalCopy *SupportReplacementFinalCopy `json:"final_copy,omitempty"`
	// RestoreReadTokenID names the read access to the copy that may still exist.
	// It is written when empty too: a checkpoint is merged into the stored one.
	RestoreReadTokenID string `json:"restore_read_token_id"`
	// HomeRestored: the destination holds the whole final copy.
	HomeRestored bool `json:"home_restored,omitempty"`
	// DestinationSpecPath is the StackSpec the copy brought.
	DestinationSpecPath string `json:"destination_spec_path,omitempty"`
	DestinationPlanHash string `json:"destination_plan_hash,omitempty"`
	DestinationApplied  bool   `json:"destination_applied,omitempty"`
}

// SupportReplacementFinalCopy is the copy a move brings to the destination.
type SupportReplacementFinalCopy struct {
	At           time.Time `json:"at"`
	HomeRecordAt time.Time `json:"home_record_at"`
}

type SupportReplacementState struct {
	TenantID                      string          `json:"tenant_id"`
	ReplacementID                 string          `json:"replacement_id"`
	OwnerSubjectID                string          `json:"owner_subject_id"`
	StackID                       string          `json:"stack_id"`
	RuntimeSlotID                 string          `json:"runtime_slot_id"`
	SourceLeaseID                 string          `json:"source_lease_id"`
	SourceServerID                string          `json:"source_server_id"`
	SourceResourceGenerationID    string          `json:"source_resource_generation_id"`
	SourceGenerationOrdinal       int64           `json:"source_generation_ordinal"`
	DestinationLeaseID            string          `json:"destination_lease_id,omitempty"`
	DestinationServerID           string          `json:"destination_server_id,omitempty"`
	DestinationResourceGeneration string          `json:"destination_resource_generation_id,omitempty"`
	DestinationGenerationOrdinal  *int64          `json:"destination_generation_ordinal,omitempty"`
	DestinationOperationID        string          `json:"destination_operation_id,omitempty"`
	DestinationWritesObserved     bool            `json:"destination_writes_observed"`
	CutoverVerifiedAt             *time.Time      `json:"cutover_verified_at,omitempty"`
	SourceTeardownOperationID     string          `json:"source_teardown_operation_id,omitempty"`
	RollbackReason                string          `json:"rollback_reason,omitempty"`
	FencedConflictReason          string          `json:"fenced_conflict_reason,omitempty"`
	CheckpointJSON                json.RawMessage `json:"checkpoint_json,omitempty"`
	Phase                         string          `json:"phase"`
	NoChargeConfirmed             bool            `json:"no_charge_confirmed"`
	CustomerAcceptedAt            *time.Time      `json:"customer_accepted_at,omitempty"`
}

type SupportReplacementTransition struct {
	TenantID                  string
	ReplacementID             string
	Phase                     string
	DestinationWritesObserved *bool
	CutoverVerifiedAt         *time.Time
	SourceTeardownOperationID string
	RollbackReason            string
	FencedConflictReason      string
	CheckpointPatchJSON       json.RawMessage
}

type SupportReplacementStore interface {
	GetSupportReplacement(ctx context.Context, tenantID, replacementID string) (SupportReplacementState, error)
	AdmitSupportReplacementDestination(ctx context.Context, tenantID, replacementID, idempotencyKey string) (SupportReplacementState, error)
	TransitionSupportReplacement(ctx context.Context, req SupportReplacementTransition) (SupportReplacementState, error)
}

type SupportReplacementStepOps interface {
	// AdmitRecoverableHome refuses a home that would not come back complete from
	// its copy. It changes nothing.
	AdmitRecoverableHome(ctx context.Context, state SupportReplacementState) error
	EnsureDestinationGuardEnrolled(ctx context.Context, state SupportReplacementState) (string, error)
	// InspectSource records what the later steps need to know of the source.
	InspectSource(ctx context.Context, state SupportReplacementState) error
	FenceSourceWriters(ctx context.Context, state SupportReplacementState) error
	// CopyFencedHome brings the stopped home into the store of its copies, photo
	// libraries included. It returns a JobWaitError while the server writes.
	CopyFencedHome(ctx context.Context, state SupportReplacementState) error
	// RestoreHomeOnDestination brings exactly that copy onto the empty server.
	RestoreHomeOnDestination(ctx context.Context, state SupportReplacementState, destAgentID string) error
	ApplyIsolatedDestination(ctx context.Context, state SupportReplacementState, destAgentID string) error
	VerifyIsolatedDestination(ctx context.Context, state SupportReplacementState, destAgentID string) error
	SwitchAddressesAndIdentityAuthority(ctx context.Context, state SupportReplacementState) error
	VerifyLiveCutover(ctx context.Context, state SupportReplacementState, destAgentID string) error
	FinalizeCutoverCustody(ctx context.Context, state SupportReplacementState) error
	ResumeDestinationWriters(ctx context.Context, state SupportReplacementState) error
	VerifyNoDestinationWrites(ctx context.Context, state SupportReplacementState) (bool, error)
	ResumeSourceWriters(ctx context.Context, state SupportReplacementState) error
	DecommissionCube(ctx context.Context, tenantID, ownerID, stackID, leaseID, generationID string) (string, error)
	VerifyAbsenceAndRelease(ctx context.Context, tenantID, leaseID, generationID string) error
	// SettleHome ends what the move opened: the read access to the copy, the
	// Homelab access of the server that is gone and the pause of the copies.
	SettleHome(ctx context.Context, state SupportReplacementState, gone SupportReplacementGoneServer) error
	RevokeStagedOriginCertificate(ctx context.Context, state SupportReplacementState) error
	FenceBothCubes(ctx context.Context, state SupportReplacementState, reason string) error
}

// SupportReplacementGoneServer is the server a settled move removed. It is
// empty when none was created.
type SupportReplacementGoneServer struct {
	ServerID string
	LeaseID  string
}

// SupportReplacementStackFenceChecker checks whether a stack is currently
// protected by an active or fenced_conflict support replacement.
type SupportReplacementStackFenceChecker interface {
	EnsureNoActiveSupportReplacementForStack(ctx context.Context, tenantID, stackID string) error
}

type SupportReplacementConfig struct {
	Store SupportReplacementStore
	Ops   SupportReplacementStepOps
}

type SupportReplacementRunOptions struct {
	ForcePreWriteRollback bool
	RollbackReason        string
}

type SupportReplacementWorkflow struct {
	Store SupportReplacementStore
	Ops   SupportReplacementStepOps
	Now   func() time.Time
}

func SupportIONOSMemoryReplacementHandler(cfg *ProvisionConfig) JobHandler {
	return func(ctx context.Context, job *Job, q *Queue) error {
		if cfg == nil || cfg.SupportReplacement == nil || cfg.SupportReplacement.Store == nil || cfg.SupportReplacement.Ops == nil {
			return NewPermanentError(fmt.Errorf("support replacement workflow is not configured"))
		}
		tenantID, _ := job.Payload["tenant_id"].(string)
		replacementID, _ := job.Payload["replacement_id"].(string)
		idempotencyKey, _ := job.Payload["idempotency_key"].(string)
		forceRollback, _ := job.Payload["force_pre_write_rollback"].(bool)
		rollbackReason, _ := job.Payload["rollback_reason"].(string)
		if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(replacementID) == "" {
			return NewPermanentError(fmt.Errorf("support replacement job requires tenant_id and replacement_id"))
		}
		if strings.TrimSpace(idempotencyKey) == "" {
			return NewPermanentError(fmt.Errorf("support replacement job requires idempotency_key"))
		}
		q.UpdateProgress(job.ID, 10, "Running fenced Memory Cube S support replacement...")
		ops := cfg.SupportReplacement.Ops
		if defaultOps, ok := ops.(*DefaultSupportReplacementStepOps); ok && defaultOps != nil {
			bound := *defaultOps
			if bound.Sender == nil {
				bound.Sender = cfg.StackKitCommander
			}
			if bound.Inventory == nil {
				bound.Inventory = cfg.ManagedStackKitInventory
			}
			if bound.AdvancedIssuer == nil {
				if cfg.AdvancedIssuer != nil {
					bound.AdvancedIssuer = cfg.AdvancedIssuer
				} else {
					bound.AdvancedIssuer = cfg.StackKitLifecycle.AdvancedIssuer
				}
			}
			if bound.RemoteCopies == nil {
				bound.RemoteCopies = cfg.RemoteCopies
			}
			if bound.OriginCertificates == nil {
				bound.OriginCertificates = cfg.OriginCertificates
			}
			if bound.StackKitLifecycle.Sender == nil {
				bound.StackKitLifecycle = cfg.StackKitLifecycle
			}
			ops = &bound
		}
		wf := &SupportReplacementWorkflow{
			Store: cfg.SupportReplacement.Store,
			Ops:   ops,
			Now:   time.Now,
		}
		state, err := wf.Run(ctx, strings.TrimSpace(tenantID), strings.TrimSpace(replacementID), job.ID, SupportReplacementRunOptions{
			ForcePreWriteRollback: forceRollback,
			RollbackReason:        rollbackReason,
		})
		job.mu.Lock()
		if job.Result == nil {
			job.Result = map[string]interface{}{}
		}
		job.Result["replacement_id"] = state.ReplacementID
		job.Result["phase"] = state.Phase
		job.Result["destination_lease_id"] = state.DestinationLeaseID
		job.Result["destination_writes_observed"] = state.DestinationWritesObserved
		job.mu.Unlock()
		if err != nil {
			if errors.Is(err, ErrSupportReplacementFencedConflict) {
				return NewPermanentError(err)
			}
			return err
		}
		q.UpdateProgress(job.ID, 100, "Support replacement settled in phase "+state.Phase)
		return nil
	}
}

func (w *SupportReplacementWorkflow) Run(
	ctx context.Context,
	tenantID, replacementID, jobID string,
	opts SupportReplacementRunOptions,
) (SupportReplacementState, error) {
	if w == nil || w.Store == nil || w.Ops == nil {
		return SupportReplacementState{}, NewPermanentError(fmt.Errorf("support replacement dependencies are nil"))
	}
	state, err := w.Store.GetSupportReplacement(ctx, tenantID, replacementID)
	if err != nil {
		return SupportReplacementState{}, err
	}
	if !state.NoChargeConfirmed || state.CustomerAcceptedAt == nil {
		return state, NewPermanentError(fmt.Errorf("support replacement %q requires confirmed zero-charge staff authorization and customer acceptance", replacementID))
	}
	switch state.Phase {
	case "completed", "rolled_back", "cancelled":
		return state, nil
	case "fenced_conflict":
		return state, fmt.Errorf("%w: %s", ErrSupportReplacementFencedConflict, state.FencedConflictReason)
	case "rolling_back":
		if strings.HasPrefix(state.FencedConflictReason, "reconciled_rollback:") {
			return w.resumeReconciledRollback(ctx, state)
		}
		return w.runRollingBackPhase(ctx, state)
	}

	if opts.ForcePreWriteRollback && !state.DestinationWritesObserved &&
		state.Phase != "cutover_verified" && state.Phase != "source_decommissioning" {
		reason := strings.TrimSpace(opts.RollbackReason)
		if reason == "" {
			reason = "operator forced pre-write rollback"
		}
		return w.rollbackPreWrite(ctx, state, reason)
	}

	// The commands of a move have the same names in every run of it, and one that
	// was sent before answers from its record.
	ctx = context.WithValue(ctx, interruptedRunContext{}, true)

	if state.Phase == "accepted" {
		// Asked before a server is ordered: a home that could not come back
		// complete keeps its server.
		if refused := w.Ops.AdmitRecoverableHome(ctx, state); refused != nil {
			return state, fmt.Errorf("the move did not start and nothing was changed: %w", refused)
		}
		next, admitErr := w.Store.AdmitSupportReplacementDestination(ctx, tenantID, replacementID, "sr-admit:"+replacementID)
		if admitErr != nil {
			return state, admitErr
		}
		state = next
	}

	if state.Phase == "destination_admitted" {
		next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
			TenantID:      state.TenantID,
			ReplacementID: state.ReplacementID,
			Phase:         "staging",
		})
		if tErr != nil {
			return state, tErr
		}
		state = next
	}

	var destAgentID string
	if state.Phase == "staging" {
		next, agentID, sErr := w.runStagingPhase(ctx, state)
		if sErr != nil {
			return next, sErr
		}
		state = next
		destAgentID = agentID
	}

	if state.Phase == "cutover_in_progress" {
		next, cErr := w.runCutoverPhase(ctx, state, destAgentID)
		if cErr != nil {
			return next, cErr
		}
		state = next
	}

	if state.Phase == "cutover_verified" {
		if state.CutoverVerifiedAt == nil {
			return w.enterFencedConflict(ctx, state, "cutover_verified missing cutover_verified_at timestamp")
		}
		opID, decommErr := w.Ops.DecommissionCube(
			ctx, state.TenantID, state.OwnerSubjectID, state.StackID,
			state.SourceLeaseID, state.SourceResourceGenerationID,
		)
		if decommErr != nil {
			return state, fmt.Errorf("source decommission start failed: %w", decommErr)
		}
		next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
			TenantID:                  state.TenantID,
			ReplacementID:             state.ReplacementID,
			Phase:                     "source_decommissioning",
			SourceTeardownOperationID: opID,
		})
		if tErr != nil {
			return state, tErr
		}
		state = next
	}

	if state.Phase == "source_decommissioning" {
		if state.CutoverVerifiedAt == nil {
			return w.enterFencedConflict(ctx, state, "source_decommissioning missing cutover_verified_at timestamp")
		}
		if err := w.Ops.VerifyAbsenceAndRelease(ctx, state.TenantID, state.SourceLeaseID, state.SourceResourceGenerationID); err != nil {
			return state, &JobWaitError{
				Reason:      WaitReasonManagedRuntimeProvider,
				Message:     fmt.Sprintf("source release verification pending: %v", err),
				ResumeAfter: 5 * time.Second,
				Cause:       err,
			}
		}
		if err := w.Ops.SettleHome(ctx, state, SupportReplacementGoneServer{ServerID: state.SourceServerID, LeaseID: state.SourceLeaseID}); err != nil {
			return state, fmt.Errorf("the server was replaced, but its copies do not go on yet: %w", err)
		}
		next, tErr := w.Store.TransitionSupportReplacement(ctx, SupportReplacementTransition{
			TenantID:      state.TenantID,
			ReplacementID: state.ReplacementID,
			Phase:         "completed",
		})
		if tErr != nil {
			return state, tErr
		}
		state = next
	}

	return state, nil
}
