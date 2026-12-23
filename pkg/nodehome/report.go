package nodehome

import (
	"encoding/json"
	"time"
)

// WorkerCapabilityKey holds the last report of a server on its worker row.
const WorkerCapabilityKey = "stackkit_home"

// Report is the stored form of one observation.
type Report struct {
	Observation
	// ObservedAt is when Homelab received the report.
	ObservedAt time.Time `json:"observed_at"`
	// ReportedAt is the server's own clock. It only orders the reports of one
	// server.
	ReportedAt time.Time `json:"reported_at"`
	// LastFound is the home this server last had when it reports none that can
	// be used now, so a page can still name its version.
	LastFound *Observation `json:"last_found,omitempty"`
}

// VersionOf is the StackKits version of a home as this server last had it, or
// "" when it never reported that home.
func (r Report) VersionOf(workspace, instanceID string) string {
	if r.Same(workspace, instanceID) {
		return r.Version
	}
	if r.LastFound != nil && r.LastFound.Same(workspace, instanceID) {
		return r.LastFound.Version
	}
	return ""
}

// WorkerReport reads the last report of a server. ok is false when there is
// none or when it is outside the contract.
func WorkerReport(capabilities map[string]any) (Report, bool) {
	stored, exists := capabilities[WorkerCapabilityKey]
	if !exists || stored == nil {
		return Report{}, false
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return Report{}, false
	}
	var report Report
	if json.Unmarshal(raw, &report) != nil {
		return Report{}, false
	}
	observation, ok := report.Normalize()
	report.Observation = observation
	if report.LastFound != nil {
		found, valid := report.LastFound.Normalize()
		if report.LastFound = &found; !valid {
			report.LastFound = nil
		}
	}
	return report, ok
}

// RecordWorkerReport replaces the home a server reported. A Guard that reports
// none, or one outside the contract, leaves no home behind; a report that
// arrives after a later one of the same server changes nothing.
func RecordWorkerReport(capabilities map[string]any, home *Observation, reportedAt, receivedAt time.Time) {
	last, known := WorkerReport(capabilities)
	if known && reportedAt.Before(last.ReportedAt) {
		return
	}
	delete(capabilities, WorkerCapabilityKey)
	if home == nil {
		return
	}
	if observation, ok := home.Normalize(); ok {
		report := Report{Observation: observation, ObservedAt: receivedAt, ReportedAt: reportedAt}
		if known && observation.State != StateFound {
			report.LastFound = last.LastFound
			if last.State == StateFound {
				report.LastFound = &last.Observation
			}
		}
		capabilities[WorkerCapabilityKey] = report
	}
}
