package guardrelease

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// D-2026-12-10-02: support the last ten published releases OR ninety days,
// whichever admits more. Specific bad versions/digests may still be revoked.
const (
	SupportedReleaseCount = 10
	SupportedReleaseAge   = 90 * 24 * time.Hour
)

// PublishedRelease is native GitHub publication metadata. Supply complete
// history; drafts and other product/channel tag lines do not count.
type PublishedRelease struct {
	Tag               string    `json:"tag_name"`
	PublishedAt       time.Time `json:"published_at"`
	Draft             bool      `json:"draft"`
	HasManifestAssets bool      `json:"has_manifest_assets,omitempty"`
}

// SupportedWindowBoundary returns the oldest supported X.Y.Z release in a tag
// line (guard-v for Guard, v for stable StackKits). Missing history is an error.
func SupportedWindowBoundary(history []PublishedRelease, prefix string, now time.Time) (string, error) {
	var releases []PublishedRelease
	seen := map[[3]int]bool{}
	for _, release := range history {
		if release.Draft || !strings.HasPrefix(release.Tag, prefix) {
			continue
		}
		version := strings.TrimPrefix(release.Tag, prefix)
		parsed, ok := parseVersion(version)
		if !ok {
			continue
		} // Prerelease tags belong to separate channels.
		if release.PublishedAt.IsZero() || release.PublishedAt.After(now) || seen[parsed] {
			return "", fmt.Errorf("invalid or duplicate publication %q", release.Tag)
		}
		seen[parsed] = true
		release.Tag = version
		releases = append(releases, release)
	}
	if len(releases) == 0 {
		return "", fmt.Errorf("publication history required for %s channel", prefix)
	}
	sort.Slice(releases, func(i, j int) bool { return releases[i].PublishedAt.After(releases[j].PublishedAt) })
	boundary := releases[0].Tag
	for i, release := range releases {
		if i >= SupportedReleaseCount && !release.PublishedAt.After(now.Add(-SupportedReleaseAge)) {
			continue
		}
		if order, _ := CompareVersions(release.Tag, boundary); order < 0 {
			boundary = release.Tag
		}
	}
	return boundary, nil
}

// ValidateSupportedWindow is a publish/configuration check, not a client gate:
// installed Guards never fetch release history or require the latest version.
func (m *Manifest) ValidateSupportedWindow(history []PublishedRelease, now time.Time, retained *Manifest) error {
	return (Floor{MinimumAdmittedVersion: m.MinimumAdmittedVersion}).ValidateSupportedWindow(history, "guard-v", now, retained)
}

// ValidateSupportedWindow also checks an accumulated floor at configuration
// time. Revocations and the anti-rollback issuance clock remain independent.
func (f Floor) ValidateSupportedWindow(history []PublishedRelease, prefix string, now time.Time, retained *Manifest) error {
	if _, ok := parseVersion(f.MinimumAdmittedVersion); !ok {
		return fmt.Errorf("invalid minimum admitted version %q", f.MinimumAdmittedVersion)
	}
	if retained != nil {
		if order, valid := CompareVersions(f.MinimumAdmittedVersion, retained.MinimumAdmittedVersion); !valid || order < 0 {
			return fmt.Errorf("minimum admitted version %s lowers or invalidates the retained security floor", f.MinimumAdmittedVersion)
		}
	}
	boundary, err := SupportedWindowBoundary(history, prefix, now)
	if err != nil {
		return err
	}
	if order, _ := CompareVersions(f.MinimumAdmittedVersion, boundary); order > 0 {
		if retained == nil {
			return fmt.Errorf("minimum admitted version %s excludes supported release %s", f.MinimumAdmittedVersion, boundary)
		}
		if order, valid := CompareVersions(f.MinimumAdmittedVersion, retained.MinimumAdmittedVersion); !valid || order > 0 {
			return fmt.Errorf("minimum admitted version %s raises the retained security floor against supported release %s", f.MinimumAdmittedVersion, boundary)
		}
	}
	// Even an initial one-release channel must not establish a latest-only floor.
	for _, release := range history {
		if release.Draft || !strings.HasPrefix(release.Tag, prefix) {
			continue
		}
		if order, ok := CompareVersions(strings.TrimPrefix(release.Tag, prefix), f.MinimumAdmittedVersion); ok && order > 0 {
			return nil
		}
	}
	return fmt.Errorf("minimum admitted version must precede the channel's latest release")
}
