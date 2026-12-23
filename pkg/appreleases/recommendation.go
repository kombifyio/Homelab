package appreleases

import (
	"regexp"
	"time"
)

// Verdicts of a recommendation.
const (
	VerdictRecommended    = "recommended"
	VerdictWait           = "wait"
	VerdictNotRecommended = "not_recommended"
)

// Reasons of a recommendation.
const (
	// RecommendChecked: kombify qualified exactly this version on this node.
	RecommendChecked = "checked"
	// RecommendSecurityFix: it closes a high advisory of the installed version.
	RecommendSecurityFix = "security_fix"
	// RecommendSettled: it has been out for the settling time.
	RecommendSettled = "settled"
	// RecommendTooNew: it is younger than the settling time; SettledAt says
	// when it is recommended.
	RecommendTooNew = "too_new"
	// RecommendAgeUnknown: nobody records when it was published.
	RecommendAgeUnknown = "age_unknown"
	// RecommendMajor: a major version; it comes with a StackKits release,
	// because its data needs a checked move.
	RecommendMajor = "major"
	// RecommendPreRelease: upstream does not call it stable.
	RecommendPreRelease = "pre_release"
	// RecommendVulnerable: a high advisory affects it that a newer version
	// does not have.
	RecommendVulnerable = "vulnerable"
)

// Steps between the installed and the offered version.
const (
	StepPatch = "patch"
	StepMinor = "minor"
	StepMajor = "major"
)

// Settling times: how long a version is out before kombify recommends it
// without having checked it. A fault in a release usually shows, and is fixed
// upstream, within these days; a patch changes less than a minor release.
const (
	settlingPatch = 7 * 24 * time.Hour
	settlingMinor = 14 * 24 * time.Hour
)

// Recommendation is kombify's opinion on moving the installed application to
// one version, always with its reason.
type Recommendation struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	Step    string `json:"step"`
	// AvailableSince is the publication date, else the day the feed first
	// carried the version.
	AvailableSince *time.Time `json:"available_since,omitempty"`
	// SettledAt is when a version that is too new is recommended.
	SettledAt *time.Time `json:"settled_at,omitempty"`
}

var preReleaseMarker = regexp.MustCompile(`(?i)[-.](alpha|beta|rc|pre|preview|dev|nightly|snapshot|canary)`)

// SameMajor reports whether two versions are one major line. A calendar
// version (Home Assistant 2026.12) starts with its year, and a new year is no
// major release. An unparsable version is never on the same line.
func SameMajor(a, b string) bool {
	left, leftOK := versionCore(a)
	right, rightOK := versionCore(b)
	if !leftOK || !rightOK {
		return false
	}
	calendar := func(number int) bool { return number >= 2000 && number < 2100 }
	return left[0] == right[0] || calendar(left[0]) && calendar(right[0])
}

func updateStep(installed, target string) string {
	if !SameMajor(installed, target) {
		return StepMajor
	}
	current, _ := versionCore(installed)
	next, _ := versionCore(target)
	if len(current) > 1 && len(next) > 1 && current[0] == next[0] && current[1] == next[1] {
		return StepPatch
	}
	return StepMinor
}

// recommend forms the opinion on every newer version once the security fix is
// known. offers is sorted newest first.
func recommend(installed string, offers []Offer, fix *SecurityFix, high []Advisory, now time.Time) {
	affected := func(version string) bool {
		for _, advisory := range high {
			if affects, known := advisoryAffects(advisory, version, false); known && affects {
				return true
			}
		}
		return false
	}
	newerClean := false
	for i := range offers {
		offer := &offers[i]
		vulnerable := affected(offer.Version)
		offer.Recommendation = recommendation(installed, *offer, fix, vulnerable && newerClean, now)
		if offer.Recommendation.Step == StepMajor {
			offer.Digest = "" // announced, never installed per application
		}
		newerClean = newerClean || !vulnerable && offer.Recommendation.Step != StepMajor && !preRelease(installed, *offer)
	}
	if fix != nil {
		for i := range offers {
			if offers[i].Version == fix.Version {
				fix.Recommendation = offers[i].Recommendation
			}
		}
	}
}

func preRelease(installed string, offer Offer) bool {
	return !preReleaseMarker.MatchString(installed) && (offer.preRelease || preReleaseMarker.MatchString(offer.Version))
}

func recommendation(installed string, offer Offer, fix *SecurityFix, vulnerable bool, now time.Time) *Recommendation {
	out := &Recommendation{Step: updateStep(installed, offer.Version)}
	for _, raw := range []string{offer.PublishedAt, offer.firstObservedAt} {
		if since, err := time.Parse(time.RFC3339, raw); err == nil {
			since = since.UTC()
			out.AvailableSince = &since
			break
		}
	}
	settling := settlingMinor
	if out.Step == StepPatch {
		settling = settlingPatch
	}
	switch {
	case out.Step == StepMajor:
		out.Verdict, out.Reason = VerdictWait, RecommendMajor
	case fix != nil && fix.Version == offer.Version:
		out.Verdict, out.Reason = VerdictRecommended, RecommendSecurityFix
	case offer.Tested:
		out.Verdict, out.Reason = VerdictRecommended, RecommendChecked
	case preRelease(installed, offer):
		out.Verdict, out.Reason = VerdictNotRecommended, RecommendPreRelease
	case vulnerable:
		out.Verdict, out.Reason = VerdictNotRecommended, RecommendVulnerable
	case out.AvailableSince == nil:
		out.Verdict, out.Reason = VerdictWait, RecommendAgeUnknown
	case now.Sub(*out.AvailableSince) < settling:
		settled := out.AvailableSince.Add(settling)
		out.Verdict, out.Reason, out.SettledAt = VerdictWait, RecommendTooNew, &settled
	default:
		out.Verdict, out.Reason = VerdictRecommended, RecommendSettled
	}
	return out
}

// BestOffer is the version the application is offered: the security fix, else
// the newest recommended version, else the newest one to wait for. A version
// kombify advises against and a major version are listed, never the offer.
func (e Evaluation) BestOffer() *Offer {
	if e.SecurityFix != nil {
		return &e.SecurityFix.Offer
	}
	if e.LatestTested != nil {
		return e.LatestTested
	}
	for _, verdict := range []string{VerdictRecommended, VerdictWait} {
		for i := range e.Newer {
			if opinion := e.Newer[i].Recommendation; opinion != nil && opinion.Verdict == verdict && opinion.Step != StepMajor {
				return &e.Newer[i]
			}
		}
	}
	return nil
}
