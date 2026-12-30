package appreleases

import (
	"reflect"
	"slices"
	"strings"
)

// sharedApplications is for read-only observations, never qualification.
// A common repository can also be a base image shared by unrelated apps.
// Require the same signed service, distinct runtimes and no failed row.
func (s Status) sharedApplications(image string) []*Application {
	key := imageKey(image)
	if !s.Verified || s.feed == nil || s.index[key] != ambiguousApplication {
		return nil
	}
	seen := map[string]bool{}
	var variants []*Application
	for i := range s.feed.Applications {
		a := &s.feed.Applications[i]
		if imageKey(a.Image) != key {
			continue
		}
		if a.Status != EvidenceVerified || a.Module == "" || a.Service == "" ||
			len(a.CatalogModule) > 128 || !qualificationModuleID.MatchString(a.CatalogModule) || seen[a.CatalogModule] {
			return nil
		}
		if len(variants) > 0 && (variants[0].Module != a.Module || variants[0].Service != a.Service) {
			return nil
		}
		seen[a.CatalogModule] = true
		variants = append(variants, a)
	}
	if len(variants) < 2 {
		return nil
	}
	return variants
}

// Compare the actual exposure of the installed version, not just the pins.
// The oldest observation bounds freshness. A disagreement must never look
// like a verified absence of vulnerabilities.
func (s Status) sharedEvaluation(image, label string) Evaluation {
	unknown := Evaluation{Matched: true, SharedRepository: true, EvidenceStatus: EvidenceNotVerified, ReasonCode: ReasonUpstreamUnverified}
	variants := s.sharedApplications(image)
	if len(variants) == 0 {
		return unknown
	}
	out := Evaluation{Matched: true, SharedRepository: true, EvidenceStatus: EvidenceVerified}
	for i, app := range variants {
		version := installedVersion(app, image, label)
		if version == "" || i > 0 && version != out.Installed {
			unknown.ReasonCode = ReasonInstalledVersionUnknown
			return unknown
		}
		facts, _ := applicationAdvisories(app, version)
		slices.SortFunc(facts, func(a, b AdvisoryFact) int { return strings.Compare(a.ID, b.ID) })
		for j := range facts {
			if facts[j].ID == "" || (j > 0 && facts[j-1].ID == facts[j].ID) {
				return unknown
			}
		}
		if i > 0 && !reflect.DeepEqual(facts, out.Advisories) {
			return unknown
		}
		out.Installed, out.Advisories = version, facts
		if at := app.ObservedAt.UTC(); out.ObservedAt == nil || at.Before(*out.ObservedAt) {
			out.ObservedAt = &at
		}
	}
	return out
}
