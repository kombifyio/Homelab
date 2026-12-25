package guardposture

import (
	"regexp"
	"time"
)

// Closed subset of StackKits backup status history.photoLibraries.
// No repository URL, host path, user filename or authority material.
type PhotoLibrary struct {
	App             string    `json:"app"`
	Component       string    `json:"component"`
	Library         string    `json:"library"`
	Storage         string    `json:"storage"`
	ApplyHash       string    `json:"apply_hash"`
	PlanHash        string    `json:"plan_hash"`
	Destination     string    `json:"destination"`
	ObservedAt      time.Time `json:"observed_at"`
	Excluded        bool      `json:"excluded,omitempty"`
	ExcludedFolders []string  `json:"excluded_folders,omitempty"`
	// Copy is the library's own copy when the node snapshot leaves it out. The
	// projection turns it into the coverage; it is not shown by itself.
	Copy     *PhotoCopy     `json:"copy,omitempty"`
	Snapshot *PhotoSnapshot `json:"snapshot,omitempty"`
	Drill    *PhotoDrill    `json:"drill,omitempty"`
}

// PhotoCopy says where the newest separate copy of a library is.
type PhotoCopy struct {
	Place       string    `json:"place"`
	CompletedAt time.Time `json:"completed_at"`
}

type PhotoSnapshot struct {
	Anchor        string    `json:"anchor"`
	SnapshotID    string    `json:"snapshot_id"`
	ObjectVersion string    `json:"object_version"`
	CopySet       bool      `json:"copy_set"`
	CapturedAt    time.Time `json:"captured_at"`
	Available     bool      `json:"available"`
}

type PhotoDrill struct {
	Scope       string `json:"scope"`
	Storage     string `json:"storage"`
	Destination string `json:"destination"`
	App         string `json:"app"`
	Library     string `json:"library"`
	Component   string `json:"component"`
	Result      string `json:"result"`
	PhotoSnapshot
	VerifiedAt   time.Time `json:"verified_at"`
	ResultID     string    `json:"result_id"`
	TreeDigest   string    `json:"tree_digest"`
	SampleDigest string    `json:"sample_digest,omitempty"`
}

var (
	photoRef    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	photoDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	photoFolder = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*(/[a-zA-Z0-9][a-zA-Z0-9_.-]*)*$`)
)

// ValidPhotoLibraries rejects the whole section before forwarding or storage.
// A malformed replacement must clear any previous success. That there was one is
// told by PhotoLibrariesUnusable.
func ValidPhotoLibraries(rows []PhotoLibrary) []PhotoLibrary {
	if len(rows) > 8 {
		return nil
	}
	for _, row := range rows {
		if !row.valid() {
			return nil
		}
	}
	return rows
}

func (s PhotoSnapshot) valid(at time.Time) bool {
	return photoDigest.MatchString(s.Anchor) && photoDigest.MatchString(s.SnapshotID) && photoDigest.MatchString(s.ObjectVersion) && !s.CapturedAt.IsZero() && !s.CapturedAt.After(at)
}

func (l PhotoLibrary) valid() bool {
	if !photoRef.MatchString(l.App) || !photoRef.MatchString(l.Component) || !photoRef.MatchString(l.Library) ||
		!photoDigest.MatchString(l.PlanHash) || !photoDigest.MatchString(l.ApplyHash) || !photoDigest.MatchString(l.Storage) || !photoDigest.MatchString(l.Destination) ||
		l.ObservedAt.IsZero() || len(l.ExcludedFolders) > 8 {
		return false
	}
	for _, f := range l.ExcludedFolders {
		if len(f) > 128 || !photoFolder.MatchString(f) {
			return false
		}
	}
	if c := l.Copy; c != nil && (!l.Excluded || (c.Place != "drive" && c.Place != "server") || c.CompletedAt.IsZero()) {
		return false
	}
	if l.Excluded {
		return l.Snapshot == nil && l.Drill == nil
	}
	if l.Snapshot != nil && !l.Snapshot.valid(l.ObservedAt) {
		return false
	}
	d := l.Drill
	if d == nil {
		return true
	}
	integrity := d.Scope == "library" && photoDigest.MatchString(d.TreeDigest) && (d.SampleDigest == "" || photoDigest.MatchString(d.SampleDigest)) ||
		d.Scope == "sample" && d.TreeDigest == "" && photoDigest.MatchString(d.SampleDigest)
	return integrity && d.Result == "passed" && d.App == l.App && d.Library == l.Library && d.Component == l.Component &&
		d.Storage == l.Storage && d.Destination == l.Destination && d.valid(d.VerifiedAt) && !d.VerifiedAt.After(l.ObservedAt) &&
		photoDigest.MatchString(d.ResultID)
}

// PhotoProtection is exposed only through the authorized backup read.
// A sample is additional evidence within a separately verified volume tree.
type PhotoProtection struct {
	*PhotoLibrary
	Exclusions []PhotoExclusion `json:"excluded_folders,omitempty"`
	Coverage   string           `json:"coverage"`
	Verdict    string           `json:"verdict"`
	Source     string           `json:"source"`
	NextAction string           `json:"next_action"`
	ExpiresAt  *time.Time       `json:"expires_at,omitempty"`
}

type PhotoExclusion struct {
	Folder     string `json:"folder"`
	Verdict    string `json:"verdict"`
	Source     string `json:"source"`
	NextAction string `json:"next_action"`
}

// PhotoLibrariesUnusable reports libraries that ValidPhotoLibraries rejects.
func PhotoLibrariesUnusable(rows []PhotoLibrary) bool {
	return len(rows) > 0 && ValidPhotoLibraries(rows) == nil
}

// ForwardedPhotoLibraries is what a Guard reports. Of a list that cannot be used
// nothing leaves the server but one empty entry, which is unusable too: so the
// control plane knows that there are photos. It is no field of its own because a
// control plane refuses a report with a field it does not know; an earlier one
// drops this entry, as it drops every unusable list.
func ForwardedPhotoLibraries(rows []PhotoLibrary) []PhotoLibrary {
	if PhotoLibrariesUnusable(rows) {
		return []PhotoLibrary{{}}
	}
	return ValidPhotoLibraries(rows)
}

type photoView struct {
	server, owner string
	rows          []PhotoProtection
	backups       []LibraryBackup
}

func (p Policy) projectPhotos(posture *Posture, now time.Time) photoView {
	if posture == nil {
		return photoView{}
	}
	r := posture.Backup
	if r.Status != ObservationObserved || r.ReasonCode != "" || r.ReportedAt.After(now) || now.Sub(r.ReportedAt) > p.observationMaxAge() ||
		len(r.PhotoLibraries) > 8 {
		return photoView{}
	}
	out := photoView{server: posture.ServerID, owner: posture.OwnerSubjectID}
	seen := map[[3]string]bool{}
	for i := range r.PhotoLibraries {
		l := &r.PhotoLibraries[i]
		copied := l.Copy
		key := [3]string{l.App, l.Component, l.Library}
		if seen[key] || !l.valid() || l.ObservedAt.After(now) || now.Sub(l.ObservedAt) > BackupLookMaxAge+p.observationMaxAge() {
			return photoView{}
		}
		seen[key] = true
		expires := l.ObservedAt.Add(BackupLookMaxAge + p.observationMaxAge())
		if limit := r.ReportedAt.Add(p.observationMaxAge()); limit.Before(expires) {
			expires = limit
		}
		v := PhotoProtection{PhotoLibrary: l, Coverage: "unknown", Verdict: "unknown", Source: "guard_backup_status", NextAction: "recheck_status", ExpiresAt: &expires}
		for _, folder := range l.ExcludedFolders {
			v.Exclusions = append(v.Exclusions, PhotoExclusion{Folder: folder, Verdict: "excluded", Source: "guard_backup_status", NextAction: "review_exclusions"})
		}
		s, d := l.Snapshot, l.Drill
		if copied != nil {
			shown := *l
			shown.Excluded, shown.Copy = false, nil
			v.PhotoLibrary = &shown
			if !copied.CompletedAt.After(now) && now.Sub(copied.CompletedAt) <= p.BackupMaxAge && len(l.ExcludedFolders) == 0 {
				v.Coverage = "included"
				if limit := copied.CompletedAt.Add(p.BackupMaxAge); limit.Before(expires) {
					expires = limit
				}
			}
		} else if l.Excluded {
			v.Coverage, v.Verdict, v.NextAction = "excluded", "excluded", "review_exclusions"
		} else {
			current := r.Ready && s != nil && s.Available && r.SnapshotState == "recorded" && r.LastSnapshotAt != nil &&
				s.CapturedAt.UTC().Truncate(time.Microsecond).Equal(r.LastSnapshotAt.UTC().Truncate(time.Microsecond)) && now.Sub(s.CapturedAt) <= p.BackupMaxAge && len(l.ExcludedFolders) == 0
			if current {
				v.Coverage = "included"
				if limit := s.CapturedAt.Add(p.BackupMaxAge); limit.Before(expires) {
					expires = limit
				}
			}
			switch {
			case d != nil:
				v.Source = "isolated_photo_readback"
				v.Verdict, v.NextAction = "historical", "review_current_copy"
				if now.Sub(d.VerifiedAt) > p.RestoreDrillMaxAge {
					v.Verdict = "stale"
				}
				if current && d.PhotoSnapshot == *s && v.Verdict != "stale" {
					v.Verdict, v.NextAction = "verified", "compare_changes"
					if d.Scope == "sample" {
						v.Verdict = "sample_verified"
					}
					if limit := d.VerifiedAt.Add(p.RestoreDrillMaxAge); limit.Before(expires) {
						expires = limit
					}
				}
			case r.RestoreState == "recorded" && r.LastRestoreAt != nil && !r.LastRestoreAt.After(now):
				v.Verdict, v.NextAction = "server_only", "review_drill_scope"
			}
		}
		out.rows = append(out.rows, v)
	}
	return out
}

// OwnerPhotos requires both the current owner and a matching verified Apply.
// An unscoped posture view is also serialized on other surfaces, so its
// private fields must never expose an app, filename or repository there.
func (v View) OwnerPhotos(owner, server, plan, apply string, verified time.Time, workloads map[string]bool) []PhotoProtection {
	var out []PhotoProtection
	if owner != "" && server != "" && v.photos.owner == owner && v.photos.server == server && !verified.IsZero() {
		for _, row := range v.photos.rows {
			if row.PlanHash == plan && row.ApplyHash == apply && workloads[row.App] && !row.ObservedAt.Before(verified) &&
				(row.Snapshot == nil || !row.Snapshot.CapturedAt.Before(verified)) && (row.Drill == nil || !row.Drill.CapturedAt.Before(verified)) {
				out = append(out, row)
			}
		}
	}
	if len(out) == 0 {
		unknown := PhotoProtection{Coverage: "unknown", Verdict: "unknown", Source: "guard_backup_status", NextAction: "recheck_status"}
		if v.Recovery.RestoreDrill.State == DrillVerified || v.Recovery.RestoreDrill.State == DrillStale {
			unknown.Verdict, unknown.NextAction = "server_only", "review_drill_scope"
		}
		return []PhotoProtection{unknown}
	}
	return out
}
