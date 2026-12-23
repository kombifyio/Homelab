package config

import (
	"os"
	"slices"
	"strings"
)

// The settings that tie an installation to the kombify Gateway: what it signs
// and checks service calls with, what the Edge signs requests with, the
// Gateway's addresses and queue key, and the custody of a hosted build. This is
// the one list of them. A new setting of a listed family counts by itself.
var (
	gatewayLinkFamilies = []string{
		"SERVICE_AUTH_", "EDGE_", "HOMELAB_EDGE_", "HOMELAB_GATEWAY_", "HOMELAB_GUARD_REACH_", "HOMELAB_RIL_", "KOMBIFY_GATEWAY_",
		"KOMBIFY_HOSTED_", "HOMELAB_COMPANY_SECRETS",
	}
	// Any other setting of Homelab or kombify counts when it points there.
	gatewayLinkHost = "api.kombify.io"
)

// GatewayLink names the settings of this process that belong to a Gateway link,
// complete or not. An empty value is not set; every other value counts, also
// "false".
func (c *Config) GatewayLink() []string {
	var found []string
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if strings.TrimSpace(value) == "" {
			continue
		}
		family := func(prefix string) bool { return strings.HasPrefix(name, prefix) }
		if slices.ContainsFunc(gatewayLinkFamilies, family) ||
			(family("HOMELAB_") || family("KOMBIFY_")) && strings.Contains(strings.ToLower(value), gatewayLinkHost) {
			found = append(found, name)
		}
	}
	// The Edge secrets can also come from the configuration file.
	if len(found) == 0 && strings.TrimSpace(c.EdgeAuthSecret+c.EdgeAuthNextSecret) != "" {
		found = append(found, "edge_auth_secret")
	}
	slices.Sort(found)
	return found
}

// OwnerDecides reports an installation without a kombify Gateway, where the
// Owner's own approval decides about an app. That is a positive choice: the
// environment declares KOMBIFY_EDITION=selfhost-oss and holds no sign of a
// Gateway link. An edition that is unset, misspelled or only the default does
// not count, nor does one that DEPLOYMENT_MODE contradicts. Otherwise because
// names the settings that leave the decision with the Gateway.
func (c *Config) OwnerDecides() (decides bool, because []string) {
	if strings.TrimSpace(os.Getenv("KOMBIFY_EDITION")) != string(EditionSelfHostOSS) || c.Edition != EditionSelfHostOSS || !c.DeploymentMode.IsSelfHosted() {
		because = append(because, "KOMBIFY_EDITION")
	}
	if mode := strings.TrimSpace(os.Getenv("DEPLOYMENT_MODE")); mode != "" && mode != string(ModeSelfHosted) {
		because = append(because, "DEPLOYMENT_MODE")
	}
	because = append(because, c.GatewayLink()...)
	return len(because) == 0, because
}
