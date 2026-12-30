package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

func (s *PostgresAuthority) Create(ctx context.Context, input CreateGovernedCard) (*GovernedCard, error) {
	prepared, err := s.PrepareCreate(ctx, input)
	if err != nil {
		return nil, err
	}
	var out *GovernedCard
	err = s.withTenant(ctx, prepared.TenantID, func(tx *sql.Tx) error {
		card, err := CreateInTx(ctx, tx, *prepared)
		out = card
		return err
	})
	return out, err
}

// PrepareCreate derives the same release and target as Create before a
// caller-owned transaction. No lifecycle or external calls run under its locks.
func (s *PostgresAuthority) PrepareCreate(ctx context.Context, input CreateGovernedCard) (*CreateGovernedCard, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("ril actions: database not configured")
	}
	if primitives.IsExecutorBound(input.Template.Primitive.ID) {
		profile, ok := primitives.For(input.Template.Primitive)
		if !ok {
			return nil, ErrExecutionAdmission
		}
		if err := s.requireCommandChannel(); err != nil {
			return nil, err
		}
		if s.executorBound.Derive == nil {
			return nil, fmt.Errorf("%w: executor-bound admission unavailable", ErrExecutionAdmission)
		}
		candidate := ExecutorBoundTarget{
			TenantID: strings.TrimSpace(input.TenantID), OwnerSubjectID: strings.TrimSpace(input.OwnerSubjectID),
			ServerID: strings.TrimSpace(input.ServerID), Template: input.Template, Profile: profile,
			ManagedRestart: profile.ID == "restart-service" && IsManagedRestart(input.ID),
		}
		target, inputs, err := s.executorBound.Derive(ctx, candidate)
		if err != nil {
			return nil, RefuseAdmission(err)
		}
		if !callerRefsMatchDerived(input.Template, target, inputs) {
			return nil, fmt.Errorf("%w: caller-supplied target or input differs from the server-derived one", ErrExecutionAdmission)
		}
		input.Template.Target, input.Template.Inputs = target, inputs
		candidate.Template = input.Template
		if input.Template.ConsentDigest, err = s.consentInForce(ctx, candidate); err != nil {
			return nil, err
		}
		candidate.Template = input.Template
		hash, err := s.admitExecutorBound(ctx, candidate)
		if err != nil {
			return nil, err
		}
		if input.Template.Primitive.ContractHash != "" && input.Template.Primitive.ContractHash != hash {
			return nil, ErrExecutionAdmission
		}
		input.Template.Primitive.ContractHash = hash
	}
	return &input, nil
}

// CreateInTx inserts one governed card and its creation audit inside a caller
// transaction that already carries the card tenant's app.tenant_id scope. It
// lets another tenant-scoped authority (the RIL signal outbox) commit the card
// atomically with its own write.
func CreateInTx(ctx context.Context, tx *sql.Tx, input CreateGovernedCard) (*GovernedCard, error) {
	return createInTx(ctx, tx, input, strings.TrimSpace(input.OwnerSubjectID))
}

func createInTx(ctx context.Context, tx *sql.Tx, input CreateGovernedCard, actor string) (*GovernedCard, error) {
	if tx == nil {
		return nil, fmt.Errorf("ril actions: transaction required")
	}
	input.ID = strings.TrimSpace(input.ID)
	if input.ID == "" {
		input.ID = uuid.NewString()
	}
	input.TenantID, input.OwnerSubjectID, input.ServerID = strings.TrimSpace(input.TenantID), strings.TrimSpace(input.OwnerSubjectID), strings.TrimSpace(input.ServerID)
	input.Title, input.Severity = strings.TrimSpace(input.Title), strings.TrimSpace(input.Severity)
	if input.TenantID == "" || input.OwnerSubjectID == "" || input.ServerID == "" || input.Title == "" || strings.TrimSpace(input.Template.StackID) == "" {
		return nil, fmt.Errorf("ril actions: tenant, owner, server, stack, and title required")
	}
	if input.Severity == "" {
		input.Severity = "info"
	}
	if err := validateConnectorBindingExpectation(input.Template.ConnectorBinding); err != nil {
		return nil, err
	}
	if input.ExpectedInventoryRevision < 0 {
		return nil, ErrExecutionAdmission
	}
	templateJSON, err := json.Marshal(storedActionTemplate{
		ActionTemplate: input.Template, ExpectedInventoryRevision: input.ExpectedInventoryRevision,
	})
	if err != nil {
		return nil, err
	}
	// An executor-bound card waits for its one Gateway Decision, which the
	// acting agent's equipment answers on Begin; it never carries a grant.
	status := "awaiting_approval"
	if primitives.IsExecutorBound(input.Template.Primitive.ID) {
		profile, ok := primitives.For(input.Template.Primitive)
		if !ok || input.Template.Grant != nil || !profile.Admits(input.Template.Target, input.Template.Inputs) {
			return nil, ErrExecutionAdmission
		}
	} else if input.Template.Grant == nil {
		status = "awaiting_grant"
	}
	if controlplane.IsServiceActionReservationID(input.ID) {
		if err := controlplane.LockServiceActionReservationTx(ctx, tx, input.TenantID, input.ID); err != nil {
			return nil, err
		}
		var heldByJob bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM jobs
				WHERE tenant_id = $1 AND id = $2
			)`, input.TenantID, input.ID).Scan(&heldByJob); err != nil {
			return nil, err
		}
		if heldByJob {
			return nil, ErrReservationConflict
		}
	}
	if input.ExpectedInventoryRevision > 0 {
		var currentRevision int64
		err := tx.QueryRowContext(ctx, `
			SELECT inventory_revision
			FROM servers
			WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND stack_id=$4
			FOR SHARE`,
			input.TenantID, input.OwnerSubjectID, input.ServerID, input.Template.StackID,
		).Scan(&currentRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: current inventory binding not found", ErrExecutionAdmission)
		}
		if err != nil {
			return nil, err
		}
		if currentRevision != input.ExpectedInventoryRevision {
			return nil, &InventoryRevisionStaleError{Expected: input.ExpectedInventoryRevision, Current: currentRevision}
		}
	}
	card, err := scanGovernedCard(tx.QueryRowContext(ctx, `
		INSERT INTO ril_action_cards (
			id, tenant_id, owner_subject_id, server_id, stack_id, title,
			status, severity, action_json, decision_json, action_template_json
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'{}'::jsonb,'{}'::jsonb,$9::jsonb)
		RETURNING `+governedCardColumns,
		input.ID, input.TenantID, input.OwnerSubjectID, input.ServerID,
		input.Template.StackID, input.Title, status, input.Severity, templateJSON))
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrCardConflict
		}
		return nil, err
	}
	if err := appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
		TenantID: input.TenantID, CardID: input.ID, ToStatus: status,
		CorrelationID: newAuditCorrelation(""), ActorSubjectID: actor,
		OccurredAt: card.CreatedAt,
	}); err != nil {
		return nil, err
	}
	return card, nil
}
