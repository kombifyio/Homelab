package actions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	jsoncanonicalizer "github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"

	"github.com/google/uuid"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// beginLockedCardTx is the fenced half of Begin: it locks the card, then
// replays a finished run, resumes a running one or starts an approved one.
func beginLockedCardTx(ctx context.Context, tx *sql.Tx, current *GovernedCard, currentProfile primitives.Profile, decision beginDecision, input BeginExecution) (BeginResult, error) {
	card, err := scanGovernedCard(tx.QueryRowContext(ctx, `SELECT `+governedCardColumns+` FROM ril_action_cards WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND card_kind='governed-action' FOR UPDATE`, input.TenantID, input.OwnerSubjectID, input.CardID))
	if errors.Is(err, sql.ErrNoRows) {
		return BeginResult{}, ErrCardNotFound
	}
	if err != nil {
		return BeginResult{}, err
	}
	if err := requireCardDecision(card, currentProfile, decision); err != nil {
		return BeginResult{}, err
	}
	switch card.Status {
	case string(StatusCompleted), string(StatusFailed):
		return replayFinishedBegin(card, input)
	case string(StatusExecuting), cardVerifying:
		return resumeRunningBeginTx(ctx, tx, card, current, input)
	}
	return startBeginTx(ctx, tx, card, current, decision, input)
}

// requireCardDecision admits an executor-bound card only with a Decision made
// for this card: the Gateway's, or on a self-hosted Homelab the Owner's own.
// Never fall back to a person approval on a changed or missing card.
func requireCardDecision(card *GovernedCard, currentProfile primitives.Profile, decision beginDecision) error {
	profile, executorBound := primitives.For(card.Template.Primitive)
	if executorBound && decision.approval == nil && !beginAlreadyRan(card.Status) {
		return fmt.Errorf("%w: gateway RIL authority required", ErrExecutionAdmission)
	}
	if decision.approval != nil && (!executorBound || profile.ID != currentProfile.ID) {
		return ErrExecutionAdmission
	}
	return nil
}

// beginAlreadyRan says the card is past its start: finished or running.
func beginAlreadyRan(status string) bool {
	switch status {
	case string(StatusCompleted), string(StatusFailed), string(StatusExecuting), cardVerifying:
		return true
	default:
		return false
	}
}

func replayFinishedBegin(card *GovernedCard, input BeginExecution) (BeginResult, error) {
	if card.IdempotencyKey != input.IdempotencyKey || card.ExecutionID != input.ExecutionID || card.TraceID != input.TraceID || card.Evidence == nil {
		return BeginResult{}, ErrCardConflict
	}
	return BeginResult{Disposition: BeginReplay, Card: card}, nil
}

// resumeRunningBeginTx hands the admitted request back to the same execution
// identity only.
func resumeRunningBeginTx(ctx context.Context, tx *sql.Tx, card, current *GovernedCard, input BeginExecution) (BeginResult, error) {
	if card.IdempotencyKey != input.IdempotencyKey || card.ExecutionID != input.ExecutionID || card.TraceID != input.TraceID {
		return BeginResult{}, ErrCardConflict
	}
	request, err := frozenExecutionRequestTx(ctx, tx, card, input)
	if err != nil {
		return BeginResult{}, err
	}
	if err := validateNativeRestart(card, current, &request); err != nil {
		return BeginResult{}, err
	}
	if _, admitted := primitives.For(request.Primitive); admitted {
		if err := verifyFrozenAdmissionTx(ctx, tx, card, request, input); err != nil {
			return BeginResult{}, err
		}
	}
	return BeginResult{Disposition: BeginAcquired, Card: card, Request: request, Admission: *card.ExecutionAdmission}, nil
}

func frozenExecutionRequestTx(ctx context.Context, tx *sql.Tx, card *GovernedCard, input BeginExecution) (rilaction.Request, error) {
	var requestJSON string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(execution_request_json::text, '') FROM ril_action_cards WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3`, input.TenantID, input.OwnerSubjectID, input.CardID).Scan(&requestJSON); err != nil {
		return rilaction.Request{}, err
	}
	var request rilaction.Request
	if requestJSON == "" || json.Unmarshal([]byte(requestJSON), &request) != nil || card.ExecutionAdmission == nil {
		return rilaction.Request{}, ErrCardConflict
	}
	return request, nil
}

// verifyFrozenAdmissionTx identifies the original admission before a workflow
// can be resumed. The frozen proposal's revision is advanced and its body
// cleared on any template/owner/server change, together with the bound
// projection hash.
func verifyFrozenAdmissionTx(ctx context.Context, tx *sql.Tx, card *GovernedCard, request rilaction.Request, input BeginExecution) error {
	if card.Template.Primitive != request.Primitive {
		return ErrCardConflict
	}
	raw, err := storedDecisionProposalTx(ctx, tx, input)
	if err != nil {
		return err
	}
	if !proposalMatchesRevision(raw, card.CardRevision) {
		return ErrCardConflict
	}
	return validateConnectorBinding(card, input)
}

func storedDecisionProposalTx(ctx context.Context, tx *sql.Tx, input BeginExecution) (string, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(decision_proposal_json::text,'') FROM ril_action_cards WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3`, input.TenantID, input.OwnerSubjectID, input.CardID).Scan(&raw)
	return raw, err
}

// startBeginTx admits an approved (or just decided) card and moves it to
// executing under the locks of the surrounding transaction.
func startBeginTx(ctx context.Context, tx *sql.Tx, card, current *GovernedCard, decision beginDecision, input BeginExecution) (BeginResult, error) {
	statusBefore := card.Status
	profile, executorBound := primitives.For(card.Template.Primitive)
	var proposal DecisionProposal
	if decision.approval != nil {
		var err error
		if proposal, err = applyBeginDecisionTx(ctx, tx, card, current, profile, decision, input); err != nil {
			return BeginResult{}, err
		}
	} else if card.Status != string(StatusApproved) || card.Approval == nil {
		return BeginResult{}, ErrApprovalRequired
	}
	if err := RefuseUnentitledStart(card, input); err != nil {
		return BeginResult{}, err
	}
	validUntil := grantValidUntil(card, input.Now)
	request := rilaction.Request{APIVersion: rilaction.APIVersionV1Alpha1, ActionCardID: card.ID, ExecutionID: input.ExecutionID, TraceID: input.TraceID, TenantID: input.TenantID, StackID: card.Template.StackID, Primitive: card.Template.Primitive, ResolvedPlanHash: card.Template.ResolvedPlanHash, Approval: card.Approval.binding(), Grant: *card.Template.Grant, Target: card.Template.Target, Inputs: card.Template.Inputs, EvidenceSinkRef: card.Template.EvidenceSinkRef, IssuedAt: input.Now.Format(time.RFC3339Nano), ValidUntil: validUntil.Format(time.RFC3339Nano), Nonce: "nonce-" + uuid.NewString(), IdempotencyKey: input.IdempotencyKey}
	admission, admittedRequest, err := admitExecutionTx(ctx, tx, card, request, input.Now)
	if err != nil {
		return BeginResult{}, err
	}
	if err := card.checkInventoryRevision(admission.InventoryRevision); err != nil {
		return BeginResult{}, err
	}
	if executorBound && profile.Mutation {
		if err = refuseConcurrentMutationTx(ctx, tx, profile, request, input); err != nil {
			return BeginResult{}, err
		}
	}
	if decision.approval != nil && !decidedAdmissionHolds(admission, decision.heads, proposal) {
		return BeginResult{}, ErrExecutionAdmission
	}
	if decision.approval != nil && decision.checkConsent {
		snapshot, snapErr := readServerConsentSnapshotTx(ctx, tx, input.TenantID, card.ServerID, " FOR SHARE")
		if snapErr != nil {
			return BeginResult{}, snapErr
		}
		if snapshot != decision.consentSnapshot {
			return BeginResult{}, RefuseAdmission(ErrConsentSuperseded)
		}
	}
	card, err = persistBeginTx(ctx, tx, admittedRequest, admission, statusBefore, decision, input)
	if err != nil {
		return BeginResult{}, err
	}
	card.ExecutionAdmission = &admission
	return BeginResult{Disposition: BeginAcquired, Card: card, Request: admittedRequest, Admission: admission}, nil
}

// applyBeginDecisionTx puts the Decision's approval and grant on the locked
// card, provided it still answers the frozen proposal.
func applyBeginDecisionTx(ctx context.Context, tx *sql.Tx, card, current *GovernedCard, profile primitives.Profile, decision beginDecision, input BeginExecution) (DecisionProposal, error) {
	if card.Status != cardAwaitingApproval {
		return DecisionProposal{}, ErrApprovalRequired
	}
	if err := validateNativeRestart(card, current, nil); err != nil {
		return DecisionProposal{}, err
	}
	proposal, err := decidedProposalTx(ctx, tx, card, decision.issue.Effect, input)
	if err != nil {
		return DecisionProposal{}, err
	}
	card.Approval = decision.approval
	if card.Template.Grant != nil {
		return DecisionProposal{}, ErrExecutionAdmission
	}
	grant := decision.ownerGrant
	if grant == nil {
		if grant, err = gatewayLeaseGrant(decision.issue, profile); err != nil {
			return DecisionProposal{}, ErrExecutionAdmission
		}
	}
	card.Template.Grant = grant
	return proposal, nil
}

// decidedProposalTx reads the frozen proposal and requires the decided effect
// to be canonically the same as the proposed one.
func decidedProposalTx(ctx context.Context, tx *sql.Tx, card *GovernedCard, decided json.RawMessage, input BeginExecution) (DecisionProposal, error) {
	raw, err := storedDecisionProposalTx(ctx, tx, input)
	if err != nil {
		return DecisionProposal{}, err
	}
	if !proposalMatchesRevision(raw, card.CardRevision) {
		return DecisionProposal{}, ErrCardConflict
	}
	var proposal DecisionProposal
	if json.Unmarshal([]byte(raw), &proposal) != nil {
		return DecisionProposal{}, ErrExecutionAdmission
	}
	storedEffect, err := json.Marshal(proposal.Effect)
	if err != nil {
		return DecisionProposal{}, err
	}
	left, err := jsoncanonicalizer.Transform(storedEffect)
	if err != nil {
		return DecisionProposal{}, err
	}
	right, err := jsoncanonicalizer.Transform(decided)
	if err != nil || !bytes.Equal(left, right) {
		return DecisionProposal{}, ErrExecutionAdmission
	}
	return proposal, nil
}

// refuseConcurrentMutationTx: two clicks on one app can both pass the earlier
// lookup. They meet here, under the locked server row, and only one of them
// runs.
func refuseConcurrentMutationTx(ctx context.Context, tx *sql.Tx, profile primitives.Profile, request rilaction.Request, input BeginExecution) error {
	// Only a start, stop or restart leaves the other services of the stack alone.
	serviceKey := ""
	switch profile.ID {
	case "start-service", "stop-service", restartServicePrimitive:
		serviceKey = primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef)
	}
	active, err := serviceMutationConflictTx(ctx, tx, input.TenantID, request.StackID, request.Target.SiteRef, serviceKey, input.CardID)
	if err != nil {
		return fmt.Errorf("%w: read active service actions: %w", ErrAdmissionUnavailable, err)
	}
	if active.Unresolved {
		return fmt.Errorf("%w: %w", ErrExecutionAdmission, ErrOutcomeUnresolved)
	}
	if active.CardID != "" {
		return fmt.Errorf("%w: another action of this service", ErrExecutionInProgress)
	}
	return nil
}

// decidedAdmissionHolds says the admission still stands on the heads and the
// proposal the Decision was made for.
func decidedAdmissionHolds(admission ExecutionAdmission, heads LifecycleAuthority, proposal DecisionProposal) bool {
	return admission.InventoryRevision == heads.InventoryRevision && admission.ServerGeneration == heads.ServerGeneration &&
		admission.ServerRevision >= proposal.ServerRevision && admission.LifecycleRevision == proposal.LifecycleRevision && admission.LifecycleRevision != 0
}

// persistBeginTx writes the admitted execution, the approval it runs under and
// the status transition audit.
func persistBeginTx(ctx context.Context, tx *sql.Tx, request rilaction.Request, admission ExecutionAdmission, statusBefore string, decision beginDecision, input BeginExecution) (*GovernedCard, error) {
	requestJSON, _ := json.Marshal(request)
	// The Owner's own Decision has no Gateway lease, so there is none to keep.
	var sealed []byte
	var leaseExpires any
	if decision.approval != nil && decision.ownerGrant == nil {
		var err error
		leaseExpires = request.ValidUntil
		sealed, err = SealRILIssuedLease(input.TenantID, input.CardID, input.ExecutionID, request.Grant.BindingHash, decision.issue)
		if err != nil {
			return nil, err
		}
	}
	card, err := scanGovernedCard(tx.QueryRowContext(ctx, `UPDATE ril_action_cards SET status='executing', execution_request_json=$4::jsonb, execution_id=$5, trace_id=$6, idempotency_key=$7, execution_started_at=$8, admission_inventory_revision=$9, admission_server_revision=$10, admission_server_generation=$11, admission_lease_id=$12, admission_lease_revision=$13, admission_resource_generation_id=$14::uuid, execution_admission_digest=$15, updated_at=now() WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND status=$16 RETURNING `+governedCardColumns, input.TenantID, input.OwnerSubjectID, input.CardID, requestJSON, input.ExecutionID, input.TraceID, input.IdempotencyKey, input.Now, admission.InventoryRevision, admission.ServerRevision, admission.ServerGeneration, admission.LifecycleAuthorityID, admission.LifecycleRevision, admission.LifecycleGenerationID, admission.Digest, statusBefore))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCardConflict
	}
	if err != nil {
		return nil, err
	}
	if decision.approval != nil {
		// The approval (receipt and Decision id) is persisted with the
		// execution so the typed step receipt carries the approval it ran
		// under.
		approvalJSON, err := json.Marshal(decision.approval)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE ril_action_cards SET issued_lease_ciphertext=$4,issued_lease_expires_at=$5,approval_json=$6::jsonb WHERE tenant_id=$1 AND id=$2 AND execution_id=$3`, input.TenantID, input.CardID, input.ExecutionID, sealed, leaseExpires, approvalJSON); err != nil {
			return nil, err
		}
	}
	if err := appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
		TenantID: input.TenantID, CardID: input.CardID, FromStatus: statusBefore,
		ToStatus: string(StatusExecuting), CorrelationID: newAuditCorrelation(input.TraceID),
		ActorSubjectID: input.OwnerSubjectID, ExecutionID: input.ExecutionID,
		TraceID: input.TraceID, OccurredAt: input.Now,
	}); err != nil {
		return nil, err
	}
	return card, nil
}
