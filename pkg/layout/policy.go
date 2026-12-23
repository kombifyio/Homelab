package layout

import "strings"

// Household priority bands. Importance is household policy, owned by
// Homelab; StackKits states only technical facts (boundary §15.4).
const (
	BandImportant = "important"
	BandStandard  = "standard"
	BandTolerant  = "tolerant"
)

// DefaultPolicyProfile is the versioned default household policy.
const DefaultPolicyProfile = "homelab.kombify.io/layout-policy/household-default@v1"

// defaultBands is the default importance of each use case: what a household
// misses first when it is down. Passwords, the smart home and the home
// network are important; AI and game servers tolerate being offline.
var defaultBands = map[string]string{
	"vault":       BandImportant,
	"smart-home":  BandImportant,
	"network":     BandImportant,
	"mail-server": BandImportant,
	"ai":          BandTolerant,
	"game":        BandTolerant,
}

// DefaultBand returns the band of a use case under the default policy.
func DefaultBand(goal string) string {
	if band, ok := defaultBands[strings.ToLower(strings.TrimSpace(goal))]; ok {
		return band
	}
	return BandStandard
}

// defaultSiteAffinities are the multi-site preferences of use cases: local,
// sensitive or LAN-bound workloads prefer Home; mail and other edge-facing
// workloads prefer the Cloud server. Preferences rank; they never refuse.
var defaultSiteAffinities = map[string]string{
	"smart-home":  SiteAffinityPreferHome,
	"network":     SiteAffinityPreferHome,
	"vault":       SiteAffinityPreferHome,
	"photos":      SiteAffinityPreferHome,
	"files":       SiteAffinityPreferHome,
	"documents":   SiteAffinityPreferHome,
	"media":       SiteAffinityPreferHome,
	"ai":          SiteAffinityPreferHome,
	"mail":        SiteAffinityPreferCloud,
	"mail-server": SiteAffinityPreferCloud,
	"marketplace": SiteAffinityPreferCloud,
	"game":        SiteAffinityPreferCloud,
	"dev":         SiteAffinityPreferCloud,
}

// DefaultSiteAffinity returns the multi-site preference of a use case.
func DefaultSiteAffinity(goal string) string {
	return defaultSiteAffinities[strings.ToLower(strings.TrimSpace(goal))]
}

// siteAffinityRank orders candidates by site preference: 0 matches, 1 does
// not. A node of unknown site kind ranks neutral, so a preference never
// decides between nodes without site evidence.
func siteAffinityRank(affinity, siteKind string) int {
	switch {
	case siteKind == "":
		return 0
	case affinity == SiteAffinityHomeOnly || affinity == SiteAffinityPreferHome:
		if siteKind == SiteKindHome {
			return 0
		}
		return 1
	case affinity == SiteAffinityPreferCloud:
		if siteKind == SiteKindCloud {
			return 0
		}
		return 1
	}
	return 0
}

func bandRank(band string) int {
	switch band {
	case BandImportant:
		return 0
	case BandStandard:
		return 1
	default:
		return 2
	}
}

func availabilityRank(class string) int {
	switch class {
	case AvailabilityAlwaysOn:
		return 0
	case AvailabilityPartTime:
		return 2
	default:
		return 1
	}
}
