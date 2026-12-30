// Package jobs provides UI-to-Spec conversion utilities.
package jobs

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
)

const (
	identityHeadPocketBase   = "pocketbase"
	identityHeadPocketID     = "pocket_id"
	serviceNameImmich        = "immich"
	serviceNameImmichML      = "immich-ml"
	serviceNameImmichServer  = "immich-server"
	serviceNameOTelCollector = "otel-collector"
	serviceNamePocketID      = "pocket-id"
	serviceNameTraefik       = "traefik"
	serviceNameUptimeKuma    = "uptime-kuma"
	serviceNameVaultwarden   = "vaultwarden"
	serviceNameNextcloud     = "nextcloud"
	serviceNameImmichDB      = "immich-postgres"
	serviceNameImmichCache   = "immich-redis"
	serviceTypeAuth          = "auth"
	serviceTypeCache         = "cache"
	serviceTypeDatabase      = "database"
	serviceTypeMedia         = "media"
	serviceTypeMonitoring    = "monitoring"
	serviceTypeReverseProxy  = "reverse-proxy"
	serviceTypeStorage       = "storage"
	defaultUIStackName       = runtimeActionServiceName
	uiNetworkDomainPublic    = "public"
)

func convertUIConfigToSpec(data interface{}) (*core.KombinationSpec, error) {
	dataMap, ok := data.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("spec must be a JSON object")
	}
	if err := validateFreshManagedProviderSpec(dataMap, nil); err != nil {
		return nil, err
	}
	if _, ok := dataMap["stackkit"]; ok {
		return convertStackKitConfigToSpec(dataMap)
	}

	name := defaultUIStackName
	if rawName, ok := dataMap["name"].(string); ok {
		name = sanitizeDNSName(rawName)
	}
	provider := authoritativeUIProviderID(dataMap)
	if provider == "" {
		provider = providerLocal
	}
	if p, ok := dataMap[providerField].(string); provider == providerLocal && ok && strings.TrimSpace(p) != "" {
		provider = strings.TrimSpace(p)
	}
	provider = mapWizardProviderToUnifier(provider)
	kit := uiSpecKit(dataMap)
	metadata, err := uiSpecMetadata(dataMap, provider, kit)
	if err != nil {
		return nil, err
	}
	spec := &core.KombinationSpec{
		Name:    name,
		Kit:     kit,
		Network: uiSpecNetwork(dataMap),
		Nodes: []core.NodeSpec{{
			Name:     stackRoleMain,
			Type:     stackRoleMain,
			Provider: provider,
		}},
		Services: uiSpecServices(dataMap),
		Metadata: metadata,
	}
	if len(spec.Services) == 0 && isDefaultSingleEnvironmentKit(spec.Kit) {
		spec.Services = mergeServices(defaultBaseKitVerifiedServices(), spec.Services)
	}
	return spec, nil
}

func uiSpecKit(dataMap map[string]interface{}) string {
	kit := ""
	if _, fromWizard := dataMap["wizardType"]; fromWizard || dataMap[providerField] != nil || dataMap["goals"] != nil {
		kit = DefaultBasementKitRef
	}
	if isManagedRuntimeUIConfig(dataMap) {
		kit = DefaultCloudKitRef
	}
	if explicitKit, ok := dataMap["kit"].(string); ok {
		kit = normalizeUIStackKitRef(explicitKit, kit)
	}
	return normalizeUIStackKitRef(kit, DefaultBasementKitRef)
}

func normalizeUIStackKitRef(value, defaultKit string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return defaultKit
	case "basement", "basementkit":
		return DefaultBasementKitRef
	case "cloud", "cloudkit", "kombify-cloud-kit":
		return DefaultCloudKitRef
	default:
		return strings.TrimSpace(value)
	}
}

func stringMapFromAny(value interface{}) map[string]string {
	switch v := value.(type) {
	case map[string]string:
		out := make(map[string]string, len(v))
		for key, item := range v {
			out[key] = item
		}
		return out
	case map[string]interface{}:
		out := make(map[string]string, len(v))
		for key, item := range v {
			// Runtime metadata can contain nested telemetry arrays (for example
			// the provider's `host` observation). Those are not scalar metadata
			// and must never become an SSH hostname through fmt.Sprint.
			if s := metricStringFromInterface(item); s != "" {
				out[key] = s
			}
		}
		return out
	default:
		return nil
	}
}

func mergeStringInterfaceMaps(base, overlay map[string]interface{}) map[string]interface{} {
	if base == nil {
		return overlay
	}
	if overlay == nil {
		return base
	}
	out := make(map[string]interface{}, len(base)+len(overlay))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range overlay {
		out[key] = value
	}
	return out
}

func stringFromMap(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	value, ok := m[key]
	if !ok || value == nil {
		return ""
	}
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func intFromMap(m map[string]interface{}, key string) int {
	if m == nil {
		return 0
	}
	switch value := m[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		n, _ := value.Int64()
		return int(n)
	default:
		return 0
	}
}

// nonDNSChars matches characters that are not valid in DNS names.
var nonDNSChars = regexp.MustCompile(`[^a-z0-9-]+`)

// multiDash matches multiple consecutive dashes.
var multiDash = regexp.MustCompile(`-+`)

// sanitizeDNSName sanitizes a name to DNS-safe format (RFC 1123 subdomain).
func sanitizeDNSName(name string) string {
	trimmed := strings.TrimSpace(strings.ToLower(name))
	trimmed = strings.ReplaceAll(trimmed, "_", "-")
	trimmed = strings.ReplaceAll(trimmed, " ", "-")
	trimmed = nonDNSChars.ReplaceAllString(trimmed, "-")
	trimmed = multiDash.ReplaceAllString(trimmed, "-")
	trimmed = strings.Trim(trimmed, "-")
	if trimmed == "" {
		return defaultUIStackName
	}
	// Must start with a letter for our schema (RFC 1123 subdomain)
	if trimmed[0] < 'a' || trimmed[0] > 'z' {
		trimmed = "ks-" + trimmed
	}
	// Max 63 chars for DNS label
	if len(trimmed) > 63 {
		trimmed = trimmed[:63]
		trimmed = strings.Trim(trimmed, "-")
	}
	if trimmed == "" {
		return defaultUIStackName
	}
	return trimmed
}

// generateRegistrationToken creates a cryptographically secure token for worker enrollment.
// Returns a token in format: ks_<64-hex-chars> (32 bytes of randomness).
func generateRegistrationToken(_ string) string {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		// This should never happen with crypto/rand, but handle gracefully
		// by returning an empty token which will fail validation
		return ""
	}
	return fmt.Sprintf("ks_%x", bytes)
}
