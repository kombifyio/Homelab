package jobs

import (
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
)

func isManagedRuntimeUIConfig(dataMap map[string]interface{}) bool {
	if rawUsesManagedRuntimeMode(dataMap) {
		return true
	}
	for _, sectionName := range []string{"metadata", "options"} {
		if rawUsesManagedRuntimeMode(mapFromInterface(dataMap[sectionName])) {
			return true
		}
	}
	for _, rawNode := range interfaceSlice(dataMap["nodes"]) {
		if node := mapFromInterface(rawNode); rawStringExact(node, metadataKeyProviderID) != "" {
			return true
		}
	}
	return false
}

func authoritativeUIProviderID(dataMap map[string]interface{}) string {
	candidates := []string{rawStringExact(dataMap, metadataKeyProviderID)}
	for _, sectionName := range []string{"metadata", "options"} {
		candidates = append(candidates, rawStringExact(mapFromInterface(dataMap[sectionName]), metadataKeyProviderID))
	}
	for _, rawNode := range interfaceSlice(dataMap["nodes"]) {
		candidates = append(candidates, rawStringExact(mapFromInterface(rawNode), metadataKeyProviderID))
	}
	providerID, err := providercatalog.ResolveCanonicalProviderID(candidates...)
	if err != nil {
		return ""
	}
	return providerID
}

func uiSpecMetadata(dataMap map[string]interface{}, provider string, kit string) (map[string]string, error) {
	metadata := defaultUIMetadata(kit, provider)
	if options, ok := dataMap["options"].(map[string]interface{}); ok {
		applyUIMetadataOverrides(metadata, options)
	}
	if isManagedRuntimeUIConfig(dataMap) {
		if err := projectManagedOrder(dataMap, providerIDFromProvider(provider), metadata); err != nil {
			return nil, err
		}
		return normalizeMonthlyRuntimeMetadata(metadata, providerIDFromProvider(provider))
	}
	return metadata, nil
}

func defaultUIMetadata(kit string, provider string) map[string]string {
	metadata := providerRuntimeMetadata(provider)
	metadata[metadataKeyDesiredState] = desiredStateRunning
	metadata[metadataKeyBillingMode] = billingModeSubscription
	metadata[metadataKeyStackKitCatalogRef] = firstNonEmpty(kit, DefaultBasementKitRef)
	metadata[metadataKeyVerificationStatus] = verificationStatusPending
	return metadata
}

func providerRuntimeMetadata(provider string) map[string]string {
	metadata := map[string]string{
		metadataKeyServerMode:        serverModeUserOwned,
		metadataKeyRuntimeLane:       "",
		metadataKeyProviderID:        "",
		metadataKeySimulateLifecycle: "",
		metadataKeyBillingCadence:    "",
	}
	if canonicalProvider, err := providercatalog.CanonicalProviderID(provider); err == nil {
		metadata[metadataKeyServerMode] = serverModeMonthlyRuntime
		metadata[metadataKeyRuntimeLane] = serverModeMonthlyRuntime
		metadata[metadataKeyProviderID] = canonicalProvider
		metadata[metadataKeySimulateLifecycle] = simulateLifecyclePVM
		metadata[metadataKeyBillingCadence] = billingCadenceMonthly
	}
	return metadata
}

func applyUIMetadataOverrides(metadata map[string]string, options map[string]interface{}) {
	for _, key := range []string{
		metadataKeyServerMode,
		metadataKeyRuntimeLane,
		metadataKeyProviderID,
		metadataKeyProviderRegion,
		metadataKeyIONOSDatacenter,
		metadataKeySimulateLifecycle,
		metadataKeyDesiredState,
		metadataKeyBillingMode,
		metadataKeyBillingCadence,
		metadataKeyStackKitCatalogRef,
		metadataKeyVerificationStatus,
	} {
		if value := strings.TrimSpace(optionString(options, key)); value != "" {
			if key == metadataKeyStackKitCatalogRef {
				value = normalizeUIStackKitRef(value, metadata[metadataKeyStackKitCatalogRef])
			}
			metadata[key] = value
		}
	}
}

// mapWizardProviderToUnifier maps wizard provider labels to Unifier-compatible providers.
//
//nolint:goconst // Wizard provider labels are external UI wire values.
func mapWizardProviderToUnifier(provider string) string {
	switch provider {
	case "homelab":
		// Legacy UI/provider label: treat as local/on-prem.
		return "local"
	case "cloud":
		return "cloud"
	case "local":
		return "local"
	default:
		// If the UI already provides a concrete provider, pass through.
		return provider
	}
}

func providerIDFromProvider(provider string) string {
	canonical, err := providercatalog.CanonicalProviderID(provider)
	if err != nil {
		return ""
	}
	return canonical
}
