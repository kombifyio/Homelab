package actions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// What a server found out about a change whose card had ended without knowing.
const (
	// GuardOutcomeOpen: not known yet; the server takes no other change until it is.
	GuardOutcomeOpen = "open"
	// GuardOutcomeApplied: the change took effect.
	GuardOutcomeApplied = "applied"
	// GuardOutcomeNotApplied: the wanted state was not reached, or the change
	// never started.
	GuardOutcomeNotApplied = "not_applied"
	// GuardOutcomeFailed: the server's own late answer says the change failed.
	GuardOutcomeFailed = "failed"
	// GuardOutcomeUnverified: the owner released the server without knowing.
	GuardOutcomeUnverified = "unverified"
)

// GuardOutcome is the server's later answer about one ended card. It is read
// from the card's own command on every read and never stored on the card: the
// evidence stays what it was when the card ended.
type GuardOutcome struct {
	State string `json:"state"`
	// Reason is what the server saw at the service, when it settled the outcome
	// by looking.
	Reason string `json:"reason,omitempty"`
	// SettledBy is "server" or "owner".
	SettledBy string     `json:"settled_by,omitempty"`
	SettledAt *time.Time `json:"settled_at,omitempty"`
}

// GuardOutcomeReader reads the later answer about a card; nil when the card
// ended knowing its outcome or changes nothing.
type GuardOutcomeReader interface {
	GuardOutcome(ctx context.Context, card *GovernedCard) (*GuardOutcome, error)
}

// observedReasons are the reasons a Guard gives after it looked at the service
// (httpguard.ServiceObserved*). No other text of the node leaves here.
var observedReasons = []string{"service_observed_running", "service_observed_stopped", "service_observed_started_again", "service_observed_not_restarted"}

// GuardOutcome implements GuardOutcomeReader.
func (s *PostgresAuthority) GuardOutcome(ctx context.Context, card *GovernedCard) (*GuardOutcome, error) {
	if card == nil || card.Status != string(StatusFailed) || card.ExecutionID == "" || card.CompletedAt == nil ||
		(card.Evidence != nil && card.Evidence.Verification.RuntimeStateObserved) {
		return nil, nil
	}
	if profile, ok := primitives.For(card.Template.Primitive); !ok || !profile.Mutation {
		return nil, nil
	}
	var state, message string
	var succeeded, wasUnknown bool
	var settledAt sql.NullTime
	err := s.withTenant(ctx, card.TenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT CASE WHEN command.state='queued' AND command.expires_at<=clock_timestamp() THEN 'failed' ELSE command.state END,
			       COALESCE(command.error,''), COALESCE(command.result_json->>'success','false')='true', command.completed_at,
			       EXISTS (SELECT 1 FROM typed_agent_command_revisions revision
			         WHERE revision.tenant_id=command.tenant_id AND revision.command_id=command.command_id AND revision.state='outcome_unknown')
			FROM typed_agent_commands command
			JOIN servers server ON server.tenant_id=command.tenant_id AND server.worker_id=command.agent_id
			WHERE command.tenant_id=$1 AND command.command_id=$2 AND command.command_family='stackkit'
			  AND server.id=$3 AND server.owner_subject_id=$4`, card.TenantID, card.ExecutionID, card.ServerID, card.OwnerSubjectID).
			Scan(&state, &message, &succeeded, &settledAt, &wasUnknown)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if state != "completed" && state != "failed" {
		return &GuardOutcome{State: GuardOutcomeOpen}, nil
	}
	outcome := settledGuardOutcome(state, message, succeeded)
	if answered := state == "completed" || strings.HasPrefix(message, "guard_rejected: "); answered && !wasUnknown &&
		settledAt.Valid && !settledAt.Time.After(*card.CompletedAt) {
		// The server's own answer was there when the card ended, so the evidence
		// has it. A settled outcome never is evidence, however early it came.
		return nil, nil
	}
	if outcome != nil && settledAt.Valid {
		at := settledAt.Time.UTC()
		outcome.SettledAt = &at
	}
	return outcome, nil
}

// settledGuardOutcome reads the stored end of a command (agentcontrol).
func settledGuardOutcome(state, message string, succeeded bool) *GuardOutcome {
	outcome := &GuardOutcome{SettledBy: "server"}
	kind, reason, _ := strings.Cut(message, ": ")
	reason, _, _ = strings.Cut(reason, ";")
	if slices.Contains(observedReasons, reason) {
		outcome.Reason = reason
	}
	switch {
	case state == "completed" && succeeded, kind == "outcome_resolved_observed_converged":
		outcome.State = GuardOutcomeApplied
	case state == "completed":
		outcome.State = GuardOutcomeFailed
	case kind == "outcome_resolved_not_applied", kind == "authority_expired_before_start", kind == "guard_rejected":
		outcome.State = GuardOutcomeNotApplied
	case kind == "outcome_resolved_operator_verified_applied":
		outcome.State, outcome.SettledBy = GuardOutcomeApplied, "owner"
	case kind == "outcome_resolved_operator_verified_not_applied":
		outcome.State, outcome.SettledBy = GuardOutcomeNotApplied, "owner"
	case kind == "outcome_accepted_unknown_by_operator":
		outcome.State, outcome.SettledBy = GuardOutcomeUnverified, "owner"
	default:
		return nil
	}
	return outcome
}

// Guidance says what the later answer means for the person. It replaces the
// guidance of the card's evidence, which knew less.
func (o *GuardOutcome) Guidance(card *GovernedCard) *UserGuidance {
	if o == nil {
		return nil
	}
	settled := "This was settled after the answer got lost. The action was not repeated."
	if o.SettledBy == "owner" {
		settled = "The owner confirmed it. The action was not repeated."
	}
	switch o.State {
	case GuardOutcomeOpen:
		return &UserGuidance{
			Title: "It is not known yet whether this took effect",
			Body:  "The connection to the server was lost during the action. The server checks the real state itself and makes no other change until that is clear. The action is not repeated.",
			NextSteps: []string{
				"Wait for the server to report; the result appears on this same action.",
				"If the server reports nothing for more than 30 minutes, the owner can settle this one outcome on the server.",
			},
		}
	case GuardOutcomeApplied:
		if card != nil && card.Template.Primitive.ID == restartServicePrimitive &&
			primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef) != "" &&
			card.FunctionalCheckStatus != functionalCheckPassed {
			return &UserGuidance{
				Title: "The restart took effect; awaiting functional check",
				Body:  settled + " The incident stays open until the read-only Home Assistant functional check passes.",
				NextSteps: []string{
					"Confirm the Home Assistant functional check passes before closing the incident.",
				},
			}
		}
		return &UserGuidance{Title: "The action took effect after all", Body: settled, NextSteps: []string{}}
	case GuardOutcomeNotApplied:
		next := []string{"Request the action again if it is still wanted."}
		if o.Reason == "service_observed_stopped" && strings.HasPrefix(card.Template.Primitive.ID, "restart-") {
			return &UserGuidance{Title: "The restart did not finish and the application is stopped", Body: settled, NextSteps: []string{"Start the application."}}
		}
		return &UserGuidance{Title: "The action did not take effect", Body: settled, NextSteps: next}
	case GuardOutcomeUnverified:
		return &UserGuidance{
			Title: "It was never verified whether this took effect", Body: "The owner released the server without a verified result.",
			NextSteps: []string{"Check the current state of the application before you change it again."},
		}
	default:
		return nil
	}
}
