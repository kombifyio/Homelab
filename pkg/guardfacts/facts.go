// Package guardfacts evaluates the seven canonical kombify Guard readiness
// facts and overall Guard readiness from persisted control-plane evidence
// (GUARD-RELIABILITY-SECURITY-TARGET.md §5.1).
//
// Invariants:
//   - A fact is "ok" only when positively evidenced by fresh evidence.
//   - Absent, malformed, future-skewed or expired evidence is "unknown".
//   - A heartbeat alone never makes Connected "ok"; it requires a persisted
//     authenticated command/result round trip verified under the current
//     identity within freshness bounds.
//   - Legacy credential, journal or privilege layouts report "attention" with
//     reduced=true rather than "ok".
//   - Overall "ready" is true only when all seven facts are "ok".
package guardfacts

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardcompat"
)

// FactKey identifies one of the seven canonical Guard readiness facts.
type FactKey string

const (
	FactBound         FactKey = "bound"
	FactConnected     FactKey = "connected"
	FactOperations    FactKey = "operations"
	FactConfiguration FactKey = "configuration"
	FactUpdated       FactKey = "updated"
	FactRecoverable   FactKey = "recoverable"
	FactReachable     FactKey = "reachable"
)

// OrderedFactKeys is the canonical display and evaluation order.
var OrderedFactKeys = []FactKey{
	FactBound,
	FactConnected,
	FactOperations,
	FactConfiguration,
	FactUpdated,
	FactRecoverable,
	FactReachable,
}

// FactState is the closed readiness verdict of one fact.
type FactState string

const (
	StateOK        FactState = "ok"
	StateAttention FactState = "attention"
	StateUnknown   FactState = "unknown"
)

// OverallState summarizes the seven facts.
type OverallState string

const (
	OverallReady      OverallState = "ready"
	OverallAttention  OverallState = "attention"
	OverallUnverified OverallState = "unverified"
)

// Freshness bounds when the evidence itself carries no explicit expires_at.
const (
	HeartbeatMaxAge   = guardcompat.OfflineAfter // 5 minutes
	ObservationMaxAge = 24 * time.Hour
	ReachMaxAge       = 24 * time.Hour
	futureClockMargin = 60 * time.Second
)

// Message is a structured localized message ID with optional template params.
type Message struct {
	ID     string         `json:"id"`
	Params map[string]any `json:"params,omitempty"`
}

// Fact is one evaluated Guard readiness fact served by the backend.
type Fact struct {
	Key        FactKey    `json:"key"`
	State      FactState  `json:"state"`
	Reduced    bool       `json:"reduced"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Reason     Message    `json:"reason"`
	Next       *Message   `json:"next,omitempty"`
	Details    []Message  `json:"details"`
}

// Assessment is the canonical 7-fact Guard readiness verdict served by the
// backend so clients render persisted truth directly without client-side
// derivation.
type Assessment struct {
	EvaluatedAt    time.Time    `json:"evaluated_at"`
	Facts          []Fact       `json:"facts"`
	OKCount        int          `json:"ok_count"`
	AttentionCount int          `json:"attention_count"`
	UnknownCount   int          `json:"unknown_count"`
	Ready          bool         `json:"ready"`
	Overall        OverallState `json:"overall"`
	Notices        []Message    `json:"notices"`
}

// SettingsRefusedReason reports whether a backup check stopped at a stored
// StackSpec that the server refuses.
func SettingsRefusedReason(reasonCode string) bool {
	switch strings.TrimSpace(reasonCode) {
	case "invalid_stackspec", "backup_retained_apply_unusable", "privileged_route_owner_decision_required":
		return true
	default:
		return false
	}
}

// Evaluate computes the canonical seven-fact Guard readiness assessment at now
// from persisted backend evidence.
func Evaluate(in Input, now time.Time) Assessment {
	now = now.UTC()
	facts := []Fact{
		evaluateBound(in, now),
		evaluateConnected(in, now),
		evaluateOperations(in, now),
		evaluateConfiguration(in, now),
		evaluateUpdated(in, now),
		evaluateRecoverable(in, now),
		evaluateReachable(in, now),
	}
	var okCount, attentionCount int
	for _, entry := range facts {
		switch entry.State {
		case StateOK:
			okCount++
		case StateAttention:
			attentionCount++
		}
	}
	unknownCount := len(facts) - okCount - attentionCount
	ready := okCount == len(OrderedFactKeys)
	overall := OverallUnverified
	if ready {
		overall = OverallReady
	} else if attentionCount > 0 {
		overall = OverallAttention
	}
	return Assessment{
		EvaluatedAt:    now,
		Facts:          facts,
		OKCount:        okCount,
		AttentionCount: attentionCount,
		UnknownCount:   unknownCount,
		Ready:          ready,
		Overall:        overall,
		Notices:        evaluateNotices(in.Posture),
	}
}

func evaluateNotices(posture *PostureInput) []Message {
	notices := []Message{}
	if posture == nil {
		return notices
	}
	switch normalized(posture.Mode) {
	case "legacy_root":
		notices = append(notices, msg("guard.notice.legacyRoot", nil))
	case "unavailable":
		notices = append(notices, msg("guard.notice.executorUnavailable", nil))
	}
	if posture.DenyMutations {
		notices = append(notices, msg("guard.notice.mutationsDenied", nil))
	}
	return notices
}
