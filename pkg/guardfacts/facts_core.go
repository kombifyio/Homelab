package guardfacts

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardcompat"
)

func evaluateBound(in Input, now time.Time) Fact {
	fresh, obs, exp := heartbeatFreshness(in, now)
	if in.Connection != nil && normalized(in.Connection.State) == "revoked" {
		return makeFact(FactBound, StateAttention, msg("guard.fact.bound.revoked", nil),
			withObserved(obs), withNext(msg("guard.fact.bound.revokedNext", nil)))
	}
	binding := normalized(in.IdentityBinding)
	if binding == "" {
		return makeFact(FactBound, StateUnknown, msg("guard.fact.bound.unknown", nil),
			withNext(msg("guard.fact.bound.unknownNext", nil)))
	}
	if fresh != freshnessFresh {
		return makeFact(FactBound, StateUnknown, msg("guard.fact.bound.stale", nil),
			withObserved(obs), withExpires(exp), withNext(msg("guard.fact.connected.reconnectNext", nil)))
	}
	switch binding {
	case "host_key", "key_bound":
		return makeFact(FactBound, StateOK, msg("guard.fact.bound.ok", nil),
			withObserved(obs), withExpires(exp))
	case "legacy_bearer":
		return makeFact(FactBound, StateAttention, msg("guard.fact.bound.legacy", nil),
			withObserved(obs), withExpires(exp), withReduced(), withNext(msg("guard.fact.bound.legacyNext", nil)))
	default:
		return makeFact(FactBound, StateUnknown, msg("guard.fact.bound.unknown", nil),
			withObserved(obs), withNext(msg("guard.fact.bound.unknownNext", nil)))
	}
}

func evaluateConnected(in Input, now time.Time) Fact {
	if in.Connection == nil {
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.unknown", nil),
			withNext(msg("guard.fact.connected.pendingNext", nil)))
	}
	fresh, obs, hbExp := heartbeatFreshness(in, now)
	details := reasonCodeDetail(in.Connection.ReasonCode)
	switch normalized(in.Connection.State) {
	case "connected":
		return evaluateConnectedActive(in.RoundTrip, fresh, obs, hbExp, details, now)
	case "degraded":
		return makeFact(FactConnected, StateAttention, msg("guard.fact.connected.degraded", nil),
			withObserved(obs), withDetails(details), withNext(msg("guard.fact.connected.reconnectNext", nil)))
	case "offline":
		return makeFact(FactConnected, StateAttention, msg("guard.fact.connected.offline", nil),
			withObserved(obs), withDetails(details), withNext(msg("guard.fact.connected.reconnectNext", nil)))
	case "revoked":
		return makeFact(FactConnected, StateAttention, msg("guard.fact.connected.revoked", nil),
			withObserved(obs), withDetails(details), withNext(msg("guard.fact.bound.revokedNext", nil)))
	case "stale":
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.stale", nil),
			withObserved(obs), withExpires(hbExp), withDetails(details), withNext(msg("guard.fact.connected.reconnectNext", nil)))
	case "pending", "connecting":
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.pending", nil),
			withObserved(obs), withDetails(details), withNext(msg("guard.fact.connected.pendingNext", nil)))
	default:
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.unknown", nil),
			withNext(msg("guard.fact.connected.pendingNext", nil)))
	}
}

func evaluateConnectedActive(rt *RoundTripInput, hbFresh freshness, obs, hbExp *time.Time, details []Message, now time.Time) Fact {
	if hbFresh != freshnessFresh {
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.stale", nil),
			withObserved(obs), withExpires(hbExp), withDetails(details), withNext(msg("guard.fact.connected.reconnectNext", nil)))
	}
	rtState := ""
	var rtAck *time.Time
	if rt != nil {
		rtState = normalized(rt.State)
		if rt.AcknowledgedAt != nil && !rt.AcknowledgedAt.IsZero() {
			t := rt.AcknowledgedAt.UTC()
			rtAck = &t
		}
	}
	chosenObs := obs
	if rtAck != nil {
		chosenObs = rtAck
	}
	switch rtState {
	case "verified":
		var rtExp *time.Time
		if rtAck != nil {
			t := rtAck.Add(guardcompat.CommandRoundTripFreshness)
			rtExp = &t
		}
		switch freshnessOf(rtAck, guardcompat.CommandRoundTripFreshness, now, nil) {
		case freshnessFresh:
			exp := earliestTime(hbExp, rtExp)
			return makeFact(FactConnected, StateOK, msg("guard.fact.connected.ok", nil),
				withObserved(rtAck), withExpires(exp), withDetails(details))
		case freshnessStale:
			return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.roundTripStale", nil),
				withObserved(chosenObs), withExpires(rtExp), withDetails(details), withNext(msg("guard.fact.connected.roundTripNext", nil)))
		default:
			return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.awaitingRoundTrip", nil),
				withObserved(obs), withDetails(details), withNext(msg("guard.fact.connected.roundTripNext", nil)))
		}
	case "stale", "superseded":
		var rtExp *time.Time
		if rtAck != nil {
			t := rtAck.Add(guardcompat.CommandRoundTripFreshness)
			rtExp = &t
		}
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.roundTripStale", nil),
			withObserved(chosenObs), withExpires(rtExp), withDetails(details), withNext(msg("guard.fact.connected.roundTripNext", nil)))
	default:
		return makeFact(FactConnected, StateUnknown, msg("guard.fact.connected.awaitingRoundTrip", nil),
			withObserved(obs), withDetails(details), withNext(msg("guard.fact.connected.roundTripNext", nil)))
	}
}

func evaluateOperations(in Input, now time.Time) Fact {
	ops := in.Operations
	fresh, obs, exp := heartbeatFreshness(in, now)
	if ops == nil {
		return makeFact(FactOperations, StateUnknown, msg("guard.fact.operations.unknown", nil),
			withNext(msg("guard.fact.operations.unknownNext", nil)))
	}
	if fresh != freshnessFresh {
		return makeFact(FactOperations, StateUnknown, msg("guard.fact.operations.stale", nil),
			withObserved(obs), withExpires(exp), withNext(msg("guard.fact.connected.reconnectNext", nil)))
	}
	if ops.UnresolvedOutcomeUnknown > 0 {
		return makeFact(FactOperations, StateAttention,
			msg("guard.fact.operations.unresolved", map[string]any{"count": ops.UnresolvedOutcomeUnknown}),
			withObserved(obs), withExpires(exp), withNext(msg("guard.fact.operations.unresolvedNext", nil)))
	}
	journal := strings.TrimSpace(ops.Journal)
	if journal == "" {
		return makeFact(FactOperations, StateAttention, msg("guard.fact.operations.legacy", nil),
			withObserved(obs), withExpires(exp), withReduced(), withNext(msg("guard.fact.operations.legacyNext", nil)))
	}
	if journal != "ok" || !ops.Durable {
		return makeFact(FactOperations, StateAttention, msg("guard.fact.operations.denied", nil),
			withObserved(obs), withExpires(exp), withDetails(reasonCodeDetail(ops.Reason)), withNext(msg("guard.fact.operations.deniedNext", nil)))
	}
	var details []Message
	if ops.UnackedResults > 0 {
		details = []Message{msg("guard.fact.operations.unacked", map[string]any{"count": ops.UnackedResults})}
	}
	return makeFact(FactOperations, StateOK, msg("guard.fact.operations.ok", nil),
		withObserved(obs), withExpires(exp), withDetails(details))
}

func evaluateConfiguration(in Input, now time.Time) Fact {
	sec := in.Security
	if sec == nil {
		return makeFact(FactConfiguration, StateUnknown, msg("guard.fact.configuration.notReported", nil),
			withNext(msg("guard.fact.configuration.notReportedNext", nil)))
	}
	var details []Message
	if bv := strings.TrimSpace(sec.BaselineVersion); bv != "" {
		details = append(details, msg("guard.fact.configuration.baseline", map[string]any{"version": bv}))
	}
	obs := utcPtr(sec.ObservedAt)
	exp := utcPtr(sec.ExpiresAt)
	if exp == nil && obs != nil {
		t := obs.Add(ObservationMaxAge)
		exp = &t
	}
	state := normalized(sec.State)
	if state == "unknown" || state == "" {
		details = append(details, reasonCodeDetail(sec.ReasonCode)...)
		return makeFact(FactConfiguration, StateUnknown, msg("guard.fact.configuration.unknown", nil),
			withObserved(obs), withExpires(exp), withDetails(details), withNext(msg("guard.fact.configuration.verifyNext", nil)))
	}
	if freshnessOf(obs, ObservationMaxAge, now, sec.ExpiresAt) != freshnessFresh {
		return makeFact(FactConfiguration, StateUnknown, msg("guard.fact.configuration.stale", nil),
			withObserved(obs), withExpires(exp), withDetails(details), withNext(msg("guard.fact.configuration.verifyNext", nil)))
	}
	switch state {
	case "drifted":
		drifted := 0
		for _, f := range sec.Findings {
			if normalized(f.State) == "drifted" {
				drifted++
			}
		}
		return makeFact(FactConfiguration, StateAttention,
			msg("guard.fact.configuration.drifted", map[string]any{"count": drifted}),
			withObserved(obs), withExpires(exp), withDetails(details), withNext(msg("guard.fact.configuration.driftedNext", nil)))
	case "exception_only":
		exceptions := 0
		for _, f := range sec.Findings {
			if f.HasException {
				exceptions++
			}
		}
		details = append(details, msg("guard.fact.configuration.exceptions", map[string]any{"count": exceptions}))
		return makeFact(FactConfiguration, StateOK, msg("guard.fact.configuration.okExceptions", nil),
			withObserved(obs), withExpires(exp), withDetails(details))
	case "compliant":
		return makeFact(FactConfiguration, StateOK, msg("guard.fact.configuration.ok", nil),
			withObserved(obs), withExpires(exp), withDetails(details))
	default:
		return makeFact(FactConfiguration, StateUnknown, msg("guard.fact.configuration.unknown", nil),
			withObserved(obs), withExpires(exp), withDetails(details), withNext(msg("guard.fact.configuration.verifyNext", nil)))
	}
}
