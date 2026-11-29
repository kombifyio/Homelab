package actions

import (
	"context"
	"database/sql"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

type WikiCardFact struct {
	ID, ServerID, Actor, Primitive, Status, ServiceRef         string
	ReturnedToPreviousRelease, RollbackFailed, MissingEvidence bool
	CompletedAt                                                time.Time
}

func (s *PostgresAuthority) ListWikiCardFacts(ctx context.Context, scope controlplane.InventoryReadScope, limit int) ([]WikiCardFact, error) {
	if !scope.IsOwnerScoped() || !scope.AuthorizesTarget(controlplane.InventoryReadTargetServerCollection, "") {
		return nil, controlplane.ErrInvalidInventoryReadScope
	}
	var facts []WikiCardFact
	err := s.withTenant(ctx, scope.TenantID(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT c.id, s.id, COALESCE(c.approval_json->>'actor_subject_id',c.owner_subject_id), c.action_template_json #>> '{primitive,id}', c.status,
				COALESCE((SELECT value->>'opaque_ref' FROM jsonb_array_elements(COALESCE(c.action_template_json->'inputs','[]'::jsonb))
					WHERE value->>'id'='runtime-instance-ref' LIMIT 1),''),
				COALESCE(c.evidence_json->'summary_codes' ? 'service-update-returned-to-previous-release',false),
				COALESCE(c.evidence_json->'summary_codes' ? 'service-update-rollback-failed',false),
				c.evidence_json IS NULL, c.completed_at
			FROM ril_action_cards c JOIN servers s ON s.tenant_id=c.tenant_id AND s.id=c.server_id
			WHERE c.tenant_id=$1 AND c.owner_subject_id=$2 AND s.owner_subject_id=$2
				AND c.status IN ('completed','failed') AND c.completed_at IS NOT NULL
				AND c.action_template_json #>> '{primitive,id}' IN ('start-service','stop-service','restart-service','update-service','run-backup')
			ORDER BY c.completed_at DESC,c.id DESC LIMIT $3`, scope.TenantID(), scope.OwnerSubjectID(), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var fact WikiCardFact
			if err := rows.Scan(&fact.ID, &fact.ServerID, &fact.Actor, &fact.Primitive, &fact.Status, &fact.ServiceRef,
				&fact.ReturnedToPreviousRelease, &fact.RollbackFailed, &fact.MissingEvidence, &fact.CompletedAt); err != nil {
				return err
			}
			facts = append(facts, fact)
		}
		return rows.Err()
	})
	return facts, err
}
