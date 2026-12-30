package jobs

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
)

func updateManagedRuntimeLeaseMetadata(ctx context.Context, manager ManagedLeaseManager, tenantID, leaseID string, target *ManagedRuntimeTarget, metrics map[string]string) error {
	updater, ok := manager.(ManagedLeaseMetadataUpdater)
	if !ok || updater == nil {
		return nil
	}
	metadata := managedRuntimeLeaseMetadata(target, metrics)
	if len(metadata) == 0 {
		return nil
	}
	return updater.UpdateLeaseMetadata(ctx, tenantID, leaseID, metadata)
}

func managedRuntimeLeaseMetadata(target *ManagedRuntimeTarget, metrics map[string]string) map[string]string {
	metadata := map[string]string{}
	put := func(key, value string) {
		if strings.TrimSpace(key) != "" && strings.TrimSpace(value) != "" {
			metadata[key] = strings.TrimSpace(value)
		}
	}
	if target = normalizeManagedRuntimeTarget(target); target != nil {
		put(metadataKeyRuntimeSSHHost, target.Host)
		put("runtime_host", target.Host)
		put(metadataKeyRuntimePublicIP, target.PublicIP)
		put("node_public_ip", target.PublicIP)
		put("public_ip", target.PublicIP)
		put(metadataKeyRuntimePrivateIP, target.PrivateIP)
		put("node_private_ip", target.PrivateIP)
		put(metadataKeyRuntimeSSHUser, target.SSHUser)
		if target.SSHPort > 0 {
			put(metadataKeyRuntimeSSHPort, strconv.Itoa(target.SSHPort))
		}
		put("runtime_docker_host", target.DockerHost)
		put("docker_host", target.DockerHost)
	}
	for key, value := range metrics {
		put(key, value)
	}
	return metadata
}

func mergeRuntimeMetrics(dst map[string]string, result map[string]interface{}) {
	if dst == nil || result == nil {
		return
	}
	metrics := mapFromInterface(result["runtime_metrics"])
	if len(metrics) == 0 {
		return
	}
	copyMetric := func(outKey string, keys ...string) {
		for _, key := range keys {
			if value := metricStringFromInterface(metrics[key]); value != "" {
				dst[outKey] = value
				return
			}
		}
	}
	copyMetric("runtime_cpu_percent", "cpu_percent", "cpuPercent")
	copyMetric("runtime_memory_percent", "memory_percent", "memoryPercent")
	copyMetric("runtime_disk_percent", "disk_percent", "diskPercent")
	copyMetric("runtime_uptime_seconds", "uptime_seconds", "uptimeSeconds")
	copyMetric("runtime_metrics_updated_at", "updated_at", "updatedAt")
}

func metricStringFromInterface(value interface{}) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case json.Number:
		return strings.TrimSpace(v.String())
	default:
		return ""
	}
}

func stringInterfaceMap(values map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func managedRuntimeTargetFromRuntimeMap(values map[string]interface{}, source string) *ManagedRuntimeTarget {
	if values == nil {
		return nil
	}
	nested := managedRuntimeTargetFromNestedMap(values["runtime_target"], source)
	// SSH keys arrive only as inline key material; there is no key-path
	// field to read a host file from (platform-3a34g.13).
	target := &ManagedRuntimeTarget{
		Host: firstNonEmpty(
			stringFromMap(values, metadataKeyRuntimeSSHHost),
			stringFromMap(values, "ssh_host"),
			stringFromMap(values, "host"),
			stringFromMap(values, metadataKeyRuntimePublicIP),
			stringFromMap(values, "node_public_ip"),
			stringFromMap(values, "public_ip"),
			stringFromMap(values, metadataKeyRuntimePrivateIP),
			stringFromMap(values, "node_private_ip"),
			stringFromMap(values, "private_ip"),
		),
		PublicIP:            firstNonEmpty(stringFromMap(values, metadataKeyRuntimePublicIP), stringFromMap(values, "node_public_ip"), stringFromMap(values, "public_ip")),
		PrivateIP:           firstNonEmpty(stringFromMap(values, metadataKeyRuntimePrivateIP), stringFromMap(values, "node_private_ip"), stringFromMap(values, "private_ip")),
		SSHUser:             firstNonEmpty(stringFromMap(values, metadataKeyRuntimeSSHUser), stringFromMap(values, "ssh_user")),
		SSHPort:             firstPositiveInt(intFromMap(values, metadataKeyRuntimeSSHPort), intFromMap(values, "ssh_port")),
		SSHPrivateKey:       firstNonEmpty(stringFromMap(values, "runtime_ssh_private_key"), stringFromMap(values, "ssh_private_key"), stringFromMap(values, "private_key")),
		SSHClientPrivateKey: firstNonEmpty(stringFromMap(values, "runtime_client_private_key"), stringFromMap(values, "client_private_key")),
		SSHPassword:         firstNonEmpty(stringFromMap(values, "runtime_ssh_password"), stringFromMap(values, "ssh_password"), stringFromMap(values, "password")),
		DockerHost:          firstNonEmpty(stringFromMap(values, "runtime_docker_host"), stringFromMap(values, "docker_host")),
		Source:              source,
	}
	target = mergeManagedRuntimeTarget(target, nested)
	if normalized := normalizeManagedRuntimeTarget(target); normalized != nil {
		return normalized
	}
	return nested
}

func cloneManagedRuntimeTarget(target *ManagedRuntimeTarget) *ManagedRuntimeTarget {
	if target == nil {
		return nil
	}
	copied := *target
	return &copied
}

func mergeManagedRuntimeTarget(primary, fallback *ManagedRuntimeTarget) *ManagedRuntimeTarget {
	if primary == nil {
		return cloneManagedRuntimeTarget(fallback)
	}
	if fallback == nil {
		return primary
	}
	if primary.Host == "" {
		primary.Host = fallback.Host
	}
	if primary.PublicIP == "" {
		primary.PublicIP = fallback.PublicIP
	}
	if primary.PrivateIP == "" {
		primary.PrivateIP = fallback.PrivateIP
	}
	if primary.SSHUser == "" {
		primary.SSHUser = fallback.SSHUser
	}
	if primary.SSHPort <= 0 {
		primary.SSHPort = fallback.SSHPort
	}
	if primary.SSHPrivateKey == "" {
		primary.SSHPrivateKey = fallback.SSHPrivateKey
	}
	if primary.SSHClientPrivateKey == "" {
		primary.SSHClientPrivateKey = fallback.SSHClientPrivateKey
	}
	if primary.SSHPassword == "" {
		primary.SSHPassword = fallback.SSHPassword
	}
	if primary.SSHProviderPrivateKey == "" {
		primary.SSHProviderPrivateKey = fallback.SSHProviderPrivateKey
	}
	if primary.DockerHost == "" {
		primary.DockerHost = fallback.DockerHost
	}
	if primary.Source == "" {
		primary.Source = fallback.Source
	}
	return primary
}

func managedRuntimeTargetFromNestedMap(raw interface{}, source string) *ManagedRuntimeTarget {
	switch value := raw.(type) {
	case map[string]interface{}:
		return managedRuntimeTargetFromRuntimeMap(value, source)
	default:
		return nil
	}
}

func managedRuntimeOwnerID(job *Job, spec *core.KombinationSpec) string {
	if job == nil {
		return metadataString(spec, "owner_id")
	}
	return managedRuntimeOwnerIDFromSnapshot(job.Snapshot(), spec)
}

func managedRuntimeOwnerIDFromSnapshot(job JobSnapshot, spec *core.KombinationSpec) string {
	return firstNonEmpty(
		stringFromMap(job.Payload, "owner_id"),
		stringFromMap(job.Result, "owner_id"),
		metadataString(spec, "owner_id"),
	)
}

func managedRuntimeTenantID(job *Job, spec *core.KombinationSpec) string {
	if job == nil {
		return metadataString(spec, tenantIDField)
	}
	return managedRuntimeTenantIDFromSnapshot(job.Snapshot(), spec)
}

func managedRuntimeTenantIDFromSnapshot(job JobSnapshot, spec *core.KombinationSpec) string {
	return firstNonEmpty(
		stringFromMap(job.Payload, tenantIDField),
		stringFromMap(job.Result, tenantIDField),
		metadataString(spec, tenantIDField),
		managedRuntimeOwnerIDFromSnapshot(job, spec),
	)
}
