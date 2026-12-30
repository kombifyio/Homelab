package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// InventoryRevisionStaleCode is the persisted and wire reason for a changed inventory.
const InventoryRevisionStaleCode = "inventory_revision_stale"

// The service route and the generic execute route share this fence. Previously
// prepared service actions without a confirmed revision need a fresh card.
// Host actions share the job namespace but do not use service inventory.
func (card *GovernedCard) checkInventoryRevision(current int64) error {
	expected := card.ExpectedInventoryRevision
	if expected == 0 {
		if !controlplane.IsServiceActionReservationID(card.ID) {
			return nil
		}
		if profile, ok := primitives.For(card.Template.Primitive); ok && profile.IsHost() {
			return nil
		}
	}
	if expected <= 0 || current != expected {
		return &InventoryRevisionStaleError{Expected: expected, Current: current}
	}
	return nil
}

// Retire only the unstarted revision we checked. A concurrent admission, a
// changed template, or the owner's own decision must never be overwritten.
func retireStaleInventoryTx(ctx context.Context, tx *sql.Tx, card *GovernedCard, correlation string, now time.Time) error {
	correlation = newAuditCorrelation(correlation)
	data, err := json.Marshal(map[string]any{
		"decision": "denied", "actor_subject_id": managedOperator,
		"reason_code": InventoryRevisionStaleCode, "audit_correlation_id": correlation, "denied_at": now,
	})
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE ril_action_cards SET status='denied', denied_at=$5, updated_at=$5, approval_json=$6::jsonb, error_code=$7
		 WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND decision_card_revision=$4
		   AND card_kind='governed-action' AND status='awaiting_approval' AND execution_id IS NULL`,
		card.TenantID, card.OwnerSubjectID, card.ID, card.CardRevision, now, data, InventoryRevisionStaleCode)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
		TenantID: card.TenantID, CardID: card.ID, FromStatus: cardAwaitingApproval, ToStatus: "denied",
		CorrelationID: correlation, ActorSubjectID: managedOperator, OccurredAt: now,
	})
}
