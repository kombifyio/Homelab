package guardfacts

import (
	"strings"
	"time"
)

var (
	updateOKStates = map[string]bool{
		"current": true, "up_to_date": true, "committed": true, "update_committed": true, "ok": true,
	}
	updateProblemStates = map[string]bool{
		"outdated": true, "below_minimum": true, "unsigned": true, "failed": true,
		"denied": true, "update_denied": true, "update_rolled_back": true, "rolled_back": true,
		"layout_rolled_back": true, "recovery-needed": true, "recovery_needed": true,
	}
	updatePendingStates = map[string]bool{
		"update_staged": true, "update_trial": true, "staged": true, "trial": true,
	}
)

type updateHalf struct {
	state   FactState
	reduced bool
	reason  Message
	next    *Message
}

func evaluateGuardUpdateHalf(in Input) updateHalf {
	var guard *GuardUpdateInput
	if in.Updates != nil {
		guard = in.Updates.Guard
	}
	posture := in.Posture
	postureState := ""
	if posture != nil {
		postureState = normalized(posture.UpdateState)
	}
	version := "—"
	if guard != nil && strings.TrimSpace(guard.Version) != "" {
		version = strings.TrimSpace(guard.Version)
	} else if posture != nil && strings.TrimSpace(posture.UpdateVersion) != "" {
		version = strings.TrimSpace(posture.UpdateVersion)
	}
	if guard != nil && normalized(guard.State) == "reinstall_required" {
		n := msg("guard.fact.updated.reinstallRequiredNext", nil)
		return updateHalf{state: StateAttention, reason: msg("guard.fact.updated.reinstallRequired", map[string]any{"version": version}), next: &n}
	}
	if updateProblemStates[postureState] {
		n := msg("guard.fact.updated.guardProblemNext", nil)
		return updateHalf{state: StateAttention, reason: msg("guard.fact.updated.guardProblem", map[string]any{"state": postureState, "version": version}), next: &n}
	}
	if updatePendingStates[postureState] {
		id := "guard.fact.updated.guardInProgress"
		if posture != nil && posture.UpdateReason == "waits_for_running_job" {
			id = "guard.fact.updated.guardWaiting"
		}
		return updateHalf{state: StateUnknown, reason: msg(id, nil)}
	}
	if guard == nil {
		n := msg("guard.fact.updated.unknownNext", nil)
		return updateHalf{state: StateUnknown, reason: msg("guard.fact.updated.guardUnknown", nil), next: &n}
	}
	state := normalized(guard.State)
	if state == "unknown" && strings.TrimSpace(guard.Version) == "" && !guard.Signed {
		n := msg("guard.fact.updated.unknownNext", nil)
		return updateHalf{state: StateUnknown, reason: msg("guard.fact.updated.guardUnknown", nil), next: &n}
	}
	if !guard.Signed {
		n := msg("guard.fact.updated.guardProblemNext", nil)
		reduced := posture != nil && normalized(posture.Mode) == "legacy_root"
		return updateHalf{state: StateAttention, reduced: reduced, reason: msg("guard.fact.updated.guardUnsigned", nil), next: &n}
	}
	if updateProblemStates[state] {
		n := msg("guard.fact.updated.guardProblemNext", nil)
		return updateHalf{state: StateAttention, reason: msg("guard.fact.updated.guardProblem", map[string]any{"state": state, "version": version}), next: &n}
	}
	if updateOKStates[state] {
		return updateHalf{state: StateOK, reason: msg("guard.fact.updated.guardOk", map[string]any{"version": version})}
	}
	n := msg("guard.fact.updated.unknownNext", nil)
	return updateHalf{state: StateUnknown, reason: msg("guard.fact.updated.guardUnknown", nil), next: &n}
}

func evaluateOSUpdateHalf(in Input) updateHalf {
	if in.Updates == nil || in.Updates.OS == nil {
		n := msg("guard.fact.updated.unknownNext", nil)
		return updateHalf{state: StateUnknown, reason: msg("guard.fact.updated.osUnknown", nil), next: &n}
	}
	os := in.Updates.OS
	if os.PendingSecurityUpdates != nil && *os.PendingSecurityUpdates > 0 {
		n := msg("guard.fact.updated.osPendingNext", nil)
		return updateHalf{
			state:  StateAttention,
			reason: msg("guard.fact.updated.osPending", map[string]any{"count": *os.PendingSecurityUpdates}),
			next:   &n,
		}
	}
	if os.RebootRequired != nil && *os.RebootRequired {
		n := msg("guard.fact.updated.osRebootNext", nil)
		return updateHalf{state: StateAttention, reason: msg("guard.fact.updated.osReboot", nil), next: &n}
	}
	if os.PendingSecurityUpdates != nil && *os.PendingSecurityUpdates == 0 && os.RebootRequired != nil && !*os.RebootRequired {
		return updateHalf{state: StateOK, reason: msg("guard.fact.updated.osOk", nil)}
	}
	n := msg("guard.fact.updated.unknownNext", nil)
	return updateHalf{state: StateUnknown, reason: msg("guard.fact.updated.osUnknown", nil), next: &n}
}

func evaluateUpdated(in Input, now time.Time) Fact {
	fresh, obs, hbExp := heartbeatFreshness(in, now)
	guardHalf := evaluateGuardUpdateHalf(in)
	osHalf := evaluateOSUpdateHalf(in)
	details := []Message{guardHalf.reason, osHalf.reason}
	if in.Updates != nil && in.Updates.OS != nil && in.Updates.OS.LastUnattendedRun != nil && !in.Updates.OS.LastUnattendedRun.IsZero() {
		details = append(details, msg("guard.fact.updated.lastRun", map[string]any{"at": in.Updates.OS.LastUnattendedRun.UTC().Format(time.RFC3339)}))
	}
	worst := StateUnknown
	switch {
	case guardHalf.state == StateAttention || osHalf.state == StateAttention:
		worst = StateAttention
	case guardHalf.state == StateOK && osHalf.state == StateOK:
		worst = StateOK
	}
	stale := fresh != freshnessFresh
	state := worst
	if worst == StateOK && stale {
		state = StateUnknown
	}
	var lead Message
	switch state {
	case StateOK:
		lead = msg("guard.fact.updated.ok", nil)
	case StateAttention:
		lead = msg("guard.fact.updated.attention", nil)
	default:
		if worst == StateOK && stale {
			lead = msg("guard.fact.updated.stale", nil)
		} else {
			lead = msg("guard.fact.updated.unknown", nil)
		}
	}
	var next *Message
	if guardHalf.state != StateOK && guardHalf.next != nil {
		next = guardHalf.next
	} else if osHalf.state != StateOK && osHalf.next != nil {
		next = osHalf.next
	}
	exp := hbExp
	if in.Security != nil && in.Security.ExpiresAt != nil && !in.Security.ExpiresAt.IsZero() {
		secExp := in.Security.ExpiresAt.UTC()
		exp = earliestTime(hbExp, &secExp)
	}
	opts := []factOption{withObserved(obs), withExpires(exp), withDetails(details)}
	if guardHalf.reduced {
		opts = append(opts, withReduced())
	}
	if next != nil {
		opts = append(opts, withNext(*next))
	}
	return makeFact(FactUpdated, state, lead, opts...)
}
