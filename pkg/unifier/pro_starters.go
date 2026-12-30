package unifier

import (
	"net/netip"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// DocumentsMediaWorkloadEnvelope documents the supported Pro Standard VPS
// operating envelope for full Documents & Media (Cloudreve + full Immich with
// smart search + Jellyfin) with zero surcharge.
type DocumentsMediaWorkloadEnvelope = core.DocumentsMediaWorkloadEnvelope

// DefaultDocumentsMediaProEnvelope returns the documented Pro Standard VPS
// envelope for full Documents & Media (kombify-StackKits-8l2z.2).
func DefaultDocumentsMediaProEnvelope() DocumentsMediaWorkloadEnvelope {
	return DocumentsMediaWorkloadEnvelope{
		SupportedPlaybackModes: []string{"direct-play", "remux"},
		MaxConcurrentWorkloads: 2,
		MinRootDiskGB:          80,
		BackupWorkingSpaceGB:   10,
		RequiresFullImmich:     true,
	}
}

// ProStarterID names a Creation Wizard Pro starter preset.
type ProStarterID = string

const (
	ProStarterDocumentsMedia ProStarterID = "documents-media"
	ProStarterFamily         ProStarterID = "family"
	ProStarterSelfEmployed   ProStarterID = "self-employed"
)

// ProStarterAlternative describes a concrete, explicit alternative when the
// full starter preset does not fit the target host.
type ProStarterAlternative = core.WizardProStarterAlternative

// ProStarterEvaluation describes what starts now, what is deferred for later,
// whether the full choice already fits, and concrete reversible alternatives.
type ProStarterEvaluation = core.WizardProStarter

// resolveManagedPackageForRequest is the single source of truth for resolving
// the admitted managed provider package (e.g. IONOS Memory Cube S for full
// Immich when IONOSMemoryEnabled is active, Basic Cube S for Immich Lite / Ente
// Photos / non-Immich selections).
// Both EvaluateServerFit and AssessWizardCapacity / InitialCapacitySelection
// share this helper so preview, capacity advice, and rollout never disagree.
func resolveManagedPackageForRequest(
	catalog stackkitrelease.UseCaseCatalog,
	catalogErr error,
	request core.WizardRecommendationRequest,
	providerID, offeringID string,
) (monthlyruntime.ProviderPackage, error) {
	providerID = strings.TrimSpace(providerID)
	offeringID = strings.TrimSpace(offeringID)
	sku := ""
	if providerID == monthlyruntime.ProviderIONOS && offeringID == "monthly-runtime-standard" {
		if catalogErr == nil && request.IONOSMemoryEnabled {
			// Standard managed rollouts always evaluate at standard tier.
			computeProfile := request.ComputeProfile
			if computeProfile != "" {
				computeProfile = ""
			}
			if footprints, err := selectedFootprints(catalog, request.Goals, computeProfile, request.UseCaseSettings, request.UseCaseCapabilities); err == nil {
				for _, footprint := range footprints {
					if footprint.Workload == "photos" && footprint.Module == "stackkits-immich-runtime" {
						sku = "Memory Cube S"
						break
					}
				}
			}
		}
	}
	return monthlyruntime.PackageForRecordedSKU(providerID, offeringID, sku)
}

// EvaluateProStarters evaluates one selection per released profile. Homelab
// owns fit, reachability and advice. StackKits owns membership and ordering.
func EvaluateProStarters(
	base core.WizardRecommendationRequest,
	inventory WizardRecommendationInventory,
	lanReachable bool,
) (map[string]ProStarterEvaluation, error) {
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return nil, err
	}
	starters := make(map[string]ProStarterEvaluation, len(catalog.BlueprintProfiles))
	for _, profile := range catalog.BlueprintProfiles {
		starters[profile.ID] = evaluateReleasedStarter(profile, catalog, base, inventory, lanReachable)
	}
	return starters, nil
}

// EvaluateProStarter resolves an individual released profile for a target.
func EvaluateProStarter(
	id ProStarterID,
	base core.WizardRecommendationRequest,
	inventory WizardRecommendationInventory,
	lanReachable bool,
) ProStarterEvaluation {
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	profile, found := catalog.FindBlueprintProfile(id)
	if err != nil || !found {
		return ProStarterEvaluation{ID: id}
	}
	return evaluateReleasedStarter(profile, catalog, base, inventory, lanReachable)
}

func filterOfferedStarterGoals(goals, availableGoals []string) []string {
	if len(availableGoals) == 0 {
		return slices.Clone(goals)
	}
	allowed := make(map[string]struct{}, len(availableGoals))
	for _, goal := range availableGoals {
		if normalized := strings.ToLower(strings.TrimSpace(goal)); normalized != "" {
			allowed[normalized] = struct{}{}
		}
	}
	filtered := make([]string, 0, len(goals))
	for _, goal := range goals {
		if _, ok := allowed[strings.ToLower(strings.TrimSpace(goal))]; ok {
			filtered = append(filtered, goal)
		}
	}
	return filtered
}

// A full "all" selection must fit together on this target. Success for
// individual profiles cannot prove that their combined load will fit.
func fullStarterGoals(profile stackkitrelease.BlueprintProfile, catalog stackkitrelease.UseCaseCatalog, available []string) []string {
	goals := filterOfferedStarterGoals(profile.FullGoals(), available)
	if !profile.AllGoals {
		return goals
	}
	for _, id := range available {
		if !slices.Contains(goals, id) {
			goals = append(goals, id)
		}
	}
	return slices.DeleteFunc(goals, func(id string) bool {
		goal, found := catalog.FindUseCase(id)
		return !found || goal.Layer != "application" || goal.WorkloadRef == "" || goal.DefaultAlternative == ""
	})
}

func starterSettings(profile stackkitrelease.BlueprintProfile, catalog stackkitrelease.UseCaseCatalog, goals []string, base core.WizardRecommendationRequest) map[string]map[string]any {
	settings := cloneUseCaseSettings(base.UseCaseSettings)
	setDefault := func(goal, key, value string) {
		if settings[goal] == nil {
			settings[goal] = map[string]any{}
		}
		if _, set := settings[goal][key]; !set {
			settings[goal][key] = value
		}
	}
	if profile.ID == ProStarterDocumentsMedia && slices.Contains(goals, "photos") {
		setDefault("photos", "backend", "immich")
	}
	if slices.Contains(goals, "mail") {
		if mail, ok := catalog.FindUseCase("mail"); ok {
			if _, declared := mail.FindSetting("hosting"); declared {
				setDefault("mail", "hosting", "existing")
			}
		}
	}
	return settings
}

func evaluateReleasedStarter(
	profile stackkitrelease.BlueprintProfile,
	catalog stackkitrelease.UseCaseCatalog,
	base core.WizardRecommendationRequest,
	inventory WizardRecommendationInventory,
	lanReachable bool,
) ProStarterEvaluation {
	full := fullStarterGoals(profile, catalog, base.AvailableGoals)
	settings := starterSettings(profile, catalog, full, base)
	result := ProStarterEvaluation{ID: profile.ID, StartsWith: []string{}, DefaultSettings: settings}
	if profile.ID == ProStarterDocumentsMedia {
		envelope := DefaultDocumentsMediaProEnvelope()
		result.WorkloadEnvelope = &envelope
	}
	if len(full) == 0 {
		return result
	}
	fullRequest := reqWithGoals(base, full, settings)
	var fullFit *core.WizardServerFit
	requiresLAN := slices.Contains(full, "smart-home")
	if (!requiresLAN || lanReachable) && (!profile.AllGoals || len(base.AvailableGoals) > 0) {
		fullFit = EvaluateServerFit(fullRequest, inventory)
		if fullFit != nil && fullFit.Status == FitStatusFits {
			result.RecommendedFull = true
			result.StartsWith, result.Fit = full, fullFit
			return result
		}
	}

	// Start at the released standard. Automation is optional on some
	// profiles and only starts with an installable footprint and a proven fit.
	start := filterOfferedStarterGoals(profile.StandardGoals, base.AvailableGoals)
	start = slices.DeleteFunc(start, func(goal string) bool { return !slices.Contains(full, goal) })
	if slices.Contains(start, "automation") && slices.Contains(profile.AllowedExpansion, "automation") {
		_, err := catalog.WorkloadFootprints("automation", "", "standard", "")
		if err != nil || !starterFits(reqWithGoals(base, start, settings), inventory) {
			start = slices.DeleteFunc(start, func(goal string) bool { return goal == "automation" })
		}
	}
	result.StartsWith = start
	for _, goal := range full {
		if !slices.Contains(start, goal) && slices.Contains(profile.AllowedExpansion, goal) {
			result.DeferredGoals = append(result.DeferredGoals, goal)
		}
	}
	if slices.Equal(start, full) {
		result.Fit = fullFit
	} else if len(start) > 0 {
		result.Fit = EvaluateServerFit(reqWithGoals(base, start, settings), inventory)
	}
	if insufficientFit(result.Fit) {
		result.RequiresConfirmation = true
		if profile.ID == ProStarterDocumentsMedia {
			result.ConfirmationReasons = append(result.ConfirmationReasons, "documents_media_host_insufficient")
		}
		result.Alternatives = starterAlternatives(catalog, result.Fit, slices.Contains(start, "photos"))
	}
	if slices.Contains(result.DeferredGoals, "smart-home") {
		switch {
		case !lanReachable:
			result.ConfirmationReasons = append(result.ConfirmationReasons, "smart_home_deferred_lan_reach")
		case insufficientFit(fullFit):
			result.ConfirmationReasons = append(result.ConfirmationReasons, "smart_home_deferred_host_capacity")
		}
	}
	// A missing LAN path or unmeasured inventory is not evidence that the
	// chosen server lacks capacity for AI.
	if slices.Contains(result.DeferredGoals, "ai") && insufficientFit(fullFit) &&
		slices.ContainsFunc(fullFit.Deficits, func(deficit core.WizardServerFitFact) bool { return deficit.Goal == "ai" }) {
		result.ConfirmationReasons = append(result.ConfirmationReasons, "local_ai_requires_suitable_host")
	}
	if !insufficientFit(result.Fit) && insufficientFit(fullFit) && fullFit.Recovery != nil &&
		fullFit.Recovery.Action == "switch_offering" {
		result.Alternatives = starterAlternatives(catalog, fullFit, false)
	}
	if requiresLAN {
		inventory = ownedLANReachableInventory(inventory)
	}
	switch {
	case slices.Contains(result.DeferredGoals, "smart-home"):
		offerOwnedStarter(&result, "smart-home", fullRequest, inventory)
	case slices.Contains(result.DeferredGoals, "ai"):
		offerOwnedStarter(&result, "ai", fullRequest, inventory)
	case insufficientFit(result.Fit):
		offerOwnedStarter(&result, "", reqWithGoals(base, start, settings), inventory)
	}
	result.RequiresConfirmation = result.RequiresConfirmation || len(result.ConfirmationReasons) > 0 || len(result.Alternatives) > 0
	return result
}

func starterFits(req core.WizardRecommendationRequest, inventory WizardRecommendationInventory) bool {
	fit := EvaluateServerFit(req, inventory)
	return fit != nil && fit.Status == FitStatusFits
}

func insufficientFit(fit *core.WizardServerFit) bool {
	return fit != nil && (fit.Status == FitStatusDoesNotFit || fit.Status == FitStatusTight)
}

func offerOwnedStarter(result *ProStarterEvaluation, goal string, req core.WizardRecommendationRequest, inventory WizardRecommendationInventory) {
	excludeServerID := ""
	if req.ServerFit != nil {
		excludeServerID = strings.TrimSpace(req.ServerFit.ServerID)
	}
	worker, ok := bestCapableOwnedWorker(req, excludeServerID, inventory)
	if !ok {
		return
	}
	id := firstNonEmptyRecommendation(worker.ServerID, worker.ID)
	for _, alt := range result.Alternatives {
		if alt.Kind == "use_owned_server" && alt.ServerID == id {
			return
		}
	}
	result.Alternatives = append(result.Alternatives, ProStarterAlternative{
		Kind: "use_owned_server", Goal: goal, ServerID: id,
		ServerName:           firstNonEmptyRecommendation(worker.Name, worker.ServerID, worker.ID),
		RequiresConfirmation: true,
	})
}

func reqWithGoals(base core.WizardRecommendationRequest, goals []string, settings map[string]map[string]any) core.WizardRecommendationRequest {
	out := base
	out.Goals = goals
	out.UseCaseSettings = settings
	return out
}

func ownedLANReachableInventory(inventory WizardRecommendationInventory) WizardRecommendationInventory {
	filtered := inventory
	filtered.Workers = make([]core.Worker, 0, len(inventory.Workers))
	for _, worker := range inventory.Workers {
		if hasOwnedLANReachable(worker) {
			filtered.Workers = append(filtered.Workers, worker)
		}
	}
	return filtered
}

func hasOwnedLANReachable(worker core.Worker) bool {
	if !isOwnedNonManagedWorker(worker) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(worker.Tags["lan_reachable"])) {
	case "false":
		return false
	case "true":
		return true
	}
	ip := strings.TrimSpace(worker.Tags["ip"])
	if ip == "" {
		return false
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	return addr.IsPrivate()
}

func starterAlternatives(
	catalog stackkitrelease.UseCaseCatalog,
	fit *core.WizardServerFit,
	includePhotos bool,
) []ProStarterAlternative {
	var alts []ProStarterAlternative
	if fit != nil && fit.Recovery != nil {
		switch fit.Recovery.Action {
		case "switch_provider":
			if fit.Recovery.ProviderID != "" {
				alts = append(alts, ProStarterAlternative{
					Kind:                 "switch_provider",
					ProviderID:           fit.Recovery.ProviderID,
					OfferingID:           fit.Recovery.OfferingID,
					OfferingSKU:          fit.Recovery.OfferingSKU,
					RequiresConfirmation: true,
				})
			}
		case "use_owned_server":
			if fit.Recovery.ServerID != "" {
				alts = append(alts, ProStarterAlternative{
					Kind:                 "use_owned_server",
					ServerID:             fit.Recovery.ServerID,
					ServerName:           firstNonEmptyRecommendation(fit.Recovery.ServerName, fit.Recovery.ServerID),
					RequiresConfirmation: true,
				})
			}
		case "switch_offering":
			if fit.Recovery.OfferingID != "" && fit.RefusalClass != RefusalClassEntitlement {
				alts = append(alts, ProStarterAlternative{
					Kind:                 "switch_offering",
					OfferingID:           fit.Recovery.OfferingID,
					OfferingSKU:          fit.Recovery.OfferingSKU,
					RequiresConfirmation: true,
				})
			}
		}
	}
	if photos, ok := catalog.FindUseCase("photos"); includePhotos && ok {
		if _, installable := photos.InstallingAlternative("ente-photos"); installable {
			alts = append(alts, ProStarterAlternative{
				Kind:                 "switch_profile",
				Goal:                 "photos",
				Profile:              "ente-photos",
				RequiresConfirmation: true,
				LostFunctions:        []string{"ai-search"},
				Settings:             map[string]any{"backend": "ente-photos"},
			})
		}
		if _, installable := photos.InstallingAlternative("immich-lite"); installable {
			alts = append(alts, ProStarterAlternative{
				Kind:                 "switch_profile",
				Goal:                 "photos",
				Profile:              "immich-lite",
				RequiresConfirmation: true,
				LostFunctions:        []string{"ai-search"},
				Settings:             map[string]any{"backend": "immich-lite"},
			})
		}
	}
	return alts
}

func cloneUseCaseSettings(in map[string]map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(in))
	for k, v := range in {
		cp := make(map[string]any, len(v))
		for sk, sv := range v {
			cp[sk] = sv
		}
		out[k] = cp
	}
	return out
}

// PreserveStarterSelection verifies a fit preserves the complete chosen starter
// function set and never treats an omitted workload as a full success.
func PreserveStarterSelection(requestedGoals, keptGoals []string) bool {
	if len(requestedGoals) == 0 {
		return false
	}
	for _, goal := range requestedGoals {
		if !slices.Contains(keptGoals, goal) {
			return false
		}
	}
	return true
}
