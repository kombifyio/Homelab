package monitoring

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/drivehealth"
	"github.com/kombifyio/homelab/pkg/guardtelemetry"
)

func (s *DriveHealthService) Ingest(ctx context.Context, id guardtelemetry.Identity, epoch string, sequence int64, c drivehealth.Collection) error {
	if s.Store == nil || id.ServerID == "" || id.WorkerID == "" || epoch == "" || sequence <= 0 {
		return errors.New("drive health needs authenticated server identity and storage")
	}
	if err := c.Validate(s.now()); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, r := range c.Drives {
		if r.ObservedAt.IsZero() || r.ObservedAt.After(c.ObservedAt.Add(time.Minute)) || r.ObservedAt.Before(c.ObservedAt.Add(-time.Minute)) {
			return errors.New("invalid drive observation time")
		}
		if r.DriveID != "" {
			if seen[r.DriveID] {
				return errors.New("duplicate drive identity")
			}
			seen[r.DriveID] = true
		}
	}
	return s.Store.Update(ctx, id, func(state *DriveServerState) ([]DriveAlert, error) {
		if (!state.LastAttemptAt.IsZero() && (c.ObservedAt.Before(state.LastAttemptAt) || (state.SourceEpoch != epoch && !c.ObservedAt.After(state.LastAttemptAt)))) || (state.SourceEpoch == epoch && sequence <= state.Sequence) {
			return nil, nil
		}
		state.WorkerID = id.WorkerID
		state.SourceEpoch = epoch
		state.Sequence = sequence
		state.LastAttemptAt = c.ObservedAt.UTC()
		state.CollectionStatus = c.Status
		state.CollectionReason = c.Reason
		state.InventoryComplete = c.Complete
		if state.lastReadingAt(nil) == "" && !slices.ContainsFunc(c.Drives, drivehealth.Reading.ReportsHealth) {
			endUnreported(state.Alerts, "collection", c.ObservedAt)
			endUnreported(state.Alerts, driveCodeStale, c.ObservedAt)
		}
		// Anonymous readings have no continuity across collection attempts.
		retained := state.Drives[:0]
		for _, d := range state.Drives {
			if !strings.HasPrefix(d.DriveID, "unidentified-") {
				retained = append(retained, d)
			}
		}
		state.Drives = retained
		var events []DriveAlert
		identified := map[string]bool{}
		anonymousPaths := map[string]bool{}
		for _, r := range c.Drives {
			if r.DriveID == "" {
				anonymousPaths[r.DevicePath] = true
			} else {
				identified[r.DriveID] = true
			}
		}
		collection := map[string]DriveAlert{}
		covered := map[string]bool{"collection": true, "stale": true}
		if c.Status != "available" {
			// The path conditions below speak for a drive that was found unreadable.
			last := state.lastReadingAt(func(d *DriveState) bool { return identified[d.DriveID] || anonymousPaths[d.DevicePath] })
			if last != "" {
				collection["collection"] = condition("collection", "collection", "warning", driveMessageCollectionUnavailable, map[string]string{"status": c.Status, "reason": c.Reason, driveEvidenceLastReading: last}, driveStepCheckGuardTooling)
			}
		}
		for _, r := range c.Drives {
			key := driveAvailabilityKey(r.DevicePath)
			if r.DriveID != "" {
				if d := findDrive(state, r.DriveID); r.ReportsHealth() && (d == nil || !d.readingsLost(r)) {
					covered[key] = true
				}
				continue
			}
			covered[key] = true
			last := ""
			for i := range state.Drives {
				if d := &state.Drives[i]; d.DevicePath == r.DevicePath && !identified[d.DriveID] && d.readingsLost(r) {
					last = max(last, d.lastReadingAt())
				}
			}
			if last == "" {
				endUnreported(state.Alerts, key, c.ObservedAt)
				continue
			}
			a := condition("collection", "observation", "warning", driveMessageUnattributed, map[string]string{"device_path": r.DevicePath, "status": r.Status, "reason": r.Reason, "source": r.Source, "observed_at": r.ObservedAt.UTC().Format(time.RFC3339Nano), driveEvidenceLastReading: last}, driveStepReadIdentity)
			a.ConditionKey = key
			collection[key] = a
		}
		events = append(events, reconcileDriveAlerts(state, "", collection, covered, c.ObservedAt)...)
		old := map[string]*DriveState{}
		for i := range state.Drives {
			old[state.Drives[i].DriveID] = &state.Drives[i]
		}
		observed := map[string]bool{}
		for n, r := range c.Drives {
			driveID := r.DriveID
			if driveID == "" {
				hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%d", epoch, sequence, n)))
				driveID = fmt.Sprintf("unidentified-%x", hash[:10])
			}
			observed[driveID] = true
			d := old[driveID]
			if d == nil {
				state.Drives = append(state.Drives, DriveState{DriveID: driveID, Alerts: []DriveAlert{}})
				d = &state.Drives[len(state.Drives)-1]
			}
			previous := d.LastSuccess
			lastReading, lost := d.lastReadingAt(), d.readingsLost(r)
			d.DevicePath = r.DevicePath
			d.ObservationStatus = r.Status
			if r.Status == drivehealth.Missing {
				d.ObservationStatus = "disconnected"
			}
			copyReading := r
			d.LastAttempt = &copyReading
			d.LastAttemptAt = r.ObservedAt
			d.Health = "unknown"
			current, coverage := driveConditions(r, previous)
			coverage["disconnected"] = true
			coverage["stale"] = true
			if r.Status == drivehealth.Missing {
				current["disconnected"] = condition("collection", "disconnected", "warning", driveMessageAbsent, map[string]string{"device_path": r.DevicePath}, driveStepCheckConnection)
			} else if lost {
				current["observation"] = condition("collection", "observation", "warning", driveMessageObservationIncomplete, map[string]string{"status": r.Status, "reason": r.Reason, driveEvidenceLastReading: lastReading}, driveStepCheckFields)
			} else if r.Status != drivehealth.Available {
				endUnreported(d.Alerts, "observation", r.ObservedAt)
			}
			coverage["observation"] = true
			for code, alert := range current {
				if alert.Evidence == nil {
					alert.Evidence = map[string]string{}
				}
				alert.Evidence = d.namedEvidence(alert.Evidence)
				alert.Evidence["source"] = r.Source
				alert.Evidence["observed_at"] = r.ObservedAt.UTC().Format(time.RFC3339Nano)
				current[code] = alert
			}
			if r.DriveID != "" {
				events = append(events, reconcileDriveAlerts(state, driveID, current, coverage, r.ObservedAt)...)
			}
			// Re-find after append: slice growth can move addresses retained in old.
			d = findDrive(state, driveID)
			if r.DriveID != "" && r.Status == "available" {
				success := r
				d.LastSuccess = &success
			}
			d.Health = driveRisk(r, d.Alerts)
			if r.DriveID == "" {
				d.Health = "unknown"
			}
			old = map[string]*DriveState{}
			for i := range state.Drives {
				old[state.Drives[i].DriveID] = &state.Drives[i]
			}
		}
		for i := range state.Drives {
			d := &state.Drives[i]
			if !observed[d.DriveID] && anonymousPaths[d.DevicePath] {
				d.ObservationStatus = "incomplete"
				d.Health = "unknown"
				d.LastAttemptAt = c.ObservedAt
				// The server/path availability episode owns this ambiguous attempt.
				continue
			}
			if !observed[d.DriveID] && (c.Status != drivehealth.Available || !c.Complete) && d.ObservationStatus != "disconnected" {
				d.ObservationStatus = c.Status
				if d.ObservationStatus == drivehealth.Available {
					d.ObservationStatus = drivehealth.Incomplete
				}
				d.Health = "unknown"
				d.LastAttemptAt = c.ObservedAt
				continue
			}
			if !observed[d.DriveID] && c.Status == "available" && c.Complete {
				d.ObservationStatus = "disconnected"
				d.Health = "unknown"
				events = append(events, reconcileDriveAlerts(state, d.DriveID, map[string]DriveAlert{"disconnected": condition("collection", "disconnected", "warning", driveMessageAbsent, d.namedEvidence(map[string]string{}), driveStepCheckConnection)}, map[string]bool{"disconnected": true}, c.ObservedAt)...)
			}
		}
		pruneDriveHistory(state, c.ObservedAt)
		sort.Slice(state.Drives, func(i, j int) bool { return state.Drives[i].DriveID < state.Drives[j].DriveID })
		return events, nil
	})
}

// namedEvidence adds what tells a person which drive is meant: its path and,
// once a reading carried it, its model.
func (d *DriveState) namedEvidence(evidence map[string]string) map[string]string {
	evidence[driveEvidencePath] = d.DevicePath
	for _, reading := range []*drivehealth.Reading{d.LastAttempt, d.LastSuccess} {
		if reading != nil && reading.Model != "" {
			evidence[driveEvidenceModel] = reading.Model
			break
		}
	}
	return evidence
}

// lastReadingAt is when the drive last gave health readings, or empty when it
// never did. A virtual disk and a controller that hides its drives never do.
func (d *DriveState) lastReadingAt() string {
	for _, reading := range []*drivehealth.Reading{d.LastAttempt, d.LastSuccess} {
		if reading != nil && reading.ReportsHealth() {
			return reading.ObservedAt.UTC().Format(time.RFC3339)
		}
	}
	// The attempt that lost the readings replaced them; its condition keeps the time.
	if open := openDriveAlert(d.Alerts, "observation"); open != nil {
		return open.Evidence[driveEvidenceLastReading]
	}
	return ""
}

// readingsLost says whether r lacks readings that the drive gave before. Only
// that is worth a warning: a drive that never gave them, or never all of them,
// works as it always did and nobody can change it.
func (d *DriveState) readingsLost(r drivehealth.Reading) bool {
	return r.Status != drivehealth.Available && d.lastReadingAt() != "" && (d.LastSuccess != nil || !r.ReportsHealth())
}

// lastReadingAt is when a drive of this server last gave health readings, or
// empty when none ever did. Removed drives and those skip accepts do not count.
func (s *DriveServerState) lastReadingAt(skip func(*DriveState) bool) string {
	last := ""
	for i := range s.Drives {
		if d := &s.Drives[i]; d.ObservationStatus != driveCodeDisconnected && (skip == nil || !skip(d)) {
			last = max(last, d.lastReadingAt())
		}
	}
	return last
}

func findDrive(s *DriveServerState, id string) *DriveState {
	for i := range s.Drives {
		if s.Drives[i].DriveID == id {
			return &s.Drives[i]
		}
	}
	return nil
}

func driveAvailabilityKey(path string) string {
	digest := sha256.Sum256([]byte(path))
	return fmt.Sprintf("availability-%x", digest[:12])
}
