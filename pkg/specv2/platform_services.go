package specv2

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// Match StackKits' special-use identity names and the single-label managed zone.
var reservedReachDomain = regexp.MustCompile(`(^|\.)(localhost|local|internal|arpa|test|invalid|example|home|lan|kombify\.me)$`)

// AdmitProfileExpansions checks new requests against the catalog the Wizard
// serves. Deferred wishes never add executable goals. Already admitted wishes
// remain readable across pin changes, even if a profile is later retired.
func (intent *WizardIntent) AdmitProfileExpansions(catalog stackkitrelease.UseCaseCatalog) error {
	for _, expansion := range intent.ProfileExpansions {
		profile, ok := catalog.FindBlueprintProfile(expansion.Profile)
		if !ok {
			return fmt.Errorf("specv2: unreleased expansion profile %q", expansion.Profile)
		}
		for _, goal := range expansion.DeferredGoals {
			if !slices.Contains(profile.AllowedExpansion, goal) {
				return fmt.Errorf("specv2: invalid deferred goal %q for %s", goal, expansion.Profile)
			}
		}
	}
	return nil
}

// BindPlatformWorkloads makes selected workloads visible to the existing
// capacity, Wiki admission and lifecycle checks before any run is accepted.
func (intent *WizardIntent) BindPlatformWorkloads(catalog stackkitrelease.UseCaseCatalog) error {
	selection := GoalSelection{Goals: intent.Goals, PlatformServices: intent.PlatformServices}
	if err := selection.bindPlatformServices(*intent, catalog); err != nil {
		return err
	}
	intent.Goals = selection.Goals
	return nil
}

func (s *GoalSelection) bindPlatformServices(intent WizardIntent, catalog stackkitrelease.UseCaseCatalog) error {
	if len(s.PlatformServices) == 0 {
		return nil
	}
	s.Goals = slices.Clone(s.Goals)
	for _, id := range slices.Sorted(maps.Keys(s.PlatformServices)) {
		value := s.PlatformServices[id]
		option, ok := catalog.PlatformOption(intent.KitAssignment.KitSlug, id, value)
		if !ok {
			return fmt.Errorf("platform service %q=%q is unavailable in this kit and release", id, value)
		}
		if option.Activation == "reach" {
			if !intent.Access.IsRemote() {
				return fmt.Errorf("tunnels require remote access")
			}
			domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(intent.DomainBase)), ".")
			managed := IsInstallZone(domain) || RequiresInstallZone(intent)
			own := domain != "" && !reservedReachDomain.MatchString(domain)
			if !(value == "kombify-me" && managed || value == "cloudflare-tunnel" && own) {
				return fmt.Errorf("tunnel %q does not match the selected domain", value)
			}
		}
		ref := option.WorkloadRef
		if ref == "" {
			continue
		}
		workload, ok := catalog.FindUseCase(ref)
		if !ok || workload.Layer != "platform" {
			return fmt.Errorf("platform workload %q is unavailable", ref)
		}
		if _, ok := intent.UseCaseSettings[ref]["backend"]; ok {
			return fmt.Errorf("select the %s backend through platform services only", ref)
		}
		if !slices.Contains(s.Goals, ref) {
			s.Goals = append(s.Goals, ref)
		}
		if value != workload.DefaultAlternative {
			alt, ok := workload.InstallingAlternative(value)
			if !ok {
				return fmt.Errorf("platform alternative %q is unavailable", value)
			}
			if s.Alternatives == nil {
				s.Alternatives = map[string]WorkloadChoice{}
			}
			s.Alternatives[ref] = WorkloadChoice{Goal: ref, Alternative: alt.ID, Module: alt.Modules[0].ID}
		}
	}
	return nil
}
