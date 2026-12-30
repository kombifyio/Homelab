package actions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
)

func (s *PostgresAuthority) Approve(ctx context.Context, tenantID, ownerID, cardID, correlationID string, now time.Time) (*GovernedCard, error) {
	return s.approveAtRevision(ctx, tenantID, ownerID, cardID, correlationID, 0, now)
}

// RevisionGuardedApprover approves a card only while it is still the revision
// the caller read. A card whose governed template changed in between is a
// conflict: the approval the caller intended was for the earlier effect.
type RevisionGuardedApprover interface {
	ApproveAtRevision(ctx context.Context, tenantID, ownerID, cardID, correlationID string, expectedRevision int64, now time.Time) (*GovernedCard, error)
}

// ApproveAtRevision returns ErrCardRevisionMismatch (wrapping ErrCardConflict)
// for a stale revision on the locked governed card. The approval statement
// also requires the expected revision.
func (s *PostgresAuthority) ApproveAtRevision(ctx context.Context, tenantID, ownerID, cardID, correlationID string, expectedRevision int64, now time.Time) (*GovernedCard, error) {
	if expectedRevision < 1 {
		return nil, ErrCardConflict
	}
	return s.approveAtRevision(ctx, tenantID, ownerID, cardID, correlationID, expectedRevision, now)
}

// approveAtRevision stamps the owner step-up approval; expectedRevision 0
// accepts the card at whatever revision it currently holds.
func (s *PostgresAuthority) approveAtRevision(ctx context.Context, tenantID, ownerID, cardID, correlationID string, expectedRevision int64, now time.Time) (*GovernedCard, error) {
	correlationID = strings.TrimSpace(correlationID)
	if correlationID == "" {
		correlationID = "audit-" + uuid.NewString()
	}
	receiptRef := "approval:" + cardID
	receiptHash := digestText(receiptRef + "\x00" + ownerID + "\x00" + correlationID + "\x00" + now.Format(time.RFC3339Nano))
	record := ApprovalRecord{ReceiptRef: receiptRef, ReceiptHash: receiptHash, ActorSubjectID: ownerID, Class: rilaction.ApprovalClassOwnerStepUp, AuditCorrelation: correlationID, ApprovedAt: now, ValidUntil: now.Add(rilaction.MaxAuthorityValidity)}
	data, _ := json.Marshal(record)
	return s.transition(ctx, tenantID, ownerID, cardID, `status='awaiting_approval' AND COALESCE(action_template_json->'primitive'->>'id','') NOT IN (`+executorBoundPrimitiveList()+`)`, "approved", `approval_json=$5::jsonb, approved_at=$6`, data, now, expectedRevision)
}

func (s *PostgresAuthority) Deny(ctx context.Context, tenantID, ownerID, cardID, correlationID string, now time.Time) (*GovernedCard, error) {
	correlationID = newAuditCorrelation(correlationID)
	data, _ := json.Marshal(map[string]any{"decision": "denied", "actor_subject_id": ownerID, "audit_correlation_id": correlationID, "denied_at": now})
	return s.transition(ctx, tenantID, ownerID, cardID, `status IN ('awaiting_grant','awaiting_approval')`, "denied", `approval_json=$5::jsonb, denied_at=$6`, data, now, 0)
}

// transition moves one card to a new status under statusPredicate. A
// non-zero expectedRevision additionally binds the move to the card revision
// the caller read.
func (s *PostgresAuthority) transition(ctx context.Context, tenantID, ownerID, cardID, statusPredicate, to, set string, data []byte, now time.Time, expectedRevision int64) (*GovernedCard, error) {
	var out *GovernedCard
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var from string
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT status, decision_card_revision FROM ril_action_cards
			WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND card_kind='governed-action'
			FOR UPDATE`, tenantID, ownerID, cardID).Scan(&from, &revision); errors.Is(err, sql.ErrNoRows) {
			return ErrCardConflict
		} else if err != nil {
			return err
		}
		args := []any{tenantID, ownerID, cardID, to, data, now}
		predicate := statusPredicate
		if expectedRevision > 0 {
			// A card may also be ineligible for approval at its current revision.
			// Distinguish stale intent under the lock and keep the write guard.
			if revision != expectedRevision {
				return ErrCardRevisionMismatch
			}
			args = append(args, expectedRevision)
			predicate += fmt.Sprintf(" AND decision_card_revision=$%d", len(args))
		}
		card, err := scanGovernedCard(tx.QueryRowContext(ctx, `UPDATE ril_action_cards SET status=$4, `+set+`, updated_at=now()
			WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND card_kind='governed-action' AND `+predicate+`
			RETURNING `+governedCardColumns, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCardConflict
		}
		if err != nil {
			return err
		}
		correlationID := auditCorrelationFromDecision(data)
		if err := appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
			TenantID: tenantID, CardID: cardID, FromStatus: from, ToStatus: to,
			CorrelationID: correlationID, ActorSubjectID: ownerID, OccurredAt: now,
		}); err != nil {
			return err
		}
		out = card
		return nil
	})
	return out, err
}

type actionTransitionAudit struct {
	TenantID, CardID, FromStatus, ToStatus, CorrelationID, ActorSubjectID string
	ExecutionID, TraceID                                                  string
	OccurredAt                                                            time.Time
}

func appendActionTransitionAudit(ctx context.Context, tx *sql.Tx, audit actionTransitionAudit) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO ril_action_transition_audit (
			tenant_id, action_card_id, from_status, to_status,
			audit_correlation_id, actor_subject_id, execution_id, trace_id, occurred_at
		) VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9)
	`, audit.TenantID, audit.CardID, audit.FromStatus, audit.ToStatus,
		audit.CorrelationID, audit.ActorSubjectID, audit.ExecutionID, audit.TraceID, audit.OccurredAt)
	return err
}

func newAuditCorrelation(value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return "audit-" + uuid.NewString()
}

func auditCorrelationFromDecision(data []byte) string {
	var decision struct {
		AuditCorrelationID string `json:"audit_correlation_id"`
	}
	if json.Unmarshal(data, &decision) == nil {
		return newAuditCorrelation(decision.AuditCorrelationID)
	}
	return newAuditCorrelation("")
}

func digestText(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}
