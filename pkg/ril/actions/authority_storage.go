package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"

	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
)

func (s *PostgresAuthority) Get(ctx context.Context, tenantID, ownerID, cardID string) (*GovernedCard, error) {
	var out *GovernedCard
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		card, err := scanGovernedCard(tx.QueryRowContext(ctx, `SELECT `+governedCardColumns+` FROM ril_action_cards WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND card_kind='governed-action'`, tenantID, ownerID, cardID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCardNotFound
		}
		out = card
		return err
	})
	return out, err
}

func (s *PostgresAuthority) List(ctx context.Context, tenantID, ownerID string) ([]GovernedCard, error) {
	var out []GovernedCard
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+governedCardColumns+` FROM ril_action_cards WHERE tenant_id=$1 AND owner_subject_id=$2 AND card_kind='governed-action' ORDER BY created_at DESC`, tenantID, ownerID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			card, err := scanGovernedCard(rows)
			if err != nil {
				return err
			}
			out = append(out, *card)
		}
		return rows.Err()
	})
	return out, err
}

const governedCardColumns = `id,tenant_id,owner_subject_id,COALESCE(server_id,''),title,severity,status,action_template_json::text,COALESCE(approval_json::text,''),COALESCE(execution_id,''),COALESCE(idempotency_key,''),COALESCE(trace_id,''),COALESCE(evidence_json::text,''),COALESCE(error_code,''),created_at,updated_at,approved_at,denied_at,execution_started_at,completed_at,admission_inventory_revision,admission_server_revision,admission_server_generation,COALESCE(admission_lease_id,''),admission_lease_revision,COALESCE(admission_resource_generation_id::text,''),COALESCE(execution_admission_digest,''),decision_card_revision`

// Only the authority writes this part of action_template_json. The template's
// revision trigger also invalidates a prepared decision if this fence changes.
type storedActionTemplate struct {
	ActionTemplate
	ExpectedInventoryRevision int64 `json:"expected_inventory_revision,omitempty"`
}

type scanner interface{ Scan(...any) error }

func scanGovernedCard(row scanner, extra ...any) (*GovernedCard, error) {
	var c GovernedCard
	var templateJSON, approvalJSON, evidenceJSON, admissionLeaseID, admissionGenerationID, admissionDigest string
	var admissionInventoryRevision, admissionServerRevision, admissionServerGeneration, admissionLeaseRevision sql.NullInt64
	fields := []any{&c.ID, &c.TenantID, &c.OwnerSubjectID, &c.ServerID, &c.Title, &c.Severity, &c.Status, &templateJSON, &approvalJSON, &c.ExecutionID, &c.IdempotencyKey, &c.TraceID, &evidenceJSON, &c.ErrorCode, &c.CreatedAt, &c.UpdatedAt, &c.ApprovedAt, &c.DeniedAt, &c.ExecutionStartedAt, &c.CompletedAt, &admissionInventoryRevision, &admissionServerRevision, &admissionServerGeneration, &admissionLeaseID, &admissionLeaseRevision, &admissionGenerationID, &admissionDigest, &c.CardRevision}
	err := row.Scan(append(fields, extra...)...)
	if err != nil {
		return nil, err
	}
	var stored storedActionTemplate
	if err = json.Unmarshal([]byte(templateJSON), &stored); err != nil {
		return nil, err
	}
	c.Template = stored.ActionTemplate
	c.ExpectedInventoryRevision = stored.ExpectedInventoryRevision
	if approvalJSON != "" {
		c.Approval = &ApprovalRecord{}
		if err = json.Unmarshal([]byte(approvalJSON), c.Approval); err != nil {
			return nil, err
		}
	}
	if evidenceJSON != "" {
		c.Evidence = &rilaction.Evidence{}
		if err = json.Unmarshal([]byte(evidenceJSON), c.Evidence); err != nil {
			return nil, err
		}
	}
	if admissionInventoryRevision.Valid || admissionServerRevision.Valid || admissionServerGeneration.Valid || admissionLeaseID != "" || admissionLeaseRevision.Valid || admissionGenerationID != "" || admissionDigest != "" {
		if !admissionInventoryRevision.Valid || !admissionServerRevision.Valid || !admissionServerGeneration.Valid || !admissionLeaseRevision.Valid || admissionInventoryRevision.Int64 < 1 || admissionServerRevision.Int64 < 1 || admissionServerGeneration.Int64 < 1 || admissionLeaseRevision.Int64 < 1 || admissionLeaseID == "" || admissionGenerationID == "" || admissionDigest == "" {
			return nil, fmt.Errorf("ril actions: incomplete persisted execution admission")
		}
		c.ExecutionAdmission = &ExecutionAdmission{
			InventoryRevision: admissionInventoryRevision.Int64,
			ServerRevision:    admissionServerRevision.Int64, ServerGeneration: admissionServerGeneration.Int64,
			LifecycleAuthorityID: admissionLeaseID,
			LifecycleRevision:    admissionLeaseRevision.Int64, LifecycleGenerationID: admissionGenerationID,
			Digest: admissionDigest,
		}
	}
	c.stampSelfHealPolicy()
	return &c, nil
}
func (s *PostgresAuthority) withTenant(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("ril actions: database not configured")
	}
	// Shared reservation advisory locks rely on seeing commits made by the
	// previous lock holder. Pin the transaction to READ COMMITTED even if a
	// deployment changes the session default.
	tx, err := tenantcontext.Database(ctx, s.db).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = tenantcontext.ApplyTenant(ctx, tx, strings.TrimSpace(tenantID)); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
