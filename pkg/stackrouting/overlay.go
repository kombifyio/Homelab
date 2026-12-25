package stackrouting

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
	"gopkg.in/yaml.v3"
)

// MetadataKeyAdditionalDomains carries the ordered list of custom domains
// served beside the homelab's primary address through v1 handoffs into
// Architecture v2 projection derivation.
const MetadataKeyAdditionalDomains = "routing_additional_domains"

// ApplyToKombination applies desired routing after immutable intent loading.
// For a custom primary domain it removes stale kombify.me allocation metadata
// so StackKits cannot select a conflicting address mode; when the primary
// address stays on a managed kombify.me install zone and custom domains are
// added beside it (D-2026-12-16-07), existing kombify.me metadata stays intact.
func ApplyToKombination(spec *core.KombinationSpec, state *DesiredState) error {
	if spec == nil || state == nil {
		return nil
	}
	if state.Mode != ModeCustomDomain || strings.TrimSpace(state.Domain) == "" {
		return fmt.Errorf("%w: unsupported persisted routing overlay", ErrInvalid)
	}
	if spec.Metadata == nil {
		spec.Metadata = map[string]string{}
	}
	additional := state.AdditionalDomainNames()
	if (state.Domain == managedAddressParent || isManagedAddressDomain(state.Domain)) && len(additional) > 0 {
		// Adding custom domains beside an existing managed kombify.me home keeps
		// the home's kombify.me address mode and metadata untouched so StackKits
		// binds or reuses its exact install zone before applying additional
		// addresses.
		spec.Metadata["routing_revision"] = strconv.FormatInt(state.Revision, 10)
		spec.Metadata["routing_server_id"] = state.ServerID
		if state.LeaseID != "" {
			spec.Metadata["routing_lease_id"] = state.LeaseID
		}
		spec.Metadata[MetadataKeyAdditionalDomains] = strings.Join(additional, ",")
		return nil
	}
	spec.Network.Domain = state.Domain
	removeStaleStringMetadata(spec.Metadata)
	spec.Metadata["address_mode"] = ModeCustomDomain
	spec.Metadata["domain"] = state.Domain
	// StackKits flat routing treats an absent prefix as eligible for legacy
	// defaults in some precedence paths. An explicit empty value is the
	// authoritative custom-domain handoff.
	spec.Metadata["subdomainPrefix"] = ""
	spec.Metadata["routing_revision"] = strconv.FormatInt(state.Revision, 10)
	spec.Metadata["routing_server_id"] = state.ServerID
	if state.LeaseID != "" {
		spec.Metadata["routing_lease_id"] = state.LeaseID
	}
	spec.Metadata["routing_source"] = state.Provenance.Source
	spec.Metadata["dns_provider"] = state.Provenance.DNSProvider
	if state.Provenance.ZoneID != "" {
		spec.Metadata["dns_zone_id"] = state.Provenance.ZoneID
	}
	if state.Provenance.ExternalDomainID != "" {
		spec.Metadata["routing_external_domain_id"] = state.Provenance.ExternalDomainID
	}
	if len(additional) > 0 {
		spec.Metadata[MetadataKeyAdditionalDomains] = strings.Join(additional, ",")
	}
	return nil
}

// ApplyToPersistedStackSpec rewrites only the derived StackKits handoff file;
// kombination.yaml remains byte-exact user intent.
func ApplyToPersistedStackSpec(persister *unifier.SpecPersister, state *DesiredState) (string, string, error) {
	if persister == nil || state == nil || !persister.StackSpecExists() {
		return "", "", nil
	}
	data, err := os.ReadFile(persister.GetStackSpecPath())
	if err != nil {
		return "", "", fmt.Errorf("read StackKits routing handoff: %w", err)
	}
	next, err := ApplyToStackSpecBytes(data, state)
	if err != nil {
		return "", "", err
	}
	path, hash, err := persister.SaveStackSpecBytes(next)
	if err != nil {
		return "", "", fmt.Errorf("persist StackKits routing handoff: %w", err)
	}
	return path, hash, nil
}

func ApplyToStackSpecBytes(data []byte, state *DesiredState) ([]byte, error) {
	if state == nil || state.Mode != ModeCustomDomain || strings.TrimSpace(state.Domain) == "" {
		return nil, fmt.Errorf("%w: unsupported persisted routing overlay", ErrInvalid)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("parse StackKits routing handoff: %w", err)
	}
	if spec == nil {
		spec = map[string]any{}
	}
	applyMapRoutingOverlay(spec, state)
	// Legacy/control-plane configs can carry a nested copy whose network/domain
	// fields otherwise outrank the root handoff. Update existing copies too;
	// never create a second desired-state container when one was absent.
	for _, key := range []string{"user_config", "config"} {
		if nested, ok := spec[key].(map[string]any); ok {
			applyMapRoutingOverlay(nested, state)
			spec[key] = nested
		}
	}
	encoded, err := yaml.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("serialize StackKits routing handoff: %w", err)
	}
	return encoded, nil
}

func removeStaleStringMetadata(metadata map[string]string) {
	for key := range metadata {
		if overlayOwnedKey(key) {
			delete(metadata, key)
		}
	}
}

func removeStaleMapRouting(values map[string]any) {
	for key := range values {
		if overlayOwnedKey(key) {
			delete(values, key)
		}
	}
	if mode, ok := values["mode"].(string); ok && strings.EqualFold(strings.TrimSpace(mode), "kombify.me") {
		delete(values, "mode")
	}
}

func overlayOwnedKey(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	switch normalized {
	case "domain", "address_mode", "addressmode", "requested_address_mode", "requestedaddressmode",
		"subdomainprefix", "subdomain_prefix", "dns_provider", "dns_zone_id",
		"kombify_me", "kombifyme":
		return true
	}
	return strings.HasPrefix(normalized, "routing_") ||
		strings.HasPrefix(normalized, "kombify_me_") ||
		strings.HasPrefix(normalized, "kombifyme_")
}

func applyMapRoutingOverlay(values map[string]any, state *DesiredState) {
	if specv2.RequireCanonicalV2(values) == nil {
		applyCanonicalV2RoutingOverlay(values, state)
		return
	}
	additional := state.AdditionalDomainNames()
	if (state.Domain == managedAddressParent || isManagedAddressDomain(state.Domain)) && len(additional) > 0 {
		metadata := mapFromAny(values["metadata"])
		metadata["routing_revision"] = strconv.FormatInt(state.Revision, 10)
		metadata["routing_server_id"] = state.ServerID
		if state.LeaseID != "" {
			metadata["routing_lease_id"] = state.LeaseID
		}
		metadata[MetadataKeyAdditionalDomains] = strings.Join(additional, ",")
		values["metadata"] = metadata
		return
	}
	removeStaleMapRouting(values)
	values["domain"] = state.Domain
	values["address_mode"] = ModeCustomDomain
	values["subdomainPrefix"] = ""
	network := mapFromAny(values["network"])
	removeStaleMapRouting(network)
	network["domain"] = state.Domain
	network["address_mode"] = ModeCustomDomain
	network["subdomainPrefix"] = ""
	values["network"] = network
	metadata := mapFromAny(values["metadata"])
	removeStaleMapRouting(metadata)
	metadata["address_mode"] = ModeCustomDomain
	metadata["domain"] = state.Domain
	metadata["subdomainPrefix"] = ""
	metadata["routing_revision"] = strconv.FormatInt(state.Revision, 10)
	metadata["routing_server_id"] = state.ServerID
	if state.LeaseID != "" {
		metadata["routing_lease_id"] = state.LeaseID
	}
	metadata["routing_source"] = state.Provenance.Source
	metadata["dns_provider"] = state.Provenance.DNSProvider
	if state.Provenance.ZoneID != "" {
		metadata["dns_zone_id"] = state.Provenance.ZoneID
	}
	if state.Provenance.ExternalDomainID != "" {
		metadata["routing_external_domain_id"] = state.Provenance.ExternalDomainID
	}
	if len(additional) > 0 {
		metadata[MetadataKeyAdditionalDomains] = strings.Join(additional, ",")
	}
	values["metadata"] = metadata
}

func applyCanonicalV2RoutingOverlay(values map[string]any, state *DesiredState) {
	network := mapFromAny(values["network"])
	domain := mapFromAny(network["domain"])
	currentBase := normalizeDomainName(anyString(domain["base"]))
	// Adding custom domains beside a managed kombify.me home leaves the
	// unallocated placeholder intact until StackKits address bind rewrites both
	// network.domain.base and every route host together (platform-do1401).
	if !((state.Domain == managedAddressParent || isManagedAddressDomain(state.Domain)) && len(state.AdditionalDomains) > 0 && currentBase == managedAddressParent) {
		domain["base"] = state.Domain
		network["domain"] = domain
		values["network"] = network
	}
	ApplyAdditionalDomainsToCanonicalV2(values, state.AdditionalDomainNames())
}

// ApplyAdditionalDomainsToCanonicalV2 authors routes.*.addresses on every
// non-sign-in, non-local route of a canonical Architecture v2 StackSpec so the
// homelab serves each additional custom domain beside its primary address
// without moving network.domain.base or Pocket ID (D-2026-12-16-07).
//
// While network.domain.base is still the unallocated kombify.me placeholder
// (before `stackkit address bind` rewrites route hosts), this function is a
// no-op; stackkit_cli applies it immediately after address bind produces the
// bound spec so primary addresses always match route.host.
//
// The Hub route ("base" / "basement-hub") serves both the apex (<domain>) and
// base.<domain> so opening https://<domain> works and passes Cloud's apex HTTPS
// readiness probe. Application routes serve <serviceRef>.<domain>. Sign-in
// services ("id", "auth") and Ente Photos (fixed sibling origin set) keep their
// single primary host.
func ApplyAdditionalDomainsToCanonicalV2(values map[string]any, additionalDomains []string) {
	if values == nil || len(additionalDomains) == 0 {
		return
	}
	base := normalizeDomainName(anyString(mapFromAny(mapFromAny(values["network"])["domain"])["base"]))
	if base == "" || (base == managedAddressParent && anyString(mapFromAny(mapFromAny(values["network"])["domain"])["subdomainPrefix"]) == "") {
		return
	}
	domains := make([]string, 0, len(additionalDomains))
	seenDomains := map[string]struct{}{}
	for _, raw := range additionalDomains {
		d := normalizeDomainName(raw)
		if !canAddAsAdditionalDomain(d) || domainsOverlap(d, base) {
			continue
		}
		overlaps := false
		for existing := range seenDomains {
			if domainsOverlap(d, existing) {
				overlaps = true
				break
			}
		}
		if overlaps {
			continue
		}
		seenDomains[d] = struct{}{}
		domains = append(domains, d)
	}
	if len(domains) == 0 {
		return
	}
	routes, ok := values["routes"].(map[string]any)
	if !ok || len(routes) == 0 {
		return
	}
	// Collect every primary route host first so no generated additional host can
	// ever collide with an existing service or sign-in host.
	takenHosts := map[string]struct{}{}
	for _, raw := range routes {
		if route, ok := raw.(map[string]any); ok && route != nil {
			if host := normalizeDomainName(anyString(route["host"])); host != "" {
				takenHosts[host] = struct{}{}
			}
		}
	}
	for id, raw := range routes {
		route, ok := raw.(map[string]any)
		if !ok || route == nil {
			continue
		}
		serviceRef := strings.ToLower(strings.TrimSpace(anyString(route["serviceRef"])))
		if serviceRef == "" || serviceRef == "id" || serviceRef == "auth" {
			continue
		}
		if strings.EqualFold(anyString(route["exposure"]), "local") {
			continue
		}
		if strings.EqualFold(anyString(route["moduleRef"]), "stackkits-ente-photos-runtime") {
			continue
		}
		primaryHost := normalizeDomainName(anyString(route["host"]))
		if primaryHost == "" || strings.HasSuffix(primaryHost, ".invalid") {
			continue
		}
		addresses, seen := existingRouteAddresses(route["addresses"], primaryHost)
		for _, d := range domains {
			var candidates []string
			if serviceRef == "base" || serviceRef == "basement-hub" {
				candidates = []string{d, "base." + d}
			} else {
				candidates = []string{serviceRef + "." + d}
			}
			for _, candidate := range candidates {
				if _, exists := seen[candidate]; exists {
					continue
				}
				if _, collision := takenHosts[candidate]; collision {
					continue
				}
				seen[candidate] = struct{}{}
				takenHosts[candidate] = struct{}{}
				addresses = append(addresses, map[string]any{"host": candidate, "primary": false})
			}
		}
		if len(addresses) > 1 {
			route["addresses"] = addresses
			routes[id] = route
		}
	}
	values["routes"] = routes
}

func existingRouteAddresses(raw any, primaryHost string) ([]any, map[string]struct{}) {
	addresses := []any{map[string]any{"host": primaryHost, "primary": true}}
	seen := map[string]struct{}{primaryHost: {}}
	list, ok := raw.([]any)
	if !ok {
		return addresses, seen
	}
	for _, entry := range list {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		host := normalizeDomainName(anyString(obj["host"]))
		if host == "" {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		addresses = append(addresses, map[string]any{"host": host, "primary": false})
	}
	return addresses, seen
}

func mapFromAny(value any) map[string]any {
	if typed, ok := value.(map[string]any); ok && typed != nil {
		return typed
	}
	return map[string]any{}
}
