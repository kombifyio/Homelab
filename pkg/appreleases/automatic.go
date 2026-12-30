package appreleases

import (
	"slices"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
)

// AutomaticRelease is the version "Automatic" installs next on this node and
// the exact platform images the update moves between.
type AutomaticRelease struct {
	Offer  Offer
	Module string
	// OldManifest and NewManifest are the platform images of this node.
	OldManifest, NewManifest string
	// ReceiptSHA256 names kombify's own check of this exact move when one was
	// published. It is a note about the version, never a condition.
	ReceiptSHA256 string
	Watermark     FeedWatermark
	ValidUntil    time.Time
}

// AutomaticUpdate selects the version for one node from a verified generation.
// The scheduler checks its watermark against Postgres in the same transaction
// as the policy decision.
func (s Status) AutomaticUpdate(image, label string, node QualificationContext, now time.Time) (AutomaticRelease, bool) {
	var none AutomaticRelease
	if !s.Verified || s.feed == nil || s.qualification == nil || s.qualification.verifiedDigest == "" ||
		s.qualification.Sequence <= 0 || node.Mode != "advanced_guard" || node.GuardVersion == "" || node.Arch == "" || now.IsZero() {
		return none, false
	}
	app, ok := s.Application(image)
	// An incomplete feed row cannot authorize a dispatch.
	if !ok || app.Status != EvidenceVerified || app.Module == "" || !qualificationModuleID.MatchString(app.CatalogModule) {
		return none, false
	}
	index := s.qualification
	freshUntil := s.feed.GeneratedAt.Add(MaxFeedAge)
	if limit := index.GeneratedAt.Add(MaxFeedAge); limit.Before(freshUntil) {
		freshUntil = limit
	}
	installed := installedVersion(app, image, label)
	oldManifest := appcatalog.ParseImage(image).Digest
	if installed == "" || oldManifest == "" || !now.Before(freshUntil) {
		return none, false
	}
	candidate, ok := newestStable(app, installed, node.Arch)
	newManifest := platformManifest(candidate, node.Arch)
	if !ok || newManifest == oldManifest {
		return none, false
	}
	receipt, _ := s.qualificationFor(app, candidate, image, node, now)
	offer := offerOf(candidate)
	offer.Tested = receipt.ReceiptSHA256 != ""
	return AutomaticRelease{
		Offer: offer, Module: app.CatalogModule, OldManifest: oldManifest, NewManifest: newManifest,
		ReceiptSHA256: receipt.ReceiptSHA256, ValidUntil: freshUntil,
		Watermark: FeedWatermark{FeedKey: PointerURL, Sequence: index.Sequence, IndexSHA256: index.verifiedDigest, GeneratedAt: index.GeneratedAt},
	}, true
}

// newestStable is the version Automatic moves to: the newest one on the
// installed major line. It leaves out a pre-release, and a version with a known
// high or critical advisory that the installed or an older offered version does
// not have. Without an arch the platform images are not looked at.
func newestStable(app *Application, installed, arch string) (Candidate, bool) {
	var offered []Candidate
	// The feed lists its candidates oldest first; the stable sort keeps the
	// later build of one version in front.
	for _, candidate := range slices.Backward(app.Candidates) {
		order, comparable := appcatalog.CompareVersions(candidate.Version, installed)
		if !comparable || order <= 0 || !SameMajor(installed, candidate.Version) || preRelease(installed, offerOf(candidate)) ||
			// The node keeps the minor of a "patch" track and would refuse the move.
			app.Track == StepPatch && updateStep(installed, candidate.Version) != StepPatch ||
			candidate.Digest == "" || arch != "" && platformManifest(candidate, arch) == "" {
			continue
		}
		offered = append(offered, candidate)
	}
	slices.SortStableFunc(offered, func(a, b Candidate) int {
		order, _ := appcatalog.CompareVersions(b.Version, a.Version)
		return order
	})
	for i, candidate := range offered {
		older := []string{installed}
		for _, other := range offered[i+1:] {
			if !sameVersion(other.Version, candidate.Version) {
				older = append(older, other.Version)
			}
		}
		if !addsHighAdvisory(app, candidate.Version, older) {
			return candidate, true
		}
	}
	return Candidate{}, false
}

// platformManifest is the candidate's image for one CPU architecture.
func platformManifest(candidate Candidate, arch string) string {
	if manifest := candidate.Platforms["linux/"+arch]; manifest != "" {
		return manifest
	}
	return candidate.Platforms[arch]
}

// addsHighAdvisory reports a known high or critical advisory of version that
// one of the older versions is known not to have.
func addsHighAdvisory(app *Application, version string, older []string) bool {
	affects := func(advisory Advisory, version string) (bool, bool) {
		return advisoryAffects(advisory, version, sameVersion(version, app.Current.Version))
	}
	for _, advisory := range app.Advisories {
		if !highAdvisory(advisory) {
			continue
		}
		if affected, known := affects(advisory, version); !known || !affected {
			continue
		}
		for _, other := range older {
			if affected, known := affects(advisory, other); known && !affected {
				return true
			}
		}
	}
	return false
}
