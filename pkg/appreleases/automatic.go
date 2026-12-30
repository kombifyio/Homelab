package appreleases

import (
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
)

// AutomaticRelease is the newest checked forward release on the installed
// major and the exact signed receipt that makes it eligible on this node.
type AutomaticRelease struct {
	Offer      Offer
	Receipt    QualificationEntry
	Watermark  FeedWatermark
	ValidUntil time.Time
}

// AutomaticUpdate reads only a verified generation. The scheduler checks its
// watermark against Postgres in the same transaction as the policy decision.
func (s Status) AutomaticUpdate(image, label string, node QualificationContext, now time.Time) (AutomaticRelease, bool) {
	var best AutomaticRelease
	if !s.Verified || s.feed == nil || s.qualification == nil || s.qualification.verifiedDigest == "" ||
		s.qualification.Sequence <= 0 || node.Mode != "advanced_guard" || node.GuardVersion == "" || now.IsZero() {
		return best, false
	}
	app, ok := s.Application(image)
	// An incomplete feed row cannot authorize a dispatch. The display
	// slug is required for the row, while qualificationFor matches only
	// the measured CatalogModule against the signed receipt.
	if !ok || app.Status != EvidenceVerified || app.Module == "" {
		return best, false
	}
	installed := installedVersion(app, image, label)
	index := s.qualification
	freshUntil := s.feed.GeneratedAt.Add(MaxFeedAge)
	if limit := index.GeneratedAt.Add(MaxFeedAge); limit.Before(freshUntil) {
		freshUntil = limit
	}
	if !now.Before(freshUntil) {
		return best, false
	}
	for _, candidate := range app.Candidates {
		order, comparable := appcatalog.CompareVersions(candidate.Version, installed)
		if !SameMajor(installed, candidate.Version) || !comparable || order <= 0 {
			continue
		}
		receipt, matched := s.qualificationFor(app, candidate, image, node, now)
		if !matched || receipt.ReceiptSHA256 == "" || receipt.OldPlatformManifestDigest == receipt.NewPlatformManifestDigest {
			continue
		}
		if best.Offer.Version != "" {
			if order, ok := appcatalog.CompareVersions(candidate.Version, best.Offer.Version); !ok || order <= 0 {
				continue
			}
		}
		best = AutomaticRelease{Offer: offerOf(candidate), Receipt: receipt, ValidUntil: freshUntil,
			Watermark: FeedWatermark{FeedKey: PointerURL, Sequence: index.Sequence, IndexSHA256: index.verifiedDigest, GeneratedAt: index.GeneratedAt}}
		// The V1 flag covers every architecture. Eligibility here belongs
		// to this node's exact advanced_guard receipt.
		best.Offer.Tested = true
		if receipt.ExpiresAt.Before(best.ValidUntil) {
			best.ValidUntil = receipt.ExpiresAt
		}
	}
	return best, best.Offer.Version != ""
}
