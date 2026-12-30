package stackkitrelease

import (
	"fmt"
	"slices"
	"strings"
)

// BlueprintProfile is a named set of use cases one person starts together
// (StackKits #UseCaseBlueprintProfile). The release owns every goal list and
// its order; Homelab adds hardware and package advice, never goals.
type BlueprintProfile struct {
	ID string `json:"id"`
	// Goals is empty exactly when AllGoals is set, which selects every
	// application use case the release offers.
	Goals         []string `json:"goals"`
	AllGoals      bool     `json:"allGoals,omitempty"`
	StandardGoals []string `json:"standardGoals"`
	Expansion     []string `json:"expansion"`
	// AllowedExpansion lists the goals a person may leave for later. A
	// standard goal in it is not essential to the start.
	AllowedExpansion  []string `json:"allowedExpansion"`
	BlueprintGoals    []string `json:"blueprintGoals"`
	OptionalWorkloads []string `json:"optionalWorkloads,omitempty"`
}

// FullGoals are the standard goals followed by the expansion.
func (profile BlueprintProfile) FullGoals() []string {
	return slices.Concat(profile.StandardGoals, profile.Expansion)
}

// EssentialGoals are the standard goals the profile never leaves for later.
func (profile BlueprintProfile) EssentialGoals() []string {
	return slices.DeleteFunc(slices.Clone(profile.StandardGoals), func(goal string) bool {
		return slices.Contains(profile.AllowedExpansion, goal)
	})
}

// FindBlueprintProfile returns a profile the release declares. A release from
// before StackKits declared profiles has none; callers then offer no profile
// and never substitute a list of their own.
func (catalog UseCaseCatalog) FindBlueprintProfile(id string) (BlueprintProfile, bool) {
	for _, profile := range catalog.BlueprintProfiles {
		if profile.ID == id {
			return profile, true
		}
	}
	return BlueprintProfile{}, false
}

// validateBlueprintProfiles refuses a release whose profiles are not closed
// over its own use cases. Absent profiles (nil) are valid.
func (catalog UseCaseCatalog) validateBlueprintProfiles() error {
	if catalog.BlueprintProfiles != nil && len(catalog.BlueprintProfiles) == 0 {
		return fmt.Errorf("stackkitrelease: the use-case catalog declares an empty blueprint profile list")
	}
	seen := map[string]bool{}
	for _, profile := range catalog.BlueprintProfiles {
		refuse := func(reason string, args ...any) error {
			return fmt.Errorf("stackkitrelease: blueprint profile %q %s", profile.ID, fmt.Sprintf(reason, args...))
		}
		if strings.TrimSpace(profile.ID) == "" || profile.ID != strings.TrimSpace(profile.ID) || seen[profile.ID] {
			return refuse("has an empty, padded or repeated id")
		}
		seen[profile.ID] = true
		if profile.Goals == nil || profile.Expansion == nil || profile.AllowedExpansion == nil || len(profile.StandardGoals) == 0 || len(profile.BlueprintGoals) == 0 {
			return refuse("lacks a required goal list")
		}
		if profile.AllGoals != (len(profile.Goals) == 0) {
			return refuse("must name its goals or select all of them")
		}
		for _, goals := range [][]string{profile.Goals, profile.StandardGoals, profile.Expansion, profile.AllowedExpansion, profile.BlueprintGoals} {
			listed := map[string]bool{}
			for _, goal := range goals {
				if listed[goal] {
					return refuse("repeats goal %q", goal)
				}
				listed[goal] = true
				if useCase, ok := catalog.FindUseCase(goal); !ok || useCase.Layer != "application" {
					return refuse("names %q, which is not an application use case of the release", goal)
				}
				if !profile.AllGoals && !slices.Contains(profile.Goals, goal) {
					return refuse("names %q outside its goals", goal)
				}
			}
		}
		for _, goal := range profile.Expansion {
			if slices.Contains(profile.StandardGoals, goal) || !slices.Contains(profile.AllowedExpansion, goal) {
				return refuse("cannot leave %q for later", goal)
			}
		}
		for _, goal := range profile.BlueprintGoals {
			useCase, _ := catalog.FindUseCase(goal)
			if useCase.WorkloadRef == "" || useCase.DefaultAlternative == "" {
				return refuse("has no default application for %q", goal)
			}
		}
		if profile.OptionalWorkloads != nil && len(profile.OptionalWorkloads) == 0 {
			return refuse("declares an empty optional workload list")
		}
		seenOptional := map[string]bool{}
		for _, ref := range profile.OptionalWorkloads {
			if seenOptional[ref] {
				return refuse("repeats optional workload %q", ref)
			}
			seenOptional[ref] = true
			if !slices.ContainsFunc(profile.BlueprintGoals, func(goal string) bool {
				useCase, _ := catalog.FindUseCase(goal)
				return slices.ContainsFunc(useCase.AddOns, func(addOn UseCaseAddOn) bool { return addOn.ID == ref && addOn.DefaultAlternative != "" })
			}) {
				return refuse("optional workload %q is not an add-on of its blueprint goals", ref)
			}
		}
	}
	return nil
}
