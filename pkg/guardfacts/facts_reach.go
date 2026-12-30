package guardfacts

import (
	"strings"
	"time"
)

var reachReasonMessageIDs = map[string]string{
	"guard_key_not_bound":       "guard.reach.reason.guard_key_not_bound",
	"connect_tenant_unmappable": "guard.reach.reason.connect_tenant_unmappable",
	"host_proof_pending":        "guard.reach.reason.host_proof_pending",
	"host_proof_rejected":       "guard.reach.reason.host_proof_rejected",
	"kombify_me_unavailable":    "guard.reach.reason.kombify_me_unavailable",
	"kombify_me_denied":         "guard.reach.reason.kombify_me_denied",
	"connect_unavailable":       "guard.reach.reason.connect_unavailable",
	"connect_not_enabled":       "guard.reach.reason.connect_not_enabled",
	"connect_denied":            "guard.reach.reason.connect_denied",
	"reach_layout_unsupported":  "guard.reach.reason.reach_layout_unsupported",
	"revocation_incomplete":     "guard.reach.reason.revocation_incomplete",
	"identity_unresolved":       "guard.reach.reason.identity_unresolved",
}

func evaluateReachable(in Input, now time.Time) Fact {
	reach := in.Reach
	if reach == nil {
		if addr := strings.TrimSpace(in.HomeOpenAt); addr != "" {
			return homeOpenFact(addr, nil, nil)
		}
		if in.HomeWithoutAddress {
			return makeFact(FactReachable, StateOK, msg("guard.fact.reachable.notEnabled", nil))
		}
		return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.notReported", nil),
			withNext(msg("guard.fact.reachable.notReportedNext", nil)))
	}
	obs := utcPtr(reach.UpdatedAt)
	var exp *time.Time
	if obs != nil {
		t := obs.Add(ReachMaxAge)
		exp = &t
	}
	var details []Message
	if reach.KombifyMe != nil && strings.TrimSpace(reach.KombifyMe.Address) != "" {
		details = append(details, msg("guard.fact.reachable.address", map[string]any{"address": strings.TrimSpace(reach.KombifyMe.Address)}))
	}
	code := primaryReachReasonCode(reach)
	reasonDetails := reasonCodeDetail(code)
	reasonNext := reachNextMessage(code)
	allDetails := append(append([]Message(nil), details...), reasonDetails...)

	switch normalized(reach.State) {
	case "ready":
		return evaluateReachReady(reach, obs, exp, details, now)
	case "failed":
		return makeFact(FactReachable, StateAttention, msg("guard.fact.reachable.failed", nil),
			withObserved(obs), withDetails(allDetails), withNext(fallbackMsg(reasonNext, msg("guard.fact.reachable.failedNext", nil))))
	case "revoked":
		return makeFact(FactReachable, StateAttention, msg("guard.fact.reachable.revoked", nil),
			withObserved(obs), withDetails(allDetails), withNext(msg("guard.fact.reachable.revokedNext", nil)))
	case "not_enabled":
		return evaluateReachNotEnabled(in, reach, obs, exp, allDetails, reasonNext, now)
	case "pending":
		return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.pending", nil),
			withObserved(obs), withDetails(allDetails), withNext(fallbackMsg(reasonNext, msg("guard.fact.reachable.pendingNext", nil))))
	default:
		return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.notEnrolled", nil),
			withObserved(obs), withDetails(details), withNext(msg("guard.fact.reachable.notReportedNext", nil)))
	}
}

func evaluateReachReady(reach *ReachInput, obs, exp *time.Time, details []Message, now time.Time) Fact {
	if freshnessOf(obs, ReachMaxAge, now, nil) != freshnessFresh {
		return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.stale", nil),
			withObserved(obs), withExpires(exp), withDetails(details), withNext(msg("guard.fact.reachable.pendingNext", nil)))
	}
	if reach.Relay != nil {
		switch normalized(reach.Relay.State) {
		case "denied", "stopped":
			d := append(append([]Message(nil), details...), reasonCodeDetail(reach.Relay.ReasonCode)...)
			return makeFact(FactReachable, StateAttention, msg("guard.fact.reachable.relayDown", nil),
				withObserved(obs), withDetails(d), withNext(msg("guard.fact.reachable.relayDownNext", nil)))
		case "connecting":
			return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.relayConnecting", nil),
				withObserved(obs), withDetails(details), withNext(msg("guard.fact.reachable.pendingNext", nil)))
		}
	}
	return makeFact(FactReachable, StateOK, msg("guard.fact.reachable.ok", nil),
		withObserved(obs), withExpires(exp), withDetails(details))
}

func evaluateReachNotEnabled(in Input, reach *ReachInput, obs, exp *time.Time, allDetails []Message, reasonNext *Message, now time.Time) Fact {
	connectApplicable := reach.Connect != nil && normalized(reach.Connect.Applicability) == "applicable"
	if connectApplicable && normalized(reach.Connect.State) != "registered" {
		if normalized(reach.Connect.State) == "failed" {
			return makeFact(FactReachable, StateAttention, msg("guard.fact.reachable.failed", nil),
				withObserved(obs), withDetails(allDetails), withNext(fallbackMsg(reasonNext, msg("guard.fact.reachable.failedNext", nil))))
		}
		return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.pending", nil),
			withObserved(obs), withDetails(allDetails), withNext(fallbackMsg(reasonNext, msg("guard.fact.reachable.pendingNext", nil))))
	}
	// Observed reach state (any timestamped evidence or applicable Connect governance)
	// must be fresh and non-future-skewed before reporting ok (GUARD-RELIABILITY-SECURITY-TARGET.md §5.1).
	// Only policy-only local-only mode (Connect not applicable and no timestamped observation) passes without obs.
	if obs != nil || connectApplicable {
		if freshnessOf(obs, ReachMaxAge, now, nil) != freshnessFresh {
			return makeFact(FactReachable, StateUnknown, msg("guard.fact.reachable.stale", nil),
				withObserved(obs), withExpires(exp), withDetails(allDetails), withNext(msg("guard.fact.reachable.pendingNext", nil)))
		}
	}
	if addr := strings.TrimSpace(in.HomeOpenAt); addr != "" {
		return homeOpenFact(addr, obs, exp)
	}
	return makeFact(FactReachable, StateOK, msg("guard.fact.reachable.notEnabled", nil),
		withObserved(obs), withExpires(exp), withNext(msg("guard.fact.reachable.notEnabledNext", nil)))
}

func homeOpenFact(address string, obs, exp *time.Time) Fact {
	return makeFact(FactReachable, StateOK, msg("guard.fact.reachable.homeOpen", nil),
		withObserved(obs), withExpires(exp),
		withDetails([]Message{msg("guard.fact.reachable.address", map[string]any{"address": address})}))
}

func primaryReachReasonCode(reach *ReachInput) string {
	for _, target := range []*ReachTargetInput{reach.KombifyMe, reach.Connect} {
		if target == nil {
			continue
		}
		st := normalized(target.State)
		if (st == "failed" || st == "revoked") && strings.TrimSpace(target.ReasonCode) != "" {
			return strings.TrimSpace(target.ReasonCode)
		}
	}
	for _, candidate := range []string{targetReason(reach.KombifyMe), targetReason(reach.Connect), relayReason(reach.Relay)} {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

func targetReason(t *ReachTargetInput) string {
	if t == nil {
		return ""
	}
	return strings.TrimSpace(t.ReasonCode)
}

func relayReason(r *RelayInput) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.ReasonCode)
}

func reachNextMessage(code string) *Message {
	if id, ok := reachReasonMessageIDs[code]; ok {
		m := msg(id, nil)
		return &m
	}
	return nil
}

func fallbackMsg(preferred *Message, fallback Message) Message {
	if preferred != nil {
		return *preferred
	}
	return fallback
}
