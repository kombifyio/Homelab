package stacks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/activities"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/ril/workflows"
)

var ErrGovernedOperationPending = errors.New("governed node operation has no terminal result")
var ErrGovernedNodeFailed = errors.New("governed node operation failed")
var ErrGovernedOutcomeUnclear = errors.New("governed rollback ended without a node result")

// GovernedOperationStore is the canonical store surface used by governed
// operation activities. *controlplane.PostgresStore satisfies it directly.
type GovernedOperationStore interface {
	controlplane.StackStore
	controlplane.ServiceRuntimeStore
	controlplane.ServerRuntimeStore
	controlplane.JobStore
	GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
}

// GovernedOperationBackend is an adapter over the existing card authority,
// canonical stores, route guardrails and StackKits lifecycle dispatcher.
// One card admits one exact server; fleet orchestration cannot widen it.
type GovernedOperationBackend struct {
	Authority actions.Authority
	Store     GovernedOperationStore
	Orch      *orchestrator.Orchestrator
}

type governedCompensationSettler interface {
	FailGovernedCompensation(ctx context.Context, req actions.GovernedCompensationSettlement) (*actions.GovernedCard, error)
}

func (b *GovernedOperationBackend) RunOperationActivity(ctx context.Context, activity string, input activities.OperationInput, state map[string]any) (map[string]any, error) {
	if b == nil || b.Authority == nil || b.Store == nil || b.Orch == nil {
		return nil, orchestrator.ErrStackKitLifecycleUnavailable
	}
	card, err := b.card(ctx, input, input.CardID, false)
	if err != nil {
		return nil, err
	}
	switch activity {
	case workflows.ActQueryMonitoringSignal:
		if _, err := b.prepare(ctx, input, card, false); err != nil {
			return nil, err
		}
		stack, err := b.Store.GetStack(ctx, input.TenantID, card.Template.StackID)
		if err != nil || stack == nil || stack.OwnerSubjectID != input.OwnerSubjectID {
			return nil, controlplane.ErrNotFound
		}
		return map[string]any{"active": stack.DriftStatus == "drifted"}, nil
	case workflows.ActDispatchGovernedOperation:
		// Resolve the separately approved recovery before consuming the primary
		// approval. Its scope must be the same exact stack, server and worker.
		compensation, err := b.card(ctx, input, input.CompensationID, true)
		if err != nil || !sameOperationTarget(card, compensation) ||
			(card.Status == "approved" && compensation.Status != "approved") {
			return nil, actions.ErrApprovalRequired
		}
		return b.dispatch(ctx, input, card)
	case workflows.ActVerifyGovernedOperation:
		return b.verify(ctx, input, card, state)
	case workflows.ActRecordGovernedOperationAudit:
		return b.audit(ctx, input, card, state)
	case workflows.ActExecuteGovernedCompensation:
		return b.compensate(ctx, input, card, state)
	default:
		return nil, activities.ErrOperationReference
	}
}

func (b *GovernedOperationBackend) card(ctx context.Context, input activities.OperationInput, cardID string, compensation bool) (*actions.GovernedCard, error) {
	card, err := b.Authority.Get(ctx, input.TenantID, input.OwnerSubjectID, cardID)
	if err != nil {
		return nil, err
	}
	if card == nil || card.ID != cardID || card.TenantID != input.TenantID || card.OwnerSubjectID != input.OwnerSubjectID ||
		len(input.Targets) != 1 || input.Targets[0] != card.ServerID || card.Template.StackID == "" || card.Template.Target.RuntimeInstanceRef == "" {
		return nil, activities.ErrOperationTargets
	}
	class := input.Operation
	if compensation {
		class = "coordinated-rollback"
	}
	if card.Template.Primitive.OperationClass != class || card.Approval == nil || card.Approval.ActorSubjectID != input.OwnerSubjectID {
		return nil, actions.ErrApprovalRequired
	}
	if !compensation && card.Approval.ReceiptRef != input.AuthorizationRef {
		return nil, activities.ErrOperationAuthorization
	}
	if card.Status != "approved" && card.Status != "executing" && card.Status != "verifying" && card.Status != "completed" && card.Status != "failed" &&
		(!compensation || card.Status != string(actions.StatusDismissed)) {
		return nil, actions.ErrApprovalRequired
	}
	return card, nil
}

func sameOperationTarget(left, right *actions.GovernedCard) bool {
	return left != nil && right != nil && left.Template.StackID == right.Template.StackID && left.ServerID == right.ServerID &&
		left.Template.Target == right.Template.Target
}

func lifecycleOperation(class string) (string, string, error) {
	switch class {
	case "drift-correction":
		return jobs.StackKitLifecycleDriftReconcile, "stackkit-drift-reconcile", nil
	case "certificate-rotation":
		return jobs.StackKitLifecyclePublicTLSRepair, "stackkit-public-tls-repair", nil
	case "rolling-update":
		return jobs.StackKitLifecycleUpgrade, "stackkit-upgrade", nil
	case "coordinated-rollback":
		return jobs.StackKitLifecycleRollback, "stackkit-rollback", nil
	default:
		return "", "", activities.ErrOperationReference
	}
}

func requireOperationGrant(card *actions.GovernedCard, scope string) error {
	if card.Template.Grant == nil {
		return actions.ErrGrantRequired
	}
	for _, admitted := range card.Template.Grant.Scopes {
		if admitted == scope {
			return nil
		}
	}
	return actions.ErrGrantRequired
}

func (b *GovernedOperationBackend) prepare(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard, verify bool) (jobs.StackKitLifecycleRequest, error) {
	operation, scope, err := lifecycleOperation(card.Template.Primitive.OperationClass)
	if err != nil {
		return jobs.StackKitLifecycleRequest{}, err
	}
	if verify {
		operation, scope = jobs.StackKitLifecycleVerify, "stackkit-verify"
	}
	if err := requireOperationGrant(card, scope); err != nil {
		return jobs.StackKitLifecycleRequest{}, err
	}
	if card.Approval == nil || !time.Now().UTC().Before(card.Approval.ValidUntil) {
		return jobs.StackKitLifecycleRequest{}, actions.ErrApprovalRequired
	}
	if err := actions.RefuseUnentitledStart(card, actions.BeginExecution{Now: time.Now().UTC()}); err != nil {
		return jobs.StackKitLifecycleRequest{}, err
	}
	request := jobs.StackKitLifecycleRequest{
		TenantID: input.TenantID, OwnerID: input.OwnerSubjectID, StackID: card.Template.StackID,
		AgentID: card.Template.Target.RuntimeInstanceRef, Operation: operation, OwnerApproved: true,
		ExpectedSpecHash: card.Template.ResolvedPlanHash,
	}
	for _, parameter := range card.Template.Inputs {
		switch parameter.ID {
		case "target-release":
			if parameter.Type != rilaction.InputTypeStringEnum {
				return request, activities.ErrOperationReference
			}
			request.TargetRelease = parameter.Enum
		case "rollback-target":
			if parameter.Type != rilaction.InputTypeOpaqueReference || !strings.HasPrefix(parameter.OpaqueRef, "change:") {
				return request, activities.ErrOperationReference
			}
			request.RollbackTargetRef = "sha256:" + strings.TrimPrefix(parameter.OpaqueRef, "change:")
		default:
			return request, activities.ErrOperationReference
		}
	}
	if operation == jobs.StackKitLifecycleUpgrade && request.TargetRelease == "" {
		return request, activities.ErrOperationReference
	}
	if operation == jobs.StackKitLifecyclePublicTLSRepair {
		stack, err := b.Store.GetStack(ctx, request.TenantID, request.StackID)
		if err != nil || stack == nil || stack.OwnerSubjectID != request.OwnerID {
			return request, controlplane.ErrNotFound
		}
		request.OriginHosts = jobs.DegradedPublicTLSHosts(stack.RuntimeSummary)
		if len(request.OriginHosts) == 0 {
			return request, orchestrator.ErrPublicTLSRepairNotNeeded
		}
	}
	request, err = jobs.NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return request, err
	}
	h := crudRouteHandlers{serviceStore: b.Store, serverStore: b.Store}
	if locked, err := h.lockedStackServicesContext(ctx, request.TenantID, request.StackID, request.Operation); err != nil {
		return request, err
	} else if len(locked) != 0 {
		return request, controlplane.ErrConflict
	}
	if _, err := h.activeStackMaintenanceContext(ctx, request.TenantID, request.StackID, request.AgentID); !errors.Is(err, controlplane.ErrNotFound) {
		if err != nil {
			return request, err
		}
		return request, controlplane.ErrConflict
	}
	return request, nil
}

func (b *GovernedOperationBackend) dispatch(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard) (map[string]any, error) {
	request, err := b.prepare(ctx, input, card, false)
	if err != nil {
		return nil, err
	}
	identity := sha256.Sum256([]byte(input.TenantID + "\x00" + card.ID + "\x00" + input.IdempotencyKey))
	begin, err := b.Authority.Begin(ctx, actions.BeginExecution{
		TenantID: input.TenantID, OwnerSubjectID: input.OwnerSubjectID, CardID: card.ID,
		ExecutionID: fmt.Sprintf("ril-operation-%x", identity), TraceID: fmt.Sprintf("ril-trace-%x", identity),
		IdempotencyKey: input.IdempotencyKey, Now: time.Now().UTC(),
	})
	if err != nil {
		return nil, err
	}
	if begin.Disposition == actions.BeginReplay {
		return nil, actions.ErrCardConflict
	}
	request, err = jobs.BindRILStackKitOperation(request, begin.Request, begin.Admission.Digest, input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	jobID, err := b.Orch.EnqueueStackKitLifecycle(ctx, request)
	if err != nil {
		return nil, err
	}
	return map[string]any{"job_id": jobID, "card_id": card.ID, "execution_id": begin.Request.ExecutionID}, nil
}

func (b *GovernedOperationBackend) admitted(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard) (actions.BeginResult, error) {
	if (card.Status != "executing" && card.Status != "verifying") || card.ExecutionAdmission == nil || card.IdempotencyKey == "" {
		return actions.BeginResult{}, actions.ErrExecutionAdmission
	}
	return b.Authority.Begin(ctx, actions.BeginExecution{
		TenantID: input.TenantID, OwnerSubjectID: input.OwnerSubjectID, CardID: card.ID,
		ExecutionID: card.ExecutionID, TraceID: card.TraceID, IdempotencyKey: card.IdempotencyKey, Now: time.Now().UTC(),
	})
}

func operationState(state map[string]any, key string) map[string]any {
	value, _ := state[key].(map[string]any)
	return value
}

func operationString(state map[string]any, key string) string {
	value, _ := state[key].(string)
	return value
}

func (b *GovernedOperationBackend) result(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard, jobID, operation string, admitted actions.BeginResult) (*controlplane.Job, bool, error) {
	// RequestDigest is not a persisted admission column. Recompute it from
	// the stored admitted request when an executing card is resumed.
	requestDigest, err := rilaction.ComputeRequestDigest(admitted.Request)
	if err != nil {
		return nil, false, actions.ErrExecutionAdmission
	}
	job, err := b.boundJob(ctx, input, card, jobID, operation, admitted, requestDigest)
	if err != nil {
		return nil, false, err
	}
	if job.State == "pending" || job.State == "running" || job.State == "waiting" {
		return job, true, nil
	}
	if job.State != "completed" || job.CompletedAt == nil || !operationResultIdentity(job, card, operation) || job.Result["success"] != true {
		return job, false, ErrGovernedNodeFailed
	}
	return job, false, nil
}

func operationResultIdentity(job *controlplane.Job, card *actions.GovernedCard, operation string) bool {
	return job.Result["schema_version"] == "homelab.stackkit-lifecycle-result/v1" &&
		job.Result["kit_deployment_id"] == card.Template.StackID &&
		job.Result["agent_id"] == card.Template.Target.RuntimeInstanceRef && job.Result["operation"] == operation
}

// boundJob reads the durable job only when its persisted intent and receipt
// belong to exactly this card's admitted execution.
func (b *GovernedOperationBackend) boundJob(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard, jobID, operation string, admitted actions.BeginResult, requestDigest string) (*controlplane.Job, error) {
	// GetJob leaves the persisted intent out, which the receipt is checked against.
	job, err := b.Store.GetJobForRecovery(ctx, input.TenantID, jobID)
	if err != nil || job == nil || job.StackID != card.Template.StackID || job.Type != string(jobs.JobTypeStackKitLifecycle) {
		return nil, controlplane.ErrNotFound
	}
	request, err := jobs.RILStackKitOperationFromJob(&jobs.Job{ID: job.ID, TargetID: job.StackID, Payload: job.Payload, Result: job.Result})
	if err != nil || request.TenantID != input.TenantID || request.OwnerID != input.OwnerSubjectID || request.Operation != operation {
		return nil, actions.ErrExecutionAdmission
	}
	receipt, _ := job.Result[jobs.RILOperationReceiptKey].(map[string]any)
	if err := validateGovernedOperationReceipt(input, card.ID, operation, admitted, requestDigest, receipt); err != nil {
		return nil, err
	}
	return job, nil
}

func validateGovernedOperationReceipt(input activities.OperationInput, cardID, operation string, admitted actions.BeginResult, requestDigest string, receipt map[string]any) error {
	if requestDigest == "" || operationString(receipt, "card_id") != cardID || operationString(receipt, "execution_id") != admitted.Request.ExecutionID ||
		operationString(receipt, "request_digest") != requestDigest || operationString(receipt, "admission_digest") != admitted.Admission.Digest ||
		operationString(receipt, "tenant_id") != input.TenantID || operationString(receipt, "owner_id") != input.OwnerSubjectID ||
		operationString(receipt, "agent_id") != admitted.Request.Target.RuntimeInstanceRef || operationString(receipt, "operation") != operation {
		return actions.ErrExecutionAdmission
	}
	return nil
}

func (b *GovernedOperationBackend) verify(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard, state map[string]any) (map[string]any, error) {
	admitted, err := b.admitted(ctx, input, card)
	if err != nil {
		return nil, err
	}
	operation, _, _ := lifecycleOperation(input.Operation)
	original := operationState(state, "operation_result")
	jobID := operationString(original, "job_id")
	if operationString(original, "card_id") != card.ID || operationString(original, "execution_id") != admitted.Request.ExecutionID {
		return nil, actions.ErrExecutionAdmission
	}
	_, pending, err := b.result(ctx, input, card, jobID, operation, admitted)
	if err != nil {
		return nil, err
	}
	if pending {
		return map[string]any{"pending": true, "job_id": jobID}, nil
	}
	request, err := b.prepare(ctx, input, card, true)
	if err != nil {
		return nil, err
	}
	request, err = jobs.BindRILStackKitOperation(request, admitted.Request, admitted.Admission.Digest, input.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	verifyID, err := b.Orch.EnqueueStackKitLifecycle(ctx, request)
	if err != nil {
		return nil, err
	}
	_, pending, err = b.result(ctx, input, card, verifyID, jobs.StackKitLifecycleVerify, admitted)
	if err != nil {
		return nil, err
	}
	return map[string]any{"verified": !pending, "pending": pending, "job_id": jobID, "verify_job_id": verifyID}, nil
}

func (b *GovernedOperationBackend) audit(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard, state map[string]any) (map[string]any, error) {
	admitted, err := b.admitted(ctx, input, card)
	if err != nil {
		return nil, err
	}
	operation, _, _ := lifecycleOperation(input.Operation)
	result := operationState(state, "operation_result")
	original, pending, err := b.result(ctx, input, card, operationString(result, "job_id"), operation, admitted)
	if err != nil {
		return nil, err
	}
	if pending {
		return nil, ErrGovernedOperationPending
	}
	verification := operationState(state, "verification_result")
	verified, pending, err := b.result(ctx, input, card, operationString(verification, "verify_job_id"), jobs.StackKitLifecycleVerify, admitted)
	if err != nil {
		return nil, err
	}
	if pending {
		return nil, ErrGovernedOperationPending
	}
	if verified.CreatedAt.Before(*original.CompletedAt) {
		return nil, actions.ErrExecutionAdmission
	}
	evidence, err := operationEvidence(admitted.Request, *verified.CompletedAt)
	if err != nil {
		return nil, err
	}
	if _, err := b.Authority.Complete(ctx, input.TenantID, card.ID, evidence, "", time.Now().UTC()); err != nil {
		return nil, err
	}
	return map[string]any{"evidence_id": evidence.EvidenceID}, nil
}

func operationEvidence(request rilaction.Request, at time.Time) (rilaction.Evidence, error) {
	return succeededEvidence(request, at, "stackkit-pinned-cli-verify", "stackkit-verify", "stackkit-verify-passed")
}

func succeededEvidence(request rilaction.Request, at time.Time, kind, check, summary string) (rilaction.Evidence, error) {
	digest, err := rilaction.ComputeRequestDigest(request)
	if err != nil {
		return rilaction.Evidence{}, err
	}
	const executor = "stackkits-governed-lifecycle-v1"
	id, err := rilaction.ComputeEvidenceID(digest, executor)
	if err != nil {
		return rilaction.Evidence{}, err
	}
	target, err := rilaction.TargetReference(request)
	if err != nil {
		return rilaction.Evidence{}, err
	}
	evidence := rilaction.Evidence{
		APIVersion: rilaction.EvidenceAPIVersionV1, EvidenceID: id, EvidenceSinkRef: request.EvidenceSinkRef,
		ActionCardID: request.ActionCardID, ExecutionID: request.ExecutionID, TraceID: request.TraceID, TenantID: request.TenantID, StackID: request.StackID,
		PrimitiveID: request.Primitive.ID, PrimitiveContractHash: request.Primitive.ContractHash, ResolvedPlanHash: request.ResolvedPlanHash,
		RequestDigest: digest, ExecutorRef: executor, TargetRef: target, Status: "succeeded",
		Verification: rilaction.VerificationEvidence{Kind: kind, Status: "passed", RuntimeStateObserved: true,
			Checks: []rilaction.VerificationCheck{{ID: check, Status: "passed"}}},
		Recovery:     rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"},
		SummaryCodes: []string{summary}, EvaluatedAt: at.UTC().Format(time.RFC3339Nano),
	}
	return evidence, rilaction.ValidateEvidenceForRequest(request, evidence)
}

func (b *GovernedOperationBackend) compensate(ctx context.Context, input activities.OperationInput, card *actions.GovernedCard, state map[string]any) (map[string]any, error) {
	original := operationState(state, "operation_result")
	if operationString(original, "card_id") != card.ID || operationString(original, "execution_id") != card.ExecutionID || card.ExecutionAdmission == nil {
		return nil, actions.ErrExecutionAdmission
	}
	if card.Status == "failed" {
		// Fail may have committed immediately before the workflow checkpoint.
		// Revalidate the exact recovery below; never reacquire a failed card.
		if card.ErrorCode != "stackkit_execution_failed" {
			return nil, actions.ErrCardConflict
		}
	} else {
		admitted, err := b.admitted(ctx, input, card)
		if err != nil {
			return nil, err
		}
		operation, _, _ := lifecycleOperation(input.Operation)
		_, pending, resultErr := b.result(ctx, input, card, operationString(original, "job_id"), operation, admitted)
		if pending {
			return map[string]any{"pending": true, "waiting_for_original": true}, nil
		}
		if resultErr != nil && !errors.Is(resultErr, ErrGovernedNodeFailed) {
			return nil, resultErr
		}
	}
	compensation, err := b.card(ctx, input, input.CompensationID, true)
	if err != nil || !sameOperationTarget(card, compensation) {
		return nil, actions.ErrApprovalRequired
	}
	jobID := jobs.RILStackKitOperationJobID(input.TenantID, input.OwnerSubjectID, compensation.ID, input.IdempotencyKey)
	if compensation.Status == "completed" || compensation.Status == "failed" {
		return b.settledCompensation(ctx, input, card, compensation, jobID, state)
	}
	checkpoint := operationState(state, "compensation_result")
	if saved := operationString(checkpoint, "job_id"); saved != "" &&
		(saved != jobID || operationString(checkpoint, "card_id") != compensation.ID || operationString(checkpoint, "execution_id") != compensation.ExecutionID) {
		return nil, actions.ErrExecutionAdmission
	}
	_, err = b.Store.GetJob(ctx, input.TenantID, jobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		// With no workflow checkpoint, the deterministic reservation also
		// closes a crash after enqueue but before the pending result was saved.
		if operationString(checkpoint, "job_id") != "" {
			return nil, controlplane.ErrNotFound
		}
		if now := time.Now().UTC(); compensation.Status == string(actions.StatusDismissed) || actions.UnstartedAuthorityEnded(compensation, now) {
			// The approved recovery never began. Closing its card proves that
			// nobody else began it meanwhile or can still begin it. Another one
			// needs a new decision of the owner.
			if compensation, err = b.Authority.DismissUnstarted(ctx, input.TenantID, input.OwnerSubjectID, compensation.ID, now); err != nil {
				return nil, err
			}
			return b.closeCompensated(ctx, input, card, compensation, map[string]any{"card_id": compensation.ID, "settled_by": jobs.RollbackNeverStarted})
		}
		if card.Status == "failed" {
			return nil, controlplane.ErrNotFound
		}
		result, err := b.dispatch(ctx, input, compensation)
		if err != nil {
			return nil, err
		}
		if operationString(result, "job_id") != jobID {
			return nil, actions.ErrExecutionAdmission
		}
	} else if err != nil {
		return nil, err
	}
	compensation, err = b.card(ctx, input, input.CompensationID, true)
	if err != nil {
		return nil, err
	}
	compensated, err := b.admitted(ctx, input, compensation)
	if err != nil {
		return nil, err
	}
	if compensation.IdempotencyKey != input.IdempotencyKey {
		return nil, actions.ErrExecutionAdmission
	}
	result := map[string]any{"job_id": jobID, "card_id": compensation.ID, "execution_id": compensation.ExecutionID}
	copyRollbackGapCheckpoint(result, checkpoint)
	job, pending, err := b.result(ctx, input, compensation, jobID, jobs.StackKitLifecycleRollback, compensated)
	if err != nil && !errors.Is(err, ErrGovernedNodeFailed) {
		return result, err
	}
	if pending {
		if job.State == "pending" && !b.Orch.StackKitLifecycleJobQueued(jobID) {
			// A restart may lose only the in-memory offer. Re-offer the exact
			// validated persisted intent through the canonical reservation;
			// its durable execution claim prevents a second executor.
			request, err := jobs.RILStackKitOperationFromJob(&jobs.Job{ID: job.ID, TargetID: job.StackID, Payload: job.Payload, Result: job.Result})
			if err != nil {
				return result, err
			}
			resumedID, err := b.Orch.EnqueueStackKitLifecycle(ctx, request)
			if err != nil {
				return result, err
			}
			if resumedID != jobID {
				return result, actions.ErrExecutionAdmission
			}
		}
		result["pending"] = true
		return result, nil
	}
	// The recovery card is closed first: a retry then finds its terminal state
	// and only has to close the original card.
	now := time.Now().UTC()
	switch rollbackOutcome(job, compensation) {
	case rollbackConverged:
		evidence, err := succeededEvidence(compensated.Request, *job.CompletedAt, "stackkit-coordinated-rollback", "stackkit-rollback-verify", "stackkit-rollback-converged")
		if err != nil {
			// No contract-valid receipt can exist, for example because the
			// rollback ended outside its approved window. It is then never
			// reported as a success.
			compensation, err = b.Authority.Fail(ctx, input.TenantID, compensation.ID, compensation.ExecutionID, "execution_unavailable", now)
		} else {
			compensation, err = b.Authority.Complete(ctx, input.TenantID, compensation.ID, evidence, "", now)
		}
		if err != nil {
			return result, err
		}
	case rollbackFailed:
		if compensation, err = b.Authority.Fail(ctx, input.TenantID, compensation.ID, compensation.ExecutionID, "stackkit_execution_failed", now); err != nil {
			return result, err
		}
	default:
		settled, err := b.settledRollback(ctx, input, card, compensation, job, state, result, now)
		if err != nil {
			return result, err
		}
		// Nobody but the server can prove a success, and its answer came too
		// late for Homelab to save the restored setup. Fence both card
		// terminalizations and the workflow run's failed transition in one
		// transaction so a stale worker can never free either card.
		return b.settleUnclearCompensation(ctx, input, card, compensation, job, state, result, settled, now)
	}
	return b.closeCompensated(ctx, input, card, compensation, result)
}

// settledRollback looks up what became of the exact rollback command of a job
// that ended without the server's answer: a person settled its outcome, the
// server answered later, or no server ever ran it. When a command record was
// already removed, the gap is named on result and stays blocked until the
// current owner documents an independently verified outcome for exactly this
// operation. It never sends anything and never infers success.
func (b *GovernedOperationBackend) settledRollback(ctx context.Context, input activities.OperationInput, card, compensation *actions.GovernedCard, job *controlplane.Job, state, result map[string]any, now time.Time) (jobs.RollbackRecord, error) {
	if job.State != "failed" && job.State != "cancelled" {
		return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
	}
	if job.CompletedAt == nil {
		return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
	}
	settled, err := jobs.ReadRollbackRecord(ctx, b.Orch.StackKitCommander(), input.TenantID, compensation.Template.Target.RuntimeInstanceRef,
		job.ID, job.CreatedAt, *job.CompletedAt)
	if err != nil {
		return jobs.RollbackRecord{}, fmt.Errorf("%w: %w", ErrGovernedOutcomeUnclear, err)
	}
	if settled.Gap != "" {
		return b.resolveRollbackRecordGap(ctx, input, card, compensation, job, state, result, settled, now)
	}
	// A retained command supersedes the missing-record question. A retained
	// unknown result stays blocked on the normal Guard resolution path.
	clearRollbackGapForNonGapObservation(operationState(state, workflow.CompensationResultContextKey), result)
	if settled.Source == "" {
		return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
	}
	if settled.Source == jobs.RollbackSettledByServer && !lateRollbackAnswer(job, compensation, settled.Result) {
		return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
	}
	return settled, nil
}

// resolveRollbackRecordGap names a missing-record gap in the compensation
// checkpoint and accepts only a committed, independently verified owner
// resolution tied to this exact operation, server, and current owner. When
// newer evidence points to a different missing command (or incompatible gap),
// the earlier resolution never auto-resolves it: the gap explicitly re-opens at
// a strictly higher revision while preserving the former resolution for audit.
func (b *GovernedOperationBackend) resolveRollbackRecordGap(ctx context.Context, input activities.OperationInput, card, compensation *actions.GovernedCard, job *controlplane.Job, state, result map[string]any, settled jobs.RollbackRecord, now time.Time) (jobs.RollbackRecord, error) {
	checkpoint := operationState(state, workflow.CompensationResultContextKey)
	agentID := compensation.Template.Target.RuntimeInstanceRef
	prevGap := operationString(checkpoint, workflow.RollbackGapField)
	prevMissingID := operationString(checkpoint, workflow.RollbackGapMissingCommandKey)
	prevDetectedAt := operationString(checkpoint, workflow.RollbackGapDetectedAtField)
	prevRevision, hasPrev := operationInt64(checkpoint, workflow.RollbackGapRevisionField)
	priorResolutions := workflow.ExtractPriorRollbackGapResolutions(checkpoint)

	if res, ok := workflow.ExtractRollbackGapResolution(checkpoint); ok {
		if !validRollbackGapResolutionIdentity(input, card, compensation, job, state, prevRevision, hasPrev, res) {
			// Tampered or malformed committed resolution: fail closed without
			// lowering gap_revision or closing the run.
			return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
		}
		if !workflow.RollbackGapResolutionMatchesEvidence(res, settled.Gap, settled.MissingCommandID) {
			// Evidence changed (e.g. an earlier renewal was also removed by
			// retention after a later missing renewal was confirmed). Never
			// auto-resolve the different command: explicitly re-open at a
			// strictly higher revision and retain the former resolution for audit.
			nextRevision := prevRevision
			if res.Revision > nextRevision {
				nextRevision = res.Revision
			}
			nextRevision++
			detectedAt := now.UTC().Format(time.RFC3339Nano)
			if res.MissingCommandID == settled.MissingCommandID && prevDetectedAt != "" {
				detectedAt = prevDetectedAt
			}
			result[workflow.RollbackGapAgentIDField] = agentID
			result[workflow.RollbackGapField] = settled.Gap
			result[workflow.RollbackGapMissingCommandKey] = settled.MissingCommandID
			result[workflow.RollbackGapDetectedAtField] = detectedAt
			result[workflow.RollbackGapRevisionField] = nextRevision
			delete(result, workflow.RollbackGapResolutionField)
			prior := workflow.AppendPriorRollbackGapResolution(priorResolutions, res)
			if len(prior) > 0 {
				result[workflow.RollbackGapPriorResolutionsField] = prior
			}
			return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
		}
		server, err := b.Store.GetServerRuntime(ctx, input.TenantID, card.ServerID)
		if err != nil {
			if !errors.Is(err, controlplane.ErrNotFound) {
				// Transient store error: keep the committed resolution intact.
				return jobs.RollbackRecord{}, fmt.Errorf("%w: %w", ErrGovernedOutcomeUnclear, err)
			}
			return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
		}
		if server == nil || server.OwnerSubjectID != input.OwnerSubjectID || server.WorkerID != agentID {
			return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
		}
		result[workflow.RollbackGapAgentIDField] = agentID
		result[workflow.RollbackGapField] = res.Gap
		result[workflow.RollbackGapMissingCommandKey] = res.MissingCommandID
		if prevDetectedAt != "" {
			result[workflow.RollbackGapDetectedAtField] = prevDetectedAt
		}
		result[workflow.RollbackGapRevisionField] = res.Revision
		result[workflow.RollbackGapResolutionField] = checkpoint[workflow.RollbackGapResolutionField]
		if len(priorResolutions) > 0 {
			result[workflow.RollbackGapPriorResolutionsField] = priorResolutions
		}
		return jobs.RollbackRecord{
			Source:           jobs.RollbackSettledByOperator,
			Gap:              res.Gap,
			MissingCommandID: res.MissingCommandID,
			Disposition:      res.Disposition,
			Revision:         res.Revision,
		}, nil
	}

	nextRevision := int64(1)
	detectedAt := now.UTC().Format(time.RFC3339Nano)
	if hasPrev && prevRevision >= 1 {
		if prevGap == settled.Gap && prevMissingID == settled.MissingCommandID {
			nextRevision = prevRevision
			if prevDetectedAt != "" {
				detectedAt = prevDetectedAt
			}
		} else {
			nextRevision = prevRevision + 1
			if prevMissingID == settled.MissingCommandID && prevDetectedAt != "" {
				detectedAt = prevDetectedAt
			}
		}
	}
	result[workflow.RollbackGapAgentIDField] = agentID
	result[workflow.RollbackGapField] = settled.Gap
	result[workflow.RollbackGapMissingCommandKey] = settled.MissingCommandID
	result[workflow.RollbackGapDetectedAtField] = detectedAt
	result[workflow.RollbackGapRevisionField] = nextRevision
	delete(result, workflow.RollbackGapResolutionField)
	if len(priorResolutions) > 0 {
		result[workflow.RollbackGapPriorResolutionsField] = priorResolutions
	}
	return jobs.RollbackRecord{}, ErrGovernedOutcomeUnclear
}

func validRollbackGapResolutionIdentity(input activities.OperationInput, card, compensation *actions.GovernedCard, job *controlplane.Job, state map[string]any, checkpointRevision int64, hasCheckpointRevision bool, res workflow.RollbackGapResolution) bool {
	runID := operationString(state, "run_id")
	note := strings.TrimSpace(res.Note)
	return runID != "" && res.RunID == runID &&
		res.TenantID == input.TenantID &&
		res.OwnerID == input.OwnerSubjectID &&
		res.ActorID == input.OwnerSubjectID &&
		res.ServerID == card.ServerID &&
		res.CardID == card.ID &&
		res.CompensationCardID == compensation.ID &&
		res.ExecutionID == compensation.ExecutionID &&
		res.JobID == job.ID &&
		res.AgentID == compensation.Template.Target.RuntimeInstanceRef &&
		workflow.VerifiedRollbackGapDisposition(res.Disposition) &&
		note != "" && len(note) <= agentcontrol.MaxOperatorNoteBytes &&
		hasCheckpointRevision && res.PriorRevision >= 1 && res.Revision == res.PriorRevision+1 && res.Revision == checkpointRevision
}

func copyRollbackGapCheckpoint(dst, src map[string]any) {
	if dst == nil || src == nil {
		return
	}
	for _, key := range []string{
		workflow.RollbackGapAgentIDField, workflow.RollbackGapField, workflow.RollbackGapMissingCommandKey,
		workflow.RollbackGapRevisionField, workflow.RollbackGapDetectedAtField, workflow.RollbackGapResolutionField,
		workflow.RollbackGapPriorResolutionsField,
	} {
		if value, exists := src[key]; exists {
			dst[key] = value
		}
	}
}

func clearRollbackGapForNonGapObservation(checkpoint, result map[string]any) {
	if checkpoint == nil || result == nil {
		return
	}
	prevRevision, hasPrev := operationInt64(checkpoint, workflow.RollbackGapRevisionField)
	prevGap := operationString(checkpoint, workflow.RollbackGapField)
	res, hasRes := workflow.ExtractRollbackGapResolution(checkpoint)
	if !hasRes && !workflow.IsRollbackGap(prevGap) {
		return
	}
	nextRevision := int64(0)
	if hasPrev && prevRevision > 0 {
		nextRevision = prevRevision
	}
	if hasRes && res.Revision > nextRevision {
		nextRevision = res.Revision
	}
	nextRevision++
	delete(result, workflow.RollbackGapField)
	delete(result, workflow.RollbackGapMissingCommandKey)
	delete(result, workflow.RollbackGapDetectedAtField)
	delete(result, workflow.RollbackGapResolutionField)
	result[workflow.RollbackGapRevisionField] = nextRevision
	if hasRes {
		prior := workflow.AppendPriorRollbackGapResolution(workflow.ExtractPriorRollbackGapResolutions(checkpoint), res)
		if len(prior) > 0 {
			result[workflow.RollbackGapPriorResolutionsField] = prior
		}
	}
}

func operationInt64(state map[string]any, key string) (int64, bool) {
	if state == nil {
		return 0, false
	}
	switch value := state[key].(type) {
	case int64:
		return value, true
	case int:
		return int64(value), true
	case int32:
		return int64(value), true
	case float64:
		i := int64(value)
		return i, float64(i) == value
	case json.Number:
		i, err := value.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

// lateRollbackAnswer reports whether the answer that arrived after the job had
// ended is one the job itself would have accepted.
func lateRollbackAnswer(job *controlplane.Job, card *actions.GovernedCard, late map[string]any) bool {
	answered := *job
	answered.State = "failed"
	answered.Result = map[string]any{
		"schema_version": "homelab.stackkit-lifecycle-result/v1", "kit_deployment_id": card.Template.StackID,
		"agent_id": card.Template.Target.RuntimeInstanceRef, "operation": jobs.StackKitLifecycleRollback,
		"success": false, "command_result": late["command_result"],
	}
	succeeded := operationState(late, "command_result")["status"] == "success"
	return late["success"] == succeeded && rollbackOutcome(&answered, card) == rollbackFailed
}

// settledCompensation repeats the answer of a recovery card that is already
// closed. It never dispatches and never reacquires the card.
func (b *GovernedOperationBackend) settledCompensation(ctx context.Context, input activities.OperationInput, card, compensation *actions.GovernedCard, jobID string, state map[string]any) (map[string]any, error) {
	if compensation.IdempotencyKey != input.IdempotencyKey || compensation.ExecutionAdmission == nil {
		return nil, actions.ErrExecutionAdmission
	}
	admitted := actions.BeginResult{Admission: *compensation.ExecutionAdmission}
	admitted.Request.ExecutionID = compensation.ExecutionID
	admitted.Request.Target = compensation.Template.Target
	job, err := b.Store.GetJobForRecovery(ctx, input.TenantID, jobID)
	if err != nil || job == nil {
		return nil, controlplane.ErrNotFound
	}
	// The admission digest covers the request digest, which a closed card
	// keeps only inside its receipt.
	receipt, _ := job.Result[jobs.RILOperationReceiptKey].(map[string]any)
	requestDigest := operationString(receipt, "request_digest")
	if compensation.Evidence != nil {
		requestDigest = compensation.Evidence.RequestDigest
	}
	if job, err = b.boundJob(ctx, input, compensation, jobID, jobs.StackKitLifecycleRollback, admitted, requestDigest); err != nil {
		return nil, err
	}
	outcome := rollbackOutcome(job, compensation)
	switch {
	case compensation.Status == "completed" && compensation.Evidence != nil && outcome == rollbackConverged:
	case compensation.Status == "failed" && compensation.ErrorCode == "stackkit_execution_failed" && outcome == rollbackFailed:
	case compensation.Status == "failed" && compensation.ErrorCode == "execution_unavailable" && outcome == rollbackConverged:
	case compensation.Status == "failed" && compensation.ErrorCode == "execution_unavailable" && outcome == rollbackUnclear &&
		(job.State == "failed" || job.State == "cancelled"):
		// Always re-observe command evidence, live ownership, and prior
		// resolutions before closing the original card or workflow run so a
		// retry after any interruption can never bypass an open or changed gap
		// or close without attribution.
		now := time.Now().UTC()
		result := map[string]any{"job_id": jobID, "card_id": compensation.ID, "execution_id": compensation.ExecutionID}
		copyRollbackGapCheckpoint(result, operationState(state, workflow.CompensationResultContextKey))
		settled, err := b.settledRollback(ctx, input, card, compensation, job, state, result, now)
		if err != nil {
			return result, err
		}
		return b.settleUnclearCompensation(ctx, input, card, compensation, job, state, result, settled, now)
	default:
		return nil, actions.ErrCardConflict
	}
	result := map[string]any{"job_id": jobID, "card_id": compensation.ID, "execution_id": compensation.ExecutionID}
	return b.closeCompensated(ctx, input, card, compensation, result)
}

func (b *GovernedOperationBackend) settleUnclearCompensation(ctx context.Context, input activities.OperationInput, card, compensation *actions.GovernedCard, job *controlplane.Job, state, result map[string]any, settled jobs.RollbackRecord, now time.Time) (map[string]any, error) {
	checkpoint := operationState(state, workflow.CompensationResultContextKey)
	expectedRev, ok := checkpointGapRevision(checkpoint)
	if !ok {
		return nil, ErrGovernedOutcomeUnclear
	}
	settledResult := make(map[string]any, len(result)+5)
	for k, v := range result {
		settledResult[k] = v
	}
	settledResult["settled_by"] = settled.Source
	settledResult["disposition"] = settled.Disposition
	settledResult["revision"] = settled.Revision
	settledResult["compensation_failed"] = true

	var gapRes *workflow.RollbackGapResolution
	if settled.Gap != "" {
		res, ok := workflow.ExtractRollbackGapResolution(checkpoint)
		if !ok || !validRollbackGapResolutionIdentity(input, card, compensation, job, state, expectedRev, expectedRev >= 1, res) ||
			!workflow.RollbackGapResolutionMatchesEvidence(res, settled.Gap, settled.MissingCommandID) {
			return nil, ErrGovernedOutcomeUnclear
		}
		gapRes = &res
	}

	if settler, ok := b.Authority.(governedCompensationSettler); ok {
		runID := operationString(state, "run_id")
		if runID == "" {
			return nil, actions.ErrExecutionAdmission
		}
		stepErr := fmt.Errorf("%w: %s", workflow.ErrCompensationFailed, input.Operation).Error()
		if _, err := settler.FailGovernedCompensation(ctx, actions.GovernedCompensationSettlement{
			Run: workflow.FinalizeCompensatingRollbackRequest{
				TenantID:                 input.TenantID,
				OwnerID:                  input.OwnerSubjectID,
				RunID:                    runID,
				ServerID:                 card.ServerID,
				CardID:                   card.ID,
				CompensationCardID:       compensation.ID,
				CompensationExecutionID:  compensation.ExecutionID,
				JobID:                    job.ID,
				AgentID:                  compensation.Template.Target.RuntimeInstanceRef,
				ExpectedGapRevision:      expectedRev,
				ObservedGap:              settled.Gap,
				ObservedMissingCommandID: settled.MissingCommandID,
				GapResolution:            gapRes,
				CompensationResult:       settledResult,
				StepError:                stepErr,
				Now:                      now,
			},
			OriginalCardID:          card.ID,
			OriginalExecutionID:     card.ExecutionID,
			OriginalErrorCode:       "stackkit_execution_failed",
			CompensationCardID:      compensation.ID,
			CompensationExecutionID: compensation.ExecutionID,
			CompensationErrorCode:   "execution_unavailable",
			Now:                     now,
		}); err != nil {
			// Do not leak settled_by/compensation_failed into run context when
			// the fenced settlement transaction was rejected or rolled back.
			return nil, err
		}
		settledResult["run_finalized"] = true
		return settledResult, nil
	}

	var err error
	if compensation.Status != "failed" {
		if compensation, err = b.Authority.Fail(ctx, input.TenantID, compensation.ID, compensation.ExecutionID, "execution_unavailable", now); err != nil {
			return nil, err
		}
	}
	delete(settledResult, "compensation_failed")
	closed, err := b.closeCompensated(ctx, input, card, compensation, settledResult)
	if err != nil {
		return nil, err
	}
	return closed, nil
}

func checkpointGapRevision(checkpoint map[string]any) (int64, bool) {
	if checkpoint == nil {
		return 0, true
	}
	raw, exists := checkpoint[workflow.RollbackGapRevisionField]
	if !exists || raw == nil {
		return 0, true
	}
	rev, ok := operationInt64(checkpoint, workflow.RollbackGapRevisionField)
	if !ok || rev < 0 {
		return 0, false
	}
	return rev, true
}

// closeCompensated closes the original card, which stays failed and is never
// "completed" by a recovery job, and reports the closed recovery card.
func (b *GovernedOperationBackend) closeCompensated(ctx context.Context, input activities.OperationInput, card, compensation *actions.GovernedCard, result map[string]any) (map[string]any, error) {
	if _, err := b.Authority.Fail(ctx, input.TenantID, card.ID, card.ExecutionID, "stackkit_execution_failed", time.Now().UTC()); err != nil {
		return result, err
	}
	if compensation.Status == "completed" {
		result["compensated"] = true
	} else {
		result["compensation_failed"] = true
	}
	return result, nil
}

const (
	rollbackUnclear = iota
	rollbackConverged
	rollbackFailed
)

// rollbackOutcome reads what the node itself proved. A finished job without
// the node's own rollback answer (lost connection, reclaimed process,
// contradicting result) proves neither success nor failure.
func rollbackOutcome(job *controlplane.Job, card *actions.GovernedCard) int {
	if job.CompletedAt == nil || !operationResultIdentity(job, card, jobs.StackKitLifecycleRollback) {
		return rollbackUnclear
	}
	answer := operationState(job.Result, "command_result")
	data := operationState(answer, "data")
	if answer["schemaVersion"] != "stackkit.command-result/v1" || answer["command"] != "stackkit advanced rollback run" {
		return rollbackUnclear
	}
	report := data["schemaVersion"] == "stackkit.rollback-result/v1"
	converged := answer["status"] == "success" && report && data["status"] == "converged" && data["runtimeVerified"] == true
	switch {
	case job.State == "completed" && job.Result["success"] == true && converged:
		return rollbackConverged
	case job.State != "failed" || job.Result["success"] != false:
		return rollbackUnclear
	case converged:
		// The server is back, but Homelab could not save the restored setup.
		// The job ended for good, so the rollback as a whole failed.
		return rollbackFailed
	case answer["status"] == "failed" && (report && data["status"] == "failed" || data["schemaVersion"] == "stackkit.actionable-error/v1"):
		return rollbackFailed
	case answer["status"] == "denied" && data["schemaVersion"] == "stackkit.operation-denial/v1":
		return rollbackFailed
	}
	return rollbackUnclear
}
