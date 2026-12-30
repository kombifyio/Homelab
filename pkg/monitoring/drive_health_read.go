package monitoring

import (
	"context"
	"time"

	"github.com/kombifyio/homelab/pkg/guardtelemetry"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

// Read ages evidence under the same serialized transaction as ingestion, so an
// API read cannot overwrite a concurrently arriving recovery.
func (s *DriveHealthService) Read(ctx context.Context, tenantID, serverID string) (DriveHealthResponse, error) {
	now := s.now()
	states, err := s.Store.List(ctx, tenantID, serverID)
	if err != nil {
		return DriveHealthResponse{}, err
	}
	updated := false
	for _, state := range states {
		notice := s.staleNotice(ctx, &state, now)
		if notice == nil && !driveStateNeedsStaleCheck(state, now, s.staleAfter()) {
			continue
		}
		id := guardtelemetry.Identity{TenantID: tenantID, ServerID: state.ServerID, WorkerID: state.WorkerID}
		err = s.Store.Update(ctx, id, func(latest *DriveServerState) ([]DriveAlert, error) {
			var events []DriveAlert
			for i := range latest.Drives {
				d := &latest.Drives[i]
				if !driveNeedsStaleCheck(d, now, s.staleAfter()) {
					continue
				}
				updated = true
				d.ObservationStatus = "stale"
				d.Health = "unknown"
				if d.lastReadingAt() == "" {
					continue // It never gave readings, so none are missing.
				}
				events = append(events, reconcileDriveAlerts(latest, d.DriveID, map[string]DriveAlert{"stale": condition("collection", "stale", "warning", driveMessageDriveStale, d.namedEvidence(map[string]string{"last_attempt_at": d.LastAttemptAt.Format(time.RFC3339)}), driveStepRestoreGuardConnectivity)}, map[string]bool{"stale": true}, now)...)
			}
			if driveCollectionNeedsStaleCheck(latest, now, s.staleAfter()) {
				updated = true
				latest.CollectionStatus = "stale"
				latest.CollectionReason = "collection_not_recent"
			}
			// A report or another pass may have come in since the list was read.
			if notice == nil || !latest.staleNoticeDue(now, s.staleAfter()) {
				return events, nil
			}
			if held := openDriveAlert(latest.Alerts, driveCodeStale); held == nil {
				updated = true
				events = append(events, reconcileDriveAlerts(latest, "", map[string]DriveAlert{driveCodeStale: *notice}, map[string]bool{driveCodeStale: true}, now)...)
			} else if listed := openDriveAlert(state.Alerts, driveCodeStale); listed != nil && listed.ID == held.ID {
				// The outage is over and the drive check is still silent: the same
				// episode now speaks for itself and is sent once more.
				updated = true
				held.Evidence, held.LastSeenAt = notice.Evidence, now
				events = append(events, *held)
			}
			return events, nil
		})
		if err != nil {
			return DriveHealthResponse{}, err
		}
	}
	if updated {
		states, err = s.Store.List(ctx, tenantID, serverID)
		if err != nil {
			return DriveHealthResponse{}, err
		}
	}
	if states == nil {
		states = []DriveServerState{}
	}
	if serverID != "" && len(states) == 0 {
		states = append(states, DriveServerState{ServerID: serverID, CollectionStatus: "missing", CollectionReason: "no_observation", Drives: []DriveState{}, Alerts: []DriveAlert{}})
	}
	return DriveHealthResponse{GeneratedAt: now, Servers: states}, nil
}

// staleNoticeDue says whether the drive check of this server has stopped and
// that has no condition of its own yet. A condition that only accompanied an
// outage of the server does not count: it says nothing about the time after.
func (s *DriveServerState) staleNoticeDue(now time.Time, staleAfter time.Duration) bool {
	if now.Sub(s.LastAttemptAt) <= staleAfter || s.lastReadingAt(nil) == "" {
		return false
	}
	open := openDriveAlert(s.Alerts, driveCodeStale)
	return open == nil || open.Evidence[driveEvidenceUnreachable] != ""
}

// staleNotice is the condition to raise for a drive check that has stopped, or
// nil when there is none to raise now.
func (s *DriveHealthService) staleNotice(ctx context.Context, state *DriveServerState, now time.Time) *DriveAlert {
	if !state.staleNoticeDue(now, s.staleAfter()) {
		return nil
	}
	var contact ServerContact
	if s.ServerContact != nil {
		var err error
		if contact, err = s.ServerContact(ctx, state.TenantID, state.ServerID); err != nil {
			s.reportError(err) // The next pass decides.
			return nil
		}
	}
	evidence := map[string]string{"last_attempt_at": state.LastAttemptAt.Format(time.RFC3339), driveEvidenceLastReading: state.lastReadingAt(nil)}
	switch {
	case !contact.UnreachableSince.IsZero():
		if openDriveAlert(state.Alerts, driveCodeStale) != nil {
			return nil
		}
		evidence[driveEvidenceUnreachable] = contact.UnreachableSince.UTC().Format(time.RFC3339)
	case now.Sub(contact.ResumedAt) <= s.staleAfter():
		return nil // The server is back and its first drive report is still to come.
	}
	notice := condition("collection", driveCodeStale, "warning", driveMessageCollectionStale, evidence, driveStepRestoreGuardConnectivity)
	return &notice
}

func driveStateNeedsStaleCheck(state DriveServerState, now time.Time, staleAfter time.Duration) bool {
	if driveCollectionNeedsStaleCheck(&state, now, staleAfter) {
		return true
	}
	for i := range state.Drives {
		if driveNeedsStaleCheck(&state.Drives[i], now, staleAfter) {
			return true
		}
	}
	return false
}

func driveCollectionNeedsStaleCheck(state *DriveServerState, now time.Time, staleAfter time.Duration) bool {
	return state.CollectionStatus != "stale" && now.Sub(state.LastAttemptAt) > staleAfter
}

func driveNeedsStaleCheck(drive *DriveState, now time.Time, staleAfter time.Duration) bool {
	return drive.ObservationStatus != "stale" && drive.ObservationStatus != "disconnected" &&
		!drive.LastAttemptAt.IsZero() && now.Sub(drive.LastAttemptAt) > staleAfter
}

// Run ages evidence and retries durable notification events in tenant scopes.
func (s *DriveHealthService) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if s.TenantScopes != nil {
			tenants, err := s.TenantScopes(ctx)
			s.reportError(err)
			if err == nil {
				for _, tenant := range tenants {
					s.reconcileTenant(ctx, tenant)
				}
			}
		} else {
			after := ""
			for {
				tenants, err := s.Store.ListTenants(ctx, after, 100)
				if err != nil {
					s.reportError(err)
					break
				}
				for _, tenant := range tenants {
					s.reconcileTenant(ctx, tenant)
				}
				if len(tenants) < 100 {
					break
				}
				after = tenants[len(tenants)-1]
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (s *DriveHealthService) reconcileTenant(ctx context.Context, tenant string) {
	// The other release channel runs this tenant's work (pkg/releasechannel).
	if !releasechannel.OwnsTenant(tenant) {
		return
	}
	_, err := s.Read(ctx, tenant, "")
	s.reportError(err)
	if s.Notifier != nil {
		s.reportError(s.Store.Deliver(ctx, tenant, s.Notifier))
	}
}
func (s *DriveHealthService) reportError(err error) {
	if err != nil && s.OnError != nil {
		s.OnError(err)
	}
}
