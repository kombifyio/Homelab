package routes

import (
	"encoding/json"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"golang.org/x/crypto/ssh"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// Address collection diagnostics belong only to the current host observation.
// They must not change the inventory revision that pending approvals bind to.
func runtimeHostMap(host workerInventoryHost) map[string]any {
	out := inventoryHostMap(host)
	if c := host.AddressCheck; c != nil {
		out["address_check"] = map[string]any{
			"interfaces_listed":     c.InterfacesListed,
			"interface_read_failed": c.InterfaceReadFailed,
			"route_selected":        c.RouteSelected,
			"route_on_link":         c.RouteOnLink,
			"override_present":      c.OverridePresent,
			"override_used":         c.OverrideUsed,
		}
	}
	return out
}

func inventoryHostMap(host workerInventoryHost) map[string]any {
	out := map[string]any{
		workerFieldHostname:              host.Hostname,
		"os":                             host.OS,
		"os_version":                     host.OSVersion,
		workerInventoryArchKey:           host.Arch,
		"public_ip":                      host.PublicIP,
		"private_ip":                     host.PrivateIP,
		"local_ip":                       host.LocalIP,
		workerFieldCPU:                   host.CPUCores,
		workerFieldRAM:                   host.RAMMB,
		workerFieldDisk:                  host.DiskGB,
		workerFieldDockerVersion:         host.DockerVersion,
		workerInventoryMemoryUsedKey:     host.MemoryUsedBytes,
		workerInventoryMemoryTotalKey:    host.MemoryTotalBytes,
		workerInventoryDiskUsedBytesKey:  host.DiskUsedBytes,
		workerInventoryDiskTotalBytesKey: host.DiskTotalBytes,
		workerInventoryUptimeSecondsKey:  host.UptimeSeconds,
		"ssh_host_keys":                  boundedSSHHostKeys(host.SSHHostKeys),
	}
	if host.ContainerRuntime != nil {
		out[containerruntime.MetadataKey] = host.ContainerRuntime.Sanitized().Map()
	}
	if network := networkMap(host.Network); network != nil {
		out[workerNetworkKey] = network
	}
	if len(host.PublicIPs) > 0 {
		out["public_ips"] = host.PublicIPs
	}
	if hardware := inventoryHardwareMap(host.Hardware); hardware != nil {
		out[workerHardwareKey] = hardware
	}
	if volumes := inventoryVolumeMaps(host.Volumes); len(volumes) > 0 {
		out["volumes"] = volumes
	}
	if storageCap := inventoryStorageCapacityMap(host.StorageCapacity); storageCap != nil {
		out["storage_capacity"] = storageCap
	}
	if host.CPUPercent != nil {
		out[workerInventoryCPUPercentKey] = *host.CPUPercent
	}
	if system := httpguard.SanitizeHostObservedOS(host.ObservedOS); system != nil {
		out[workerInventoryObservedOSKey] = map[string]any{
			"family": system.Family, "distribution": system.Distribution, "version": system.Version,
		}
	}
	return out
}

func inventoryStorageCapacityMap(cap *httpguard.HostStorageCapacity) map[string]any {
	clean := httpguard.SanitizeHostStorageCapacity(cap)
	if clean == nil {
		return nil
	}
	return map[string]any{
		"source_ref":         clean.SourceRef,
		"path":               clean.Path,
		"free_gib":           clean.FreeGiB,
		"filesystem_type":    clean.FilesystemType,
		"filesystem_class":   clean.FilesystemClass,
		"supports_ownership": clean.SupportsOwnership,
	}
}

func inventoryVolumeMaps(volumes []httpguard.HostVolume) []map[string]any {
	clean := httpguard.SanitizeHostVolumes(volumes)
	if len(clean) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(clean))
	for _, volume := range clean {
		out = append(out, map[string]any{
			"mount_point": volume.MountPoint,
			"size_gb":     volume.SizeGB,
			"free_gb":     volume.FreeGB,
			"filesystem":  volume.Filesystem,
			"label":       volume.Label,
			"external":    volume.External,
		})
	}
	return out
}

func boundedSSHHostKeys(values []string) []string {
	result := make([]string, 0, min(len(values), 4))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 16*1024 || len(result) == 4 {
			continue
		}
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(value)); err == nil {
			result = append(result, value)
		}
	}
	return result
}

func inventoryDeploymentMetadata(req workerInventoryRequest) map[string]any {
	metadata := map[string]any{}
	for key, value := range map[string]string{
		serviceStackKit:    req.StackKit,
		"stackkit_version": req.StackKitVersion,
		"stackkit_mode":    req.StackKitMode,
		"domain":           req.Domain,
	} {
		if value = strings.TrimSpace(value); value != "" {
			metadata[key] = value
		}
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

// inventoryWorkerDeploymentMetadata records the Guard-observed StackKit
// deployment metadata on the worker row, admitting sign_in_origin_url only
// from a host-key-bound Guard whose access manifest was observed on a
// non-local-only domain and whose origin passes guardreach.ParseSignInOrigin
// (D-2026-12-16-08, D-2026-12-17-01). A home on a local-only domain records how
// a device opens it instead (homeNamesMetadata).
func inventoryWorkerDeploymentMetadata(authCtx runtimeAgentAuthContext, req workerInventoryRequest) map[string]any {
	metadata := inventoryDeploymentMetadata(req)
	if authCtx.IdentityBinding != controlplane.IdentityBindingHostKey || !req.ManifestObserved {
		return metadata
	}
	if guardreach.IsLocalOnlyDomain(req.Domain) {
		if names := homeNamesMetadata(req); names != nil {
			metadata[homeNamesKey] = names
		}
		return metadata
	}
	origin, ok := guardreach.ParseSignInOrigin(strings.TrimSpace(req.SignInOriginURL))
	if !ok {
		return metadata
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["sign_in_origin_url"] = origin
	return metadata
}

const homeNamesKey = "home_names"

var homeCASHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// homeNamesMetadata admits what a device installs to open a home-only home: a
// DNS server inside the home network and the fingerprint of the home's root
// certificate. The sign-in host is named only where it lies outside the domain.
func homeNamesMetadata(req workerInventoryRequest) map[string]any {
	if req.HomeNames == nil {
		return nil
	}
	address, err := netip.ParseAddr(strings.TrimSpace(req.HomeNames.Address))
	if err != nil || address.Zone() != "" || !address.IsPrivate() || !homeCASHA256Pattern.MatchString(req.HomeNames.CASHA256) {
		return nil
	}
	names := map[string]any{"address": address.String(), "ca_sha256": req.HomeNames.CASHA256}
	if origin, ok := guardreach.ParseSignInOrigin(strings.TrimSpace(req.SignInOriginURL)); ok {
		names["sign_in_host"] = strings.TrimPrefix(origin, "https://")
	}
	return names
}

func inventoryServices(services []workerInventoryService) []map[string]any {
	out := make([]map[string]any, 0, len(services))
	for _, svc := range services {
		access := deriveInventoryServiceAccess(svc)
		entry := map[string]any{
			"id":                        svc.ID,
			serviceInventoryIDKey:       svc.ServiceID,
			"key":                       svc.Key,
			routeNameField:              svc.Name,
			preCheckStatusField:         svc.Status,
			"source":                    inventoryServiceSource(svc),
			serviceAccessURLKey:         stringFromAnyMap(access, serviceAccessURLKey),
			"access":                    access,
			"owner_stack":               svc.OwnerStack,
			"target_server":             svc.TargetServer,
			"container_id":              svc.ContainerID,
			"platform_id":               svc.PlatformID,
			"platform_type":             svc.PlatformType,
			"image":                     svc.Image,
			"image_version":             svc.ImageVersion,
			"description":               svc.Description,
			"instance":                  svc.Instance,
			"stackkit_version":          svc.StackKit,
			"actions":                   svc.Actions,
			workerInventoryHealthKey:    svc.Health,
			workerInventoryEndpointsKey: inventoryEndpoints(svc.Endpoints),
			"application_key":           svc.ApplicationKey,
			"application_display_name":  svc.ApplicationDisplayName,
			"role":                      svc.Role,
			"lifecycle":                 svc.Lifecycle,
			"operational_impact":        svc.OperationalImpact,
			"internal_address":          svc.InternalAddress,
			"runtime_identity":          svc.RuntimeIdentity,
			serviceObservedRelationsKey: inventoryObservedRelations(svc.ObservedRelations),
		}
		if len(svc.Labels) > 0 {
			entry[serviceRecognitionLabelsKey] = svc.Labels
		}
		if fingerprint := boundedFingerprint(svc.Fingerprint); fingerprint != "" {
			entry[serviceFingerprintKey] = fingerprint
		}
		if favicon := boundedFavicon(svc.Favicon); favicon != "" {
			entry[serviceFaviconKey] = favicon
		}
		out = append(out, entry)
	}
	return out
}

func boundedInternalServiceAddress(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 512 || strings.ContainsAny(value, "\r\n\t@") {
		return ""
	}
	return value
}

// personServiceAddress leaves out an address that only containers resolve: a
// host without a dot is the name of a container on its own network, and no
// browser of a person ever reaches http://cloudreve:5212. Guard reports the
// published ports of a server with its IP address.
func personServiceAddress(value string) string {
	value = boundedInternalServiceAddress(value)
	raw := value
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || !strings.ContainsAny(parsed.Hostname(), ".:") {
		return ""
	}
	return value
}

func boundedStringMap(values map[string]string, maxItems, maxKey, maxValue int) map[string]string {
	result := make(map[string]string, min(len(values), maxItems))
	for key, value := range values {
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if key == "" || value == "" || len(key) > maxKey || len(value) > maxValue || len(result) == maxItems {
			continue
		}
		result[key] = value
	}
	return result
}

func inventoryEndpoints(endpoints []workerInventoryEndpoint) []map[string]any {
	out := make([]map[string]any, 0, len(endpoints))
	for _, endpoint := range endpoints {
		endpointURL := ""
		address := endpoint.Address
		if strings.EqualFold(endpoint.TargetType, "tunnel") {
			endpointURL = safeKombifyRelayURL(endpoint.URL)
			address = ""
		} else if parsed, ok := parseServiceURL(endpoint.URL); ok {
			endpointURL = parsed.String()
		}
		if parsed, ok := parseServiceURL(address); ok {
			address = parsed.String()
		} else if strings.Contains(address, "@") {
			address = ""
		}
		out = append(out, map[string]any{
			serviceAccessURLKey:      endpointURL,
			"address":                address,
			"visibility":             endpoint.Visibility,
			serviceAccessSourceKey:   endpoint.Provenance,
			serviceInventoryKindKey:  endpoint.Kind,
			workerInventoryHealthKey: endpoint.Health,
			"target_type":            endpoint.TargetType,
			"route_id":               endpoint.RouteID,
			"access_profile_ref":     endpoint.AccessProfileRef,
		})
	}
	return out
}

func inventoryChannels(channels []workerInventoryChannel) []map[string]any {
	out := make([]map[string]any, 0, len(channels))
	for _, channel := range channels {
		out = append(out, map[string]any{
			serviceInventoryKindKey: channel.Kind,
			serviceAccessURLKey:     channel.URL,
			preCheckStatusField:     channel.Status,
			serviceAccessSourceKey:  channel.Provenance,
		})
	}
	return out
}

func mergeAnyMaps(left, right map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range left {
		out[key] = value
	}
	for key, value := range right {
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func stringFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}
