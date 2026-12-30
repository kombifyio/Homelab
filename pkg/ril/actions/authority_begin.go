package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardreach"

	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// The card states and the primitive Begin treats specially.
const (
	cardAwaitingApproval    = "awaiting_approval"
	cardVerifying           = "verifying"
	restartServicePrimitive = "restart-service"
)

// beginDecision is what an executor-bound card obtained before its row is
// locked. It stays zero for every other card: approval is the marker that a
// Decision was made.
type beginDecision struct {
	issue           guardreach.RILAuthorityResult
	approval        *ApprovalRecord
	ownerGrant      *rilaction.GrantBinding
	heads           LifecycleAuthority
	checkConsent    bool
	consentSnapshot string
}

func (s *PostgresAuthority) Begin(ctx context.Context, input BeginExecution) (BeginResult, error) {
	if input.Now.Location() != time.UTC {
		return BeginResult{}, fmt.Errorf("ril actions: UTC clock required")
	}
	current, err := s.Get(ctx, input.TenantID, input.OwnerSubjectID, input.CardID)
	if err != nil {
		return BeginResult{}, err
	}
	out, err := s.beginCard(ctx, current, input)
	if !errors.Is(err, ErrInventoryRevisionStale) {
		return out, err
	}
	// The attempted Begin has rolled back. Persist only the refusal, then
	// let an identical request that already won the race resume normally.
	if retireErr := s.withTenant(ctx, input.TenantID, func(tx *sql.Tx) error {
		return retireStaleInventoryTx(ctx, tx, current, input.TraceID, time.Now().UTC())
	}); retireErr != nil {
		return BeginResult{}, retireErr
	}
	latest, getErr := s.Get(ctx, input.TenantID, input.OwnerSubjectID, input.CardID)
	if getErr != nil {
		return BeginResult{}, getErr
	}
	if beginAlreadyRan(latest.Status) {
		return s.beginCard(ctx, latest, input)
	}
	return BeginResult{}, err
}

func (s *PostgresAuthority) beginCard(ctx context.Context, current *GovernedCard, input BeginExecution) (BeginResult, error) {
	var err error
	currentProfile, currentExecutorBound := primitives.For(current.Template.Primitive)
	if primitives.IsExecutorBound(current.Template.Primitive.ID) && !currentExecutorBound {
		return BeginResult{}, ErrExecutionAdmission
	}
	var decision beginDecision
	if currentExecutorBound && current.Status == cardAwaitingApproval {
		if decision, err = s.decideBeforeBegin(ctx, current, input, currentProfile); err != nil {
			return BeginResult{}, err
		}
		input.Now = time.Now().UTC()
	}
	var out BeginResult
	err = s.withTenant(ctx, input.TenantID, func(tx *sql.Tx) error {
		var txErr error
		out, txErr = beginLockedCardTx(ctx, tx, current, currentProfile, decision, input)
		return txErr
	})
	return out, err
}

// decideBeforeBegin admits an executor-bound card again and asks for its one
// Decision, outside the transaction that later locks the card.
func (s *PostgresAuthority) decideBeforeBegin(ctx context.Context, current *GovernedCard, input BeginExecution, profile primitives.Profile) (beginDecision, error) {
	// The card's connector binding (when it has one) must carry this
	// primitive's grant scope before any Decision or lease is issued.
	if err := validateConnectorBinding(current, input); err != nil {
		return beginDecision{}, err
	}
	if err := validateNativeRestart(current, current, nil); err != nil {
		return beginDecision{}, err
	}
	// The inventory the Decision is asked for is the one it is admitted
	// with. A heartbeat in between changes neither.
	heads, err := s.lifecycleHeads(ctx, current, input)
	if err != nil {
		return beginDecision{}, err
	}
	if err := current.checkInventoryRevision(heads.InventoryRevision); err != nil {
		return beginDecision{}, err
	}
	var consentSnapshot string
	checkConsent := cardNamesContainer(current.Template)
	if checkConsent {
		if err = s.withTenant(ctx, input.TenantID, func(tx *sql.Tx) error {
			var snapErr error
			consentSnapshot, snapErr = readServerConsentSnapshotTx(ctx, tx, input.TenantID, current.ServerID, "")
			return snapErr
		}); err != nil {
			return beginDecision{}, err
		}
	}
	if err = s.readmitForDecision(ctx, current, input, profile); err != nil {
		return beginDecision{}, err
	}
	decision, err := s.issueBeginDecision(ctx, current, input, profile)
	if err != nil {
		return beginDecision{}, err
	}
	decision.heads = heads
	decision.checkConsent = checkConsent
	decision.consentSnapshot = consentSnapshot
	return decision, nil
}

func cardNamesContainer(template ActionTemplate) bool {
	return primitives.InputValue(template.Inputs, primitives.InputApplicationRef) != "" ||
		primitives.InputValue(template.Inputs, primitives.InputHostContainerRef) != ""
}

// readServerConsentSnapshotTx captures each service's management state and
// adoption consent document on serverID. Routine Guard heartbeats leave both
// fields unchanged, while narrowing consent, releasing or re-adopting changes
// them immediately.
func readServerConsentSnapshotTx(ctx context.Context, tx *sql.Tx, tenantID, serverID, locking string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, management_state, COALESCE(metadata_json->'application_consent', 'null'::jsonb)::text
		FROM services
		WHERE tenant_id=$1 AND server_id=$2
		ORDER BY id`+locking, tenantID, serverID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	parts := []string{}
	for rows.Next() {
		var id, state, consent string
		if err := rows.Scan(&id, &state, &consent); err != nil {
			return "", err
		}
		parts = append(parts, id+"\x00"+state+"\x00"+consent)
	}
	return strings.Join(parts, "\n"), rows.Err()
}

// readmitForDecision admits fresh inventory and the exact release capability
// again before the card's one Decision is filed.
func (s *PostgresAuthority) readmitForDecision(ctx context.Context, current *GovernedCard, input BeginExecution, profile primitives.Profile) error {
	hash, err := s.admitExecutorBound(ctx, ExecutorBoundTarget{
		CardID: input.CardID, PreparedAt: current.CreatedAt, TenantID: input.TenantID, OwnerSubjectID: input.OwnerSubjectID,
		ServerID: current.ServerID, Template: current.Template, Profile: profile,
		ManagedRestart: profile.ID == restartServicePrimitive && IsManagedRestart(input.CardID),
	})
	if err != nil {
		return err
	}
	if hash != current.Template.Primitive.ContractHash {
		return fmt.Errorf("%w: release capability or primitive changed", ErrExecutionAdmission)
	}
	if IsManagedRestart(input.CardID) {
		return s.checkManagedDecision(ctx, current, input)
	}
	return nil
}

// issueBeginDecision records the Owner's own Decision on a self-hosted
// Homelab, and asks the Gateway everywhere else.
func (s *PostgresAuthority) issueBeginDecision(ctx context.Context, current *GovernedCard, input BeginExecution, profile primitives.Profile) (beginDecision, error) {
	var decision beginDecision
	var err error
	if s.ownerDecidesCard(current, input) {
		var effect json.RawMessage
		effect, decision.approval, decision.ownerGrant, err = s.recordOwnerDecision(ctx, current, input, profile)
		if errors.Is(err, ErrCardConflict) {
			return beginDecision{}, err
		}
		if err != nil {
			return beginDecision{}, RefuseAdmission(fmt.Errorf("owner decision unavailable: %w", err))
		}
		decision.issue.Effect = effect
		return decision, nil
	}
	if decision.issue, decision.approval, err = prepareAndIssueDecision(ctx, s.decisionGateway, input, profile); err != nil {
		return beginDecision{}, gatewayDecisionRefusal(err)
	}
	return decision, nil
}

// gatewayDecisionRefusal maps a failed Gateway Decision to the refusal the
// caller sees.
func gatewayDecisionRefusal(err error) error {
	var denial *guardreach.GatewayError
	if errors.As(err, &denial) && denial.Status == 403 && denial.ReasonCode == "ril_decision_not_allowed" {
		return ErrApprovalRequired
	}
	if errors.As(err, &denial) && denial.Status == 409 {
		if denial.ReasonCode == "ril_escalation_ack_required" {
			return ErrRetryInterlocked
		}
		return ErrCardConflict
	}
	if denial != nil && denial.Retryable {
		return fmt.Errorf("%w: gateway decision unavailable: %w", ErrAdmissionUnavailable, err)
	}
	return RefuseAdmission(fmt.Errorf("gateway decision unavailable: %w", err))
}
