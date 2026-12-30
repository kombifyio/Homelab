package incidents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// PostgresStore persists deduplicated adopted Home Assistant incidents in the
// tenant-isolated ril_incidents table (migration 265_ril_incidents.additive.sql,
// FORCE ROW LEVEL SECURITY on both hosted and self-hosted runtimes) using
// row-level locking so concurrent health failures serialize cleanly without
// duplicating active incidents or action cards.
type PostgresStore struct {
	db *sql.DB
}

func NewPostgresStore(db *sql.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) withTenant(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("ril incidents: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return ErrInvalidIncident
	}
	// A statement after a lock wait must see what the previous holder committed.
	tx, err := tenantcontext.Database(ctx, s.db).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

const (
	loadIncidentSQL = `SELECT state_json FROM ril_incidents WHERE tenant_id = $1 AND incident_key = $2`

	upsertIncidentSQL = `
		INSERT INTO ril_incidents (
			tenant_id, incident_key, owner_subject_id, server_id, service_id,
			container_id, episode_id, status, action_card_id, last_execution_id,
			readback_required, functional_check_status, recurrence_count,
			state_json, opened_at, updated_at, closed_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, $13,
			$14::jsonb, $15, $16, $17
		)
		ON CONFLICT (tenant_id, incident_key)
		DO UPDATE SET
			owner_subject_id = EXCLUDED.owner_subject_id,
			server_id = EXCLUDED.server_id,
			service_id = EXCLUDED.service_id,
			container_id = EXCLUDED.container_id,
			episode_id = EXCLUDED.episode_id,
			status = EXCLUDED.status,
			action_card_id = EXCLUDED.action_card_id,
			last_execution_id = EXCLUDED.last_execution_id,
			readback_required = EXCLUDED.readback_required,
			functional_check_status = EXCLUDED.functional_check_status,
			recurrence_count = EXCLUDED.recurrence_count,
			state_json = EXCLUDED.state_json,
			opened_at = EXCLUDED.opened_at,
			updated_at = EXCLUDED.updated_at,
			closed_at = EXCLUDED.closed_at`

	findByActionCardSQL = `
		SELECT state_json FROM ril_incidents
		WHERE tenant_id = $1 AND (action_card_id = $2 OR state_json->'card_verdicts' ? $2)
		ORDER BY (action_card_id = $2) DESC, updated_at DESC LIMIT 1`

	findByServerServiceSQL = `
		SELECT state_json FROM ril_incidents
		WHERE tenant_id = $1 AND server_id = $2 AND (service_id = $3 OR container_id = $3)
		ORDER BY updated_at DESC LIMIT 1`
)

func loadIncidentTx(ctx context.Context, tx *sql.Tx, tenantID, incidentKey string, forUpdate bool) (*Incident, error) {
	query := loadIncidentSQL
	if forUpdate {
		query += ` FOR UPDATE`
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, query, tenantID, incidentKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var inc Incident
	if err := json.Unmarshal(raw, &inc); err != nil {
		return nil, err
	}
	if inc.IncidentKey == "" {
		return nil, nil
	}
	return &inc, nil
}

func upsertIncidentTx(ctx context.Context, tx *sql.Tx, inc *Incident) error {
	raw, err := json.Marshal(inc)
	if err != nil {
		return err
	}
	openedAt := inc.OpenedAt.UTC()
	if openedAt.IsZero() {
		openedAt = time.Now().UTC()
	}
	updatedAt := inc.UpdatedAt.UTC()
	if updatedAt.IsZero() {
		updatedAt = openedAt
	}
	var closedAt any
	if inc.ClosedAt != nil && !inc.ClosedAt.IsZero() {
		closedAt = inc.ClosedAt.UTC()
	}
	fcStatus := strings.TrimSpace(inc.FunctionalCheckStatus)
	if fcStatus == "" {
		fcStatus = FunctionalCheckNotRun
	}
	_, err = tx.ExecContext(ctx, upsertIncidentSQL,
		inc.TenantID, inc.IncidentKey, inc.OwnerSubjectID, inc.ServerID, inc.ServiceID,
		inc.ContainerID, inc.EpisodeID, inc.Status, inc.ActionCardID, inc.LastExecutionID,
		inc.ReadbackRequired, fcStatus, inc.RecurrenceCount,
		raw, openedAt, updatedAt, closedAt)
	return err
}

// ObserveFailureTx deduplicates or reopens an adopted Home Assistant incident
// inside an existing tenant-scoped database transaction (for example the Guard
// inventory projection transaction).
func ObserveFailureTx(ctx context.Context, tx *sql.Tx, obs FailureObservation) (ObserveResult, error) {
	if tx == nil {
		return ObserveResult{}, fmt.Errorf("ril incidents: transaction required")
	}
	key := strings.TrimSpace(obs.IncidentKey)
	if key == "" {
		key = AdoptedHAIncidentKey(obs.ServerID, obs.ServiceID, obs.ContainerID)
		obs.IncidentKey = key
	}
	tenantID := strings.TrimSpace(obs.TenantID)
	if tenantID == "" || key == "" {
		return ObserveResult{}, ErrInvalidIncident
	}
	existing, err := loadIncidentTx(ctx, tx, tenantID, key, true)
	if err != nil {
		return ObserveResult{}, err
	}
	res, err := applyObservation(existing, obs)
	if err != nil {
		return ObserveResult{}, err
	}
	if res.Disposition != DispositionStaleIgnored {
		if err := upsertIncidentTx(ctx, tx, res.Incident); err != nil {
			return ObserveResult{}, err
		}
	}
	return res, nil
}

// BindActionCardTx binds one governed action card to an open incident episode
// inside an existing tenant-scoped database transaction.
func BindActionCardTx(ctx context.Context, tx *sql.Tx, tenantID, incidentKey, episodeID, cardID string, now time.Time) (*Incident, error) {
	if tx == nil {
		return nil, fmt.Errorf("ril incidents: transaction required")
	}
	tenantID, incidentKey = strings.TrimSpace(tenantID), strings.TrimSpace(incidentKey)
	if tenantID == "" || incidentKey == "" {
		return nil, ErrInvalidIncident
	}
	existing, err := loadIncidentTx(ctx, tx, tenantID, incidentKey, true)
	if err != nil {
		return nil, err
	}
	updated, err := applyBindActionCard(existing, episodeID, cardID, now)
	if err != nil {
		return nil, err
	}
	if err := upsertIncidentTx(ctx, tx, updated); err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *PostgresStore) Get(ctx context.Context, tenantID, incidentKey string) (*Incident, error) {
	incidentKey = strings.TrimSpace(incidentKey)
	if incidentKey == "" {
		return nil, ErrInvalidIncident
	}
	var out *Incident
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		inc, err := loadIncidentTx(ctx, tx, strings.TrimSpace(tenantID), incidentKey, false)
		if err != nil {
			return err
		}
		if inc == nil {
			return ErrIncidentNotFound
		}
		out = inc
		return nil
	})
	return out, err
}

func (s *PostgresStore) FindByActionCard(ctx context.Context, tenantID, cardID string) (*Incident, error) {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return nil, ErrInvalidIncident
	}
	var out *Incident
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var raw []byte
		err := tx.QueryRowContext(ctx, findByActionCardSQL, strings.TrimSpace(tenantID), cardID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncidentNotFound
		}
		if err != nil {
			return err
		}
		var inc Incident
		if err := json.Unmarshal(raw, &inc); err != nil {
			return err
		}
		out = &inc
		return nil
	})
	return out, err
}

func (s *PostgresStore) FindByServerService(ctx context.Context, tenantID, serverID, serviceID string) (*Incident, error) {
	serverID, serviceID = strings.TrimSpace(serverID), strings.TrimSpace(serviceID)
	if serverID == "" || serviceID == "" {
		return nil, ErrInvalidIncident
	}
	var out *Incident
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var raw []byte
		err := tx.QueryRowContext(ctx, findByServerServiceSQL, strings.TrimSpace(tenantID), serverID, serviceID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncidentNotFound
		}
		if err != nil {
			return err
		}
		var inc Incident
		if err := json.Unmarshal(raw, &inc); err != nil {
			return err
		}
		out = &inc
		return nil
	})
	return out, err
}

func (s *PostgresStore) ObserveFailure(ctx context.Context, obs FailureObservation) (ObserveResult, error) {
	var result ObserveResult
	err := s.withTenant(ctx, obs.TenantID, func(tx *sql.Tx) error {
		res, err := ObserveFailureTx(ctx, tx, obs)
		if err != nil {
			return err
		}
		result = res
		return nil
	})
	return result, err
}

func (s *PostgresStore) mutate(ctx context.Context, tenantID, incidentKey string, fn func(*Incident) (*Incident, error)) (*Incident, error) {
	return s.prove(ctx, tenantID, incidentKey, nil, fn)
}

// prove is mutate for a passed check. The proof locks what it reads before the
// case is locked, in the order in which a new inventory takes the same rows, and
// all of it stays locked until the case is written.
func (s *PostgresStore) prove(ctx context.Context, tenantID, incidentKey string, proof Proof, fn func(*Incident) (*Incident, error)) (*Incident, error) {
	incidentKey = strings.TrimSpace(incidentKey)
	if incidentKey == "" {
		return nil, ErrInvalidIncident
	}
	var out *Incident
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var holds func(*Incident) bool
		if proof != nil {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
				return err
			}
			var err error
			if holds, err = proof(ctx, tx); err != nil {
				return errors.Join(ErrProofLapsed, err)
			}
			if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout TO DEFAULT`); err != nil {
				return err
			}
		}
		existing, err := loadIncidentTx(ctx, tx, strings.TrimSpace(tenantID), incidentKey, true)
		if err != nil {
			return err
		}
		updated, err := fn(existing)
		if err != nil {
			return err
		}
		if holds != nil && !holds(existing) {
			return ErrProofLapsed
		}
		if existing.Active() && !updated.Active() {
			var now time.Time
			if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
				return err
			}
			fenceRestarts(existing, updated, now)
		}
		if err := upsertIncidentTx(ctx, tx, updated); err != nil {
			return err
		}
		out = updated
		return nil
	})
	return out, err
}

func (s *PostgresStore) BindActionCard(ctx context.Context, tenantID, incidentKey, episodeID, cardID string, now time.Time) (*Incident, error) {
	return s.mutate(ctx, tenantID, incidentKey, func(existing *Incident) (*Incident, error) {
		return applyBindActionCard(existing, episodeID, cardID, now)
	})
}

func (s *PostgresStore) MarkExecutionStarted(ctx context.Context, tenantID, incidentKey string, ref CardExecutionRef, startedAt time.Time) (*Incident, error) {
	return s.mutate(ctx, tenantID, incidentKey, func(existing *Incident) (*Incident, error) {
		return applyMarkExecutionStarted(existing, ref, startedAt)
	})
}

func (s *PostgresStore) RecordRestartReceipt(ctx context.Context, tenantID, incidentKey string, check FunctionalCheckUpdate) (*Incident, error) {
	return settleCheck(ctx, s.prove, tenantID, incidentKey, check, applyRestartReceipt)
}

func (s *PostgresStore) RecordLostReply(ctx context.Context, tenantID, incidentKey string, ref CardExecutionRef, reason string, observedAt time.Time) (*Incident, error) {
	return s.mutate(ctx, tenantID, incidentKey, func(existing *Incident) (*Incident, error) {
		return applyLostReply(existing, ref, reason, observedAt)
	})
}

func (s *PostgresStore) SettleReadback(ctx context.Context, tenantID, incidentKey string, outcome ReadbackOutcome, now time.Time) (*Incident, error) {
	return settleReadback(ctx, s.prove, tenantID, incidentKey, outcome, now)
}

func (s *PostgresStore) ApplyFunctionalCheck(ctx context.Context, tenantID, incidentKey string, update FunctionalCheckUpdate) (*Incident, error) {
	return settleCheck(ctx, s.prove, tenantID, incidentKey, update, applyFunctionalCheck)
}

func (s *PostgresStore) ResolveSelfRecovery(ctx context.Context, tenantID, incidentKey string, check SelfRecoveryCheck) (*Incident, error) {
	return resolveSelfRecovery(ctx, s.prove, tenantID, incidentKey, check)
}

func (s *PostgresStore) RecordEffectStart(ctx context.Context, tenantID, incidentKey string, start EffectStart) (*Incident, error) {
	return s.mutate(ctx, tenantID, incidentKey, func(existing *Incident) (*Incident, error) {
		return applyEffectStart(existing, start)
	})
}

func (s *PostgresStore) MarkEscalationPending(ctx context.Context, tenantID, incidentKey string, update EscalationPendingUpdate) (*Incident, error) {
	return s.mutate(ctx, tenantID, incidentKey, func(existing *Incident) (*Incident, error) {
		return applyMarkEscalationPending(existing, update)
	})
}

func (s *PostgresStore) RecordEscalationDispatched(ctx context.Context, tenantID, incidentKey string, update EscalationDispatchedUpdate) (*Incident, error) {
	return s.mutate(ctx, tenantID, incidentKey, func(existing *Incident) (*Incident, error) {
		return applyRecordEscalationDispatched(existing, update)
	})
}

var _ Store = (*PostgresStore)(nil)
