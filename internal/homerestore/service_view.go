package homerestore

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// view builds what the Owner sees from the rows.
func (s *Service) view(f *facts, home Home) (*View, error) {
	now := time.Now()
	view := &View{Phase: PhaseNone, ComesBack: []string{}, StaysAway: []string{}, Photos: []photoView{}}
	lost, reason := f.refusal(now)
	view.Available, view.Reason = reason == "", reason
	if s.runtime == nil {
		view.Available, view.Reason = false, ReasonRestoreNotConfigured
	}
	if f.ownKey || f.serverKey || f.modern || reason == ReasonOwnHardware {
		view.KeyHolder = keyHeldByOwner
	} else {
		view.KeyHolder = keyHeldByKombify
	}
	if lost != nil {
		view.Server = serverView(*lost, now)
		if f.start.Possible && !f.starting(now) && reason != ReasonOwnHardware && reason != ReasonRestoreRunning {
			view.Restart = restart(*lost)
		}
	}
	copyAt, recordAt, bytes, photos := f.lastCopy, f.record, f.bytes, f.photos
	if f.run != nil && f.run.state == stateOpen {
		copyAt, recordAt = sql.NullTime{Time: f.run.copyAt, Valid: true}, sql.NullTime{Time: f.run.recordAt, Valid: true}
		bytes, photos = f.run.bytes, f.run.photos
		view.Server = &ServerView{ServerID: f.run.oldServer, LeaseID: f.run.oldLease}
		for _, candidate := range f.servers {
			if candidate.id == f.run.oldServer {
				view.Server = serverView(candidate, now)
			}
		}
	}
	if recordAt.Valid {
		view.Copy = &CopyView{At: recordAt.Time.UTC(), LastAt: timePointer(copyAt)}
		if bytes.Valid {
			view.Copy.SizeBytes = &bytes.Int64
		}
	}
	if view.Copy != nil && view.KeyHolder == keyHeldByKombify {
		view.ComesBack = []string{"app_data", "settings", "accounts_and_passkeys", "addresses"}
		view.StaysAway = []string{"changes_since_copy", "device_connections", "member_access", "recovery_code", "own_changes_on_server"}
		var err error
		if view.Photos, err = photoViews(photos, f.photosInPlan); err != nil {
			return nil, err
		}
	}
	if f.run == nil || f.run.state == stateEnded {
		return view, nil
	}
	s.progress(home, f, view, now)
	return view, nil
}

func serverView(s server, now time.Time) *ServerView {
	return &ServerView{ServerID: s.id, LeaseID: s.lease, Name: s.name, Answers: s.answers(now), Gone: s.gone, SwitchedOff: !s.gone && s.off, LastSeenAt: timePointer(s.seen)}
}

func restart(s server) *ActionView {
	return &ActionView{Action: "start_server", Method: "POST", Path: "/api/v1/monthly-runtimes/" + s.lease + "/start", Body: map[string]any{}}
}

func photoViews(raw []byte, inPlan bool) ([]photoView, error) {
	var libraries []struct {
		App   string    `json:"app"`
		State string    `json:"state"`
		Time  time.Time `json:"time"`
	}
	if err := json.Unmarshal(raw, &libraries); err != nil {
		return nil, fmt.Errorf("decode the photo copies of the home: %w", err)
	}
	views := make([]photoView, 0, len(libraries))
	for _, library := range libraries {
		photo := photoView{App: library.App, ComesBack: !library.Time.IsZero()}
		switch {
		case photo.ComesBack:
		case !inPlan:
			photo.Reason = "not_in_plan"
		default:
			photo.Reason = "no_copy_yet"
		}
		views = append(views, photo)
	}
	return views, nil
}

// progress says where a started restore is and which request continues it.
// Homelab removes the old server, orders the new one and tries again by itself;
// a request appears where the Owner can do more than wait.
func (s *Service) progress(home Home, f *facts, view *View, now time.Time) {
	r := f.run
	view.Restore = &RunView{ID: r.id, StartedAt: r.created.UTC(), Attempts: r.attempts, OpenedAt: timePointer(r.opened), ServerID: r.serverID,
		LastError: r.lastError, RestoredAt: timePointer(r.restored), OldCopyKeptUntil: timePointer(r.wipeAfter)}
	if len(r.result) > len("{}") {
		view.Restore.Result = json.RawMessage(r.result)
	}
	if r.state != stateOpen {
		view.Phase = PhaseRestored
		return
	}
	view.Reason = "" // from here on only what the restore lacks
	again := &ActionView{Action: "continue", Method: "POST", Path: "/api/v1/stacks/" + home.StackID + "/home-restore",
		Body: map[string]any{"confirmed": true, "copy_at": r.recordAt.UTC().Format(time.RFC3339Nano)}}
	if !r.closed.Valid {
		view.Phase, view.NextAction = PhaseClosingOldServer, again
		return
	}
	o := readOrder(r.order)
	next := f.newServer()
	if reason := f.unpaid(); next == nil && o.Waiting != "" {
		view.Reason = o.Waiting
	} else if reason != "" && !f.busy {
		view.Reason = reason
	}
	if next != nil {
		f.progressWithServer(home, view, next, again, now)
		return
	}
	view.Phase = PhaseRemovingOldServer
	if o.Request != nil || o.LeaseID != "" {
		view.Phase = PhaseServerNeeded
	}
	switch {
	case f.busy:
	case o.Waiting == ReasonServerLimit: // Homelab orders once the limit allows it
	case o.Waiting != "" || planStops(f.copyState) != "":
		view.NextAction = again // reads the plan now
	case view.Reason != "":
	case r.orderError != "":
		view.Restore.LastError, view.NextAction = r.orderError, again
	}
}

// progressWithServer is progress once the home has its new server. It offers a
// request only while Homelab would accept it: a deploy is refused at once unless
// the server takes one now.
func (f *facts) progressWithServer(home Home, view *View, next *server, again *ActionView, now time.Time) {
	view.Restore.ServerID, view.Restore.LeaseID = next.id, next.lease
	// An error appears only where Homelab waits with the next set-up or stopped.
	view.Restore.LastError = ""
	switch {
	case f.busy:
		view.Phase = PhaseRestoring
		if !f.run.opened.Valid && !next.answers(now) {
			view.Phase = PhaseStartingServer
		}
		return
	case next.takesSetUp(now):
		view.Phase = PhaseReady
		due, _, lastError := f.setUp(next, now)
		if due {
			lastError = f.run.orderError // the set-up could not be started
		}
		view.Restore.LastError = lastError
		if lastError != "" && f.unpaid() == "" {
			view.NextAction = &ActionView{Action: "restore", Method: "POST", Path: "/api/v1/stacks/" + home.StackID + "/deploy", Body: map[string]any{}}
		}
	default:
		view.Phase = PhaseStartingServer
		f.progressWithoutAnswer(view, next, again, now)
	}
	if planStops(f.copyState) != "" {
		view.NextAction = again // reads the plan now
	}
}

// progressWithoutAnswer says what helps while the new server takes no set-up.
// Homelab goes on by itself once it does, unless the set-up has stopped: then
// the Owner reads what it waits for, and gets a request only if one helps now.
func (f *facts) progressWithoutAnswer(view *View, next *server, again *ActionView, now time.Time) {
	_, stopped, lastError := f.setUp(next, now)
	starting, silent := f.starting(now), next.silentFor(now) >= lostAfter
	waitsFor := ""
	switch {
	case next.off:
		waitsFor = ReasonServerSwitchedOff
		if f.start.Possible && !starting {
			view.NextAction = restart(*next)
		}
	case f.run.orderError != "":
		lastError, stopped, view.NextAction = f.run.orderError, true, again
	case starting:
		if stopped {
			waitsFor, stopped = ReasonServerStarting, false
		}
	case silent && f.ordered(next) && !next.answers(now) && !next.held:
		view.NextAction = again // orders another one
	case silent || stopped:
		if !silent {
			waitsFor = ReasonServerRecentlySeen
		}
		if f.start.Possible {
			view.NextAction = restart(*next) // of a server the Owner added, they decide
		}
	}
	if stopped {
		view.Restore.LastError = lastError
	}
	if view.Reason == "" { // what the plan lacks comes first
		view.Reason = waitsFor
	}
}
