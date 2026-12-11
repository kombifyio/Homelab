package updateclient

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/internal/semverlite"
)

// D-2026-12-10-02: support the last ten published releases OR ninety days,
// whichever admits more. These are channel windows, never latest-only floors.
const (
	SupportedReleaseCount = 10
	SupportedReleaseAge   = 90 * 24 * time.Hour
)

// PublishedRelease is publication metadata supplied by the channel authority.
// Callers supply the complete channel history, not just its latest manifest.
type PublishedRelease struct {
	Version     string
	Channel     string
	PublishedAt time.Time
}

// SupportedWindowBoundary returns the oldest version still supported in channel.
// Publication order, not version arithmetic, determines the last ten releases.
func SupportedWindowBoundary(releases []PublishedRelease, channel string, now time.Time) (string, error) {
	var history []PublishedRelease
	seen := map[semverlite.Version]int{}
	for _, release := range releases {
		if release.Channel != channel {
			continue
		}
		release.Version = strings.TrimPrefix(strings.TrimSpace(release.Version), "v")
		version, err := semverlite.Parse(release.Version)
		if err != nil {
			return "", err
		}
		if release.PublishedAt.IsZero() || release.PublishedAt.After(now) {
			return "", fmt.Errorf("updateclient: invalid publication %q", release.Version)
		}
		version.Build = ""
		if index, exists := seen[version]; exists {
			// Aliases count once, at their first publication; build metadata
			// cannot renew a release's age or displace another supported release.
			if release.PublishedAt.Before(history[index].PublishedAt) {
				history[index] = release
			}
			continue
		}
		seen[version] = len(history)
		history = append(history, release)
	}
	if len(history) == 0 {
		return "", fmt.Errorf("updateclient: publication history required for channel %q", channel)
	}
	sort.Slice(history, func(i, j int) bool { return history[i].PublishedAt.After(history[j].PublishedAt) })
	boundary := history[0].Version
	for i, release := range history {
		if i >= SupportedReleaseCount && !release.PublishedAt.After(now.Add(-SupportedReleaseAge)) {
			continue
		}
		if order, _ := semverlite.CompareStrings(release.Version, boundary); order < 0 {
			boundary = release.Version
		}
	}
	return boundary, nil
}

func validateWindowFloor(cfg Config, now time.Time) error {
	boundary, err := SupportedWindowBoundary(cfg.ChannelReleases, cfg.Channel, now)
	if err != nil {
		return err
	}
	if order, _ := semverlite.CompareStrings(cfg.MinSupportedVersion, boundary); order > 0 {
		return fmt.Errorf("updateclient: MinSupportedVersion %s excludes supported release %s", cfg.MinSupportedVersion, boundary)
	}
	// An initial one-release channel needs no floor. Refuse a latest-only floor
	// even there; otherwise the next publisher can silently perpetuate the lock.
	older := false
	for _, release := range cfg.ChannelReleases {
		if release.Channel == cfg.Channel {
			if order, _ := semverlite.CompareStrings(strings.TrimPrefix(strings.TrimSpace(release.Version), "v"), cfg.MinSupportedVersion); order > 0 {
				older = true
			}
		}
	}
	if !older {
		return fmt.Errorf("updateclient: MinSupportedVersion must precede the channel's latest release")
	}
	return nil
}
