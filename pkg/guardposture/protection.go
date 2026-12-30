package guardposture

import (
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// ObservationMaxAge is how old the newest report may be before a fact it
// carries is no longer current.
func (p Policy) ObservationMaxAge() time.Duration { return p.Normalize().observationMaxAge() }

// Within reports that something happened, and no longer ago than maxAge. A time
// from the future counts only within the clock skew every receipt may have.
func Within(at *time.Time, now time.Time, maxAge time.Duration) bool {
	if at == nil || at.IsZero() {
		return false
	}
	age := now.Sub(*at)
	return age >= -maxClockSkew && age <= maxAge
}

// NoBackup reports a reason of an unknown backup that says there is none, as
// opposed to one that could not be read: StackKits answered and named no
// authenticated receipt, or the server makes no backup by itself.
func (b BackupView) NoBackup() bool {
	if b.State != RecoveryUnknown || b.LastSnapshotAt != nil {
		return false
	}
	switch b.ReasonCode {
	case ReasonNoReceipt, reasonBackupNotConfigured, reasonBackupSourceAbsent, reasonModernCloudNoBackup, stackkitcommand.BackupConfigurationStale:
		return true
	}
	return false
}

// BackupGap reports that the newest look at the backup, whatever its age, found
// a snapshot nobody can vouch for: the repository did not open, or a change that
// did not finish left applications no backup holds.
func (v View) BackupGap() bool { return v.backupGap }

func backupGap(posture *Posture) bool {
	return posture != nil && posture.Backup.Status == ObservationObserved &&
		(!posture.Backup.Ready || stackkitcommand.BackupLeavesApplicationsOut(posture.Backup.ReasonCode))
}

// BackupRunFailed reports that the newest look, whatever its age, found the last
// backup the server started by itself without a result.
func (v View) BackupRunFailed() bool { return v.runFailed }

func backupRunFailed(posture *Posture) bool {
	return posture != nil && posture.Backup.Status == ObservationObserved && posture.Backup.ReasonCode == stackkitcommand.BackupRunFailed
}

// LookedAt is when the server really read the backup the newest report is about,
// nil when the record does not say so. Most reports repeat an older look, and
// only a photo library carries its time.
func (v View) LookedAt() *time.Time { return v.lookedAt }

func lookedAt(posture *Posture) *time.Time {
	if posture == nil || posture.Backup.Status != ObservationObserved {
		return nil
	}
	return newestLook(posture.Backup.PhotoLibraries)
}

// StoredLook is LookedAt for the photo record as the store keeps it.
func StoredLook(record []byte) *time.Time {
	var libraries []PhotoLibrary
	if len(record) == 0 || json.Unmarshal(record, &libraries) != nil {
		return nil
	}
	return newestLook(libraries)
}

func newestLook(libraries []PhotoLibrary) *time.Time {
	var newest *time.Time
	for i := range libraries {
		if at := libraries[i].ObservedAt.UTC(); !at.IsZero() && (newest == nil || at.After(*newest)) {
			newest = &at
		}
	}
	return newest
}

// ProofStands reports whether the receipt of a scheduled restore test still
// speaks for itself although the Guard does not name it. It ends with the first
// look at the backup after the test. Where the record does not say when that was,
// a report counts as such a look once it is later than any repeated older one can
// be: a look is repeated for BackupLookMaxAge, a report for the observation bound.
func (p Policy) ProofStands(proven time.Time, reported, looked *time.Time) bool {
	if looked != nil {
		return !looked.After(proven)
	}
	return reported == nil || !reported.After(proven.Add(BackupLookMaxAge+p.ObservationMaxAge()))
}

// receiptRecorded is the state of an authenticated receipt.
const receiptRecorded = "recorded"

// Whether a photo library is in the backup on the server.
const (
	LibraryIncluded = "included"
	LibraryExcluded = "excluded"
	LibraryUnknown  = "unknown"
)

// LibraryBackup is what the newest look at the backup says about one photo
// library, for the verdict about the home. Unlike PhotoProtection it is not
// bound to the present Apply: adding an application does not undo the copy of
// the photos that was made before. It proves no restore.
type LibraryBackup struct {
	App, Component string
	State          string
	// Separate: the library is not in the snapshot of the server. It has, or
	// gets, a copy of its own.
	Separate bool
	planHash string
}

// LibraryBackups returns the photo libraries on record for the owner of the
// server. A record of an earlier Apply counts as long as its application is
// still there. A record that cannot be used is one library of unknown state, so
// that it never reads as no photos.
func (v View) LibraryBackups(owner, server, plan string, applied map[string]bool) []LibraryBackup {
	if len(v.photos.backups) == 0 {
		return nil
	}
	if owner == "" || server == "" || v.photos.owner != owner || v.photos.server != server {
		return []LibraryBackup{{State: LibraryUnknown}}
	}
	var out []LibraryBackup
	for _, library := range v.photos.backups {
		if library.App != "" && plan != "" && library.planHash != plan && !applied[library.App] {
			continue // removed since
		}
		out = append(out, library)
	}
	return out
}

//nolint:gocyclo // one closed table: what the record says about a library
func (p Policy) libraryBackups(posture *Posture, now time.Time) []LibraryBackup {
	if posture == nil || posture.Backup.Status != ObservationObserved {
		return nil
	}
	record := posture.Backup
	unusable := []LibraryBackup{{State: LibraryUnknown}}
	if record.PhotosUnusable || len(record.PhotoLibraries) > 8 {
		return unusable
	}
	newest := record.Ready && record.SnapshotState == receiptRecorded && Within(record.LastSnapshotAt, now, p.BackupMaxAge)
	seen := map[[3]string]bool{}
	var out []LibraryBackup
	for i := range record.PhotoLibraries {
		library := &record.PhotoLibraries[i]
		key := [3]string{library.App, library.Component, library.Library}
		if seen[key] || !library.valid() {
			return unusable
		}
		seen[key] = true
		backup := LibraryBackup{App: library.App, Component: library.Component, State: LibraryUnknown, Separate: library.Excluded, planHash: library.PlanHash}
		included := false
		switch {
		case library.Excluded && library.Copy == nil:
			backup.State = LibraryExcluded
		case len(library.ExcludedFolders) > 0:
			// A part of it is left out, so nobody can call it complete.
		case library.Copy != nil:
			included = Within(&library.Copy.CompletedAt, now, p.BackupMaxAge)
		case library.Snapshot == nil:
			// StackKits names the snapshot of a library only for the very Apply it
			// was made under. The newest snapshot it reports at all was made from
			// the present sources, and this library is one of them.
			included = newest
		default:
			included = newest && library.Snapshot.Available &&
				library.Snapshot.CapturedAt.UTC().Truncate(time.Microsecond).Equal(record.LastSnapshotAt.UTC().Truncate(time.Microsecond))
		}
		if included {
			backup.State = LibraryIncluded
		}
		out = append(out, backup)
	}
	return out
}
