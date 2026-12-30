package jobs

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
)

func uiSpecServices(dataMap map[string]interface{}) []core.ServiceSpec {
	var services []core.ServiceSpec
	if goals, ok := dataMap["goals"].(map[string]interface{}); ok {
		services = mapGoalsToServices(goals)
	}
	if servicesRaw, ok := dataMap["services"].([]interface{}); ok && len(servicesRaw) > 0 {
		services = mapServicesArrayToSpec(servicesRaw)
	}
	if options, ok := dataMap["options"].(map[string]interface{}); ok {
		if optServices := mapOptionsToServices(options); len(optServices) > 0 {
			services = mergeServices(services, optServices)
		}
	}
	return services
}

// mapServicesArrayToSpec converts a string array of service names to ServiceSpec.
func mapServicesArrayToSpec(services []interface{}) []core.ServiceSpec {
	var specs []core.ServiceSpec
	seen := map[string]bool{}
	for _, s := range services {
		name, ok := s.(string)
		if !ok || name == "" {
			continue
		}
		name = canonicalServiceName(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		specs = append(specs, core.ServiceSpec{
			Name: name,
			Type: mapServiceNameToType(name),
		})
	}
	return specs
}

// mapOptionsToServices converts options map to ServiceSpecs.
// IMPORTANT: Types must match CUE schema #ServiceType!
func mapOptionsToServices(options map[string]interface{}) []core.ServiceSpec {
	var services []core.ServiceSpec

	addService := func(name string) {
		for _, svc := range services {
			if svc.Name == name {
				return
			}
		}
		services = append(services, core.ServiceSpec{Name: name, Type: mapServiceNameToType(name)})
	}

	if enabled, ok := options["enable_traefik"].(bool); ok && enabled {
		services = append(services, core.ServiceSpec{Name: "traefik", Type: "reverse-proxy"})
	}

	identityHead := normalizeIdentityHead(optionString(options, "identity_head"))
	enablePocketBaseBackend := optionBool(options, "enable_pocketbase_backend") || optionBool(options, "enable_pocketbase")
	enablePocketID := optionBool(options, "enable_pocket_id") || identityHead == identityHeadPocketID
	requiresPasskeys := optionBool(options, "requires_passkeys")

	if enablePocketBaseBackend || identityHead == identityHeadPocketBase {
		addService(identityHeadPocketBase)
	}
	if enablePocketID || (requiresPasskeys && (enablePocketBaseBackend || identityHead == identityHeadPocketBase)) {
		addService(serviceNamePocketID)
	}
	if enabled, ok := options["enable_headscale"].(bool); ok && enabled {
		addService("headscale")
	}
	if enabled, ok := options["enable_monitoring"].(bool); ok && enabled {
		addService(serviceNameOTelCollector)
	}

	return services
}

func optionBool(options map[string]interface{}, key string) bool {
	enabled, ok := options[key].(bool)
	return ok && enabled
}

func optionString(options map[string]interface{}, key string) string {
	value, ok := options[key].(string)
	if !ok {
		return ""
	}
	return value
}

func normalizeIdentityHead(identityHead string) string {
	normalized := strings.ToLower(strings.TrimSpace(identityHead))
	normalized = strings.ReplaceAll(normalized, "-", "_")
	switch normalized {
	case "pocketid", identityHeadPocketID:
		return identityHeadPocketID
	case identityHeadPocketBase, "pocket_base":
		return identityHeadPocketBase
	default:
		return normalized
	}
}

// mapServiceNameToType maps common service names to their types.
//
//nolint:goconst // Service aliases are external StackKit/import compatibility names.
func mapServiceNameToType(name string) string {
	// IMPORTANT: Types must match CUE schema #ServiceType.
	// Keep this in sync with `pkg/unifier/schema/*.cue`.
	name = canonicalServiceName(name)
	typeMap := map[string]string{
		// Reverse proxies
		serviceNameTraefik: serviceTypeReverseProxy,
		"nginx":            serviceTypeReverseProxy,
		"caddy":            serviceTypeReverseProxy,
		// Databases
		"postgres": serviceTypeDatabase,
		"mysql":    serviceTypeDatabase,
		"mariadb":  serviceTypeDatabase,
		"mongodb":  serviceTypeDatabase,
		"redis":    serviceTypeDatabase,
		// PaaS platforms
		"caprover":  "paas",
		"coolify":   "paas",
		"dokku":     "paas",
		"portainer": "paas",
		// Monitoring
		serviceNameOTelCollector: serviceTypeMonitoring,
		"otel-gateway":           serviceTypeMonitoring,
		"victoriametrics":        serviceTypeMonitoring,
		"grafana":                serviceTypeMonitoring,
		"loki":                   serviceTypeMonitoring,
		"monitoring":             serviceTypeMonitoring,
		serviceNameUptimeKuma:    serviceTypeMonitoring,
		"uptime":                 serviceTypeMonitoring,
		// Legacy compatibility names accepted for imported specs.
		"prometheus": serviceTypeMonitoring,
		// Storage
		serviceNameNextcloud:    serviceTypeStorage,
		"minio":                 serviceTypeStorage,
		"seafile":               serviceTypeStorage,
		serviceNameVaultwarden:  serviceTypeAuth,
		serviceNameImmich:       serviceTypeMedia,
		serviceNameImmichServer: serviceTypeMedia,
		serviceNameImmichML:     serviceTypeMedia,
		serviceNameImmichDB:     serviceTypeDatabase,
		serviceNameImmichCache:  serviceTypeCache,
		// Auth
		"keycloak":           serviceTypeAuth,
		"authentik":          serviceTypeAuth,
		"authelia":           serviceTypeAuth,
		serviceNamePocketID:  serviceTypeAuth,
		identityHeadPocketID: serviceTypeAuth,
		"pocketid":           serviceTypeAuth,
		"tinyauth":           serviceTypeAuth,
		// Backup
		"restic": "backup",
		"borg":   "backup",
		// Backend services
		identityHeadPocketBase: "backend",
		// VPN overlay
		"headscale": "vpn",
		"tailscale": "vpn",
		"jellyfin":  "custom",
		"plex":      "custom",
	}
	if t, ok := typeMap[name]; ok {
		return t
	}
	return "service"
}

func canonicalServiceName(name string) string {
	normalized := strings.ToLower(strings.TrimSpace(name))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch normalized {
	case "", "-":
		return ""
	case "monitoring", "otlp", "opentelemetry-collector":
		return serviceNameOTelCollector
	case "pocketid":
		return serviceNamePocketID
	case "pocket-base":
		return identityHeadPocketBase
	default:
		return normalized
	}
}

// mapGoalsToServices converts wizard goals to service definitions.
// IMPORTANT: Types must match CUE schema #ServiceType!
//
//nolint:goconst // Goal keys are external UI wire values.
func mapGoalsToServices(goals map[string]interface{}) []core.ServiceSpec {
	var services []core.ServiceSpec

	// Website/Email goal
	if websiteEmail, ok := goals["websiteEmail"].(bool); ok && websiteEmail {
		services = append(services,
			core.ServiceSpec{Name: "traefik", Type: "reverse-proxy"},
		)
	}

	// Storage goal
	if storage, ok := goals["storage"].(bool); ok && storage {
		services = append(services, defaultBaseKitVerifiedServices()...)
	}

	// Everything goal - add all standard services
	if everything, ok := goals["everything"].(bool); ok && everything {
		services = mergeServices(defaultBaseKitVerifiedServices(), []core.ServiceSpec{{Name: "otel-collector", Type: serviceTypeMonitoring}})
	}

	return services
}

func defaultBaseKitVerifiedServices() []core.ServiceSpec {
	return []core.ServiceSpec{
		{Name: serviceNameTraefik, Type: serviceTypeReverseProxy},
		{Name: serviceNamePocketID, Type: serviceTypeAuth},
		{Name: serviceNameVaultwarden, Type: serviceTypeAuth},
		{Name: serviceNameImmichServer, Type: serviceTypeMedia},
		{Name: serviceNameImmichML, Type: serviceTypeMedia},
		{Name: serviceNameImmichDB, Type: serviceTypeDatabase},
		{Name: serviceNameImmichCache, Type: serviceTypeCache},
		{Name: serviceNameOTelCollector, Type: serviceTypeMonitoring},
	}
}

func isDefaultSingleEnvironmentKit(kit string) bool {
	switch strings.TrimSpace(kit) {
	case DefaultBasementKitRef, DefaultCloudKitRef:
		return true
	default:
		return false
	}
}

func mergeServices(groups ...[]core.ServiceSpec) []core.ServiceSpec {
	var out []core.ServiceSpec
	seen := map[string]bool{}
	for _, group := range groups {
		for _, svc := range group {
			if svc.Name == "" || seen[svc.Name] {
				continue
			}
			seen[svc.Name] = true
			if svc.Type == "" {
				svc.Type = mapServiceNameToType(svc.Name)
			}
			out = append(out, svc)
		}
	}
	return out
}
