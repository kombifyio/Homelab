package routes

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// DetectedExistingApp is one observed application discovered on an existing
// enrolled server and classified through the 3-tier recognition spectrum for
// the creation wizard.
type DetectedExistingApp struct {
	ServiceID         string                  `json:"service_id"`
	AppID             string                  `json:"app_id"`
	DisplayName       string                  `json:"display_name"`
	SpectrumTier      appcatalog.SpectrumTier `json:"spectrum_tier"`
	UseCaseSlug       string                  `json:"use_case_slug,omitempty"`
	FirstClassPackage string                  `json:"first_class_package,omitempty"`
	// AdoptionMode, its reason and profile are this installation's route.
	AdoptionMode       string           `json:"adoption_mode"`
	AdoptionReasonCode string           `json:"adoption_reason_code,omitempty"`
	AdoptionProfileRef string           `json:"adoption_profile_ref,omitempty"`
	ContainerID        string           `json:"container_id,omitempty"`
	ComposeProject     string           `json:"compose_project,omitempty"`
	IconURL            string           `json:"icon_url,omitempty"`
	Logo               *appcatalog.Logo `json:"logo,omitempty"`
	VendorName         string           `json:"vendor_name,omitempty"`
	DocsURL            string           `json:"docs_url,omitempty"`
	HomepageURL        string           `json:"homepage_url,omitempty"`
	Ports              []int            `json:"ports,omitempty"`
	// Source binds the entry to the one installation and inventory it was read from.
	Source DetectedAppSource `json:"source"`
}

// serverApps is what the inventory of one server says about its applications.
type serverApps struct {
	Apps []DetectedExistingApp
	// Linked reports a Home Assistant a person linked by hand: it is no
	// finding, so it is never listed.
	Linked bool
	// Searched reports that Apps was read from a finished search of the current
	// inventory. Without it a missing entry proves nothing.
	Searched bool
}

// search names how far the answer reaches for someone who chooses by it.
func (found serverApps) search(err error) string {
	switch {
	case err != nil:
		return specv2.ExistingAppSearchUnavailable
	case found.Searched:
		return specv2.ExistingAppSearchComplete
	default:
		return specv2.ExistingAppSearchIncomplete
	}
}

// homeAssistant reports one found or linked. Another hub is none.
func (found serverApps) homeAssistant() bool {
	return found.Linked || slices.ContainsFunc(found.Apps, func(app DetectedExistingApp) bool { return app.AppID == homeAssistantAppID })
}

// ExistingHomeAssistant tells the wizard run whether a Home Assistant runs or
// was linked on the server, and how far that answer reaches.
func ExistingHomeAssistant(servers controlplane.ServerRuntimeStore, services controlplane.ServiceRuntimeStore) func(ctx context.Context, tenantID, ownerID, serverID string) (present bool, search string) {
	return func(ctx context.Context, tenantID, ownerID, serverID string) (bool, string) {
		found, err := detectExistingServerApps(ctx, servers, services, tenantID, ownerID, serverID)
		if err != nil {
			logger.Default().Warn("wizard_run_existing_apps_unavailable", "error", err)
		}
		return found.homeAssistant(), found.search(err)
	}
}

// detectExistingServerApps queries observed services on an enrolled existing
// server owned by ownerID in tenantID, classifies them through appcatalog's
// 3-tier spectrum and synonym table, and returns a deduplicated, deterministic
// list for wizard takeover proposals. An inventory that cannot be read is an
// error, not an empty list.
func detectExistingServerApps(
	ctx context.Context,
	serverStore controlplane.ServerRuntimeStore,
	serviceStore controlplane.ServiceRuntimeStore,
	tenantID, ownerID, serverID string,
) (serverApps, error) {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" || serviceStore == nil || serverStore == nil {
		return serverApps{}, nil
	}
	server, err := serverStore.GetServerRuntime(ctx, tenantID, serverID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return serverApps{}, nil
	}
	if err != nil {
		return serverApps{}, err
	}
	if strings.TrimSpace(server.TenantID) != strings.TrimSpace(tenantID) ||
		strings.TrimSpace(server.OwnerSubjectID) != strings.TrimSpace(ownerID) ||
		!inventoryServerActive(*server) {
		return serverApps{}, nil
	}
	now := time.Now().UTC()
	rows, searched, dockerComplete, err := observedServerServices(ctx, serverStore, serviceStore, server, now)
	if err != nil {
		return serverApps{}, err
	}
	linked := false
	rows = slices.DeleteFunc(rows, func(row controlplane.ServiceRuntime) bool {
		if !recordedByHand(row) {
			return false
		}
		linked = linked || row.Metadata[homeAssistantLinkKey] != nil
		return true
	})
	hostOS := detectedHostOS(*server)
	// Home Assistant OS always runs a Supervisor, also when its row is missing
	// (matching adoptionRouteFor).
	supervisor := isHAOSHostOS(hostOS) || slices.ContainsFunc(rows, func(row controlplane.ServiceRuntime) bool {
		return !absentObservation(row) && isHomeAssistantSupervisorRuntime(row)
	})

	type dedupeKey struct {
		appID          string
		composeProject string
		// instance separates Home Assistant installations: each has its own
		// data, so two of them are never one entry.
		instance string
	}
	var detected []DetectedExistingApp
	byKey := make(map[dedupeKey]int)

	for _, svc := range rows {
		if serviceregistry.CanonicalManagementState(svc.ManagementState) != serviceregistry.ManagementObserved ||
			absentObservation(svc) || isHomeAssistantHelper(svc) {
			continue
		}
		subject := serviceSubject(svc)
		grouping := resolveServiceApplication(svc)
		if grouping.Key == appcatalog.SystemKey {
			continue
		}
		entry := serviceCatalogEntry(svc)
		if entry == nil || entry.Infra || entry.Category == "database" {
			continue
		}

		appID := entry.ID
		if appID == "custom" || appID == "" {
			appID = firstNonEmptyString(grouping.Key, appcatalog.ContainerKey(svc.Name), svc.ServiceKey)
		}
		displayName := firstNonEmptyString(entry.DisplayName, grouping.DisplayName, svc.Name, appID)
		if entry.SpectrumTier == appcatalog.SpectrumTierCustomApp {
			displayName = firstNonEmptyString(grouping.DisplayName, svc.Name, appID)
		}

		ports := extractServicePorts(svc, entry)
		key := dedupeKey{
			appID:          appID,
			composeProject: strings.ToLower(strings.TrimSpace(subject.ComposeProject)),
		}
		source := detectedAppSource(*server, svc, now)
		if appID == homeAssistantAppID {
			// A Docker name is unique on its server, also when the same
			// installation moves from a standalone container to Compose.
			key.composeProject, key.instance = "", source.Ref
			source.Profile, source.ProfileEvidence = homeAssistantProfile(svc, supervisor, dockerComplete, hostOS)
		}
		if idx, exists := byKey[key]; exists {
			if appID != homeAssistantAppID {
				detected[idx].Ports = mergeUniquePorts(detected[idx].Ports, ports)
				continue
			}
			// A replaced container's endpoints do not describe the current one.
			if !replacesDetectedApp(source, svc.ID, detected[idx]) {
				continue
			}
		}

		route := adoptionRouteFor(svc, hostOS, rows, dockerComplete)
		if appID == homeAssistantAppID && route.InstallationType == detectedUnknown {
			source.Profile, source.ProfileEvidence = detectedUnknown, ""
		}
		item := DetectedExistingApp{
			ServiceID:          firstNonEmptyString(svc.ID, source.Ref),
			AppID:              appID,
			DisplayName:        displayName,
			SpectrumTier:       entry.SpectrumTier,
			UseCaseSlug:        entry.UseCaseSlug,
			FirstClassPackage:  entry.FirstClassPackage,
			AdoptionMode:       route.Mode,
			AdoptionReasonCode: route.ReasonCode,
			AdoptionProfileRef: route.ProfileRef,
			ContainerID:        strings.TrimSpace(stringFromAnyMap(svc.Metadata, "container_id")),
			ComposeProject:     strings.TrimSpace(subject.ComposeProject),
			IconURL:            entry.IconURL,
			Logo:               entry.Logo,
			VendorName:         entry.VendorName,
			DocsURL:            entry.DocsURL,
			HomepageURL:        entry.HomepageURL,
			Ports:              ports,
			Source:             source,
		}
		if idx, exists := byKey[key]; exists {
			detected[idx] = item
			continue
		}
		byKey[key] = len(detected)
		detected = append(detected, item)
	}

	sort.Slice(detected, func(i, j int) bool {
		ti, tj := spectrumTierOrder(detected[i].SpectrumTier), spectrumTierOrder(detected[j].SpectrumTier)
		if ti != tj {
			return ti < tj
		}
		if detected[i].DisplayName != detected[j].DisplayName {
			return strings.ToLower(detected[i].DisplayName) < strings.ToLower(detected[j].DisplayName)
		}
		return detected[i].ServiceID < detected[j].ServiceID
	})
	return serverApps{Apps: detected, Linked: linked, Searched: searched}, nil
}

// replacesDetectedApp ensures a current or newer service row is never shadowed
// by a stale row that shares the same deduplication key, regardless of store
// listing order.
func replacesDetectedApp(candidate DetectedAppSource, candidateID string, existing DetectedExistingApp) bool {
	cur := existing.Source
	if (candidate.State == detectedStateCurrent) != (cur.State == detectedStateCurrent) {
		return candidate.State == detectedStateCurrent
	}
	if candidate.InventoryRevision != cur.InventoryRevision {
		return candidate.InventoryRevision > cur.InventoryRevision
	}
	if candidate.ObservedAt != nil && cur.ObservedAt != nil && !candidate.ObservedAt.Equal(*cur.ObservedAt) {
		return candidate.ObservedAt.After(*cur.ObservedAt)
	}
	if (candidate.ObservedAt != nil) != (cur.ObservedAt != nil) {
		return candidate.ObservedAt != nil
	}
	return firstNonEmptyString(candidateID, candidate.Ref) < existing.ServiceID
}

func spectrumTierOrder(tier appcatalog.SpectrumTier) int {
	switch tier {
	case appcatalog.SpectrumTierFirstClass:
		return 0
	case appcatalog.SpectrumTierKnownCatalog:
		return 1
	default:
		return 2
	}
}

func hasDetectedSmartHome(apps []DetectedExistingApp) bool {
	for _, app := range apps {
		if app.UseCaseSlug == "smart-home" || app.AppID == homeAssistantAppID {
			return true
		}
	}
	return false
}

// applyDetectedSmartHomeContext automatically proposes non-destructive
// observation/takeover when Home Assistant is detected on the selected
// existing server and the user has not explicitly forced a fresh install. A
// Home Assistant the person linked there is kept as well, but was not detected.
func applyDetectedSmartHomeContext(
	ctx specv2.SmartHomeContext,
	settings map[string]any,
	apps []DetectedExistingApp,
	linked bool,
) specv2.SmartHomeContext {
	detected := hasDetectedSmartHome(apps)
	if !detected && !linked {
		return ctx
	}
	if origin, _ := settings["instance-origin"].(string); strings.EqualFold(strings.TrimSpace(origin), "new") {
		return ctx
	}
	ctx.Existing = true
	ctx.AutoDetected = ctx.AutoDetected || detected
	return ctx
}

func extractServicePorts(svc controlplane.ServiceRuntime, entry *appcatalog.Entry) []int {
	var ports []int
	if rawEndpoints, ok := svc.Metadata[workerInventoryEndpointsKey]; ok {
		ports = appendPortsFromEndpoints(ports, rawEndpoints)
	}
	if svc.Access != nil {
		if rawURL, ok := svc.Access["url"].(string); ok {
			if p := portFromURL(rawURL); p > 0 {
				ports = append(ports, p)
			}
		}
	}
	if len(ports) == 0 {
		if p := portFromURL(stringFromAnyMap(svc.Metadata, "internal_address")); p > 0 {
			ports = append(ports, p)
		}
	}
	if len(ports) == 0 && entry != nil && entry.WebPort > 0 {
		ports = append(ports, entry.WebPort)
	}
	return mergeUniquePorts(nil, ports)
}

func appendPortsFromEndpoints(dst []int, raw any) []int {
	switch items := raw.(type) {
	case []map[string]any:
		for _, item := range items {
			dst = appendPortFromMap(dst, item)
		}
	case []any:
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				dst = appendPortFromMap(dst, m)
			}
		}
	}
	return dst
}

func appendPortFromMap(dst []int, m map[string]any) []int {
	for _, key := range []string{"port", "host_port", "container_port"} {
		switch value := m[key].(type) {
		case int:
			if value > 0 && value <= 65535 {
				dst = append(dst, value)
			}
		case int64:
			if value > 0 && value <= 65535 {
				dst = append(dst, int(value))
			}
		case float64:
			if value > 0 && value <= 65535 {
				dst = append(dst, int(value))
			}
		}
	}
	if rawURL, ok := m["url"].(string); ok {
		if p := portFromURL(rawURL); p > 0 {
			dst = append(dst, p)
		}
	}
	return dst
}

func portFromURL(raw string) int {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Port() == "" {
		return 0
	}
	p, err := strconv.Atoi(parsed.Port())
	if err != nil || p <= 0 || p > 65535 {
		return 0
	}
	return p
}

func mergeUniquePorts(existing, incoming []int) []int {
	if len(existing) == 0 && len(incoming) == 0 {
		return nil
	}
	merged := make([]int, 0, len(existing)+len(incoming))
	for _, p := range existing {
		if p > 0 && !slices.Contains(merged, p) {
			merged = append(merged, p)
		}
	}
	for _, p := range incoming {
		if p > 0 && !slices.Contains(merged, p) {
			merged = append(merged, p)
		}
	}
	sort.Ints(merged)
	return merged
}
