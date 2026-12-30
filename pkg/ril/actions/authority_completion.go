package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
)

func (s *PostgresAuthority) Complete(ctx context.Context, tenantID, cardID string, evidence rilaction.Evidence, errorCode string, now time.Time) (*GovernedCard, error) {
	data, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}
	status := "completed"
	if evidence.Status == "failed" {
		status = "failed"
	}
	errorCode = strings.TrimSpace(errorCode)
	var out *GovernedCard
	changed := false
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var request, proposal []byte
		locked, err := scanGovernedCard(tx.QueryRowContext(ctx, `SELECT `+governedCardColumns+`, execution_request_json, decision_proposal_json FROM ril_action_cards WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenantID, cardID), &request, &proposal)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCardConflict
		}
		if err != nil {
			return err
		}
		from, ownerID := locked.Status, locked.OwnerSubjectID
		if from == "completed" || from == "failed" {
			card := locked
			persisted, _ := json.Marshal(card.Evidence)
			if card.ExecutionID != evidence.ExecutionID || string(persisted) != string(data) || card.ErrorCode != errorCode {
				return ErrCardConflict
			}
			out = card
			return nil
		}
		// Recheck the frozen permission at the last writer. A delayed result
		// from another request must not consume this card's terminal transition.
		if locked.Template.Primitive.ID == "restart-service" && locked.Template.ConnectorBinding == nil {
			var frozen rilaction.Request
			if !proposalMatchesRevision(string(proposal), locked.CardRevision) || json.Unmarshal(request, &frozen) != nil ||
				!validRestartPermission(locked, &frozen) || !validRestartEvidence(&frozen, &evidence, now) {
				return ErrCardConflict
			}
		}
		card, scanErr := scanGovernedCard(tx.QueryRowContext(ctx, `UPDATE ril_action_cards SET status=$3,evidence_json=$4::jsonb,error_code=NULLIF($5,''),completed_at=$6,issued_lease_ciphertext=NULL,issued_lease_expires_at=NULL,updated_at=now() WHERE tenant_id=$1 AND id=$2 AND status IN ('executing','verifying') AND execution_id=$7 RETURNING `+governedCardColumns, tenantID, cardID, status, data, errorCode, now, evidence.ExecutionID))
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrCardConflict
		}
		if scanErr != nil {
			return scanErr
		}
		if err := appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
			TenantID: tenantID, CardID: cardID, FromStatus: from, ToStatus: status,
			CorrelationID: newAuditCorrelation(evidence.TraceID), ActorSubjectID: ownerID,
			ExecutionID: evidence.ExecutionID, TraceID: evidence.TraceID, OccurredAt: now,
		}); err != nil {
			return err
		}
		out = card
		changed = true
		return nil
	})
	if err == nil && changed && s.terminalObserver != nil {
		s.terminalObserver(out.TenantID, out.OwnerSubjectID)
	}
	return out, err
}

// Fail terminalizes an admitted execution when no contract-valid public
// evidence exists (for example, transport failure before StackKits can return
// a result). It is idempotent for the same execution identity and records only
// a bounded public error code; raw transport or provider details never enter
// the action card.
func (s *PostgresAuthority) Fail(ctx context.Context, tenantID, cardID, executionID, errorCode string, now time.Time) (*GovernedCard, error) {
	var out *GovernedCard
	changed := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		out, changed, err = failCardTx(ctx, tx, tenantID, "", cardID, executionID, errorCode, now)
		return err
	})
	if err == nil && changed && s.terminalObserver != nil {
		s.terminalObserver(out.TenantID, out.OwnerSubjectID)
	}
	return out, err
}

// GovernedCompensationSettlement fences terminal failure of both governed
// rollback cards (compensation and original) against the persisted compensating
// workflow run in one PostgreSQL transaction.
type GovernedCompensationSettlement struct {
	Run                     workflow.FinalizeCompensatingRollbackRequest
	OriginalCardID          string
	OriginalExecutionID     string
	OriginalErrorCode       string
	CompensationCardID      string
	CompensationExecutionID string
	CompensationErrorCode   string
	Now                     time.Time
}

// FailGovernedCompensation atomically validates and finalizes the compensating
// workflow run and fails both the compensation card and the original card in
// one tenant-scoped PostgreSQL transaction. If the persisted run identity,
// status, gap revision, open-gap state, committed resolution, or live
// server/worker ownership changed, the transaction rolls back and neither card
// is transitioned.
func (s *PostgresAuthority) FailGovernedCompensation(ctx context.Context, req GovernedCompensationSettlement) (*GovernedCard, error) {
	if req.OriginalCardID == "" || req.CompensationCardID == "" || req.OriginalCardID == req.CompensationCardID ||
		req.OriginalExecutionID == "" || req.CompensationExecutionID == "" {
		return nil, ErrCardConflict
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	req.Run.Now = now
	if req.Run.CardID == "" {
		req.Run.CardID = req.OriginalCardID
	}
	if req.Run.CompensationCardID == "" {
		req.Run.CompensationCardID = req.CompensationCardID
	}
	if req.Run.CompensationExecutionID == "" {
		req.Run.CompensationExecutionID = req.CompensationExecutionID
	}
	if req.Run.CardID != req.OriginalCardID || req.Run.CompensationCardID != req.CompensationCardID ||
		req.Run.CompensationExecutionID != req.CompensationExecutionID {
		return nil, ErrCardConflict
	}

	var compCard, origCard *GovernedCard
	var compChanged, origChanged bool
	err := s.withTenant(ctx, req.Run.TenantID, func(tx *sql.Tx) error {
		if err := workflow.FinalizeCompensatingRollbackTx(ctx, tx, req.Run); err != nil {
			return err
		}
		failComp := func() error {
			var err error
			compCard, compChanged, err = failCardTx(ctx, tx, req.Run.TenantID, req.Run.OwnerID, req.CompensationCardID, req.CompensationExecutionID, req.CompensationErrorCode, now)
			return err
		}
		failOrig := func() error {
			var err error
			origCard, origChanged, err = failCardTx(ctx, tx, req.Run.TenantID, req.Run.OwnerID, req.OriginalCardID, req.OriginalExecutionID, req.OriginalErrorCode, now)
			return err
		}
		if req.CompensationCardID < req.OriginalCardID {
			if err := failComp(); err != nil {
				return err
			}
			return failOrig()
		}
		if err := failOrig(); err != nil {
			return err
		}
		return failComp()
	})
	if err != nil {
		return nil, err
	}
	if s.terminalObserver != nil {
		if compChanged && compCard != nil {
			s.terminalObserver(compCard.TenantID, compCard.OwnerSubjectID)
		}
		if origChanged && origCard != nil {
			s.terminalObserver(origCard.TenantID, origCard.OwnerSubjectID)
		}
	}
	return compCard, nil
}

func failCardTx(ctx context.Context, tx *sql.Tx, tenantID, requiredOwnerID, cardID, executionID, errorCode string, now time.Time) (*GovernedCard, bool, error) {
	errorCode = strings.TrimSpace(errorCode)
	switch errorCode {
	case "execution_unavailable", "stackkit_execution_failed", "workflow_execution_unavailable":
	default:
		errorCode = "execution_unavailable"
	}
	var from, ownerID, persistedExecutionID, persistedErrorCode string
	if err := tx.QueryRowContext(ctx, `SELECT status, owner_subject_id, COALESCE(execution_id,''), COALESCE(error_code,'') FROM ril_action_cards WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenantID, cardID).Scan(&from, &ownerID, &persistedExecutionID, &persistedErrorCode); errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrCardConflict
	} else if err != nil {
		return nil, false, err
	}
	if requiredOwnerID != "" && ownerID != requiredOwnerID {
		return nil, false, ErrCardConflict
	}
	if from == "failed" {
		if persistedExecutionID != executionID || persistedErrorCode != errorCode {
			return nil, false, ErrCardConflict
		}
		card, scanErr := scanGovernedCard(tx.QueryRowContext(ctx, `SELECT `+governedCardColumns+` FROM ril_action_cards WHERE tenant_id=$1 AND id=$2`, tenantID, cardID))
		if scanErr != nil {
			return nil, false, scanErr
		}
		return card, false, nil
	}
	card, scanErr := scanGovernedCard(tx.QueryRowContext(ctx, `UPDATE ril_action_cards SET status='failed',error_code=$4,completed_at=$5,issued_lease_ciphertext=NULL,issued_lease_expires_at=NULL,updated_at=now() WHERE tenant_id=$1 AND id=$2 AND status IN ('executing','verifying') AND execution_id=$3 RETURNING `+governedCardColumns, tenantID, cardID, executionID, errorCode, now))
	if errors.Is(scanErr, sql.ErrNoRows) {
		return nil, false, ErrCardConflict
	}
	if scanErr != nil {
		return nil, false, scanErr
	}
	if err := appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
		TenantID: tenantID, CardID: cardID, FromStatus: from, ToStatus: "failed",
		CorrelationID: newAuditCorrelation(card.TraceID), ActorSubjectID: ownerID,
		ExecutionID: executionID, TraceID: card.TraceID, OccurredAt: now,
	}); err != nil {
		return nil, false, err
	}
	return card, true, nil
}

// DismissUnstarted closes an approved card whose approval or grant is over and
// that never began. It takes the row lock of Begin, so either the execution
// began and this is refused, or no execution can begin any more. A repeat
// answers the dismissed card.
func (s *PostgresAuthority) DismissUnstarted(ctx context.Context, tenantID, ownerID, cardID string, now time.Time) (*GovernedCard, error) {
	var out *GovernedCard
	changed := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		card, err := scanGovernedCard(tx.QueryRowContext(ctx, `SELECT `+governedCardColumns+` FROM ril_action_cards WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND card_kind='governed-action' FOR UPDATE`, tenantID, ownerID, cardID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCardConflict
		}
		if err != nil {
			return err
		}
		if card.Status == string(StatusDismissed) {
			out = card
			return nil
		}
		if !UnstartedAuthorityEnded(card, now) {
			return ErrCardConflict
		}
		if out, err = scanGovernedCard(tx.QueryRowContext(ctx, `UPDATE ril_action_cards SET status='dismissed',completed_at=$4,issued_lease_ciphertext=NULL,issued_lease_expires_at=NULL,updated_at=now() WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 RETURNING `+governedCardColumns, tenantID, ownerID, cardID, now)); err != nil {
			return err
		}
		changed = true
		return appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
			TenantID: tenantID, CardID: cardID, FromStatus: card.Status, ToStatus: string(StatusDismissed),
			CorrelationID: newAuditCorrelation(card.TraceID), ActorSubjectID: ownerID, TraceID: card.TraceID, OccurredAt: now,
		})
	})
	if err != nil {
		return nil, err
	}
	if changed && s.terminalObserver != nil {
		s.terminalObserver(out.TenantID, out.OwnerSubjectID)
	}
	return out, nil
}

// UnstartedAuthorityEnded reports an approved card that never began and whose
// approval or grant is over.
func UnstartedAuthorityEnded(card *GovernedCard, now time.Time) bool {
	if card.Status != string(StatusApproved) || card.ExecutionID != "" || card.Approval == nil {
		return false
	}
	_, err := liveGrantUntil(card, now)
	return err != nil || !now.Before(card.Approval.ValidUntil)
}
