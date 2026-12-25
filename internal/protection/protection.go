// Package protection is the one place that judges whether a home is protected.
//
// Homelab knows every fact: whether the server backs itself up, whether that
// backup came back in a test, whether the copy the plan includes exists. Cloud
// Home, the Companion and Kubi show what this package says and judge nothing
// themselves.
package protection

import (
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// State is the verdict in one word.
type State string

const (
	// Protected: everything that belongs to this home's protection was read, is
	// current and works.
	Protected State = "protected"
	// Incomplete: at least one thing is missing; Reasons names every one.
	Incomplete State = "incomplete"
	// Unknown: nothing is known to be missing, but something could not be read.
	Unknown State = "unknown"
	// SettingUp: the home is still being set up, is coming back on another server,
	// or waits for its first backup. That says nothing about its protection yet.
	SettingUp State = "setting_up"
)

// Code is why a home is not protected. The set is closed and carries no text: a
// client translates it.
type Code string

const (
	SetupRunning           Code = "setup_running"
	RestoreRunning         Code = "home_restore_running"
	FirstBackupPending     Code = "first_backup_pending"
	ServerMissing          Code = "server_missing"
	ServerOff              Code = "server_off"
	BackupBlocked          Code = "backup_blocked"
	BackupMissing          Code = "backup_missing"
	BackupFailed           Code = "backup_failed"
	BackupOverdue          Code = "backup_overdue"
	RecoveryKeyMissing     Code = "recovery_key_missing"
	RemoteCopyMissing      Code = "remote_copy_missing"
	RemoteCopyFailed       Code = "remote_copy_failed"
	RemoteCopyOverdue      Code = "remote_copy_overdue"
	DriveDisconnected      Code = "drive_disconnected"
	DriveCopyOverdue       Code = "drive_copy_overdue"
	PhotosNotBackedUp      Code = "photos_not_backed_up"
	RestoreTestFailed      Code = "restore_test_failed"
	RestoreTestOverdue     Code = "restore_test_overdue"
	RestoreTestNoRoom      Code = "restore_test_no_room"
	RestoreTestServerOff   Code = "restore_test_server_off"
	RestoreTestMissing     Code = "restore_test_missing"
	RestoreTestUnconfirmed Code = "restore_test_server_unconfirmed"
	BackupUnknown          Code = "backup_unknown"
	RestoreTestUnknown     Code = "restore_test_unknown"
	PhotosUnknown          Code = "photos_unknown"
	RemoteCopyUnknown      Code = "remote_copy_unknown"
)

const (
	personHandles  = "person"
	kombifyHandles = "kombify"

	// newHomeGrace gives a home that is new, or just back on another server, its
	// first night, as the Guard's own alert does.
	newHomeGrace = 48 * time.Hour

	// earlierSetupSkew is how far the clock of a server may be behind.
	earlierSetupSkew = 5 * time.Minute
	// returnGrace is how long the Guard has after a server came back to look at
	// the backup again. Until then the server is judged as while it was off.
	returnGrace = time.Hour

	remoteCopyStateUnread = "unknown"
)

// order lists every code, the most important first. It is the order of Reasons,
// and with the handler the whole meaning of a code.
var order = []struct {
	code    Code
	handler string
}{
	{SetupRunning, kombifyHandles}, {RestoreRunning, kombifyHandles}, {FirstBackupPending, kombifyHandles},
	{ServerMissing, personHandles}, {ServerOff, personHandles},
	{BackupBlocked, personHandles}, {BackupMissing, kombifyHandles}, {BackupFailed, kombifyHandles}, {BackupOverdue, kombifyHandles},
	{RecoveryKeyMissing, personHandles},
	{RemoteCopyMissing, kombifyHandles}, {RemoteCopyFailed, kombifyHandles}, {RemoteCopyOverdue, kombifyHandles},
	{DriveDisconnected, personHandles}, {DriveCopyOverdue, personHandles}, {PhotosNotBackedUp, personHandles},
	{RestoreTestFailed, kombifyHandles}, {RestoreTestOverdue, kombifyHandles}, {RestoreTestNoRoom, personHandles}, {RestoreTestServerOff, personHandles},
	{RestoreTestUnconfirmed, personHandles}, {RestoreTestMissing, kombifyHandles},
	{BackupUnknown, kombifyHandles}, {RestoreTestUnknown, kombifyHandles}, {PhotosUnknown, kombifyHandles}, {RemoteCopyUnknown, kombifyHandles},
}

// needsServer are the codes of what became too old or was never known, and only
// a running server changes. Then the first step is to switch it on.
var needsServer = map[Code]bool{BackupMissing: true, BackupOverdue: true, BackupUnknown: true, RemoteCopyMissing: true, RemoteCopyOverdue: true,
	DriveCopyOverdue: true, RestoreTestOverdue: true, RestoreTestServerOff: true, RestoreTestMissing: true, RestoreTestUnknown: true, PhotosUnknown: true}

// unread are the codes of a fact nobody could read. They never make a home
// incomplete by themselves, and never let it be protected.
var unread = map[Code]bool{BackupUnknown: true, RestoreTestUnknown: true, PhotosUnknown: true, RemoteCopyUnknown: true}

// Reason is one thing that is missing or could not be read.
type Reason struct {
	Code Code `json:"code"`
	// HandledBy is "person" for what only a person can do, such as switching the
	// server on, connecting the drive or saving the recovery key, and "kombify"
	// for what Homelab settles by itself.
	HandledBy  string `json:"handled_by"`
	ServerID   string `json:"server_id,omitempty"`
	ServerName string `json:"server_name,omitempty"`
	// Since is when it began, only when that is known.
	Since *time.Time `json:"since,omitempty"`
}

// RemoteCopy is the copy the plan includes, for the whole home: the copy of the
// server that is worst off. A plan without one is a fact and no gap.
type RemoteCopy struct {
	// State is not_included, pending, running, present, paused, ending or unknown.
	State      string     `json:"state"`
	LastCopyAt *time.Time `json:"last_copy_at,omitempty"`
	AgeSeconds *int64     `json:"age_seconds,omitempty"`
	KeptUntil  *time.Time `json:"kept_until,omitempty"`
}

// DataKind is what is on record about one kind of data on one server. A kind
// without a record has no entry.
type DataKind struct {
	// Kind is photos or settings_and_keys.
	Kind     string `json:"kind"`
	ServerID string `json:"server_id"`
	App      string `json:"app,omitempty"`
	// Backup is included, excluded or unknown for the backup on the server.
	Backup string `json:"backup,omitempty"`
	// RestoreTest is the verdict of the newest restore test of exactly this data.
	RestoreTest  string     `json:"restore_test,omitempty"`
	RemoteCopyAt *time.Time `json:"remote_copy_at,omitempty"`
}

// Verdict is the answer to "is my data safe" for one home.
type Verdict struct {
	HomeID string `json:"home_id"`
	Name   string `json:"name"`
	State  State  `json:"state"`
	// ActionRequired: at least one reason is a person's to settle.
	ActionRequired bool     `json:"action_required"`
	Reasons        []Reason `json:"reasons"`
	// LastBackupAt and LastRestoreTestAt are those of the server whose newest one
	// is the oldest, and absent when any server has none.
	LastBackupAt      *time.Time `json:"last_backup_at,omitempty"`
	LastRestoreTestAt *time.Time `json:"last_restore_test_at,omitempty"`
	// NextRestoreTestAt is the next night Homelab repeats the test in.
	NextRestoreTestAt *time.Time `json:"next_restore_test_at,omitempty"`
	RemoteCopy        RemoteCopy `json:"remote_copy"`
	Data              []DataKind `json:"data"`
}

// Server is what was read about one server of the home.
type Server struct {
	Facts controlplane.ServerProtectionFacts
	// Backup is nil when the server is not among those the reader may see.
	Backup *controlplane.InventoryBackupFacts
	// View is the judged Guard observation; Readable is false when it could not
	// be read at all.
	View     guardposture.View
	Readable bool
	// Libraries is what the newest look at the backup says about each photo
	// library, Photos the evidence of its restore tests, for the present Apply only.
	Libraries []guardposture.LibraryBackup
	Photos    []guardposture.PhotoProtection
	// AppliedAt is when the present setup of the server was applied.
	AppliedAt *time.Time
}

// lastRestoreTest is the newest proof that the backup can be restored: the
// Guard's receipt, or the one the scheduled test brought until the Guard, which
// looks only every few hours, has read it too (guardposture.Policy.ProofStands).
func (s *Server) lastRestoreTest() *time.Time {
	last := s.Facts.LastRestoreAt
	if s.Facts.RestoreCheck == nil || s.Facts.RestoreCheck.ProvenAt == nil {
		return last
	}
	proven := s.Facts.RestoreCheck.ProvenAt
	if last != nil && !proven.After(*last) || !guardposture.DefaultPolicy().ProofStands(*proven, s.Facts.ReportedAt, s.View.LookedAt()) {
		return last
	}
	return proven
}

// Input is everything one verdict is made from.
type Input struct {
	Home    controlplane.HomeProtectionFacts
	Servers []Server
	// PlansApply: homes here belong to accounts with a plan. Then a home whose
	// plan is not known yet is unknown; on a self-hosted Homelab there is none.
	PlansApply bool
	Now        time.Time
}

type judge struct {
	in      Input
	reasons []Reason
}

func (j *judge) add(code Code, server *controlplane.ServerProtectionFacts, since *time.Time) {
	reason := Reason{Code: code, HandledBy: kombifyHandles, Since: since}
	for _, known := range order {
		if known.code == code {
			reason.HandledBy = known.handler
		}
	}
	if server != nil {
		reason.ServerID, reason.ServerName = server.ServerID, server.Name
	}
	j.reasons = append(j.reasons, reason)
}

// Judge makes the verdict about one home. Nothing unread is ever taken for
// good: a home is protected only when every check below was made and passed.
func Judge(in Input) Verdict {
	in.Now = in.Now.UTC()
	in.Servers = slices.Clone(in.Servers)
	for i := range in.Servers {
		in.Servers[i].dropEarlierSetup(in.Home.CreatedAt)
	}
	j := judge{in: in}
	home := in.Home
	backedUp := slices.ContainsFunc(in.Servers, func(s Server) bool { return s.Facts.LastBackupAt != nil })
	settingUp := home.Restoring || !home.SetUp || home.SettingUp && !backedUp
	firstBackup := !settingUp && !backedUp && len(in.Servers) > 0 && in.Now.Sub(home.LivesSince()) < newHomeGrace
	switch {
	case home.Restoring:
		j.add(RestoreRunning, nil, nil)
	case settingUp:
		j.add(SetupRunning, nil, nil)
	case firstBackup:
		j.add(FirstBackupPending, nil, nil)
	case len(in.Servers) == 0:
		j.add(ServerMissing, nil, nil)
	default:
		for i := range in.Servers {
			j.server(&in.Servers[i])
		}
	}
	out := Verdict{HomeID: home.StackID, Name: home.Name, State: Protected, Reasons: j.sorted(), Data: dataKinds(in.Servers),
		RemoteCopy: remoteCopyOf(in), LastBackupAt: oldest(in.Servers, func(s Server) *time.Time { return s.Facts.LastBackupAt }),
		LastRestoreTestAt: oldest(in.Servers, func(s Server) *time.Time { return s.lastRestoreTest() })}
	for _, reason := range out.Reasons {
		out.ActionRequired = out.ActionRequired || reason.HandledBy == personHandles
		switch {
		case !unread[reason.Code]:
			out.State = Incomplete
		case out.State == Protected:
			out.State = Unknown
		}
	}
	if settingUp || firstBackup {
		out.State = SettingUp
	}
	out.NextRestoreTestAt = nextRestoreTest(in)
	return out
}

func nextRestoreTest(in Input) *time.Time {
	var next *time.Time
	for _, server := range in.Servers {
		if check := server.Facts.RestoreCheck; check != nil && check.NextAt.After(in.Now) && (next == nil || check.NextAt.Before(*next)) {
			at := check.NextAt
			next = &at
		}
	}
	return next
}

// dropEarlierSetup forgets receipts from before this home existed: they are
// those of an earlier setup of the same server. What the present home can restore
// is StackKits' to say, which names only receipts of the present owner, sources
// and repository.
func (s *Server) dropEarlierSetup(created time.Time) {
	earlier := func(at *time.Time) bool { return at != nil && at.Before(created.Add(-earlierSetupSkew)) }
	if earlier(s.Facts.LastBackupAt) {
		s.Facts.LastBackupAt = nil
	}
	if earlier(s.Facts.LastRestoreAt) {
		s.Facts.LastRestoreAt = nil
	}
}

func (j *judge) server(s *Server) {
	off := s.Facts.WorkerID == "" || !s.Facts.Online
	// A server that is off, or only just back, does not lose what it proved: the
	// times on record count until they are too old.
	resting := off || guardposture.Within(s.Facts.ReturnedAt, j.in.Now, returnGrace)
	read := s.Readable && s.Backup != nil && s.Facts.WorkerID != ""
	before := len(j.reasons)
	j.backup(s, read, resting)
	j.restoreTest(s, read)
	j.remoteCopy(s)
	j.photos(s)
	switch s.Facts.DriveCopy {
	case "":
	case "disconnected":
		j.add(DriveDisconnected, &s.Facts, nil)
	default:
		j.add(DriveCopyOverdue, &s.Facts, nil)
	}
	if off && slices.ContainsFunc(j.reasons[before:], func(reason Reason) bool { return needsServer[reason.Code] }) {
		j.add(ServerOff, &s.Facts, nil)
	}
}

func (j *judge) backup(s *Server, read, resting bool) {
	last, backup := s.Facts.LastBackupAt, s.View.Recovery.Backup
	switch {
	case !read:
		j.add(BackupUnknown, &s.Facts, nil)
		return
	case stackkitcommand.BackupBlockedByDescription(backup.ReasonCode) && backup.State != guardposture.BackupFresh:
		j.add(BackupBlocked, &s.Facts, last)
		return
	}
	// The backup the server makes by itself counts like one Homelab started: when
	// the last one did not finish, the home is behind although its last snapshot is
	// not old yet.
	if failed := newestRunFailed(s.Backup.Runs, last); failed != nil || s.View.BackupRunFailed() {
		j.add(BackupFailed, &s.Facts, failed)
	}
	maxAge := guardposture.DefaultPolicy().BackupMaxAge
	if last == nil && backup.State == guardposture.BackupFresh {
		// The report is about another setup or another server.
		j.add(BackupMissing, &s.Facts, nil)
		return
	}
	kept := resting && backup.ReasonCode == guardposture.ReasonObservationStale && guardposture.Within(last, j.in.Now, maxAge)
	switch {
	case backup.State == guardposture.BackupFresh, kept:
		if s.View.BackupGap() {
			j.add(BackupUnknown, &s.Facts, nil)
		}
	case backup.State == guardposture.BackupStale, last != nil && j.in.Now.Sub(*last) > maxAge:
		j.add(BackupOverdue, &s.Facts, last)
	case backup.NoBackup():
		j.add(BackupMissing, &s.Facts, nil)
	default:
		j.add(BackupUnknown, &s.Facts, nil)
	}
}

// newestRunFailed is when the newest backup run failed, nil when it did not or a
// backup is newer. The newest result counts, not the last good one.
func newestRunFailed(runs []controlplane.BackupRunFact, last *time.Time) *time.Time {
	var newest *controlplane.BackupRunFact
	for i := range runs {
		if newest == nil || runs[i].At.After(newest.At) {
			newest = &runs[i]
		}
	}
	if newest == nil || newest.State != "failed" || last != nil && !newest.At.After(*last) {
		return nil
	}
	at := newest.At.UTC()
	return &at
}

//nolint:gocyclo // one decision table, in the order of what counts most
func (j *judge) restoreTest(s *Server, read bool) {
	drill, check, last := s.View.Recovery.RestoreDrill, s.Facts.RestoreCheck, s.lastRestoreTest()
	maxAge := guardposture.DefaultPolicy().RestoreDrillMaxAge
	// One job that was cut off is repeated the next night and proves nothing.
	if check != nil && check.FailedAt != nil && (check.FailureCode != jobs.RestoreCheckInterrupted || check.Failures > 1) &&
		(last == nil || check.FailedAt.After(*last)) {
		j.add(RestoreTestFailed, &s.Facts, check.FailedAt)
		return
	}
	// The scheduled test proved it and the Guard has not read that yet.
	proven := last != nil && last != s.Facts.LastRestoreAt
	switch {
	case drill.State == guardposture.DrillVerified && last != nil, proven && guardposture.Within(last, j.in.Now, maxAge):
	case drill.State == guardposture.DrillStale, last != nil && j.in.Now.Sub(*last) > maxAge:
		// Without a schedule nobody repeats the test here: this Homelab cannot run
		// it (composeRestoreChecker), the server's StackKits cannot, or the first
		// pass over a new home is still to come. A backup that was restored once is
		// then a fact of the verdict, which names the day, and no gap. With a
		// schedule the old test is overdue.
		if check != nil || last == nil {
			j.addWaitingTest(s, RestoreTestOverdue, last)
		}
	case guardposture.Within(last, j.in.Now, maxAge) && s.View.Recovery.Backup.State != guardposture.BackupFresh:
		// A current proof is on record; only the report about it is old. Whether
		// the backup itself still counts is judged above.
	case !read, drill.State != guardposture.DrillVerified && drill.ReasonCode != guardposture.ReasonNoReceipt:
		j.add(RestoreTestUnknown, &s.Facts, nil)
	default:
		j.addWaitingTest(s, RestoreTestMissing, nil)
	}
}

// addWaitingTest names what a person can do about a test that is due and cannot
// start, and on which server. Everything else Homelab settles by itself.
func (j *judge) addWaitingTest(s *Server, otherwise Code, last *time.Time) {
	code, server := otherwise, &s.Facts
	waiting := ""
	if s.Facts.RestoreCheck != nil {
		waiting = s.Facts.RestoreCheck.WaitingCode
	}
	switch {
	case s.Facts.Unconfirmed:
		code = RestoreTestUnconfirmed
	case waiting == jobs.RestoreCheckNoRoom:
		code = RestoreTestNoRoom
	case waiting == jobs.RestoreCheckServerOff:
		code = RestoreTestServerOff
	case waiting == jobs.RestoreCheckHomeOff:
		// The home server has to approve the test of this one. When it is back, or
		// was only slow that night, nobody has to do anything.
		if home := j.otherServerOff(s); home != nil {
			code, server = RestoreTestServerOff, home
		}
	case waiting == jobs.RestoreCheckOwnerDecision:
		code = BackupBlocked
	}
	// The test of the home server can wait for the same reason.
	for _, reason := range j.reasons {
		if reason.Code == code && reason.ServerID == server.ServerID {
			return
		}
	}
	j.add(code, server, last)
}

// otherServerOff is the other server of the home when that one is off.
func (j *judge) otherServerOff(s *Server) *controlplane.ServerProtectionFacts {
	for i := range j.in.Servers {
		if other := &j.in.Servers[i].Facts; other.ServerID != s.Facts.ServerID && (other.WorkerID == "" || !other.Online) {
			return other
		}
	}
	return nil
}

func (j *judge) remoteCopy(s *Server) {
	var fact *controlplane.RemoteCopyFact
	if s.Backup != nil {
		fact = s.Backup.RemoteCopy
	}
	if fact == nil {
		if j.in.PlansApply || s.Backup == nil {
			j.add(RemoteCopyUnknown, &s.Facts, nil)
		}
		return
	}
	if fact.RecoveryKeyMissing {
		j.add(RecoveryKeyMissing, &s.Facts, nil)
	}
	switch fact.State {
	case controlplane.RemoteCopyPending, controlplane.RemoteCopyRunning:
		j.add(RemoteCopyMissing, &s.Facts, nil)
	case controlplane.RemoteCopyPresent:
		maxAge := fact.MaxAge()
		switch {
		case fact.FailedAt != nil && fact.FailureReason != controlplane.RemoteCopyFailureUnreachable:
			j.add(RemoteCopyFailed, &s.Facts, fact.FailedAt)
		case fact.LastCopyAt != nil && j.in.Now.Sub(*fact.LastCopyAt) > maxAge:
			j.add(RemoteCopyOverdue, &s.Facts, fact.LastCopyAt)
		case !guardposture.Within(fact.LastCopyAt, j.in.Now, maxAge):
			// No time, or one from the future: nobody knows how old it is.
			j.add(RemoteCopyUnknown, &s.Facts, nil)
		default:
			// A try that only found the server off changes nothing before the
			// newest copy is too old.
			j.remotePhotos(s, fact, maxAge)
		}
	case controlplane.RemoteCopyNotIncluded, controlplane.RemoteCopyPaused, controlplane.RemoteCopyEnding:
		// The plan adds the copy. Without it the home's own backup still protects
		// it (D-2026-12-21-17), so this is a fact of the verdict and no gap.
	default:
		j.add(RemoteCopyUnknown, &s.Facts, nil)
	}
}

// remotePhotos: a plan that includes the photos promises their copy too.
//
//nolint:gocyclo // one closed table: what is on record about each copy
func (j *judge) remotePhotos(s *Server, fact *controlplane.RemoteCopyFact, maxAge time.Duration) {
	if !fact.Photos {
		return
	}
	var missing, failed, undated bool
	var overdue *time.Time
	for _, library := range fact.PhotoCopies {
		switch {
		case library.LastCopyAt == nil:
			missing = true
		case library.State == "failed":
			failed = true
		case j.in.Now.Sub(*library.LastCopyAt) > maxAge && (overdue == nil || library.LastCopyAt.Before(*overdue)):
			overdue = library.LastCopyAt
		case !guardposture.Within(library.LastCopyAt, j.in.Now, maxAge):
			undated = undated || library.LastCopyAt.After(j.in.Now)
		}
	}
	for _, library := range s.Libraries {
		// A library that came with the present setup waits for its first copy.
		if library.Separate && remotePhotoCopy(fact, library) == nil && !guardposture.Within(s.AppliedAt, j.in.Now, maxAge) {
			missing = true
		}
	}
	switch {
	case missing:
		j.add(RemoteCopyMissing, &s.Facts, nil)
	case failed:
		j.add(RemoteCopyFailed, &s.Facts, nil)
	case overdue != nil:
		j.add(RemoteCopyOverdue, &s.Facts, overdue)
	case undated:
		j.add(RemoteCopyUnknown, &s.Facts, nil)
	}
}

// remotePhotoCopy is the copy of one library in the store of the plan.
func remotePhotoCopy(fact *controlplane.RemoteCopyFact, library guardposture.LibraryBackup) *controlplane.RemotePhotoCopyFact {
	if fact == nil {
		return nil
	}
	for i := range fact.PhotoCopies {
		if copied := &fact.PhotoCopies[i]; strings.EqualFold(copied.App, library.App) && (copied.Component == "" || copied.Component == library.Component) {
			return copied
		}
	}
	return nil
}

func (j *judge) photos(s *Server) {
	var fact *controlplane.RemoteCopyFact
	if s.Backup != nil {
		fact = s.Backup.RemoteCopy
	}
	var missing, unknown bool
	for _, library := range s.Libraries {
		switch copied := remotePhotoCopy(fact, library); {
		case library.State == guardposture.LibraryIncluded:
		case library.State != guardposture.LibraryExcluded:
			unknown = true
		case copied != nil && copied.State != "failed" && guardposture.Within(copied.LastCopyAt, j.in.Now, fact.MaxAge()):
			// Too large for the server's own disk, and safe in the store.
		case guardposture.Within(s.AppliedAt, j.in.Now, guardposture.DefaultPolicy().BackupMaxAge):
			// The setup changed since the last night, and the photos are copied
			// after the nightly backup. Nobody has to do anything yet.
			unknown = true
		default:
			missing = true
		}
	}
	if missing {
		j.add(PhotosNotBackedUp, &s.Facts, nil)
	}
	if unknown {
		j.add(PhotosUnknown, &s.Facts, nil)
	}
}

func (j *judge) sorted() []Reason {
	rank := func(code Code) int {
		return slices.IndexFunc(order, func(known struct {
			code    Code
			handler string
		}) bool {
			return known.code == code
		})
	}
	slices.SortStableFunc(j.reasons, func(a, b Reason) int { return rank(a.Code) - rank(b.Code) })
	if j.reasons == nil {
		return []Reason{}
	}
	return j.reasons
}

// oldest is the worst of the servers' newest times, nil when one has none.
func oldest(servers []Server, of func(Server) *time.Time) *time.Time {
	var worst *time.Time
	for _, server := range servers {
		at := of(server)
		if at == nil {
			return nil
		}
		if worst == nil || at.Before(*worst) {
			worst = at
		}
	}
	return worst
}

// remoteCopyRank orders the states from the worst to the best, so that a home
// of two servers shows the copy that needs attention.
var remoteCopyRank = []string{remoteCopyStateUnread, controlplane.RemoteCopyPending, controlplane.RemoteCopyRunning, controlplane.RemoteCopyEnding,
	controlplane.RemoteCopyPaused, controlplane.RemoteCopyNotIncluded, controlplane.RemoteCopyPresent}

func remoteCopyOf(in Input) RemoteCopy {
	out := RemoteCopy{State: remoteCopyStateUnread}
	for i, server := range in.Servers {
		state := remoteCopyStateUnread
		var fact controlplane.RemoteCopyFact
		if server.Backup != nil && server.Backup.RemoteCopy != nil {
			fact = *server.Backup.RemoteCopy
			state = fact.State
		} else if server.Backup != nil && !in.PlansApply {
			state = controlplane.RemoteCopyNotIncluded
		}
		older := state == out.State && fact.LastCopyAt != nil && (out.LastCopyAt == nil || fact.LastCopyAt.Before(*out.LastCopyAt))
		if i > 0 && slices.Index(remoteCopyRank, state) >= slices.Index(remoteCopyRank, out.State) && !older {
			continue
		}
		out = RemoteCopy{State: state, LastCopyAt: fact.LastCopyAt, KeptUntil: fact.KeptUntil}
	}
	if out.LastCopyAt != nil {
		age := int64(max(in.Now.Sub(*out.LastCopyAt), 0) / time.Second)
		out.AgeSeconds = &age
	}
	return out
}

func dataKinds(servers []Server) []DataKind {
	kinds := []DataKind{}
	for _, server := range servers {
		var fact *controlplane.RemoteCopyFact
		if server.Backup != nil {
			fact = server.Backup.RemoteCopy
		}
		if fact != nil && fact.HomeRecordAt != nil {
			kinds = append(kinds, DataKind{Kind: "settings_and_keys", ServerID: server.Facts.ServerID, RemoteCopyAt: fact.HomeRecordAt})
		}
		for _, library := range server.Libraries {
			if library.App == "" {
				continue
			}
			kind := DataKind{Kind: "photos", ServerID: server.Facts.ServerID, App: library.App, Backup: library.State}
			for _, tested := range server.Photos {
				if tested.PhotoLibrary != nil && tested.App == library.App && tested.Component == library.Component {
					kind.RestoreTest = tested.Verdict
				}
			}
			if copied := remotePhotoCopy(fact, library); copied != nil {
				kind.RemoteCopyAt = copied.LastCopyAt
			}
			kinds = append(kinds, kind)
		}
	}
	return kinds
}
