package appreleases

import (
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
)

// Evidence states of an evaluation.
const (
	EvidenceVerified    = "verified"
	EvidenceNotVerified = "not_verified"
)

// Reason codes of an evaluation that is not verified.
const (
	// ReasonAdvisoryFeedUnverified: the feed is absent, unreadable, does not
	// match its receipt or is older than MaxFeedAge.
	ReasonAdvisoryFeedUnverified = "advisory_feed_unverified"
	// ReasonUpstreamUnverified: the application, registry or advisory
	// source could not be verified across all matching observations.
	ReasonUpstreamUnverified = "upstream_unverified"
	// ReasonInstalledVersionUnknown: the node reported no comparable version
	// or digest of the running image.
	ReasonInstalledVersionUnknown = "installed_version_unknown"
)

// Advisory exposure of the installed version.
const (
	AffectsInstalled = "installed"
	AffectsUnknown   = "unknown"
)

// HighCVSS is the score from which an advisory counts as high or critical
// (owner decision D-2026-11-12-06).
const HighCVSS = 7.0

// Offer is one newer version of the installed application.
type Offer struct {
	Version         string `json:"version"`
	Digest          string `json:"digest,omitempty"`
	Tested          bool   `json:"tested"`
	ReleaseNotesURL string `json:"release_notes_url,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	// Recommendation is kombify's opinion on moving to this version.
	Recommendation *Recommendation `json:"recommendation,omitempty"`

	firstObservedAt string
	preRelease      bool
}

// AdvisoryFact is one advisory that affects, or may affect, the installed
// version.
type AdvisoryFact struct {
	ID           string   `json:"id"`
	Severity     string   `json:"severity"`
	CVSS         *float64 `json:"cvss,omitempty"`
	FixedVersion string   `json:"fixed_version,omitempty"`
	URL          string   `json:"url"`
	// Affects is `installed` when the range was evaluated against the
	// installed version, `unknown` when it could not be.
	Affects string `json:"affects"`
	// High is CVSS >= 7, or severity high/critical without a score.
	High bool `json:"high"`
}

// SecurityFix is the lowest in-track version that fixes every high advisory
// affecting the installed version it can fix.
type SecurityFix struct {
	Offer
	Advisories []string `json:"advisories"`
}

// Evaluation is the feed's verdict on one installed application.
type Evaluation struct {
	// Matched is false when the verified feed watches no application with
	// this image; nothing is then claimed.
	Matched        bool
	EvidenceStatus string
	ReasonCode     string
	ObservedAt     *time.Time
	Installed      string
	// SharedRepository admits only common observations. It never grants
	// a version offer, an update name or a qualification.
	SharedRepository bool
	// Newer lists every newer version, newest first, each with its
	// recommendation. A major version carries no digest to install.
	Newer        []Offer
	LatestTested *Offer
	// Automatic is the version the setting "Automatic" installs, and Module
	// the application's catalog module.
	Automatic   *Offer
	Module      string
	Advisories  []AdvisoryFact
	SecurityFix *SecurityFix
}

// Evaluate matches the image the node reports (repository, tag or digest,
// and the measured version label) against the feed. Advisories are evaluated
// against that installed version, not against the catalog pin the feed
// observed from.
func (s Status) Evaluate(image, label string) Evaluation {
	return s.EvaluateWithQualification(image, label, QualificationContext{})
}

type QualificationContext struct {
	Arch         string
	Kit          string
	OSPin        string
	GuardVersion string
	Mode         string
}

func (s Status) EvaluateWithQualification(image, label string, context QualificationContext) Evaluation {
	if !s.Verified {
		return Evaluation{Matched: true, EvidenceStatus: EvidenceNotVerified, ReasonCode: ReasonAdvisoryFeedUnverified}
	}
	application, ok := s.Application(image)
	if !ok {
		if s.index[imageKey(image)] == ambiguousApplication {
			return s.sharedEvaluation(image, label)
		}
		return Evaluation{}
	}
	observedAt := application.ObservedAt.UTC()
	out := Evaluation{Matched: true, EvidenceStatus: EvidenceVerified, ObservedAt: &observedAt}
	if application.Status != EvidenceVerified {
		out.EvidenceStatus, out.ReasonCode = EvidenceNotVerified, ReasonUpstreamUnverified
		return out
	}
	installed := installedVersion(application, image, label)
	if installed == "" {
		out.EvidenceStatus, out.ReasonCode = EvidenceNotVerified, ReasonInstalledVersionUnknown
		return out
	}
	out.Installed = installed
	// The feed lists its candidates oldest first; the stable sort below keeps
	// the later build of one version in front.
	for _, candidate := range slices.Backward(application.Candidates) {
		if order, comparable := appcatalog.CompareVersions(candidate.Version, installed); comparable && order > 0 {
			offer := offerOf(candidate)
			offer.Tested = s.qualified(application, candidate, image, context)
			out.Newer = append(out.Newer, offer)
		}
	}
	if next := application.NextMajor; next != nil && !SameMajor(next.Version, installed) {
		if order, comparable := appcatalog.CompareVersions(next.Version, installed); comparable && order > 0 {
			out.Newer = append(out.Newer, Offer{
				Version: next.Version, ReleaseNotesURL: safeHTTPS(next.ReleaseNotesURL), PublishedAt: next.PublishedAt,
			})
		}
	}
	sort.SliceStable(out.Newer, func(i, j int) bool {
		order, _ := appcatalog.CompareVersions(out.Newer[i].Version, out.Newer[j].Version)
		return order > 0
	})
	var high []Advisory
	out.Advisories, high = applicationAdvisories(application, installed)
	out.SecurityFix = securityFix(high, sameMajorOffers(installed, out.Newer))
	recommend(installed, out.Newer, out.SecurityFix, high, time.Now().UTC())
	out.Module = application.CatalogModule
	if target, ok := newestStable(application, installed, context.Arch); ok {
		for i := range out.Newer {
			if out.Newer[i].Version == target.Version && out.Newer[i].Digest == target.Digest {
				offer := out.Newer[i]
				out.Automatic = &offer
				break
			}
		}
	}
	for i := range out.Newer {
		if out.Newer[i].Tested && out.Newer[i].Recommendation.Step != StepMajor {
			tested := out.Newer[i]
			out.LatestTested = &tested
			break
		}
	}
	return out
}

func applicationAdvisories(application *Application, installed string) ([]AdvisoryFact, []Advisory) {
	var facts []AdvisoryFact
	pinned := sameVersion(installed, application.Current.Version)
	var high []Advisory
	for _, advisory := range application.Advisories {
		affects, known := advisoryAffects(advisory, installed, pinned)
		if known && !affects {
			continue
		}
		fact := AdvisoryFact{
			ID: advisory.ID, Severity: advisory.Severity, FixedVersion: advisory.FixedVersion, URL: advisory.URL,
			Affects: AffectsInstalled, High: highAdvisory(advisory),
		}
		if advisory.CVSS != nil && advisory.CVSS.Score != nil {
			score := *advisory.CVSS.Score
			fact.CVSS = &score
		}
		if !known {
			fact.Affects = AffectsUnknown
		} else if fact.High {
			high = append(high, advisory)
		}
		facts = append(facts, fact)
	}
	return facts, high
}

func (s Status) qualified(application *Application, candidate Candidate, image string, context QualificationContext) bool {
	_, ok := s.qualificationFor(application, candidate, image, context, time.Now().UTC())
	return ok
}

// QualificationModulePattern matches the full runtime ID in the signed
// receipt schema (stackkit-app-update-qualification-v1.schema.json).
// The hold check uses the same expression for persisted claims.
const QualificationModulePattern = `^stackkits-[a-z0-9]+(-[a-z0-9]+)*-runtime$`

var qualificationModuleID = regexp.MustCompile(QualificationModulePattern)

func (s Status) qualificationFor(application *Application, candidate Candidate, image string, context QualificationContext, now time.Time) (QualificationEntry, bool) {
	if s.qualification == nil || len(application.CatalogModule) > 128 ||
		!qualificationModuleID.MatchString(application.CatalogModule) ||
		context.Arch == "" || context.Kit == "" || context.OSPin == "" {
		return QualificationEntry{}, false
	}
	oldDigest := appcatalog.ParseImage(image).Digest
	newDigest := candidate.Platforms["linux/"+context.Arch]
	if newDigest == "" {
		newDigest = candidate.Platforms[context.Arch]
	}
	if oldDigest == "" || newDigest == "" || candidate.Digest == "" {
		return QualificationEntry{}, false
	}
	for _, entry := range s.qualification.Entries {
		if entry.Module != application.CatalogModule ||
			(entry.PlatformArch != context.Arch && entry.PlatformArch != "linux/"+context.Arch) ||
			entry.Kit != context.Kit || entry.OSPin != context.OSPin ||
			entry.TargetIndexDigest != candidate.Digest ||
			entry.OldPlatformManifestDigest != oldDigest ||
			entry.NewPlatformManifestDigest != newDigest ||
			!now.Before(entry.ExpiresAt) {
			continue
		}
		switch context.Mode {
		case "":
			// Phase 1a Ask me: accept fresh node-arch standard receipt, or an exact guard-matched advanced_guard receipt.
			if entry.Mode == "standard" {
				return entry, true
			}
			if entry.Mode == "advanced_guard" && context.GuardVersion != "" && entry.GuardVersion == context.GuardVersion {
				return entry, true
			}
		case "standard":
			if entry.Mode == "standard" {
				return entry, true
			}
		case "advanced_guard":
			if entry.Mode == "advanced_guard" && context.GuardVersion != "" && entry.GuardVersion == context.GuardVersion {
				return entry, true
			}
		}
	}
	return QualificationEntry{}, false
}

// sameMajorOffers leaves out the major versions, which no application update
// installs.
func sameMajorOffers(installed string, offers []Offer) []Offer {
	out := make([]Offer, 0, len(offers))
	for _, offer := range offers {
		if SameMajor(installed, offer.Version) {
			out = append(out, offer)
		}
	}
	return out
}

func offerOf(candidate Candidate) Offer {
	return Offer{
		firstObservedAt: candidate.FirstObservedAt, preRelease: candidate.PreRelease,
		Version: candidate.Version, Digest: candidate.Digest, Tested: candidate.Tested,
		ReleaseNotesURL: safeHTTPS(candidate.ReleaseNotesURL), PublishedAt: candidate.PublishedAt,
	}
}

func safeHTTPS(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "https://") || len(raw) > 2048 {
		return ""
	}
	return raw
}

// A moving major names a release line. Prefer an exact signed digest
// match to a label that may have come from the image's base layer.
func installedVersion(application *Application, image, label string) string {
	ref := appcatalog.ParseImage(image)
	current, _, _ := appcatalog.CurrentVersion(image, label)
	if ref.MajorAlias() && ref.Digest == "" {
		return ""
	}
	if current != "" && !ref.MajorAlias() || ref.Digest == "" {
		return current
	}
	version := ""
	if application.Current.Digest == ref.Digest {
		version = strings.TrimPrefix(application.Current.Version, "v")
	}
	for _, candidate := range application.Candidates {
		matched := candidate.Digest == ref.Digest
		for _, platform := range candidate.Platforms {
			matched = matched || platform == ref.Digest
		}
		if matched {
			value := strings.TrimPrefix(candidate.Version, "v")
			if version != "" && version != value {
				return ""
			}
			version = value
		}
	}
	if ref.MajorAlias() {
		if version == "" {
			// A base image label cannot overrule missing digest evidence.
			return ""
		}
		resolved, _, _ := appcatalog.CurrentVersion(image, version)
		return resolved
	}
	return version
}

func sameVersion(a, b string) bool {
	order, comparable := appcatalog.CompareVersions(a, b)
	return comparable && order == 0
}

func highAdvisory(advisory Advisory) bool {
	if advisory.CVSS != nil && advisory.CVSS.Score != nil {
		return *advisory.CVSS.Score >= HighCVSS
	}
	return advisory.Severity == "high" || advisory.Severity == "critical"
}

// advisoryAffects reports whether the advisory affects version and whether
// that could be decided. The producer's own verdict is used only for the
// catalog pin it evaluated.
func advisoryAffects(advisory Advisory, version string, pinned bool) (affects, known bool) {
	if pinned && advisory.AffectsCurrent != nil {
		return *advisory.AffectsCurrent, true
	}
	if ranges := strings.TrimSpace(advisory.AffectedRange); ranges != "" {
		known = true
		for _, expression := range strings.Split(ranges, ";") {
			inside, understood := inVersionRange(expression, version)
			openEnded := strings.HasPrefix(strings.TrimSpace(expression), ">") && !strings.Contains(expression, "<")
			if inside && (!openEnded || !atOrAboveEveryFix(advisory.FixedVersion, version)) {
				return true, true
			}
			known = known && understood
		}
		return false, known
	}
	return belowFix(advisory.FixedVersion, version)
}

// atOrAboveEveryFix ends a range that names no upper bound, such as
// ">= 10.8.0" fixed in 10.8.10.
func atOrAboveEveryFix(fixes, version string) bool {
	current, ok := versionCore(version)
	if !ok {
		return false
	}
	found := false
	for _, fix := range splitVersions(fixes) {
		match := versionConstraint.FindStringSubmatch(fix)
		if match == nil {
			return false
		}
		bound, _ := versionCore(match[2])
		if compareCore(current, bound) < 0 {
			return false
		}
		found = true
	}
	return found
}

var versionConstraint = regexp.MustCompile(`^(<=|>=|<|>|=)?\s*v?(\d+(?:\.\d+){0,3})`)

// inVersionRange reads a GitHub vulnerable_version_range such as
// ">= 2.0.0, < 2.3.1".
func inVersionRange(expression, version string) (bool, bool) {
	expression = strings.TrimSpace(expression)
	current, ok := versionCore(version)
	if expression == "" || !ok {
		return false, false
	}
	inside := true
	for _, part := range strings.Split(expression, ",") {
		match := versionConstraint.FindStringSubmatch(strings.TrimSpace(part))
		if match == nil {
			return false, false
		}
		bound, _ := versionCore(match[2])
		order := compareCore(current, bound)
		switch match[1] {
		case "<":
			inside = inside && order < 0
		case "<=":
			inside = inside && order <= 0
		case ">":
			inside = inside && order > 0
		case ">=":
			inside = inside && order >= 0
		default:
			inside = inside && order == 0
		}
	}
	return inside, true
}

// belowFix decides from fixed versions alone (OSV gives no range): a fix in
// the installed major decides; without one nothing is known.
func belowFix(fixes, version string) (bool, bool) {
	current, ok := versionCore(version)
	if !ok {
		return false, false
	}
	for _, fix := range splitVersions(fixes) {
		bound, ok := versionCore(fix)
		if ok && bound[0] == current[0] {
			return compareCore(current, bound) < 0, true
		}
	}
	return false, false
}

// securityFix is the lowest newer version that is not affected by any high
// advisory it can be evaluated against; a tested one wins over an untested
// one. The fix must clear at least one advisory.
func securityFix(high []Advisory, newer []Offer) *SecurityFix {
	if len(high) == 0 || len(newer) == 0 {
		return nil
	}
	ascending := append([]Offer(nil), newer...)
	sort.SliceStable(ascending, func(i, j int) bool {
		order, _ := appcatalog.CompareVersions(ascending[i].Version, ascending[j].Version)
		return order < 0
	})
	var untested *SecurityFix
	for _, offer := range ascending {
		fixed := make([]string, 0, len(high))
		clean := true
		for _, advisory := range high {
			affects, known := advisoryAffects(advisory, offer.Version, false)
			switch {
			case !known:
				clean = false
			case affects:
				clean = false
			default:
				fixed = append(fixed, advisory.ID)
			}
		}
		if !clean || len(fixed) == 0 {
			continue
		}
		fix := &SecurityFix{Offer: offer, Advisories: fixed}
		if offer.Tested {
			return fix
		}
		if untested == nil {
			untested = fix
		}
	}
	return untested
}

func splitVersions(list string) []string {
	var out []string
	for _, part := range strings.Split(list, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

var corePattern = regexp.MustCompile(`^v?(\d+(?:\.\d+){0,3})`)

func versionCore(version string) ([]int, bool) {
	match := corePattern.FindStringSubmatch(strings.TrimSpace(version))
	if match == nil {
		return nil, false
	}
	var core []int
	for _, part := range strings.Split(match[1], ".") {
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		core = append(core, number)
	}
	return core, true
}

func compareCore(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	return 0
}
