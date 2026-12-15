package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

const ManagedSignalPrefix = "ril-signal:auto-restart-"
const managedCardPrefix = "ril-action-card:" + ManagedSignalPrefix
const managedOperator = "service:homelab"

func IsManagedRestart(cardID string) bool { return strings.HasPrefix(cardID, managedCardPrefix) }

func ManagedEvidenceRef(signalID string) string {
	return "evidence:managed-restart/" + strings.TrimPrefix(signalID, ManagedSignalPrefix)
}

func CreateManagedRestartInTx(ctx context.Context, tx *sql.Tx, input CreateGovernedCard) (*GovernedCard, error) {
	if !IsManagedRestart(input.ID) || input.Template.Primitive.ID != "restart-service" {
		return nil, ErrExecutionAdmission
	}
	return createInTx(ctx, tx, input, managedOperator)
}

// RetireManagedRestartTx closes only a never-started automatic card, in the
// same transaction as the final delivery fence. Never attribute a refusal
// to the owner or overwrite an actual user decision or a running workflow.
func RetireManagedRestartTx(ctx context.Context, tx *sql.Tx, input BeginExecution) error {
	if !IsManagedRestart(input.CardID) {
		return ErrExecutionAdmission
	}
	data, err := json.Marshal(map[string]any{"decision": "denied", "actor_subject_id": managedOperator,
		"reason_code": "managed_restart_not_admitted", "audit_correlation_id": input.TraceID, "denied_at": input.Now})
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE ril_action_cards SET status='denied', denied_at=$4, updated_at=$4, approval_json=$5::jsonb
		WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 AND status='awaiting_approval'
		  AND action_template_json->'primitive'->>'id'='restart-service'`,
		input.TenantID, input.OwnerSubjectID, input.CardID, input.Now, data)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return appendActionTransitionAudit(ctx, tx, actionTransitionAudit{
		TenantID: input.TenantID, CardID: input.CardID, FromStatus: "awaiting_approval", ToStatus: "denied",
		CorrelationID: input.TraceID, ActorSubjectID: managedOperator, OccurredAt: input.Now,
	})
}

// ManagedRestartExecution keeps the same execution, receipt and workflow
// identity after a lost response. The signal never contains a user credential.
func ManagedRestartExecution(tenant, owner, signalID string, now time.Time) BeginExecution {
	key := strings.TrimPrefix(signalID, ManagedSignalPrefix)
	return BeginExecution{TenantID: tenant, OwnerSubjectID: owner, CardID: "ril-action-card:" + signalID,
		ExecutionID: "exec-managed-" + key, IdempotencyKey: "idem-managed-" + key, TraceID: "ril-managed-trace:" + key, Now: now.UTC()}
}

// Check the frozen episode before asking equipment for a decision, including
// when delivery resumes after an interruption. No network call holds the lock.
func (s *PostgresAuthority) checkManagedDecision(ctx context.Context, card *GovernedCard, input BeginExecution) error {
	t := card.Template
	if !card.OpenDefaultAllowed || card.RequiresHumanApproval || card.Approval != nil ||
		t.Grant != nil || t.ConnectorBinding != nil || input.ConnectorProjection != nil {
		return ErrExecutionAdmission
	}
	return s.withTenant(ctx, input.TenantID, func(tx *sql.Tx) error {
		if _, err := LockLifecycleAuthorityTx(ctx, tx, input.TenantID, input.OwnerSubjectID, card.ServerID, t.StackID, time.Now().UTC()); err != nil {
			return err
		}
		return CheckManagedRestartTx(ctx, tx, input.OwnerSubjectID, card.ServerID, rilaction.Request{
			TenantID: input.TenantID, StackID: t.StackID, ActionCardID: input.CardID, ExecutionID: input.ExecutionID,
			IdempotencyKey: input.IdempotencyKey, TraceID: input.TraceID, Primitive: t.Primitive, Target: t.Target, Inputs: t.Inputs, EvidenceSinkRef: t.EvidenceSinkRef,
		})
	})
}

// CheckManagedRestartTx runs after locking the lifecycle before the decision,
// at admission and at dispatch. A previously approved restart cannot override newer
// owner intent, a healthy observation or the closure of its delivery claim.
func CheckManagedRestartTx(ctx context.Context, tx *sql.Tx, owner, server string, request rilaction.Request) error {
	if !IsManagedRestart(request.ActionCardID) {
		return nil
	}
	signalID := strings.TrimPrefix(request.ActionCardID, "ril-action-card:")
	expected := ManagedRestartExecution(request.TenantID, owner, signalID, time.Time{})
	if request.ExecutionID != expected.ExecutionID || request.TraceID != expected.TraceID ||
		request.IdempotencyKey != expected.IdempotencyKey || request.Primitive.ID != "restart-service" ||
		request.EvidenceSinkRef != ManagedEvidenceRef(signalID) || len(request.Inputs) != 1 ||
		request.Target.SiteRef != server || request.Target.RuntimeInstanceRef != request.Target.ExecutionChannelRef {
		return ErrExecutionAdmission
	}
	var service string
	var raw []byte
	err := tx.QueryRowContext(ctx, `
        SELECT envelope_json->>'serviceId',envelope_json->'managedFailure'
        FROM ril_signal_outbox
        WHERE tenant_id=$1 AND server_id=$2 AND signal_id=$3 AND action_card_id=$4
          AND source='health' AND envelope_json->>'userId'=$5
          AND envelope_json->>'repairAction'='restart-service' AND envelope_json->'actionable'='true'::jsonb
          AND claim_expires_at>clock_timestamp() AND failed_at IS NULL AND delivered_at IS NULL`,
		request.TenantID, server, signalID, request.ActionCardID, owner).Scan(&service, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrExecutionAdmission
	}
	if err != nil {
		return err
	}
	var saved controlplane.ManagedServiceFailure
	if json.Unmarshal(raw, &saved) != nil || saved.StackID != request.StackID || saved.WorkerID != request.Target.RuntimeInstanceRef ||
		saved.ServiceKey != primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef) {
		return ErrExecutionAdmission
	}
	current, _, err := controlplane.LockManagedServiceFailureTx(ctx, tx, request.TenantID, owner, server, service)
	if errors.Is(err, sql.ErrNoRows) || err == nil && saved != current {
		return ErrExecutionAdmission
	}
	return err
}
