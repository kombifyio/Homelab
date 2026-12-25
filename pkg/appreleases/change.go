package appreleases

// Change is what the verified feed states about one finished update.
type Change struct {
	// ClosesAdvisory is true when a known advisory affects the version before
	// and does not affect the version after. Both were evaluated; an advisory
	// whose range could not be read counts for nothing.
	ClosesAdvisory  bool
	ReleaseNotesURL string
}

// Change compares two versions of the application this image belongs to. An
// unverified feed or an unknown application states nothing.
func (s Status) Change(image, from, to string) Change {
	application, ok := s.Application(image)
	if !s.Verified || !ok || application.Status != EvidenceVerified || from == "" || to == "" {
		return Change{}
	}
	var out Change
	for _, candidate := range application.Candidates {
		if sameVersion(candidate.Version, to) {
			out.ReleaseNotesURL = safeHTTPS(candidate.ReleaseNotesURL)
		}
	}
	for _, advisory := range application.Advisories {
		before, knownBefore := advisoryAffects(advisory, from, sameVersion(from, application.Current.Version))
		after, knownAfter := advisoryAffects(advisory, to, sameVersion(to, application.Current.Version))
		if knownBefore && before && knownAfter && !after {
			out.ClosesAdvisory = true
		}
	}
	return out
}
