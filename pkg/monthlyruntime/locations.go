package monthlyruntime

import (
	"errors"
	"fmt"
	"maps"
	"strings"
)

// Google Cloud regions managed servers are created in. A server without a
// recorded region is in GCPRegion.
const (
	GCPRegion        = "europe-west3"
	GCPRegionAmerica = "us-central1"
	GCPRegionAsia    = "asia-southeast1"
)

// IONOSRegionAmerica is where Cubes are created in the USA (Lenexa, Kansas). Of
// the American IONOS locations it is the one nearest to GCPRegionAmerica with the
// cube feature; Newark (us/ewr) has it too, Las Vegas (us/las) does not
// (GET /locations, 2026-12-23).
const IONOSRegionAmerica = "us/mci"

// Location is one place a buyer can choose for a managed server. The size and
// its price are the same everywhere; which providers build there is not.
type Location struct {
	ID string `json:"id"`
	// CountryCode is ISO 3166-1 alpha-2.
	CountryCode string `json:"country_code"`
	// Place holds for every provider that builds here. Where they stand in
	// different cities it is the country.
	Place string `json:"place"`
	// EU tells whether the servers here are inside the European Union. An
	// account with EU residency is offered no other location (D-2026-10-21-09).
	EU bool `json:"eu"`
	// Default is the location of an order that names none.
	Default bool `json:"default,omitempty"`
	// ProviderRegions maps every provider that builds here to its region. The
	// region is the provider_region of an order.
	ProviderRegions map[string]string `json:"provider_regions"`
}

var locations = []Location{
	{
		ID: "europe", CountryCode: "DE", Place: "Frankfurt", EU: true, Default: true,
		ProviderRegions: map[string]string{
			ProviderIONOS: IONOSCubeDatacenter, ProviderCentron: "de-fra", ProviderGCP: GCPRegion,
		},
	},
	{
		ID: "america", CountryCode: "US", Place: "United States",
		ProviderRegions: map[string]string{
			ProviderIONOS: IONOSRegionAmerica, ProviderGCP: GCPRegionAmerica,
		},
	},
	{
		ID: "asia", CountryCode: "SG", Place: "Singapore",
		ProviderRegions: map[string]string{ProviderGCP: GCPRegionAsia},
	},
}

// ErrOrderOutsideEU means the account may only have servers inside the EU and
// the order names a location outside of it.
var ErrOrderOutsideEU = errors.New("monthlyruntime: the account's data protection profile admits servers in the EU only")

// OrderOutsideEUReason is the stable reason code of ErrOrderOutsideEU.
const OrderOutsideEUReason = "managed_location_outside_eu"

// Locations returns the places managed servers are offered in, default first.
// With euOnly it leaves out every place outside the EU.
func Locations(euOnly bool) []Location {
	out := make([]Location, 0, len(locations))
	for _, location := range locations {
		if euOnly && !location.EU {
			continue
		}
		location.ProviderRegions = maps.Clone(location.ProviderRegions)
		out = append(out, location)
	}
	return out
}

// AdmitOrderRegion is CanonicalOrderRegion for the order of one account. With
// euOnly a region outside the EU is ErrOrderOutsideEU.
func AdmitOrderRegion(providerID, region string, euOnly bool) (string, error) {
	region, err := CanonicalOrderRegion(providerID, region)
	if err != nil || !euOnly {
		return region, err
	}
	if !locationOf(providerID, region).EU {
		return "", ErrOrderOutsideEU
	}
	return region, nil
}

// AdmitOrder is AdmitOrderRegion for an order that can name the region of an
// IONOS server as ionos_datacenter as well. That field wins; an order whose two
// fields name different locations is refused.
func AdmitOrder(providerID, region, ionosDatacenter string, euOnly bool) (string, error) {
	admitted, err := AdmitOrderRegion(providerID, region, euOnly)
	if err != nil || providerID != ProviderIONOS || strings.TrimSpace(ionosDatacenter) == "" {
		return admitted, err
	}
	datacenter, err := AdmitOrderRegion(providerID, ionosDatacenter, euOnly)
	if err == nil && strings.TrimSpace(region) != "" && datacenter != admitted {
		return "", fmt.Errorf("monthlyruntime: provider_region %q and ionos_datacenter %q are different locations", region, ionosDatacenter)
	}
	return datacenter, err
}

// regionSpelling is the form regions are compared in. IONOS regions are also
// written with "\" or "_".
func regionSpelling(providerID, region string) string {
	region = strings.ToLower(strings.TrimSpace(region))
	if providerID == ProviderIONOS {
		region = strings.NewReplacer("\\", "/", "_", "/").Replace(region)
	}
	return region
}

// locationOf returns the location of a recorded region; without a known one it
// is the default location.
func locationOf(providerID, region string) Location {
	region = regionSpelling(providerID, region)
	for _, location := range locations {
		if region != "" && location.ProviderRegions[providerID] == region {
			return location
		}
	}
	return locations[0]
}

// CanonicalOrderRegion validates the region an order names for its provider and
// returns the one the order records. An empty result is the provider's own
// default in the default location, which is how every order before the location
// choice was recorded. A region this catalog knows from another provider or,
// for Google Cloud, does not know at all is refused: the server would be
// created somewhere the buyer did not choose. Any other region of the other
// providers is one of their spellings of the default location.
func CanonicalOrderRegion(providerID, region string) (string, error) {
	region = regionSpelling(providerID, region)
	if region == "" {
		return "", nil
	}
	known := false
	for _, location := range locations {
		if location.ProviderRegions[providerID] == region {
			if location.Default {
				return "", nil
			}
			return region, nil
		}
		for _, other := range location.ProviderRegions {
			known = known || (!location.Default && other == region)
		}
	}
	if known || providerID == ProviderGCP {
		return "", fmt.Errorf("monthlyruntime: provider %q creates no managed servers in region %q", providerID, region)
	}
	return "", nil
}

// RegionBesides returns the region an order moves to when another provider
// takes it over. The server stays in the location that was ordered; ok is false
// when the next provider does not build there.
func RegionBesides(providerID, region, nextProviderID string) (nextRegion string, ok bool) {
	ordered := locationOf(providerID, region)
	nextRegion, ok = ordered.ProviderRegions[nextProviderID]
	if ordered.Default {
		nextRegion = ""
	}
	return nextRegion, ok
}
