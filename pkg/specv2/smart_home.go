package specv2

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/internal/substrate"
)

func hasSmartHomeSelection(intent WizardIntent) bool {
	s := intent.UseCaseSettings["smart-home"]
	return s["operating-form"] != nil || s["instance-origin"] != nil || s["lan-discovery"] != nil || s["matter-server"] != nil || s["homekit-bridge-ip"] != nil
}

// smartHomeOriginOpen reports that a Home Assistant is wanted while nobody said
// whether one is already there.
func smartHomeOriginOpen(intent WizardIntent) bool {
	settings := intent.UseCaseSettings["smart-home"]
	return WantsHomeAssistant(intent.Goals, settings) && !HomeAssistantOriginChosen(settings)
}

// withoutOpenSmartHome keeps an unanswered Smart Home as a saved wish, for a
// caller that did not ask before. Nothing is installed for it, and the other
// selected use cases go ahead. What the homelab already has stays as it is.
func withoutOpenSmartHome(spec map[string]any, intent WizardIntent) (WizardIntent, []string) {
	if CarriesSmartHome(spec) || !smartHomeOriginOpen(intent) {
		return intent, nil
	}
	return WithoutSmartHome(intent), []string{"smart-home"}
}

func validHomeKitBridgeIPv4(raw string) bool {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return false
	}
	return addr.Is4() && addr.IsPrivate() && addr.String() == raw
}

// proposeSmartHomeSelection changes only a newly authored proposal. Admission
// and the pinned CLI still validate the selected release contract afterwards.
func proposeSmartHomeSelection(seed map[string]any, intent WizardIntent, authored *GoalAuthoring, catalog *stackkitrelease.UseCaseCatalog) error {
	if !hasSmartHomeSelection(intent) {
		return nil
	}
	s := intent.UseCaseSettings["smart-home"]
	mode, origin := "container", "new"
	if value, exists := s["operating-form"]; exists {
		var ok bool
		mode, ok = value.(string)
		if !ok {
			return fmt.Errorf("invalid Smart Home operating form")
		}
	}
	if value, exists := s["instance-origin"]; exists {
		var ok bool
		origin, ok = value.(string)
		if !ok {
			return fmt.Errorf("invalid Smart Home origin")
		}
	}
	if (mode != "container" && mode != "haos") || (origin != "new" && origin != "existing") {
		return fmt.Errorf("unsupported Smart Home installation selection")
	}
	alternative, module := "home-assistant", ""
	if origin == "existing" {
		alternative, module = "home-assistant-existing", "stackkits-home-assistant-existing-runtime"
	} else if mode == "haos" {
		alternative, module = "home-assistant-haos", "stackkits-home-assistant-haos-runtime"
	}
	original, ok := authored.Workloads["smart-home"].(map[string]any)
	if !ok {
		return fmt.Errorf("pinned release does not author the selected Smart Home workload")
	}
	flags := map[string]bool{}
	for _, id := range []string{"lan-discovery", "matter-server"} {
		if raw, supplied := s[id]; supplied {
			enabled, valid := raw.(bool)
			if !valid {
				return fmt.Errorf("Smart Home %s requires a boolean", id)
			}
			flags[id] = enabled
		}
	}
	homeKitIP := ""
	if raw, supplied := s["homekit-bridge-ip"]; supplied {
		ip, valid := raw.(string)
		if !valid {
			return fmt.Errorf("Smart Home homekit-bridge-ip requires a string")
		}
		if ip != "" && !validHomeKitBridgeIPv4(ip) {
			return fmt.Errorf("Smart Home homekit-bridge-ip %q must be a canonical RFC 1918 IPv4 address", ip)
		}
		homeKitIP = ip
	}
	enabled := flags["lan-discovery"] || flags["matter-server"] || homeKitIP != ""
	if flags["matter-server"] && !flags["lan-discovery"] {
		return fmt.Errorf("local Matter Server requires explicit home network discovery permission")
	}
	if homeKitIP != "" && !flags["lan-discovery"] {
		return fmt.Errorf("Apple Home bridge requires explicit home network discovery permission")
	}
	if original["alternative"] != "home-assistant" {
		if enabled || module != "" {
			return fmt.Errorf("the selected Smart Home alternative cannot use Home Assistant installation settings")
		}
		// Form defaults in the wizard must never replace a different hub.
		return nil
	}
	if enabled && module != "" {
		return fmt.Errorf("local discovery, Matter Server and Apple Home bridge require a new Home Assistant Container")
	}
	owned, _ := seed["workloads"].(map[string]any)
	if existing, exists := owned["smart-home"]; exists {
		entry, ok := existing.(map[string]any)
		if !ok || entry["alternative"] != alternative {
			return fmt.Errorf("existing Smart Home workload requires an explicit migration, not replacement during creation")
		}
		if enabled {
			return fmt.Errorf("configure discovery on the existing Smart Home installation separately")
		}
		return nil
	}
	if enabled {
		return proposeSmartHomeDiscovery(seed, intent, original, flags, homeKitIP, authored, catalog)
	}
	if module == "" {
		return nil
	}
	// Appliance bindings must not inherit Compose transport, secret references,
	// or container module configuration from the initial Core proposal.
	authored.Workloads["smart-home"] = map[string]any{"alternative": alternative}
	if authored.ModuleProfiles == nil {
		authored.ModuleProfiles = map[string]map[string]any{}
	}
	authored.ModuleProfiles["smart-home"] = map[string]any{module: map[string]any{"computeProfile": "standard"}}
	// The release authored route, access policy and data binding for the
	// container module that is not installed here. These alternatives run
	// outside StackKits, which declares no endpoint for them, so a route left
	// behind would name a module the plan never resolves.
	delete(authored.Routes, "smart-home")
	delete(authored.AccessPolicies, "smart-home")
	delete(authored.DataBindings, "smart-home")
	return nil
}

// An opt-in companion setting is executable only when the release advertises
// both the installing setting and the corresponding typed input on Home
// Assistant Container.
func proposeSmartHomeDiscovery(seed map[string]any, intent WizardIntent, entry map[string]any, flags map[string]bool, homeKitIP string, authored *GoalAuthoring, catalog *stackkitrelease.UseCaseCatalog) error {
	kit, _ := seed["kit"].(map[string]any)
	placement, _ := entry["placement"].(map[string]any)
	sites, _ := placement["siteRefs"].([]any)
	if seed["apiVersion"] != NativeSpecAPIVersion || kit["slug"] == KitSlugCloud || len(sites) != 1 || sites[0] != "home" {
		return fmt.Errorf("Smart Home discovery requires native Home placement")
	}
	if homeKitIP != "" {
		for _, pub := range intent.Access.Publications {
			if pub.ServiceID == "smart-home" && pub.Exposure == "public" {
				return fmt.Errorf("Apple Home bridge requires a private Home route (local or remote-private), not public exposure")
			}
		}
	}
	if catalog == nil {
		return fmt.Errorf("Smart Home discovery requires a pinned release catalog")
	}
	useCase, _ := catalog.FindUseCase("smart-home")
	var container stackkitrelease.UseCaseAlternative
	hasContainer := false
	for _, alt := range useCase.Alternatives {
		if alt.ID == "home-assistant" {
			container = alt
			hasContainer = true
			break
		}
	}
	if !hasContainer || container.Configuration == nil {
		return fmt.Errorf("pinned release has no Home Assistant Container configuration")
	}
	old, _ := entry["settings"].(map[string]any)
	settings := map[string]any{}
	maps.Copy(settings, old)
	for _, id := range []string{"lan-discovery", "matter-server"} {
		if !flags[id] {
			continue
		}
		setting, declared := useCase.FindSetting(id)
		if !declared || setting.Kind != "toggle" || setting.Realization != "install" ||
			!slices.ContainsFunc(container.Configuration.Settings, func(input stackkitrelease.UseCaseConfigurationSetting) bool {
				return input.Key == id && input.Type == "boolean"
			}) {
			return fmt.Errorf("pinned release does not support Smart Home %s", id)
		}
		settings[id] = true
	}
	if homeKitIP != "" {
		setting, declared := useCase.FindSetting("homekit-bridge-ip")
		if !declared || setting.Kind != "text" || setting.Realization != "install" ||
			!slices.ContainsFunc(container.Configuration.Settings, func(input stackkitrelease.UseCaseConfigurationSetting) bool {
				return input.Key == "homekit-bridge-ip" && input.Type == "string"
			}) {
			return fmt.Errorf("pinned release does not support Smart Home homekit-bridge-ip")
		}
		settings["homekit-bridge-ip"] = homeKitIP
	}
	proposal := maps.Clone(entry)
	proposal["settings"] = settings
	authored.Workloads["smart-home"] = proposal
	return nil
}

// SmartHomeContext is advisory input, never resource inventory or authorization.
// Provisioning rechecks all resources, locality and hardware independently.
type SmartHomeContext struct {
	Existing                    bool `json:"existing"`
	AutoDetected                bool `json:"auto_detected,omitempty"`
	ProxmoxAvailable            bool `json:"proxmox_available"`
	LANReachable                bool `json:"lan_reachable"`
	CPU                         int  `json:"cpu"`
	MemoryMiB                   int  `json:"memory_mib"`
	DiskGiB                     int  `json:"disk_gib"`
	NeedsApps                   bool `json:"needs_apps"`
	NeedsRadio                  bool `json:"needs_radio"`
	ExclusiveRadio              bool `json:"exclusive_radio"`
	PrefersApplianceMaintenance bool `json:"prefers_appliance_maintenance"`
}

type SmartHomeRecommendation struct {
	OperatingForm   string              `json:"operating_form,omitempty"`
	ManagementScope string              `json:"management_scope"`
	AutoDetected    bool                `json:"auto_detected,omitempty"`
	Reasons         []string            `json:"reasons"`
	Requirements    []string            `json:"requirements"`
	Capabilities    map[string][]string `json:"capabilities"`
}

func RecommendSmartHome(context SmartHomeContext, settings map[string]any) SmartHomeRecommendation {
	r := SmartHomeRecommendation{ManagementScope: "managed", Reasons: []string{}, Requirements: []string{}, Capabilities: map[string][]string{
		"container": {"home-assistant-core", "operator-managed-host"},
		"haos":      {"home-assistant-core", "supervisor", "apps", "appliance-maintenance"},
	}}
	if context.Existing || settings["instance-origin"] == "existing" {
		r.ManagementScope = "observed"
		r.AutoDetected = context.AutoDetected
		r.Reasons = append(r.Reasons, "preserve-existing-installation")
		r.Requirements = append(r.Requirements, "detect-installed-form-and-api-capabilities", "separate-management-grant")
		return r
	}
	capacity := false
	for _, profile := range substrate.Profiles() {
		if profile.ID == "haos" {
			capacity = context.CPU >= profile.MinCPU && context.MemoryMiB >= profile.MinMemoryMiB && context.DiskGiB >= profile.MinDiskGiB
		}
	}
	ready := context.ProxmoxAvailable && context.LANReachable && capacity
	r.OperatingForm = "container"
	if ready {
		r.OperatingForm = "haos"
		r.Reasons = append(r.Reasons, "dedicated-appliance-target-available")
	}
	if selected, ok := settings["operating-form"].(string); ok && (selected == "container" || selected == "haos") {
		r.OperatingForm = selected
		r.Reasons = append(r.Reasons, "explicit-user-selection")
	}
	if context.NeedsApps && r.OperatingForm != "haos" {
		r.Requirements = append(r.Requirements, "apps-require-haos")
	}
	if context.PrefersApplianceMaintenance {
		r.Reasons = append(r.Reasons, "haos-provides-appliance-maintenance")
	}
	if r.OperatingForm == "haos" && !ready {
		r.Requirements = append(r.Requirements, "verified-proxmox-lan-and-guest-capacity")
	}
	if !context.LANReachable {
		r.Requirements = append(r.Requirements, "verify-local-device-reachability")
	}
	if context.NeedsRadio && !context.ExclusiveRadio {
		r.Requirements = append(r.Requirements, "identify-and-exclusively-authorize-radio")
	}
	return r
}

// How far the search for applications on a named existing server reaches. Only
// a complete one makes a missing application mean that it does not run there.
const (
	ExistingAppSearchComplete    = "complete"
	ExistingAppSearchIncomplete  = "incomplete"
	ExistingAppSearchUnavailable = "unavailable"
)

// WantsHomeAssistant reports that the selection includes a Home Assistant, new
// or existing. openHAB is another hub and asks nothing here.
func WantsHomeAssistant(goals []string, settings map[string]any) bool {
	backend, _ := settings["backend"].(string)
	return strings.TrimSpace(backend) != "openhab" &&
		slices.ContainsFunc(goals, func(goal string) bool { return strings.EqualFold(strings.TrimSpace(goal), "smart-home") })
}

// HomeAssistantOriginChosen reports that the person said whether Home Assistant
// is already there. Neither a catalog default, a finding, an empty nor an
// unknown value is an answer.
func HomeAssistantOriginChosen(settings map[string]any) bool {
	origin := settings["instance-origin"]
	return origin == "new" || origin == "existing"
}

// CarriesSmartHome reports a Smart Home the deployment already has. It was
// decided before and is no new installation.
func CarriesSmartHome(spec map[string]any) bool {
	workloads, _ := spec["workloads"].(map[string]any)
	return workloads["smart-home"] != nil
}

// WithoutSmartHome drops the goal together with every decision made for it: a
// decision without its goal is refused by the projection.
func WithoutSmartHome(intent WizardIntent) WizardIntent {
	intent.Goals = slices.DeleteFunc(slices.Clone(intent.Goals), func(goal string) bool {
		return strings.EqualFold(strings.TrimSpace(goal), "smart-home")
	})
	intent.UseCaseSettings = withoutSmartHomeKey(intent.UseCaseSettings)
	intent.UseCaseCapabilities = withoutSmartHomeKey(intent.UseCaseCapabilities)
	intent.UseCaseSetupAnswers = withoutSmartHomeKey(intent.UseCaseSetupAnswers)
	intent.UseCaseFirstSteps = withoutSmartHomeKey(intent.UseCaseFirstSteps)
	intent.UseCaseAccess = withoutSmartHomeKey(intent.UseCaseAccess)
	intent.WorkloadBootstrapLevels = withoutSmartHomeKey(intent.WorkloadBootstrapLevels)
	return intent
}

func withoutSmartHomeKey[Value any](decisions map[string]Value) map[string]Value {
	kept := maps.Clone(decisions)
	delete(kept, "smart-home")
	return kept
}
