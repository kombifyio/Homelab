package incidents

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ErrProofLapsed: what a passed check was held against changed before the case
// could be closed, or could not be read again.
var ErrProofLapsed = errors.New("ril incidents: the proof of the functional check no longer holds")

// ReasonProofLapsed is the summary of a case that stays open for that reason.
const ReasonProofLapsed = "expected_effect_changed"

// EffectStart is the starting point of one case: what had last changed the parts
// of the expected effect when they were first read after the failure. It holds
// the marks Home Assistant gives each change, never a state or a value. Over a local
// read Home Assistant keeps them itself; then all three name the check begun there.
type EffectStart struct {
	// Case is the failure, episode and restart it was read for, see CaseMark.
	Case string `json:"case"`
	// Subject is the installation, target, consent and connection it was read for.
	Subject    string `json:"subject"`
	Trigger    string `json:"trigger"`
	Automation string `json:"automation"`
	Device     string `json:"device"`
	// At is a time of Home Assistant, not of this store.
	At time.Time `json:"at"`
}

// Covers reports whether the case still has the starting point for exactly this
// subject. A new failure, a new episode or a restart ends it.
func (s *EffectStart) Covers(inc *Incident, subject string) bool {
	return s != nil && inc.Active() && subject != "" && s.Subject == subject && s.Case == CaseMark(inc)
}

// CaseMark changes with every new failure, episode and restart of a case.
func CaseMark(inc *Incident) string {
	if inc == nil {
		return ""
	}
	restarted := ""
	if inc.RestartStartedAt != nil {
		restarted = inc.RestartStartedAt.UTC().Format(time.RFC3339Nano)
	}
	return strings.Join([]string{inc.IncidentKey, inc.EpisodeID, inc.ObservedAt.UTC().Format(time.RFC3339Nano), restarted, inc.LastExecutionID}, "|")
}

// Proof is asked again inside the transaction that closes a case, before the
// case itself is locked. It locks and reads what the check rests on and returns
// whether the locked case still matches. It must not leave the database.
type Proof func(ctx context.Context, tx *sql.Tx) (holds func(*Incident) bool, err error)

// Proof holds while current still names the subject of the starting point and
// the case still carries it.
func (s EffectStart) Proof(current func(ctx context.Context, tx *sql.Tx) (subject string, err error)) Proof {
	return func(ctx context.Context, tx *sql.Tx) (func(*Incident) bool, error) {
		subject, err := current(ctx, tx)
		if err != nil {
			return nil, err
		}
		return func(inc *Incident) bool {
			held := inc.EffectStart
			return held.Covers(inc, subject) && held.Trigger == s.Trigger && held.Automation == s.Automation && held.Device == s.Device && held.At.Equal(s.At)
		}, nil
	}
}

// applyEffectStart keeps the first starting point of a case. Reading again must
// not swallow an effect that came in between.
func applyEffectStart(existing *Incident, start EffectStart) (*Incident, error) {
	switch {
	case existing == nil:
		return nil, ErrIncidentNotFound
	case !existing.Active():
		return nil, ErrIncidentClosed
	case start.Trigger == "" || start.Automation == "" || start.Device == "" || start.At.IsZero():
		return nil, ErrInvalidIncident
	case !start.Covers(existing, start.Subject):
		return nil, ErrStaleEvidence
	}
	inc := existing.Clone()
	if !existing.EffectStart.Covers(existing, start.Subject) {
		inc.EffectStart = &start
	}
	return inc, nil
}

// proveFunc runs one transition of a store. With a proof it closes only while
// that holds, and answers ErrProofLapsed otherwise.
type proveFunc func(ctx context.Context, tenantID, incidentKey string, proof Proof, fn func(*Incident) (*Incident, error)) (*Incident, error)

// settleCheck records a functional check. One that passed counts only with a
// proof that still holds when the case is written; otherwise it is recorded as
// what it then is: a check that left the case open.
func settleCheck(ctx context.Context, prove proveFunc, tenantID, incidentKey string, check FunctionalCheckUpdate, apply func(*Incident, FunctionalCheckUpdate) (*Incident, error)) (*Incident, error) {
	run := func(proof Proof) (*Incident, error) {
		return prove(ctx, tenantID, incidentKey, proof, func(existing *Incident) (*Incident, error) { return apply(existing, check) })
	}
	if strings.TrimSpace(check.Status) != FunctionalCheckPassed {
		return run(nil)
	}
	settled, err := run(orUnproven(check.Proof))
	if !errors.Is(err, ErrProofLapsed) {
		return settled, err
	}
	check.Status, check.Summary = FunctionalCheckPending, ReasonProofLapsed
	return run(nil)
}

func settleReadback(ctx context.Context, prove proveFunc, tenantID, incidentKey string, outcome ReadbackOutcome, now time.Time) (*Incident, error) {
	run := func(proof Proof) (*Incident, error) {
		return prove(ctx, tenantID, incidentKey, proof, func(existing *Incident) (*Incident, error) { return applySettleReadback(existing, outcome, now) })
	}
	if strings.TrimSpace(outcome.FunctionalCheckStatus) != FunctionalCheckPassed {
		return run(nil)
	}
	settled, err := run(orUnproven(outcome.Proof))
	if !errors.Is(err, ErrProofLapsed) {
		return settled, err
	}
	outcome.FunctionalCheckStatus, outcome.Summary = FunctionalCheckPending, ReasonProofLapsed
	return run(nil)
}

func resolveSelfRecovery(ctx context.Context, prove proveFunc, tenantID, incidentKey string, check SelfRecoveryCheck) (*Incident, error) {
	return prove(ctx, tenantID, incidentKey, orUnproven(check.Proof), func(existing *Incident) (*Incident, error) {
		return applySelfRecovery(existing, check)
	})
}

func orUnproven(proof Proof) Proof {
	if proof != nil {
		return proof
	}
	return func(context.Context, *sql.Tx) (func(*Incident) bool, error) { return nil, ErrProofLapsed }
}
