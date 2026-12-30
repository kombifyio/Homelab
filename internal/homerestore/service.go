package homerestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// Phases of a restore, in their order.
const (
	PhaseNone              = "none"
	PhaseClosingOldServer  = "closing_old_server"
	PhaseRemovingOldServer = "removing_old_server"
	PhaseServerNeeded      = "server_needed"
	PhaseStartingServer    = "starting_server"
	PhaseReady             = "ready_to_restore"
	PhaseRestoring         = "restoring"
	PhaseRestored          = "restored"
)

// Who can open the copies of a home.
const (
	keyHeldByKombify = "kombify"
	keyHeldByOwner   = "owner"

	modernHomeNodeRef  = "home-main"
	modernCloudNodeRef = "cloud-edge"
)

// ErrServerNotFound is returned when a Modern Homelab request names a server_id
// that does not belong to that home.
var ErrServerNotFound = errors.New("server is not part of this home")

// Home names a home together with the Owner who asks. The caller has checked
// that the home is theirs. ServerID is optional and selects one server of a
// Modern Homelab for copy-key operations.
type Home struct{ TenantID, StackID, OwnerID, ServerID string }

// View is everything an Owner sees before, during and after a restore. Texts
// belong to the clients; every reason and item is a code.
type View struct {
	// Available: a start is possible now. Reason names why not.
	Available bool   `json:"available"`
	Reason    string `json:"reason_code,omitempty"`
	Phase     string `json:"phase"`
	// KeyHolder is "owner" when kombify cannot open the copies.
	KeyHolder string    `json:"key_holder,omitempty"`
	Copy      *CopyView `json:"copy,omitempty"`
	// Server is the one a restore replaces: the home's present server, or the
	// lost one while a restore runs.
	Server     *ServerView `json:"server,omitempty"`
	ComesBack  []string    `json:"comes_back"`
	StaysAway  []string    `json:"does_not_come_back"`
	Photos     []photoView `json:"photos"`
	Restore    *RunView    `json:"restore,omitempty"`
	NextAction *ActionView `json:"next,omitempty"`
	// Restart starts the present server again. It comes before a restore as long
	// as the provider still has the server.
	Restart *ActionView `json:"restart,omitempty"`
}

// CopyView is the copy a restore takes: the newest one that also holds the
// settings and keys of the lost server.
type CopyView struct {
	At        time.Time  `json:"at"`
	LastAt    *time.Time `json:"last_copy_at,omitempty"`
	SizeBytes *int64     `json:"size_bytes,omitempty"`
}

type ServerView struct {
	ServerID string `json:"server_id"`
	LeaseID  string `json:"lease_id"`
	Name     string `json:"name,omitempty"`
	Answers  bool   `json:"answers"`
	// Gone: the provider has removed the server. SwitchedOff: its Owner did.
	Gone        bool       `json:"gone"`
	SwitchedOff bool       `json:"switched_off"`
	LastSeenAt  *time.Time `json:"last_seen_at,omitempty"`
}

type photoView struct {
	App       string `json:"app"`
	ComesBack bool   `json:"comes_back"`
	Reason    string `json:"reason,omitempty"`
}

type RunView struct {
	ID         string          `json:"id"`
	StartedAt  time.Time       `json:"started_at"`
	Attempts   int             `json:"attempts"`
	OpenedAt   *time.Time      `json:"copy_opened_at,omitempty"`
	ServerID   string          `json:"server_id,omitempty"`
	LeaseID    string          `json:"lease_id,omitempty"`
	LastError  string          `json:"last_error,omitempty"`
	RestoredAt *time.Time      `json:"restored_at,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	// OldCopyKeptUntil is when the store of the lost server is emptied.
	OldCopyKeptUntil *time.Time `json:"old_copy_kept_until,omitempty"`
}

// ActionView is the one request that continues a restore. It is absent while
// there is only something to wait for.
type ActionView struct {
	Action string         `json:"action"`
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Body   map[string]any `json:"body"`
}

type server struct {
	id, lease, worker, node, name, lifecycle, connection, health string
	seen                                                         sql.NullTime
	created                                                      time.Time
	gone, held, off                                              bool
	// detached: its Owner disconnected it and left the machine alone.
	detached bool
	// ended is when its custody ended; not valid while it has not.
	ended sql.NullTime
	// restore is the restore that ordered it; empty for every other server.
	// createFailed: provider control ended its creation without a server. A
	// server that was delivered and never answered is not that, whatever its
	// lifecycle says.
	restore      string
	createFailed bool
}

// silentFor is the time since the last sign of a server; one that never gave a
// sign counts from its creation.
func (s server) silentFor(now time.Time) time.Duration {
	if s.seen.Valid && s.seen.Time.After(s.created) {
		return now.Sub(s.seen.Time)
	}
	return now.Sub(s.created)
}

func (s server) answers(now time.Time) bool {
	if s.gone {
		return false
	}
	switch s.connection {
	case "connected", "degraded", "connecting":
		return true
	}
	return s.seen.Valid && now.Sub(s.seen.Time) < answersWithin
}

// takesSetUp says whether a deploy to the server is admitted now. It is stricter
// than answers, and the same rule the orchestrator refuses a deploy by.
func (s server) takesSetUp(now time.Time) bool {
	return !s.gone && orchestrator.GuardRuntimeDeployEligible(controlplane.ServerRuntime{
		LifecycleState: s.lifecycle, ConnectionState: s.connection, HealthState: s.health, LastHeartbeatAt: timePointer(s.seen),
	}, now)
}

// facts are what the rows say about a home, read in one transaction.
type facts struct {
	modern, ownKey, serverKey, photosInPlan, hasStore, busy bool
	// nodeRef is the backup store node of the server being read ('' for single-
	// server homes, home-main or cloud-edge for Modern Homelab).
	nodeRef string
	// homeServerID is the home server recorded on stack_federation_links for a
	// Modern Homelab, used when its server or worker row is gone.
	homeServerID string
	// oldRelease: the StackKits release this home would be set up with cannot
	// read a copy yet. withRelease sets it.
	oldRelease bool
	// never and notNow say why kombify cannot order the server again. withServer
	// sets them.
	never, notNow    string
	name             string
	bucket, endpoint string
	copyState        string
	lastCopy, record sql.NullTime
	bytes            sql.NullInt64
	photos           []byte
	servers          []server // the newest first
	run              *run
	// change: the key of the copies is changing hands. bucket and endpoint are
	// then the former store, which still holds the copies.
	change *backupstore.KeyChange
	// earlier: only the Owner opens it, and its server has lost its key.
	earlier *backupstore.EarlierStore
	// start is about the server the home has now or gets. withStart sets it.
	start monthlyruntime.StartState
	// failedSetUps are the set-ups that failed during the open restore, the
	// newest first.
	failedSetUps []failedSetUp
}

type failedSetUp struct {
	jobID string
	at    time.Time
	error string
}

// retryPauses is the wait after each failed set-up of a restored home before the
// next one starts by itself: two more at once, then three with growing pauses.
// After the last one only the Owner, or a Homelab process started since (a new
// version), starts another.
var retryPauses = []time.Duration{0, 0, 5 * time.Minute, 15 * time.Minute, time.Hour}

// processStarted is when this process began. Set-ups that failed before do not
// stop a restore: a new version may have repaired the cause.
var processStarted = time.Now()

// automaticSetUp says whether the next set-up is due without the Owner.
func automaticSetUp(failed int, sinceLast time.Duration) bool {
	return failed == 0 || failed <= len(retryPauses) && sinceLast >= retryPauses[failed-1]
}

// setUp says how the set-up of the new server stands. A failure of bringing the
// data back waits for the Owner: every try opens the copy again. Otherwise the
// failed set-ups of this process decide. lastError is why the next one is not
// due, and stopped is what StoppedRestore tells the Owner: only Homelab's
// longest pause or their Continue is left.
func (f *facts) setUp(next *server, now time.Time) (due, stopped bool, lastError string) {
	if f.run.lastError != "" && f.run.serverID == next.id {
		return false, true, f.run.lastError
	}
	failed, last := 0, failedSetUp{}
	for _, one := range f.failedSetUps {
		if one.at.After(processStarted) && one.at.After(next.created) {
			if failed == 0 {
				last = one
			}
			failed++
		}
	}
	if automaticSetUp(failed, now.Sub(last.at)) {
		return true, false, ""
	}
	return false, failed >= len(retryPauses), errorText(errors.New(last.error))
}

type run struct {
	id, state, key, oldLease, oldServer, oldWorker, storeToken, lastError, serverID, jobID string
	copyAt, recordAt, created                                                              time.Time
	closed, tokenRevoked, opened, restored, wipeAfter                                      sql.NullTime
	bytes                                                                                  sql.NullInt64
	photos, result                                                                         []byte
	attempts                                                                               int
	order                                                                                  []byte
	orderError                                                                             string
}

// Read returns the preview of a home's restore, or its progress.
func (s *Service) Read(ctx context.Context, home Home) (*View, error) {
	f, err := s.facts(ctx, home)
	if err != nil {
		return nil, err
	}
	s.withStart(ctx, home, f)
	if f.run != nil && f.run.state == stateOpen {
		s.open.add(home)
	} else {
		s.withServer(ctx, home, f)
		s.withRelease(ctx, home, false, f)
	}
	return s.view(f, home)
}

// AlwaysShown reports whether the home needs its answer even where restores are
// not offered: a restore is open, or the server is lost and only the Owner can
// open the copies. That Owner chose the key without the offer, and the answer
// is their way to the access file once the server is off every list.
func (s *Service) AlwaysShown(ctx context.Context, home Home) (bool, error) {
	f, err := s.facts(ctx, home)
	if err != nil {
		return false, err
	}
	_, reason := f.refusal(time.Now())
	return f.run != nil && f.run.state == stateOpen || reason == ReasonOwnerHoldsKey, nil
}
