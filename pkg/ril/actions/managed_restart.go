package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	_, err := s.lifecycleHeads(ctx, card, input)
	return err
}

// lifecycleHeads reads the card's current lifecycle authority. No network call
// holds its locks.
func (s *PostgresAuthority) lifecycleHeads(ctx context.Context, card *GovernedCard, input BeginExecution) (LifecycleAuthority, error) {
	var heads LifecycleAuthority
	err := s.withTenant(ctx, input.TenantID, func(tx *sql.Tx) error {
		var err error
		heads, err = lockDecisionAuthorityTx(ctx, tx, card, input)
		return err
	})
	return heads, err
}

func lockDecisionAuthorityTx(ctx context.Context, tx *sql.Tx, card *GovernedCard, input BeginExecution) (LifecycleAuthority, error) {
	t := card.Template
	return LockExecutionAuthorityTx(ctx, tx, input.OwnerSubjectID, card.ServerID, rilaction.Request{
		TenantID: input.TenantID, StackID: t.StackID, ActionCardID: input.CardID, ExecutionID: input.ExecutionID,
		IdempotencyKey: input.IdempotencyKey, TraceID: input.TraceID, Primitive: t.Primitive, Target: t.Target, Inputs: t.Inputs, EvidenceSinkRef: t.EvidenceSinkRef,
	}, time.Now().UTC())
}

// ErrMeasurementMoved refuses only this attempt. The episode is open, but Guard
// reported again: the failure must be measured again before it is repaired.
var ErrMeasurementMoved = fmt.Errorf("%w: the measured failure moved on", ErrExecutionAdmission)

// RemeasureFailureTx measures the saved failure again on the locked server and
// lease. A different service, control, daemon or an ended episode is refused.
func RemeasureFailureTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service string, saved controlplane.ManagedServiceFailure) (controlplane.ManagedServiceFailure, error) {
	if _, err := lockLifecycleAuthorityTx(ctx, tx, tenant, owner, server, saved.StackID, time.Now().UTC(), true); err != nil {
		return controlplane.ManagedServiceFailure{}, err
	}
	return remeasureTx(ctx, tx, tenant, owner, server, service, saved)
}

// CheckFailureBindingTx admits a measurement only while the same service and
// control remain eligible on the locked server and lease.
func CheckFailureBindingTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service string, saved controlplane.ManagedServiceFailure) error {
	if _, err := lockLifecycleAuthorityTx(ctx, tx, tenant, owner, server, saved.StackID, time.Now().UTC(), true); err != nil {
		return err
	}
	return checkFailureTx(ctx, tx, tenant, owner, server, service, saved)
}

// LockExecutionAuthorityTx checks the lifecycle and the exact claimed
// episode together before the decision, at admission and at dispatch.
func LockExecutionAuthorityTx(ctx context.Context, tx *sql.Tx, owner, server string, request rilaction.Request, now time.Time) (LifecycleAuthority, error) {
	if !IsManagedRestart(request.ActionCardID) {
		return LockLifecycleAuthorityTx(ctx, tx, request.TenantID, owner, server, request.StackID, now)
	}
	binding, err := lockLifecycleAuthorityTx(ctx, tx, request.TenantID, owner, server, request.StackID, now, true)
	if err != nil {
		return LifecycleAuthority{}, err
	}
	if err := checkManagedRestartTx(ctx, tx, owner, server, request); err != nil {
		return LifecycleAuthority{}, err
	}
	return binding, nil
}

func checkManagedRestartTx(ctx context.Context, tx *sql.Tx, owner, server string, request rilaction.Request) error {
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
	return checkFailureTx(ctx, tx, request.TenantID, owner, server, service, saved)
}

func checkFailureTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service string, saved controlplane.ManagedServiceFailure) error {
	current, err := remeasureTx(ctx, tx, tenant, owner, server, service, saved)
	if err == nil && saved != current {
		return ErrMeasurementMoved
	}
	return err
}

func remeasureTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service string, saved controlplane.ManagedServiceFailure) (controlplane.ManagedServiceFailure, error) {
	current, err := controlplane.RemeasureManagedServiceFailureTx(ctx, tx, tenant, owner, server, service, saved)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrExecutionAdmission
	} else if errors.Is(err, controlplane.ErrManagedFailureUnsettled) {
		err = ErrMeasurementMoved
	}
	return current, err
}
