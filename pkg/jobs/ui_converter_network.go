package jobs

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
)

func uiSpecNetwork(dataMap map[string]interface{}) core.NetworkSpec {
	var network core.NetworkSpec
	if networkMap, ok := dataMap["network"].(map[string]interface{}); ok {
		if accessMode, ok := networkMap["accessMode"].(string); ok {
			network = mapAccessModeToNetwork(accessMode)
		}
	}
	if options, ok := dataMap["options"].(map[string]interface{}); ok {
		if vpn, ok := options["vpn"].(string); ok && vpn != "" {
			network.VPN = vpn
		}
		if publicAccess, ok := options["public_access"].(bool); ok && publicAccess {
			network.Domain = uiNetworkDomainPublic
		}
	}
	return network
}

//nolint:goconst // StackKit network values are external wire values.
func stackKitNetworkToKombinationNetwork(dataMap map[string]interface{}) core.NetworkSpec {
	network := core.NetworkSpec{Domain: stringFromMap(dataMap, "domain")}
	metadata := stringMapFromAny(dataMap["metadata"])
	if vpn, ok := dataMap["vpn"].(map[string]interface{}); ok {
		if enabled, present := vpn["enabled"].(bool); present && !enabled {
			network.VPN = "none"
		} else if typ := stringFromMap(vpn, "type"); typ != "" {
			network.VPN = typ
		}
	}
	if networkMap, ok := dataMap["network"].(map[string]interface{}); ok {
		if vpn := stringFromMap(networkMap, "vpn"); vpn != "" {
			network.VPN = vpn
		}
		if domain := stringFromMap(networkMap, "domain"); domain != "" {
			network.Domain = domain
		}
		if network.Domain == "" {
			if mode := stringFromMap(networkMap, "mode"); networkModeAsLegacyDomain(mode) {
				network.Domain = mode
			}
		}
	}
	if network.VPN == "" && stackKitAddonsInclude(dataMap["addons"], "vpn-overlay") {
		network.VPN = "headscale"
	}
	if network.Domain == "" &&
		strings.EqualFold(strings.TrimSpace(metadata[metadataKeyAddressMode]), addressModeKombifyMe) &&
		strings.EqualFold(strings.TrimSpace(stringFromMap(dataMap, "context")), "cloud") {
		network.Domain = "kombify.me"
	}
	return network
}

func networkModeAsLegacyDomain(mode string) bool {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	switch normalized {
	case "", "local", "public", "hybrid":
		return false
	default:
		return strings.Contains(normalized, ".")
	}
}

// mapAccessModeToNetwork converts wizard access mode to network config.
//
//nolint:goconst // Access modes are external UI wire values.
func mapAccessModeToNetwork(accessMode string) core.NetworkSpec {
	switch accessMode {
	case "local":
		return core.NetworkSpec{
			VPN: "none",
		}
	case "anywhere":
		return core.NetworkSpec{
			VPN:    "tailscale",
			Domain: "ts.net",
		}
	case "public":
		return core.NetworkSpec{
			VPN:    "none",
			Domain: "", // Will be configured later
		}
	default:
		return core.NetworkSpec{
			VPN:    "tailscale",
			Domain: "local",
		}
	}
}
