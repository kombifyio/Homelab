package guardfacts

import "time"

func evaluateRecoverable(in Input, now time.Time) Fact {
	rec := in.Recovery
	settingsRefused := in.SettingsRefused || (rec != nil && rec.Backup != nil && SettingsRefusedReason(rec.Backup.ReasonCode))
	if rec == nil || (rec.Backup == nil && rec.RestoreDrill == nil) {
		if settingsRefused {
			return makeFact(FactRecoverable, StateAttention, msg("guard.fact.recoverable.settingsRefused", nil),
				withDetails([]Message{msg("guard.fact.recoverable.notReported", nil)}),
				withNext(msg("guard.fact.recoverable.settingsRefusedNext", nil)))
		}
		return makeFact(FactRecoverable, StateUnknown, msg("guard.fact.recoverable.notReported", nil),
			withNext(msg("guard.fact.recoverable.notReportedNext", nil)))
	}
	backupState, backupDetail, backupObs, backupExp := evaluateBackupHalf(rec.Backup, now)
	drillState, drillDetail, drillObs, drillExp := evaluateDrillHalf(rec.RestoreDrill, now)
	details := []Message{backupDetail, drillDetail}

	state := StateUnknown
	switch {
	case backupState == StateAttention || drillState == StateAttention:
		state = StateAttention
	case backupState == StateOK && drillState == StateOK:
		state = StateOK
	}
	obs := earliestTime(backupObs, drillObs)
	exp := earliestTime(backupExp, drillExp)
	if state != StateOK && settingsRefused {
		return makeFact(FactRecoverable, StateAttention, msg("guard.fact.recoverable.settingsRefused", nil),
			withObserved(obs), withExpires(exp), withDetails(details),
			withNext(msg("guard.fact.recoverable.settingsRefusedNext", nil)))
	}
	switch state {
	case StateOK:
		return makeFact(FactRecoverable, StateOK, msg("guard.fact.recoverable.ok", nil),
			withObserved(obs), withExpires(exp), withDetails(details))
	case StateAttention:
		return makeFact(FactRecoverable, StateAttention, msg("guard.fact.recoverable.attention", nil),
			withObserved(obs), withExpires(exp), withDetails(details),
			withNext(msg("guard.fact.recoverable.attentionNext", nil)))
	default:
		return makeFact(FactRecoverable, StateUnknown, msg("guard.fact.recoverable.unknown", nil),
			withObserved(obs), withExpires(exp), withDetails(details),
			withNext(msg("guard.fact.recoverable.unknownNext", nil)))
	}
}

func evaluateBackupHalf(backup *BackupInput, now time.Time) (FactState, Message, *time.Time, *time.Time) {
	if backup == nil {
		return StateUnknown, msg("guard.fact.recoverable.backupUnknown", nil), nil, nil
	}
	snapAt := utcPtr(backup.LastSnapshotAt)
	policyDur, hasPolicy := ParsePolicyAge(backup.PolicyMaxAge)
	var exp *time.Time
	if snapAt != nil && hasPolicy {
		t := snapAt.Add(policyDur)
		exp = &t
	}
	agedOut := hasPolicy && snapAt != nil && now.Sub(*snapAt) > policyDur
	state := normalized(backup.State)
	if state == "stale" || (state == "fresh" && agedOut) {
		return StateAttention, msg("guard.fact.recoverable.backupStale", nil), snapAt, exp
	}
	if state == "fresh" && snapAt != nil {
		return StateOK, msg("guard.fact.recoverable.backupFresh", nil), snapAt, exp
	}
	return StateUnknown, msg("guard.fact.recoverable.backupUnknown", nil), snapAt, exp
}

func evaluateDrillHalf(drill *RestoreDrillInput, now time.Time) (FactState, Message, *time.Time, *time.Time) {
	if drill == nil {
		return StateUnknown, msg("guard.fact.recoverable.drillUnknown", nil), nil, nil
	}
	verifiedAt := utcPtr(drill.VerifiedAt)
	policyDur, hasPolicy := ParsePolicyAge(drill.PolicyMaxAge)
	var exp *time.Time
	if verifiedAt != nil && hasPolicy {
		t := verifiedAt.Add(policyDur)
		exp = &t
	}
	agedOut := hasPolicy && verifiedAt != nil && now.Sub(*verifiedAt) > policyDur
	state := normalized(drill.State)
	if state == "stale" || (state == "verified" && agedOut) {
		return StateAttention, msg("guard.fact.recoverable.drillStale", nil), verifiedAt, exp
	}
	if state == "verified" && verifiedAt != nil {
		return StateOK, msg("guard.fact.recoverable.drillVerified", nil), verifiedAt, exp
	}
	return StateUnknown, msg("guard.fact.recoverable.drillUnknown", nil), verifiedAt, exp
}
