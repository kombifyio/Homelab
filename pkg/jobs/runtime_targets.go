package jobs

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/guardbootstrap"
	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func ManagedRuntimeTargetFromMetadata(metadata map[string]string) *ManagedRuntimeTarget {
	if metadata == nil {
		return nil
	}
	target := &ManagedRuntimeTarget{
		Host: firstNonEmpty(
			metadata[metadataKeyRuntimeSSHHost],
			metadata["ssh_host"],
			metadata["host"],
			metadata[metadataKeyRuntimePublicIP],
			metadata["node_public_ip"],
			metadata["public_ip"],
			metadata[metadataKeyRuntimePrivateIP],
			metadata["node_private_ip"],
			metadata["private_ip"],
		),
		PublicIP: firstNonEmpty(metadata[metadataKeyRuntimePublicIP], metadata["node_public_ip"], metadata["public_ip"]),
		PrivateIP: firstNonEmpty(
			metadata[metadataKeyRuntimePrivateIP],
			metadata["node_private_ip"],
			metadata["private_ip"],
		),
		SSHUser: firstNonEmpty(metadata[metadataKeyRuntimeSSHUser], metadata["ssh_user"]),
		SSHPort: firstPositiveInt(
			parseMetadataInt(metadata, metadataKeyRuntimeSSHPort),
			parseMetadataInt(metadata, "ssh_port"),
		),
		SSHHostKey: firstNonEmpty(metadata["runtime_ssh_host_key"], metadata["ssh_host_key"]),
		DockerHost: firstNonEmpty(metadata["runtime_docker_host"], metadata["docker_host"]),
		Source:     "lease-metadata",
	}
	if normalized := normalizeManagedRuntimeTarget(target); normalized != nil {
		return normalized
	}
	return nil
}

func ManagedRuntimeTargetFromRuntimeResponse(resp *monthlyruntime.RuntimeResponse) *ManagedRuntimeTarget {
	if resp == nil {
		return nil
	}
	target := &ManagedRuntimeTarget{Source: "runtime-response"}
	if resp.SSH != nil {
		target.Host = firstNonEmpty(resp.SSH.Host, resp.SSH.DisplayHost, resp.SSH.NodePublicIP, resp.SSH.NodePrivateIP)
		target.PublicIP = strings.TrimSpace(resp.SSH.NodePublicIP)
		target.PrivateIP = strings.TrimSpace(resp.SSH.NodePrivateIP)
		target.SSHUser = strings.TrimSpace(resp.SSH.User)
		target.SSHPort = resp.SSH.Port
		target.SSHPrivateKey = strings.TrimSpace(resp.SSH.PrivateKey)
		target.SSHClientPrivateKey = strings.TrimSpace(resp.SSH.ClientPrivateKey)
		target.SSHPassword = strings.TrimSpace(resp.SSH.Password)
		target.SSHHostKey = strings.TrimSpace(resp.SSH.HostKey)
	}
	if resp.Status != nil {
		target.PublicIP = firstNonEmpty(target.PublicIP, resp.Status.PublicIP)
		target.PrivateIP = firstNonEmpty(target.PrivateIP, resp.Status.PrivateIP)
		target.Host = firstNonEmpty(target.Host, resp.Status.PublicIP, resp.Status.PrivateIP)
	}
	if normalized := normalizeManagedRuntimeTarget(target); normalized != nil {
		return normalized
	}
	return nil
}

func normalizeManagedRuntimeTarget(target *ManagedRuntimeTarget) *ManagedRuntimeTarget {
	if target == nil {
		return nil
	}
	target.Host = strings.TrimSpace(target.Host)
	target.PublicIP = strings.TrimSpace(target.PublicIP)
	target.PrivateIP = strings.TrimSpace(target.PrivateIP)
	target.SSHUser = strings.TrimSpace(target.SSHUser)
	target.SSHPrivateKey = strings.TrimSpace(target.SSHPrivateKey)
	target.SSHClientPrivateKey = strings.TrimSpace(target.SSHClientPrivateKey)
	target.SSHPassword = strings.TrimSpace(target.SSHPassword)
	target.SSHProviderPrivateKey = strings.TrimSpace(target.SSHProviderPrivateKey)
	target.SSHHostKey = strings.TrimSpace(target.SSHHostKey)
	target.DockerHost = strings.TrimSpace(target.DockerHost)
	target.Source = strings.TrimSpace(target.Source)
	if target.Host == "" {
		target.Host = firstNonEmpty(target.PublicIP, target.PrivateIP)
	}
	if target.PublicIP == "" {
		target.PublicIP = target.Host
	}
	if target.SSHPort <= 0 {
		target.SSHPort = 22
	}
	target.SSHUser = managedCloudExecutionSSHUser(target.SSHUser)
	if target.Host == "" {
		return nil
	}
	return target
}

// managedCloudExecutionSSHUser fills an empty login with the Cloud
// execution-channel account. An explicit root login is left in place so the
// first bootstrap attempt can still use it on a host that has not yet been
// hardened; later attempts continue as kombify and ubuntu.
func managedCloudExecutionSSHUser(user string) string {
	user = strings.TrimSpace(user)
	if user == "" {
		return guardbootstrap.ExecutionChannelUser
	}
	return user
}

func runtimeActionTargetFromManagedRuntimeTarget(target *ManagedRuntimeTarget) *RuntimeActionTarget {
	target = normalizeManagedRuntimeTarget(target)
	if target == nil {
		return nil
	}
	return normalizeRuntimeActionTarget(&RuntimeActionTarget{
		Host:               target.Host,
		PublicIP:           target.PublicIP,
		PrivateIP:          target.PrivateIP,
		User:               target.SSHUser,
		Port:               target.SSHPort,
		PrivateKey:         target.SSHPrivateKey,
		ClientPrivateKey:   target.SSHClientPrivateKey,
		Password:           target.SSHPassword,
		ProviderPrivateKey: target.SSHProviderPrivateKey,
		DockerHost:         target.DockerHost,
	})
}

func stackKitsRuntimeActionTargetFromManagedRuntimeTarget(target *ManagedRuntimeTarget) *RuntimeActionTarget {
	target = normalizeManagedRuntimeTarget(target)
	if target == nil {
		return nil
	}
	if target.DockerHost != "" &&
		!managedRuntimeTargetHasSSHCredential(target) &&
		target.DockerHost == strings.TrimSpace(os.Getenv("DOCKER_HOST")) {
		return nil
	}
	return runtimeActionTargetFromManagedRuntimeTarget(target)
}

func normalizeRuntimeActionTarget(target *RuntimeActionTarget) *RuntimeActionTarget {
	if target == nil {
		return nil
	}
	normalized := *target
	normalized.Host = strings.TrimSpace(normalized.Host)
	normalized.PublicIP = strings.TrimSpace(normalized.PublicIP)
	normalized.PrivateIP = strings.TrimSpace(normalized.PrivateIP)
	normalized.User = strings.TrimSpace(normalized.User)
	normalized.DockerHost = strings.TrimSpace(normalized.DockerHost)
	normalized.PrivateKey = strings.TrimSpace(normalized.PrivateKey)
	normalized.ClientPrivateKey = strings.TrimSpace(normalized.ClientPrivateKey)
	normalized.Password = strings.TrimSpace(normalized.Password)
	normalized.ProviderPrivateKey = strings.TrimSpace(normalized.ProviderPrivateKey)
	if normalized.Host == "" {
		normalized.Host = firstNonEmpty(normalized.PublicIP, normalized.PrivateIP)
	}
	if normalized.PublicIP == "" {
		normalized.PublicIP = normalized.Host
	}
	if normalized.User == "" {
		normalized.User = "root"
	}
	if normalized.Port <= 0 {
		normalized.Port = 22
	}
	if normalized.Host == "" {
		return nil
	}
	return &normalized
}

func parseMetadataInt(metadata map[string]string, key string) int {
	if metadata == nil {
		return 0
	}
	value := strings.TrimSpace(metadata[key])
	if value == "" {
		return 0
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return parsed
}

func firstPositiveInt(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func normalizeMonthlyRuntimeMetadata(metadata map[string]string, provider string) (map[string]string, error) {
	if metadata == nil {
		metadata = map[string]string{}
	}
	if err := providercatalog.ValidateNoLegacyProviderFields(
		metadata[metadataKeyLeaseProvider],
		metadata[metadataKeySimulateProviderID],
	); err != nil {
		return nil, fmt.Errorf("jobs: managed runtime metadata: %w", err)
	}
	provider, err := providercatalog.ResolveCanonicalProviderID(provider, metadata[metadataKeyProviderID])
	if err != nil {
		return nil, fmt.Errorf("jobs: managed runtime metadata: %w", err)
	}
	metadata[metadataKeyProviderID] = provider
	metadata, err = monthlyruntime.NormalizeFreshMetadata(metadata, monthlyruntime.OfferingIDFromMetadata(metadata))
	if err != nil {
		return nil, err
	}
	if metadata[metadataKeyServerMode] == serverModeManagedCloud {
		metadata[metadataKeyServerMode] = serverModeMonthlyRuntime
	}
	if strings.TrimSpace(metadata[metadataKeyServerMode]) == "" {
		metadata[metadataKeyServerMode] = serverModeMonthlyRuntime
	}
	if strings.TrimSpace(metadata[metadataKeyRuntimeLane]) == "" {
		metadata[metadataKeyRuntimeLane] = serverModeMonthlyRuntime
	}
	if strings.TrimSpace(metadata[metadataKeySimulateLifecycle]) == "" {
		metadata[metadataKeySimulateLifecycle] = simulateLifecyclePVM
	}
	if strings.TrimSpace(metadata[metadataKeyBillingMode]) == "" {
		metadata[metadataKeyBillingMode] = billingModeSubscription
	}
	if strings.TrimSpace(metadata[metadataKeyBillingCadence]) == "" {
		metadata[metadataKeyBillingCadence] = billingCadenceMonthly
	}
	if strings.TrimSpace(metadata[metadataKeyRuntimeOfferingID]) == "" {
		metadata[metadataKeyRuntimeOfferingID] = defaultRuntimeOfferingID
	}
	return metadata, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}
