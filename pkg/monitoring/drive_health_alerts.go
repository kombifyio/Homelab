package monitoring

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/google/uuid"
)

func openDriveAlert(alerts []DriveAlert, key string) *DriveAlert {
	for i := range alerts {
		if a := &alerts[i]; a.ResolvedAt == nil && a.key() == key {
			return a
		}
	}
	return nil
}

func (a *DriveAlert) key() string {
	if a.ConditionKey != "" {
		return a.ConditionKey
	}
	return a.Code
}

// endUnreported closes the stored warning about readings that never existed.
// Nothing came back, so nobody is told that it did.
func endUnreported(alerts []DriveAlert, key string, at time.Time) {
	if open := openDriveAlert(alerts, key); open != nil && open.Evidence[driveEvidenceLastReading] == "" {
		open.ResolvedAt, open.LastSeenAt = &at, at
	}
}

// notifies says whether an episode has a notice of its own. Drives go stale
// only together with their server, whose episode speaks for all of them.
func (a *DriveAlert) notifies() bool { return a.DriveID == "" || a.Code != driveCodeStale }

func condition(category, code, severity, message string, evidence map[string]string, step string) DriveAlert {
	return DriveAlert{Category: category, Code: code, Severity: severity, Message: message, Evidence: evidence, RecommendedStep: step}
}
func reconcileDriveAlerts(s *DriveServerState, driveID string, current map[string]DriveAlert, covered map[string]bool, at time.Time) []DriveAlert {
	alerts := &s.Alerts
	if driveID != "" {
		alerts = &findDrive(s, driveID).Alerts
	}
	if *alerts == nil {
		*alerts = []DriveAlert{}
	}
	var events []DriveAlert
	for i := range *alerts {
		a := &(*alerts)[i]
		if a.ResolvedAt != nil {
			continue
		}
		key := a.key()
		if c, ok := current[key]; ok {
			if c.Severity != a.Severity && severityRank(c.Severity) > severityRank(a.Severity) {
				a.Severity = c.Severity
				a.Evidence = c.Evidence
				a.Message = c.Message
				a.LastSeenAt = at
				events = append(events, *a)
			} else {
				a.Severity = c.Severity
				a.Message = c.Message
				a.RecommendedStep = c.RecommendedStep
				a.LastSeenAt = at
				a.Evidence = c.Evidence
			}
			delete(current, key)
		} else if covered[key] {
			resolved := at
			a.ResolvedAt = &resolved
			a.LastSeenAt = at
			if a.notifies() {
				events = append(events, *a)
			}
		}
	}
	keys := make([]string, 0, len(current))
	for code := range current {
		keys = append(keys, code)
	}
	sort.Strings(keys)
	for _, code := range keys {
		a := current[code]
		a.ID = uuid.NewString()
		a.TenantID = s.TenantID
		a.WorkerID = s.WorkerID
		a.ServerID = s.ServerID
		a.DriveID = driveID
		a.FirstSeenAt = at
		a.LastSeenAt = at
		*alerts = append(*alerts, a)
		if a.notifies() {
			events = append(events, a)
		}
	}
	return events
}

// driveNotification is the alert of one drive event. Its message is for people;
// the rule name, the exact evidence and the technical step stay machine-readable.
func driveNotification(a DriveAlert) Alert {
	evidence, _ := json.Marshal(a.Evidence)
	alert := Alert{
		RuleName: "DriveHealth:" + a.Code, Severity: a.Severity, FiredAt: a.FirstSeenAt, ResolvedAt: a.ResolvedAt,
		Labels: map[string]string{
			"tenant_id": a.TenantID, "server_id": a.ServerID, "drive_id": a.DriveID,
			"event_id": a.ID, "condition_id": a.ID, "agent_id": a.WorkerID, "worker_id": a.WorkerID,
			"device_path": a.Evidence[driveEvidencePath], "source": a.Evidence["source"], "observed_at": a.Evidence["observed_at"],
			"recommended_step": a.RecommendedStep, "category": a.Category, "evidence": string(evidence),
			alertLabelMessageID: driveNoticePrefix + driveNoticeKind(a), alertLabelDriveName: driveName(a.Evidence),
		},
	}
	if since := a.Evidence[driveEvidenceUnreachable]; since != "" {
		alert.Labels[driveEvidenceUnreachable] = since
	}
	if notice, ok := DriveNoticeFor(alert, ""); ok {
		alert.Message = notice.Subject + ". " + notice.Body
	}
	return alert
}

func pruneDriveHistory(s *DriveServerState, now time.Time) {
	prune := func(alerts []DriveAlert) []DriveAlert {
		out := []DriveAlert{}
		resolved := []DriveAlert{}
		for _, a := range alerts {
			if a.ResolvedAt == nil {
				out = append(out, a)
			} else if now.Sub(*a.ResolvedAt) <= 90*24*time.Hour {
				resolved = append(resolved, a)
			}
		}
		if len(resolved) > 64 {
			resolved = resolved[len(resolved)-64:]
		}
		return append(resolved, out...)
	}
	s.Alerts = prune(s.Alerts)
	for i := range s.Drives {
		s.Drives[i].Alerts = prune(s.Drives[i].Alerts)
	}
	sort.SliceStable(s.Drives, func(i, j int) bool {
		a, b := s.Drives[i], s.Drives[j]
		if (a.ObservationStatus == "disconnected") != (b.ObservationStatus == "disconnected") {
			return a.ObservationStatus != "disconnected"
		}
		if a.LastAttempt == nil {
			return false
		}
		if b.LastAttempt == nil {
			return true
		}
		return a.LastAttempt.ObservedAt.After(b.LastAttempt.ObservedAt)
	})
	retained := s.Drives[:0]
	for _, d := range s.Drives {
		if d.ObservationStatus == "disconnected" && (len(retained) >= 512 || (d.LastAttempt != nil && now.Sub(d.LastAttempt.ObservedAt) > 90*24*time.Hour)) {
			continue
		}
		retained = append(retained, d)
	}
	s.Drives = retained
}
