package jobs

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
)

func convertStackKitConfigToSpec(dataMap map[string]interface{}) (*core.KombinationSpec, error) {
	rawKit := firstNonEmpty(stringFromMap(dataMap, "kit"), stringFromMap(dataMap, "stackkit"), DefaultBasementKitRef)
	spec := &core.KombinationSpec{
		Name:     sanitizeDNSName(stringFromMap(dataMap, "name")),
		Kit:      normalizeUIStackKitRef(rawKit, DefaultBasementKitRef),
		Metadata: stringMapFromAny(dataMap["metadata"]),
	}
	if spec.Metadata == nil {
		spec.Metadata = map[string]string{}
	}
	if spec.Metadata[metadataKeyStackKitCatalogRef] == "" {
		spec.Metadata[metadataKeyStackKitCatalogRef] = spec.Kit
	} else {
		spec.Metadata[metadataKeyStackKitCatalogRef] = normalizeUIStackKitRef(spec.Metadata[metadataKeyStackKitCatalogRef], spec.Kit)
	}
	applyStackKitServiceEnablementMetadata(spec.Metadata, dataMap["services"])

	provider := defaultProviderForStackKitSpec(dataMap, spec.Metadata)
	managed := isManagedRuntimeUIConfig(dataMap)
	if managed {
		spec.Kit = DefaultCloudKitRef
		spec.Metadata[metadataKeyStackKitCatalogRef] = DefaultCloudKitRef
	}
	spec.Nodes = stackKitNodesToKombinationNodes(dataMap, provider)
	spec.Services = stackKitServicesToKombinationServices(dataMap["services"])
	if len(spec.Services) == 0 && isDefaultSingleEnvironmentKit(spec.Kit) {
		spec.Services = defaultBaseKitVerifiedServices()
	}

	spec.Network = stackKitNetworkToKombinationNetwork(dataMap)
	if managed {
		if err := projectManagedOrder(dataMap, providerIDFromProvider(provider), spec.Metadata); err != nil {
			return nil, err
		}
		metadata, err := normalizeMonthlyRuntimeMetadata(spec.Metadata, providerIDFromProvider(provider))
		if err != nil {
			return nil, err
		}
		spec.Metadata = metadata
	}
	return spec, nil
}

func stackKitNodesToKombinationNodes(dataMap map[string]interface{}, provider string) []core.NodeSpec {
	rawNodes, _ := dataMap["nodes"].([]interface{})
	nodes := make([]core.NodeSpec, 0, len(rawNodes))
	topLevelSSH, _ := dataMap["ssh"].(map[string]interface{})
	for _, raw := range rawNodes {
		nodeMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		node := core.NodeSpec{
			Name:     firstNonEmpty(stringFromMap(nodeMap, "name"), stackRoleMain),
			Type:     stackKitRoleToKombinationType(stringFromMap(nodeMap, "role")),
			Provider: firstNonEmpty(stringFromMap(nodeMap, providerField), provider),
		}
		ssh := stackKitSSHToKombinationSSH(topLevelSSH, nodeMap)
		if ssh != nil {
			node.SSH = ssh
		}
		nodes = append(nodes, node)
	}
	if len(nodes) == 0 {
		nodes = append(nodes, core.NodeSpec{
			Name:     stackRoleMain,
			Type:     stackRoleMain,
			Provider: provider,
			SSH:      stackKitSSHToKombinationSSH(topLevelSSH, nil),
		})
	}
	return nodes
}

func stackKitSSHToKombinationSSH(topLevelSSH, nodeMap map[string]interface{}) *core.SSHConfig {
	host := ""
	if nodeMap != nil {
		host = firstNonEmpty(stringFromMap(nodeMap, "host"), stringFromMap(nodeMap, "ip"))
		if nested, ok := nodeMap["ssh"].(map[string]interface{}); ok {
			host = firstNonEmpty(stringFromMap(nested, "host"), host)
			topLevelSSH = mergeStringInterfaceMaps(topLevelSSH, nested)
		}
	}
	if host == "" {
		return nil
	}
	ssh := &core.SSHConfig{
		Host: host,
		User: firstNonEmpty(stringFromMap(topLevelSSH, "user"), "root"),
		Port: intFromMap(topLevelSSH, "port"),
	}
	if ssh.Port == 0 {
		ssh.Port = 22
	}
	// core.SSHConfig has no key path: a request must not name a file on the
	// Homelab or StackKits host (platform-3a34g.13).
	return ssh
}

func stackKitServicesToKombinationServices(raw interface{}) []core.ServiceSpec {
	switch services := raw.(type) {
	case []interface{}:
		return mapServicesArrayToSpec(services)
	case map[string]interface{}:
		out := make([]core.ServiceSpec, 0, len(services))
		for rawName, value := range services {
			name := canonicalServiceName(rawName)
			if name == "" || !stackKitServiceEnabled(value) {
				continue
			}
			out = append(out, core.ServiceSpec{
				Name: name,
				Type: stackKitServiceType(name, value),
				Node: stackRoleMain,
			})
		}
		return mergeServices(out)
	default:
		return nil
	}
}

func stackKitServiceEnabled(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case map[string]interface{}:
		if enabled, ok := v["enabled"].(bool); ok {
			return enabled
		}
		return true
	default:
		return true
	}
}

func stackKitServiceType(name string, value interface{}) string {
	if m, ok := value.(map[string]interface{}); ok {
		if typ := firstNonEmpty(stringFromMap(m, "type"), stringFromMap(m, "kind")); typ != "" {
			return typ
		}
	}
	return mapServiceNameToType(name)
}

func applyStackKitServiceEnablementMetadata(metadata map[string]string, raw interface{}) {
	if metadata == nil {
		return
	}
	services, ok := raw.(map[string]interface{})
	if !ok {
		return
	}
	for rawName, value := range services {
		enableVar := stackKitServiceEnableVar(canonicalServiceName(rawName))
		if enableVar == "" {
			continue
		}
		metadata[enableVar] = strconv.FormatBool(stackKitServiceEnabled(value))
	}
}

func stackKitServiceEnableVar(name string) string {
	switch canonicalServiceName(name) {
	case "base", "dashboard":
		return "enable_dashboard"
	case "homepage":
		return "enable_homepage"
	case "traefik":
		return "enable_traefik"
	case "tinyauth", "auth":
		return "enable_tinyauth"
	case serviceNamePocketID, identityHeadPocketID, "id":
		return "enable_pocketid"
	case serviceNameUptimeKuma, "uptime":
		return "enable_uptime_kuma"
	case "whoami":
		return "enable_whoami"
	case serviceNameVaultwarden, "vault":
		return "enable_vaultwarden"
	case serviceNameImmich, serviceNameImmichServer, serviceNameImmichML, serviceNameImmichDB, serviceNameImmichCache:
		return "enable_immich"
	case "files", "cloudreve", "nextcloud":
		return "enable_files"
	case "jellyfin":
		return "enable_jellyfin"
	case "dokploy":
		return "enable_dokploy"
	case "komodo":
		return "enable_komodo"
	case "dockge":
		return "enable_dockge"
	case "kombify-point", "point":
		return "enable_kombify_point"
	case "coolify":
		return "enable_coolify"
	default:
		return ""
	}
}

func stackKitRoleToKombinationType(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "", "standalone", "control-plane":
		return stackRoleMain
	default:
		return role
	}
}

func defaultProviderForStackKitSpec(dataMap map[string]interface{}, metadata map[string]string) string {
	if provider := authoritativeUIProviderID(dataMap); provider != "" {
		return provider
	}
	if provider := metadata[metadataKeyProviderID]; provider != "" {
		return provider
	}
	for _, raw := range interfaceSlice(dataMap["nodes"]) {
		if provider := stringFromMap(mapFromInterface(raw), providerField); provider != "" && normalizeProvider(provider) != providerLocal {
			return provider
		}
	}
	return ""
}

func stackKitAddonsInclude(value interface{}, want string) bool {
	items, ok := value.([]interface{})
	if !ok {
		return false
	}
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(fmt.Sprint(item)), want) {
			return true
		}
	}
	return false
}
