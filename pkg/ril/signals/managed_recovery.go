package signals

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

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// ProjectGuardFailure queues a measurement with no execution authority. No
// monitoring label, caller-provided Observation or forwarded user credential
// can select this path. All work here belongs to the inventory transaction.
func (o *PostgresOutbox) ProjectGuardFailure(ctx context.Context, tx *sql.Tx, server *controlplane.ServerRuntime, serviceID string, failure controlplane.ManagedServiceFailure, at time.Time) error {
	digest := sha256.Sum256([]byte(strings.Join([]string{server.TenantID, server.OwnerSubjectID, server.ID,
		failure.StackID, failure.WorkerID, serviceID, fmt.Sprint(failure.LastHealthyID)}, "\x00")))
	key := hex.EncodeToString(digest[:16])
	input, envelope, err := normalizeObservation(Observation{
		TenantID: server.TenantID, UserID: server.OwnerSubjectID, ServerID: server.ID, ServiceID: serviceID,
		SignalID: actions.ManagedSignalPrefix + key, DedupeKey: "managed-failure:" + key,
		AuditID: "ril-managed-audit:" + key, TraceID: "ril-managed-trace:" + key, ReceivedAt: at,
		Source: SourceHealth, Severity: SeverityHigh, Title: "Managed service health check failed",
	})
	if errors.Is(err, ErrInvalidSignal) || envelope.ServiceID == "" || envelope.UserID == "" {
		return nil
	}
	if err != nil {
		return err
	}
	envelope.ManagedFailure = &failure
	_, _, err = o.emitTx(ctx, tx, input, envelope)
	return err
}

// BindManagedRestart commits the typed repair signal, governed card and audit
// together. Claim loss, owner changes, a changed target or a full budget leave
// no partial card. The server lock serializes competing episodes.
func (o *PostgresOutbox) BindManagedRestart(ctx context.Context, claim Claim, input actions.CreateGovernedCard) error {
	e := claim.Envelope
	f := e.ManagedFailure
	t := input.Template
	if f == nil || e.Actionable || e.RepairAction != "" || e.Source != SourceHealth || e.UserID == "" ||
		!strings.HasPrefix(e.SignalID, actions.ManagedSignalPrefix) || e.ActionCardID != "ril-action-card:"+e.SignalID ||
		input.ID != e.ActionCardID || input.OwnerSubjectID != e.UserID || input.TenantID != e.TenantID || input.ServerID != e.ServerID ||
		t.StackID != f.StackID || t.Primitive.ID != "restart-service" || t.Target.SiteRef != e.ServerID ||
		t.Target.RuntimeInstanceRef != f.WorkerID || t.Target.ExecutionChannelRef != f.WorkerID ||
		t.ConnectorBinding != nil || t.Grant != nil || len(t.Inputs) != 1 ||
		primitives.InputValue(t.Inputs, primitives.InputRuntimeInstanceRef) != f.ServiceKey ||
		t.EvidenceSinkRef != actions.ManagedEvidenceRef(e.SignalID) {
		return actions.ErrExecutionAdmission
	}
	original, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return o.mutateClaim(ctx, claim, func(tx *sql.Tx) (sql.Result, error) {
		binding, err := actions.LockLifecycleAuthorityTx(ctx, tx, e.TenantID, e.UserID, e.ServerID, f.StackID, time.Now().UTC())
		if err != nil {
			return nil, err
		}
		if binding.InventoryRevision != f.InventoryRevision || binding.ServerGeneration != f.Generation || binding.WorkerID != f.WorkerID {
			return nil, actions.ErrExecutionAdmission
		}
		current, _, err := controlplane.LockManagedServiceFailureTx(ctx, tx, e.TenantID, e.UserID, e.ServerID, e.ServiceID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current != *f {
			return nil, actions.ErrExecutionAdmission
		}
		if err != nil {
			return nil, err
		}
		var exhausted bool
		err = tx.QueryRowContext(ctx, `
        SELECT count(*)>=2 FROM ril_signal_outbox o JOIN ril_action_cards c
          ON c.tenant_id=o.tenant_id AND c.server_id=o.server_id AND c.id=o.action_card_id
        WHERE o.tenant_id=$1 AND o.server_id=$2 AND c.created_at>=clock_timestamp()-interval '1 hour'
          AND envelope_json->>'repairAction'='restart-service'
          AND envelope_json->'managedFailure'->>'stackId'=$3
          AND envelope_json->'managedFailure'->>'serviceKey'=$4`, e.TenantID, e.ServerID, f.StackID, f.ServiceKey).Scan(&exhausted)
		if err != nil {
			return nil, err
		}
		if exhausted {
			return nil, actions.ErrExecutionAdmission
		}
		card, err := actions.CreateManagedRestartInTx(ctx, tx, input)
		if err != nil {
			return nil, err
		}
		if !card.OpenDefaultAllowed || card.RequiresHumanApproval || card.Status != "awaiting_approval" {
			return nil, actions.ErrExecutionAdmission
		}
		return tx.ExecContext(ctx, `
        UPDATE ril_signal_outbox
        SET envelope_json=envelope_json || '{"actionable":true,"repairAction":"restart-service"}'::jsonb
        WHERE tenant_id=$1 AND sequence_id=$2 AND signal_id=$3 AND claim_generation=$4 AND claim_owner=$5
          AND claim_token_digest=$6 AND claim_expires_at>clock_timestamp() AND delivered_at IS NULL AND failed_at IS NULL
          AND envelope_json=$7::jsonb AND action_card_id=$8 AND server_id=$9`,
			e.TenantID, claim.SequenceID, e.SignalID, claim.Generation, claim.Owner, claimDigest(claim.Token), original, e.ActionCardID, e.ServerID)
	})
}

func retireManagedTx(ctx context.Context, tx *sql.Tx, claim Claim) error {
	e := claim.Envelope
	if e.ManagedFailure == nil {
		return nil
	}
	return actions.RetireManagedRestartTx(ctx, tx, actions.ManagedRestartExecution(e.TenantID, e.UserID, e.SignalID, time.Now().UTC()))
}
