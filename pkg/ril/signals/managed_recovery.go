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

// ManagedFailureSignalID returns the deterministic signal ID for one
// managed-service failure episode.
func ManagedFailureSignalID(tenantID, ownerID, serverID, stackID, workerID, serviceID string, lastHealthyID int64) string {
	digest := sha256.Sum256([]byte(strings.Join([]string{tenantID, ownerID, serverID,
		stackID, workerID, serviceID, fmt.Sprint(lastHealthyID)}, "\x00")))
	return actions.ManagedSignalPrefix + hex.EncodeToString(digest[:16])
}

// ProjectGuardFailure queues a measurement with no execution authority. No
// monitoring label, caller-provided Observation or forwarded user credential
// can select this path. All work here belongs to the inventory transaction.
func (o *PostgresOutbox) ProjectGuardFailure(ctx context.Context, tx *sql.Tx, server *controlplane.ServerRuntime, serviceID string, failure controlplane.ManagedServiceFailure, at time.Time) error {
	signalID := ManagedFailureSignalID(server.TenantID, server.OwnerSubjectID, server.ID,
		failure.StackID, failure.WorkerID, serviceID, failure.LastHealthyID)
	key := strings.TrimPrefix(signalID, actions.ManagedSignalPrefix)
	input, envelope, err := normalizeObservation(Observation{
		TenantID: server.TenantID, UserID: server.OwnerSubjectID, ServerID: server.ID, ServiceID: serviceID,
		SignalID: signalID, DedupeKey: "managed-failure:" + key,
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

// RemeasureManagedFailure measures the claimed episode again and records the
// newer measurement on it, so a target that Guard reported again is not lost.
// The episode keeps its identity and with it its one card. A card that has
// started keeps the measurement it was admitted with.
func (o *PostgresOutbox) RemeasureManagedFailure(ctx context.Context, claim Claim) (Claim, error) {
	e := claim.Envelope
	if e.ManagedFailure == nil {
		return claim, ErrInvalidSignal
	}
	err := o.mutateClaim(ctx, claim, func(tx *sql.Tx) (sql.Result, error) {
		if e.Actionable {
			var waiting bool
			err := tx.QueryRowContext(ctx, `
        SELECT status='awaiting_approval' FROM ril_action_cards
        WHERE tenant_id=$1 AND owner_subject_id=$2 AND id=$3 FOR UPDATE`, e.TenantID, e.UserID, e.ActionCardID).Scan(&waiting)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, actions.ErrCardNotFound
			}
			if err != nil {
				return nil, err
			}
			if !waiting {
				return keepClaim{}, nil
			}
		}
		current, err := actions.RemeasureFailureTx(ctx, tx, e.TenantID, e.UserID, e.ServerID, e.ServiceID, *e.ManagedFailure)
		if err != nil {
			return nil, err
		}
		if current == *e.ManagedFailure {
			return keepClaim{}, nil
		}
		measured, err := json.Marshal(current)
		if err != nil {
			return nil, err
		}
		claim.Envelope.ManagedFailure = &current
		return tx.ExecContext(ctx, `
        UPDATE ril_signal_outbox
        SET envelope_json=jsonb_set(envelope_json,'{managedFailure}',$7::jsonb)
        WHERE tenant_id=$1 AND sequence_id=$2 AND signal_id=$3 AND claim_generation=$4 AND claim_owner=$5
          AND claim_token_digest=$6 AND claim_expires_at>clock_timestamp() AND delivered_at IS NULL AND failed_at IS NULL`,
			e.TenantID, claim.SequenceID, e.SignalID, claim.Generation, claim.Owner, claimDigest(claim.Token), measured)
	})
	return claim, err
}

// keepClaim is the result of a claim mutation that had nothing to write.
type keepClaim struct{}

func (keepClaim) LastInsertId() (int64, error) { return 0, nil }
func (keepClaim) RowsAffected() (int64, error) { return 1, nil }

// BindManagedRestart commits the typed repair signal, governed card and audit
// together. Claim loss, owner changes, a changed target or a full budget leave
// no partial card. The server lock serializes competing episodes. A target that
// only moved on is ErrMeasurementMoved.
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
		if err := actions.CheckFailureBindingTx(ctx, tx, e.TenantID, e.UserID, e.ServerID, e.ServiceID, *f); err != nil {
			return nil, err
		}
		var exhausted bool
		err := tx.QueryRowContext(ctx, `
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
			return nil, ErrRepairBudget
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

// RepairRefusedPermission: the server's owner may not have the service
// restarted for them. RepairFailed: automatic repair has given up and the service
// still does not run properly.
const (
	RepairRefusedPermission = "permission"
	RepairFailed            = "failed"
)

var (
	// ErrRepairSettling: the restart ran, and the next Guard reports decide
	// whether the service runs again. Waiting is not an attempt.
	ErrRepairSettling = errors.New("ril signals: the restarted service is not measured yet")
	// ErrRepairIneffective ends an episode whose restart ran without helping.
	ErrRepairIneffective = errors.New("ril signals: the restart did not bring the service back")
	// ErrRepairRefused ends an episode in which no restart was carried out,
	// because it was refused or failed.
	ErrRepairRefused = errors.New("ril signals: the automatic restart was not carried out")
	// ErrRepairBudget refuses a third automatic restart of a service within an hour.
	ErrRepairBudget = fmt.Errorf("%w: the service was already restarted twice within the hour", actions.ErrExecutionAdmission)
)

// repairSettleDelay spaces the measurements after a restart that ran.
const repairSettleDelay = 20 * time.Second

// UnrepairedProjector queues the one notice that automatic repair ended without
// the service running again.
type UnrepairedProjector interface {
	ProjectUnrepaired(ctx context.Context, tx *sql.Tx, episode Envelope) error
}

// recoverClaim runs one attempt of a managed episode and ends or continues its
// delivery with the result.
func (w Worker) recoverClaim(ctx context.Context, claim Claim, lease time.Duration) error {
	cause := ErrInvalidSignal
	if w.Recover != nil && claim.Envelope.ManagedFailure != nil && claim.Attempts <= maxDeliveryAttempts {
		run, cancel := context.WithTimeout(ctx, lease-10*time.Second)
		cause = w.Recover(run, claim)
		cancel()
	}
	var told bool
	var err, failed error
	switch {
	case cause == nil:
		return w.Outbox.Complete(ctx, claim)
	case errors.Is(cause, ErrRepairSettling):
		return w.Outbox.settle(ctx, claim)
	case errors.Is(cause, ErrRepairRefused), errors.Is(cause, ErrRepairIneffective):
		told, err = w.Outbox.complete(ctx, claim, true)
	default:
		// A Gateway or runtime error may carry private service details.
		failed = errors.New("ril signals: managed restart delivery failed")
		told, err = w.Outbox.retry(ctx, claim, failed)
	}
	if told && w.OnUnrepaired != nil {
		w.OnUnrepaired(claim, cause)
	}
	return errors.Join(failed, err)
}

// settle returns the claim for a later measurement without spending an attempt.
func (o *PostgresOutbox) settle(ctx context.Context, claim Claim) error {
	return o.mutateClaim(ctx, claim, func(tx *sql.Tx) (sql.Result, error) {
		return tx.ExecContext(ctx, `
        UPDATE ril_signal_outbox
        SET available_at=clock_timestamp()+($7*interval '1 second'), attempts=GREATEST(attempts-1,0),
            claim_owner=NULL, claim_token_digest=NULL, claim_expires_at=NULL
        WHERE tenant_id=$1 AND sequence_id=$2 AND signal_id=$3 AND claim_generation=$4 AND claim_owner=$5
          AND claim_token_digest=$6 AND claim_expires_at>clock_timestamp() AND delivered_at IS NULL AND failed_at IS NULL`,
			claim.Envelope.TenantID, claim.SequenceID, claim.Envelope.SignalID, claim.Generation, claim.Owner,
			claimDigest(claim.Token), int64(repairSettleDelay/time.Second))
	})
}

// openEpisodeSQL holds while the outbox row o still describes the current failure
// of the service s: the service is meant to run, does not run properly, and has had
// none of the transitions that end an episode (see the failure anchor in
// controlplane).
const openEpisodeSQL = `s.desired_state='running' AND s.management_state='managed' AND s.health_state<>'healthy'
          AND NOT EXISTS (
              SELECT 1 FROM service_state_transitions t
              WHERE t.tenant_id=s.tenant_id AND t.service_id=s.id
                AND t.id>(o.envelope_json->'managedFailure'->>'lastHealthyId')::bigint AND (
                  (t.dimension='health' AND t.to_state='healthy') OR (t.dimension='desired' AND t.to_state='stopped') OR
                  (t.dimension='management' AND t.to_state='observed')))`

// ManagedEpisodeOpen reports whether the claimed failure still stands.
func (o *PostgresOutbox) ManagedEpisodeOpen(ctx context.Context, claim Claim) (bool, error) {
	if o == nil || o.db == nil || claim.Envelope.ManagedFailure == nil {
		return false, ErrInvalidSignal
	}
	tx, err := o.beginTenant(ctx, claim.Envelope.TenantID)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	return managedEpisodeOpenTx(ctx, tx, claim)
}

func managedEpisodeOpenTx(ctx context.Context, tx *sql.Tx, claim Claim) (bool, error) {
	f := claim.Envelope.ManagedFailure
	var open bool
	err := tx.QueryRowContext(ctx, `
        SELECT EXISTS (
          SELECT 1 FROM ril_signal_outbox o
          JOIN services s ON s.tenant_id=o.tenant_id AND s.id=o.envelope_json->>'serviceId' AND s.server_id=o.server_id
          JOIN servers v ON v.tenant_id=s.tenant_id AND v.id=s.server_id
          WHERE o.tenant_id=$1 AND o.sequence_id=$2 AND v.owner_subject_id=$3 AND v.stack_id=$4 AND v.worker_id=$5
            AND v.generation=$6 AND v.lifecycle_state='active' AND `+openEpisodeSQL+`)`,
		claim.Envelope.TenantID, claim.SequenceID, claim.Envelope.UserID, f.StackID, f.WorkerID, f.Generation).Scan(&open)
	return open, err
}

// tellUnrepairedTx records that automatic repair ended without the service
// running and queues the owner's notice. An episode that ended meanwhile, because
// the service recovered or its owner stopped it, tells nothing. A reason that was
// recorded before (permission) stays the reason the service page names.
func (o *PostgresOutbox) tellUnrepairedTx(ctx context.Context, tx *sql.Tx, claim Claim) (bool, error) {
	if claim.Envelope.ManagedFailure == nil {
		return false, nil
	}
	open, err := managedEpisodeOpenTx(ctx, tx, claim)
	if err != nil || !open {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
        UPDATE ril_signal_outbox SET envelope_json=envelope_json || jsonb_build_object('repairRefusal', $3::text)
        WHERE tenant_id=$1 AND sequence_id=$2 AND NOT envelope_json ? 'repairRefusal'`,
		claim.Envelope.TenantID, claim.SequenceID, RepairFailed); err != nil {
		return false, err
	}
	if o.Unrepaired == nil {
		return true, nil
	}
	return true, o.Unrepaired.ProjectUnrepaired(ctx, tx, claim.Envelope)
}

// UnrepairedEpisodesTx returns the episodes of the service that ended unrepaired.
func UnrepairedEpisodesTx(ctx context.Context, tx *sql.Tx, tenantID, serverID, serviceID string) ([]Envelope, error) {
	rows, err := tx.QueryContext(ctx, `
        SELECT envelope_json FROM ril_signal_outbox
        WHERE tenant_id=$1 AND server_id=$2 AND envelope_json->>'serviceId'=$3
          AND envelope_json ? 'managedFailure' AND envelope_json ? 'repairRefusal'
        ORDER BY sequence_id DESC LIMIT 20`, tenantID, serverID, serviceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var episodes []Envelope
	for rows.Next() {
		var raw []byte
		var episode Envelope
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &episode); err != nil {
			return nil, err
		}
		episodes = append(episodes, episode)
	}
	return episodes, rows.Err()
}

// RecordRepairRefusal records on the claimed episode why repair did not start;
// an empty reason withdraws what an earlier attempt recorded.
func (o *PostgresOutbox) RecordRepairRefusal(ctx context.Context, claim Claim, reason string) error {
	if claim.Envelope.ManagedFailure == nil || (reason != "" && reason != RepairRefusedPermission) {
		return ErrInvalidSignal
	}
	return o.mutateClaim(ctx, claim, func(tx *sql.Tx) (sql.Result, error) {
		return tx.ExecContext(ctx, `
        UPDATE ril_signal_outbox
        SET envelope_json=CASE WHEN $7::text='' THEN envelope_json - 'repairRefusal'
              ELSE envelope_json || jsonb_build_object('repairRefusal', $7::text) END
        WHERE tenant_id=$1 AND sequence_id=$2 AND signal_id=$3 AND claim_generation=$4 AND claim_owner=$5
          AND claim_token_digest=$6 AND claim_expires_at>clock_timestamp() AND delivered_at IS NULL AND failed_at IS NULL`,
			claim.Envelope.TenantID, claim.SequenceID, claim.Envelope.SignalID, claim.Generation, claim.Owner, claimDigest(claim.Token), reason)
	})
}

// ManagedRepairRefusals maps the owner's failing services to why automatic repair
// did not start or that it has given up. The answer stands only while its failure
// episode is open and the service is measured unhealthy.
func (o *PostgresOutbox) ManagedRepairRefusals(ctx context.Context, tenantID, ownerID string) (map[string]string, error) {
	if o == nil || o.db == nil || !validTenantID(tenantID) || strings.TrimSpace(ownerID) == "" {
		return nil, ErrInvalidSignal
	}
	tx, err := o.beginTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
        SELECT DISTINCT ON (s.id) s.id, COALESCE(o.envelope_json->>'repairRefusal','')
        FROM ril_signal_outbox o
        JOIN services s ON s.tenant_id=o.tenant_id AND s.id=o.envelope_json->>'serviceId' AND s.server_id=o.server_id
        WHERE o.tenant_id=$1 AND o.envelope_json->>'userId'=$2 AND o.envelope_json ? 'managedFailure'
          AND s.health_state='unhealthy' AND `+openEpisodeSQL+`
        ORDER BY s.id, o.sequence_id DESC`, tenantID, ownerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	refusals := map[string]string{}
	for rows.Next() {
		var serviceID, reason string
		if err := rows.Scan(&serviceID, &reason); err != nil {
			return nil, err
		}
		if reason != "" {
			refusals[serviceID] = reason
		}
	}
	return refusals, rows.Err()
}

func retireManagedTx(ctx context.Context, tx *sql.Tx, claim Claim) error {
	e := claim.Envelope
	if e.ManagedFailure == nil {
		return nil
	}
	return actions.RetireManagedRestartTx(ctx, tx, actions.ManagedRestartExecution(e.TenantID, e.UserID, e.SignalID, time.Now().UTC()))
}
