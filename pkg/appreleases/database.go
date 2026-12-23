package appreleases

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
)

// Database is one database or cache product of the feed with its release
// lines, newest first.
type Database struct {
	Product string         `json:"product"`
	Name    string         `json:"name"`
	Images  []string       `json:"images"`
	Lines   []DatabaseLine `json:"lines"`
}

// DatabaseLine is one release line, such as PostgreSQL 18 or MariaDB 11.8.
type DatabaseLine struct {
	Line              string     `json:"line"`
	ReleasedAt        time.Time  `json:"releasedAt"`
	Latest            string     `json:"latest"`
	LatestPublishedAt time.Time  `json:"latestPublishedAt"`
	SupportedUntil    *time.Time `json:"supportedUntil,omitempty"`
	// Digests holds the multi-platform index digest of Latest per image
	// variant: "" for the plain tag, "-alpine" for the Alpine one.
	Digests map[string]string `json:"digests,omitempty"`
	// ShortTerm is a line beside long-term ones; nobody should move to it.
	ShortTerm bool `json:"shortTerm,omitempty"`
}

// RecommendEndOfSupport: the running release line is no longer maintained, or
// not for long.
const RecommendEndOfSupport = "end_of_support"

const (
	// A new line of a database changes how data is stored, so it settles for
	// half a year. By then upstream has published its first fix releases.
	settlingLineMonths = 6
	// Within these months before its end of support a line should be left.
	leaveLineMonths = 6
	// A line to move to is maintained for at least these months.
	targetLineMonths = 12
)

// DatabaseFact is what kombify knows about a running database: how long its
// release line is maintained, and every version worth naming.
type DatabaseFact struct {
	Name string `json:"name"`
	// Product is the feed's key of the database, such as "postgresql".
	Product string `json:"product,omitempty"`
	Current string `json:"current"`
	// GuidedMove: StackKits can move this database's data to another version.
	GuidedMove bool `json:"guided_move,omitempty"`
	// SupportedUntil is the end of support of the running line; absent when
	// upstream names none or the line is unknown.
	SupportedUntil *time.Time `json:"supported_until,omitempty"`
	// NewerVersions holds the newest version of the running line, the newest
	// line kombify recommends and a newer one to wait for. Each names the tag
	// in the image variant that runs; one with a digest can be moved to.
	NewerVersions []Offer `json:"newer_versions,omitempty"`
}

// guidedMoveProducts are the databases and caches whose data StackKits moves
// to another version (application-release.database-move).
var guidedMoveProducts = []string{"postgresql", "mariadb", "valkey", "redis"}

var (
	// databaseTagPattern splits an official image tag into its version and the
	// image variant ("-alpine"). StackKits moves only within one variant.
	databaseTagPattern    = regexp.MustCompile(`^\d+(?:\.\d+){0,2}(-[a-z0-9][a-z0-9.-]{0,62})?$`)
	databaseDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// Best is the version kombify names first: the newest recommended one, else
// the newest one to wait for.
func (f *DatabaseFact) Best() *Offer {
	if f == nil {
		return nil
	}
	for _, verdict := range []string{VerdictRecommended, VerdictWait} {
		for i := range f.NewerVersions {
			if opinion := f.NewerVersions[i].Recommendation; opinion != nil && opinion.Verdict == verdict {
				return &f.NewerVersions[i]
			}
		}
	}
	return nil
}

// Database evaluates a database container by its image and measured version
// label. It is nil for any other image and without a verified feed. digestOf
// answers the index digest of a tag the feed names none for; "" leaves the
// version without one, and nil asks nobody.
func (s Status) Database(image, label string, digestOf func(tag string) string) *DatabaseFact {
	if !s.Verified || s.feed == nil {
		return nil
	}
	key := imageKey(image)
	position := slices.IndexFunc(s.feed.Databases, func(database Database) bool {
		return key != "" && slices.ContainsFunc(database.Images, func(candidate string) bool { return imageKey(candidate) == key })
	})
	if position < 0 {
		return nil
	}
	database, tag := s.feed.Databases[position], appcatalog.ParseImage(image).Tag
	fact := evaluateDatabase(database, tag, label, time.Now().UTC())
	if fact != nil {
		fact.nameVariant(database, tag, digestOf)
	}
	return fact
}

// nameVariant turns every newer version into the exact tag of the running
// image variant with its digest. Without a known variant, and for a database
// StackKits cannot move, a version stays a plain fact.
func (f *DatabaseFact) nameVariant(database Database, tag string, digestOf func(tag string) string) {
	variant := databaseTagPattern.FindStringSubmatch(tag)
	if variant == nil || !f.GuidedMove {
		return
	}
	suffix := variant[1]
	for i := range f.NewerVersions {
		offer := &f.NewerVersions[i]
		for _, line := range database.Lines {
			if line.Latest == offer.Version {
				offer.Digest = line.Digests[suffix]
				break
			}
		}
		offer.Version += suffix
		if offer.Digest == "" && digestOf != nil {
			offer.Digest = digestOf(offer.Version)
		}
		if !databaseDigestPattern.MatchString(offer.Digest) {
			offer.Digest = ""
		}
	}
}

func evaluateDatabase(database Database, tag, label string, now time.Time) *DatabaseFact {
	installed, ok := versionCore(tag)
	if measured, labeled := versionCore(label); labeled && (!ok || len(measured) > len(installed) && hasPrefix(measured, installed)) {
		installed, ok = measured, true
	}
	if !ok {
		return nil
	}
	fact := &DatabaseFact{
		Name: database.Name, Product: database.Product, Current: joinCore(installed),
		GuidedMove: slices.Contains(guidedMoveProducts, database.Product),
	}
	leave := false
	for _, line := range database.Lines {
		core, parsed := versionCore(line.Line)
		if !parsed || !hasPrefix(installed, core) {
			continue
		}
		fact.SupportedUntil = line.SupportedUntil
		leave = endsWithin(line, now, leaveLineMonths)
		// A tag such as "18" does not say which fix release runs.
		if latest, _ := versionCore(line.Latest); len(installed) > len(core) && compareCore(latest, installed) > 0 {
			fact.NewerVersions = append(fact.NewerVersions, databaseOffer(line.Latest, StepPatch, line.LatestPublishedAt, line.LatestPublishedAt.Add(settlingPatch), now))
		}
		break
	}
	// By version, not by date: an older line can be published later.
	byVersion := slices.Clone(database.Lines)
	slices.SortStableFunc(byVersion, func(a, b DatabaseLine) int {
		left, _ := versionCore(a.Line)
		right, _ := versionCore(b.Line)
		return compareCore(right, left)
	})
	var lines []Offer
	for _, line := range byVersion {
		core, parsed := versionCore(line.Line)
		if !parsed || line.ShortTerm || endsWithin(line, now, targetLineMonths) || !newerLine(core, installed) {
			continue
		}
		step := StepMinor
		if core[0] != installed[0] {
			step = StepMajor
		}
		offer := databaseOffer(line.Latest, step, line.ReleasedAt, line.ReleasedAt.AddDate(0, settlingLineMonths, 0), now)
		recommended := offer.Recommendation.Verdict == VerdictRecommended
		// The newest line to wait for, then the newest one that has settled.
		if recommended || len(lines) == 0 {
			lines = append(lines, offer)
		}
		if recommended {
			break
		}
	}
	if leave && len(lines) > 0 {
		target := lines[len(lines)-1].Recommendation
		target.Verdict, target.Reason, target.SettledAt = VerdictRecommended, RecommendEndOfSupport, nil
	}
	fact.NewerVersions = append(lines, fact.NewerVersions...)
	return fact
}

func databaseOffer(version, step string, since, settled, now time.Time) Offer {
	since, settled = since.UTC(), settled.UTC()
	opinion := &Recommendation{Verdict: VerdictRecommended, Reason: RecommendSettled, Step: step, AvailableSince: &since}
	if now.Before(settled) {
		opinion.Verdict, opinion.Reason, opinion.SettledAt = VerdictWait, RecommendTooNew, &settled
	}
	return Offer{Version: version, PublishedAt: since.Format(time.RFC3339), Recommendation: opinion}
}

func endsWithin(line DatabaseLine, now time.Time, months int) bool {
	return line.SupportedUntil != nil && line.SupportedUntil.Before(now.AddDate(0, months, 0))
}

// newerLine compares only as far as the installed version is known: with the
// tag "9", line 9.2 is not known to be newer.
func newerLine(line, installed []int) bool {
	known := min(len(line), len(installed))
	return compareCore(line[:known], installed[:known]) > 0
}

func hasPrefix(core, prefix []int) bool {
	return len(core) >= len(prefix) && slices.Equal(core[:len(prefix)], prefix)
}

func joinCore(core []int) string {
	parts := make([]string, len(core))
	for i, number := range core {
		parts[i] = strconv.Itoa(number)
	}
	return strings.Join(parts, ".")
}
