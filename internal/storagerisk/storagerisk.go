// Package storagerisk is the one place that says what is at risk on the
// storage of a server, and what the person does first.
//
// The dashboard, the place applications are opened from, the Companion and Kubi
// read the same facts and judge nothing themselves. A fact carries closed codes
// and measured values, never text: a client words it. Facts are derived from
// what was observed at the read, so the same event and reason are one fact, and
// a fact is gone as soon as the observation that made it is: nothing is cleared
// by hand.
package storagerisk

import (
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/storageforecast"
)

// Code is the state the storage is in. The set is closed.
type Code string

const (
	// StorageFull: the server's own storage is full or about to be.
	StorageFull Code = "storage_full"
	// DriveFull: the drive of the second copy has no room for another copy.
	DriveFull Code = "drive_full"
	// DriveUnplugged: a drive that is in use is not connected.
	DriveUnplugged Code = "drive_unplugged"
	// DriveClosed: a drive kept for media is plugged in again but not opened.
	DriveClosed Code = "drive_closed"
	// PlacementMismatch: data that belongs on a drive was confirmed to lie on
	// the server instead.
	PlacementMismatch Code = "placement_mismatch"
	// CopyStale: the second copy is older than it may be.
	CopyStale Code = "copy_stale"
	// SingleCopy: the data exists once, on the server only.
	SingleCopy Code = "single_copy"
	// DriveAttached: a usable drive is connected and not used for anything.
	DriveAttached Code = "drive_attached"
)

// Class separates what can lose data from what is only a suggestion.
const (
	// ClassSafety stays until the observation that made it is gone. No client
	// may hide it.
	ClassSafety = "safety"
	// ClassTip may be dismissed by the person.
	ClassTip = "tip"
)

// The one safe step a person takes first. The set is closed.
const (
	ActionReconnectDrive = "reconnect_drive"
	ActionOpenDrive      = "open_drive"
	ActionFreeSpace      = "free_space"
	ActionReplaceDrive   = "replace_drive"
	ActionCopyNow        = "copy_now"
	ActionChooseDrive    = "choose_drive"
	ActionUseDrive       = "use_drive"
	ActionMoveData       = "move_data"
)

// What is not known about a fact. A client says it instead of a figure.
const (
	NoReliableTrend   = "NO_RELIABLE_TREND"
	FreeSpaceUnknown  = "FREE_SPACE_UNKNOWN"
	LastCopyUnknown   = "LAST_COPY_UNKNOWN"
	LastBackupUnknown = "LAST_BACKUP_UNKNOWN"
	UploadsUnknown    = "AFFECTED_UPLOADS_UNKNOWN"
	RemoteCopyUnknown = "REMOTE_COPY_UNKNOWN"
)

// Where a fact was observed.
const (
	SourceGuardFinding = "guard_finding"
	SourceDriveStatus  = "drive_status"
	SourceDiskHistory  = "disk_history"
)

const (
	severityCritical = "critical"
	severityWarning  = "warning"
	severityInfo     = "info"

	// fullPercent is where a server stops taking uploads reliably; nearlyFull
	// is where the person should act while nothing is lost yet.
	fullPercent       = 95.0
	nearlyFullPercent = 85.0
	// soonDays is how near a measured exhaustion has to be to be worth a line.
	soonDays = 30.0
)

// order is the priority, the most urgent first: what loses data now, what
// would lose it with the next fault, then the suggestion.
var order = []Code{StorageFull, DriveUnplugged, DriveClosed, PlacementMismatch, DriveFull, CopyStale, SingleCopy, DriveAttached}

// Upload names an application whose new uploads the fact is about.
type Upload struct {
	App       string `json:"app"`
	Component string `json:"component,omitempty"`
}

// Forecast is the measured trend of the storage, only where one holds.
type Forecast struct {
	// EarliestDays and LatestDays bound when the storage is full at the
	// observed growth; LatestDays is absent when no upper bound is known.
	EarliestDays float64  `json:"earliest_days"`
	LatestDays   *float64 `json:"latest_days,omitempty"`
}

// Details is what a person opens after the first line.
type Details struct {
	// AffectedUploads are the applications whose new uploads are not safe, or
	// do not arrive, while the fact stands. Homelab changes nothing inside
	// those applications and shows nothing there.
	AffectedUploads []Upload `json:"affected_uploads,omitempty"`
	// LastBackupAt is the last successful backup on the server.
	LastBackupAt *time.Time `json:"last_backup_at,omitempty"`
	// LastCopyAt is the last finished second copy.
	LastCopyAt *time.Time `json:"last_copy_at,omitempty"`
	// LossSince: what was added after this moment exists once only and is lost
	// if the server fails now.
	LossSince *time.Time `json:"loss_since,omitempty"`
	// Reconnect is the closed code of how to connect the drive again safely:
	// same_drive_any_port or same_drive_then_open.
	Reconnect   string   `json:"reconnect,omitempty"`
	UsedPercent *float64 `json:"used_percent,omitempty"`
	FreeBytes   *int64   `json:"free_bytes,omitempty"`
}

// Diagnostics is the technical part, shown last.
type Diagnostics struct {
	Source     string     `json:"source"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	// ReasonCode is the code of the observation the fact was made from.
	ReasonCode string `json:"reason_code,omitempty"`
	// Uncertainty names what is not known. It is never empty by omission: a
	// forecast that does not hold is NO_RELIABLE_TREND.
	Uncertainty []string  `json:"uncertainty"`
	Forecast    *Forecast `json:"forecast,omitempty"`
	// MigrationRequired: the first step does not settle it for good; the data
	// has to be moved to other storage later.
	MigrationRequired bool `json:"migration_required"`
}

// Fact is one thing at risk. ID is the same for the same event and reason on
// the same server and drive, so a client shows it once and can remember that a
// tip was dismissed.
type Fact struct {
	ID          string `json:"id"`
	Code        Code   `json:"code"`
	Class       string `json:"class"`
	Dismissible bool   `json:"dismissible"`
	// Severity is critical, warning or info.
	Severity   string `json:"severity"`
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name,omitempty"`
	// Purpose is backup or media for a fact about a drive.
	Purpose   string `json:"purpose,omitempty"`
	DriveName string `json:"drive_name,omitempty"`
	// NextAction is the one safe step to take first.
	NextAction  string      `json:"next_action"`
	Details     Details     `json:"details"`
	Diagnostics Diagnostics `json:"diagnostics"`

	drive string
}

// Drive is one drive as the server lists it.
type Drive struct {
	ID string
	// State is ready, blank, unusable, unplugged or closed.
	State string
	Name  string
	// Use is backup, media or empty.
	Use string
}

// Copy is the second copy as the server reports it.
type Copy struct {
	// State is not-selected, waiting-for-first-copy, current, not-connected,
	// outdated or failed.
	State       string
	Connected   bool
	Running     bool
	DriveName   string
	LastCopyAt  *time.Time
	FreeBytes   *int64
	FailureCode string
}

// Photo is how safe the photos of one application are.
type Photo struct {
	App, Component string
	// State is safe, older, waiting, needs_drive or failed.
	State string
	// Place is drive or server.
	Place string
}

// Disk is the measured share of the server's own storage.
type Disk struct {
	UsedPercent float64
	ObservedAt  time.Time
	Forecast    storageforecast.Forecast
}

// Server is everything one read knows about the storage of one server. A nil
// field was not read and decides nothing.
type Server struct {
	ID, Name string
	// DriveFinding is the open Guard finding about the backup drive:
	// disconnected, outdated or empty.
	DriveFinding string
	// Listed is true when Drives is what the server listed just now.
	Listed bool
	Drives []Drive
	Copy   *Copy
	Photos []Photo
	// Libraries are the photo libraries on record for the server.
	Libraries    []Upload
	LastBackupAt *time.Time
	// RemoteCopy is the state of the copy in another location; empty when it
	// was not read.
	RemoteCopy string
	Disk       *Disk
	ObservedAt *time.Time
}

// Judge returns the facts of the servers, the most urgent first, each event and
// reason once.
func Judge(servers []Server) []Fact {
	facts := []Fact{}
	for i := range servers {
		facts = append(facts, judge(&servers[i])...)
	}
	rank := func(f Fact) int { return slices.Index(order, f.Code) }
	slices.SortStableFunc(facts, func(a, b Fact) int {
		if a.Class != b.Class {
			if a.Class == ClassSafety {
				return -1
			}
			return 1
		}
		if d := severityRank(a.Severity) - severityRank(b.Severity); d != 0 {
			return d
		}
		return rank(a) - rank(b)
	})
	seen := map[string]bool{}
	return slices.DeleteFunc(facts, func(f Fact) bool {
		if seen[f.ID] {
			return true
		}
		seen[f.ID] = true
		return false
	})
}

func severityRank(severity string) int {
	return slices.Index([]string{severityCritical, severityWarning, severityInfo}, severity)
}

func judge(s *Server) []Fact {
	var out []Fact
	add := func(f Fact) {
		f.ServerID, f.ServerName = s.ID, s.Name
		f.Class, f.Dismissible = ClassSafety, false
		if f.Code == DriveAttached {
			f.Class, f.Dismissible = ClassTip, true
		}
		f.ID = strings.Join([]string{s.ID, string(f.Code), f.drive}, ":")
		if f.Diagnostics.ObservedAt == nil {
			f.Diagnostics.ObservedAt = s.ObservedAt
		}
		if f.Diagnostics.Uncertainty == nil {
			f.Diagnostics.Uncertainty = []string{}
		}
		out = append(out, f)
	}
	s.disk(add)
	unplugged := s.backupDrive(add)
	s.mediaDrives(add)
	s.singleCopy(add, unplugged)
	s.attached(add)
	return out
}

func (s *Server) disk(add func(Fact)) {
	d := s.Disk
	if d == nil {
		return
	}
	f := Fact{Code: StorageFull, NextAction: ActionFreeSpace, Diagnostics: Diagnostics{Source: SourceDiskHistory, ObservedAt: &d.ObservedAt}}
	f.Details.UsedPercent, f.Details.AffectedUploads, f.Details.LastBackupAt = &d.UsedPercent, s.Libraries, s.LastBackupAt
	if d.Forecast.FreeBytes == nil {
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, FreeSpaceUnknown)
	}
	soon := false
	if e := d.Forecast.Exhaustion; e != nil && d.Forecast.State != "insufficient_data" {
		f.Diagnostics.Forecast = &Forecast{EarliestDays: e.EarliestDays, LatestDays: e.LatestDays}
		soon = e.EarliestDays <= soonDays
	} else {
		// Without a trend that holds only the measured share decides.
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, NoReliableTrend)
		f.Diagnostics.ReasonCode = d.Forecast.Reason
	}
	switch {
	case d.UsedPercent >= fullPercent:
		f.Severity = severityCritical
	case d.UsedPercent >= nearlyFullPercent || soon:
		f.Severity = severityWarning
	default:
		return
	}
	// Deleting makes room once; a storage that keeps growing needs more of it.
	f.Diagnostics.MigrationRequired = soon || d.UsedPercent >= fullPercent
	add(f)
}

// backupDrive judges the second copy. It reports whether its drive is away.
func (s *Server) backupDrive(add func(Fact)) bool {
	f := Fact{Purpose: "backup", drive: "backup", Diagnostics: Diagnostics{Source: SourceDriveStatus}}
	f.Details.LastBackupAt, f.Details.AffectedUploads = s.LastBackupAt, s.Libraries
	c := s.Copy
	if c == nil {
		// Only the Guard's finding is known: it is old enough to tell, and says
		// nothing about when the last copy was made.
		f.Diagnostics.Source, f.Diagnostics.ReasonCode = SourceGuardFinding, s.DriveFinding
		f.Diagnostics.Uncertainty = []string{LastCopyUnknown}
		switch s.DriveFinding {
		case "":
			return false
		case "disconnected":
			f.Code, f.Severity, f.NextAction, f.Details.Reconnect = DriveUnplugged, severityWarning, ActionReconnectDrive, "same_drive_any_port"
		default:
			f.Code, f.Severity, f.NextAction = CopyStale, severityWarning, ActionCopyNow
		}
		s.unknowns(&f)
		add(f)
		return f.Code == DriveUnplugged
	}
	if c.Running {
		return false
	}
	f.DriveName, f.Details.LastCopyAt, f.Details.FreeBytes, f.Diagnostics.ReasonCode = c.DriveName, c.LastCopyAt, c.FreeBytes, c.State
	// What was added after the last copy exists once.
	f.Details.LossSince = c.LastCopyAt
	if c.LastCopyAt == nil {
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, LastCopyUnknown)
	}
	switch {
	case c.State == "not-connected" || c.State == "outdated" && !c.Connected:
		f.Code, f.Severity, f.NextAction, f.Details.Reconnect = DriveUnplugged, severityWarning, ActionReconnectDrive, "same_drive_any_port"
	case c.FailureCode == "drive_full":
		f.Code, f.Severity, f.NextAction = DriveFull, severityWarning, ActionReplaceDrive
		f.Diagnostics.ReasonCode, f.Diagnostics.MigrationRequired = c.FailureCode, true
	case c.State == "outdated" || c.State == "failed":
		f.Code, f.Severity, f.NextAction = CopyStale, severityWarning, ActionCopyNow
		if c.FailureCode != "" {
			f.Diagnostics.ReasonCode = c.FailureCode
		}
	default:
		return false
	}
	s.unknowns(&f)
	add(f)
	return f.Code == DriveUnplugged
}

// unknowns names what a fact about a copy cannot say.
func (s *Server) unknowns(f *Fact) {
	if s.LastBackupAt == nil {
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, LastBackupUnknown)
	}
	if len(f.Details.AffectedUploads) == 0 {
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, UploadsUnknown)
	}
}

// mediaDrives judges the drives kept for media, and what was meant to lie on a
// drive and was confirmed on the server.
func (s *Server) mediaDrives(add func(Fact)) {
	waiting := []Upload{}
	misplaced := []Upload{}
	for _, photo := range s.Photos {
		upload := Upload{App: photo.App, Component: photo.Component}
		if photo.State == "needs_drive" {
			waiting = append(waiting, upload)
			if photo.Place == "server" {
				misplaced = append(misplaced, upload)
			}
		}
	}
	away := false
	for _, drive := range s.Drives {
		if drive.Use != "media" || drive.State != "unplugged" && drive.State != "closed" {
			continue
		}
		away = true
		f := Fact{Code: DriveUnplugged, Severity: severityWarning, Purpose: "media", DriveName: drive.Name, drive: drive.ID,
			NextAction: ActionReconnectDrive, Diagnostics: Diagnostics{Source: SourceDriveStatus, ReasonCode: drive.State}}
		f.Details.Reconnect = "same_drive_then_open"
		if drive.State == "closed" {
			f.Code, f.NextAction = DriveClosed, ActionOpenDrive
		}
		f.Details.AffectedUploads, f.Details.LastBackupAt = waiting, s.LastBackupAt
		// What the applications took in since the last backup lies on the server
		// only, or was refused.
		f.Details.LossSince = s.LastBackupAt
		s.unknowns(&f)
		add(f)
	}
	// With the drive away the uploads wait for it; that is the fact above. A
	// mismatch is only what lies on the server while its drive is connected.
	if away || len(misplaced) == 0 {
		return
	}
	f := Fact{Code: PlacementMismatch, Severity: severityWarning, Purpose: "media", drive: "media", NextAction: ActionMoveData,
		Diagnostics: Diagnostics{Source: SourceDriveStatus, ReasonCode: "needs_drive", MigrationRequired: true}}
	f.Details.AffectedUploads, f.Details.LastBackupAt = misplaced, s.LastBackupAt
	s.unknowns(&f)
	add(f)
}

// singleCopy says that the data exists once. An unread copy decides nothing,
// and a drive that is away is its own, more exact fact.
func (s *Server) singleCopy(add func(Fact), unplugged bool) {
	c := s.Copy
	if c == nil || unplugged || c.State != "not-selected" && c.State != "waiting-for-first-copy" || c.Running {
		return
	}
	switch s.RemoteCopy {
	case "present", "running", "pending":
		return
	}
	f := Fact{Code: SingleCopy, Severity: severityWarning, NextAction: ActionChooseDrive, drive: "copy",
		Diagnostics: Diagnostics{Source: SourceDriveStatus, ReasonCode: c.State}}
	if c.State == "waiting-for-first-copy" {
		f.NextAction, f.DriveName = ActionCopyNow, c.DriveName
	}
	if s.RemoteCopy == "" || s.RemoteCopy == "unknown" {
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, RemoteCopyUnknown)
	}
	f.Details.LastBackupAt, f.Details.AffectedUploads = s.LastBackupAt, s.Libraries
	if s.LastBackupAt == nil {
		f.Diagnostics.Uncertainty = append(f.Diagnostics.Uncertainty, LastBackupUnknown)
	}
	add(f)
}

// attached suggests a use for a drive that is connected and used for nothing.
func (s *Server) attached(add func(Fact)) {
	if !s.Listed {
		return
	}
	for _, drive := range s.Drives {
		if drive.Use != "" || drive.State != "ready" && drive.State != "blank" {
			continue
		}
		add(Fact{Code: DriveAttached, Severity: severityInfo, DriveName: drive.Name, drive: drive.ID, NextAction: ActionUseDrive,
			Diagnostics: Diagnostics{Source: SourceDriveStatus, ReasonCode: drive.State}})
	}
}
