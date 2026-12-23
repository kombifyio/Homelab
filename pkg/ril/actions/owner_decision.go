package actions

import (
	"context"
	"encoding/json"
	"time"

	jsoncanonicalizer "github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/google/uuid"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// ownerDecisionRequester names Homelab itself as the one that froze the
// proposal of a card its Owner decides.
var ownerDecisionRequester = DecisionRequester{Kind: "service", ID: "homelab"}

// ConfigureOwnerDecision lets the Owner's own approval in the app take the
// place of the Gateway Decision when one app is started, stopped or restarted.
// Only a self-hosted Homelab that is set up without the kombify Gateway may
// call it. An installation that never calls it has no local decision at all, so
// a Gateway that fails, answers slowly or is missing there keeps refusing.
func (s *PostgresAuthority) ConfigureOwnerDecision() { s.ownerDecides = true }

// OwnerDecidesPrimitive reports the actions on one app the Owner of a
// self-hosted Homelab decides without the Gateway.
func OwnerDecidesPrimitive(id string) bool {
	switch id {
	case "start-service", "stop-service", "restart-service": //nolint:goconst // The primitive IDs, as everywhere in this package.
		return true
	default:
		return false
	}
}

// ownerDecidesCard reports whether this request carries the Owner's own
// approval of this card. An automatic restart, a card of a connector and a
// request without the Owner's approval always go to the Gateway.
func (s *PostgresAuthority) ownerDecidesCard(card *GovernedCard, input BeginExecution) bool {
	return s.ownerDecides && input.OwnerApproved && OwnerDecidesPrimitive(card.Template.Primitive.ID) &&
		!IsManagedRestart(card.ID) && card.Template.ConnectorBinding == nil && input.ConnectorProjection == nil &&
		card.OwnerSubjectID != "" && card.OwnerSubjectID == input.OwnerSubjectID
}

// ownerApprovalReceipt is what the Owner approved: this one card at this
// revision, its exact effect, and the one execution it may start.
type ownerApprovalReceipt struct {
	SchemaVersion string `json:"schemaVersion"`
	ReceiptID     string `json:"receiptId"`
	DecisionID    string `json:"decisionId"`
	TenantID      string `json:"tenantId"`
	OwnerSubject  string `json:"ownerSubject"`
	CardID        string `json:"cardId"`
	OperationID   string `json:"operationId"`
	EffectDigest  string `json:"effectDigest"`
	ExecutionID   string `json:"executionId"`
	OptionKind    string `json:"optionKind"`
	ApprovedAt    string `json:"approvedAt"`
	ValidUntil    string `json:"validUntil"`
}

// recordOwnerDecision freezes the card's effect exactly as for the Gateway and
// answers it with the Owner's approval. Begin then checks both again under the
// row lock: the same effect, card revision, server, inventory and expiry.
func (s *PostgresAuthority) recordOwnerDecision(ctx context.Context, card *GovernedCard, input BeginExecution, profile primitives.Profile) (json.RawMessage, *ApprovalRecord, *rilaction.GrantBinding, error) {
	proposal, err := s.PrepareDecision(ctx, input.TenantID, input.OwnerSubjectID, card.ID, ownerDecisionRequester)
	if err != nil {
		return nil, nil, nil, err
	}
	effect, err := json.Marshal(proposal.Effect)
	if err != nil {
		return nil, nil, nil, err
	}
	approvedAt := time.Now().UTC()
	validUntil := approvedAt.Add(rilaction.MaxAuthorityValidity)
	if expires := time.Unix(proposal.LifecycleExpiresAt, 0).UTC(); expires.Before(validUntil) {
		validUntil = expires
	}
	if !approvedAt.Before(validUntil) {
		return nil, nil, nil, ErrExecutionAdmission
	}
	id := uuid.NewString()
	receipt := ownerApprovalReceipt{
		SchemaVersion: "homelab.owner-approval/v1", ReceiptID: "owner-" + id, DecisionID: "owner-decision-" + id,
		TenantID: input.TenantID, OwnerSubject: input.OwnerSubjectID, CardID: card.ID,
		OperationID: proposal.OperationID, EffectDigest: proposal.EffectDigest, ExecutionID: input.ExecutionID,
		OptionKind: "allow_once", ApprovedAt: approvedAt.Format(time.RFC3339Nano), ValidUntil: validUntil.Format(time.RFC3339Nano),
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return nil, nil, nil, err
	}
	canonical, err := jsoncanonicalizer.Transform(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	digest := digestText(string(canonical))
	approval := &ApprovalRecord{
		ReceiptRef: "approval:" + receipt.ReceiptID, ReceiptHash: digest, ActorSubjectID: input.OwnerSubjectID,
		Class: rilaction.ApprovalClassOwnerStepUp, AuditCorrelation: receipt.DecisionID, ApprovedAt: approvedAt, ValidUntil: validUntil,
	}
	grant := &rilaction.GrantBinding{
		BindingRef: "grant:" + receipt.ReceiptID, BindingHash: digest, Audience: "stackkits", Scopes: []string{profile.GrantScope},
		GrantedAt: receipt.ApprovedAt, ValidUntil: receipt.ValidUntil,
	}
	return effect, approval, grant, nil
}
