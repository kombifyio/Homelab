package routes

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/placement"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// registryApplicationMoveMeta extracts the runtime ref, adapter name, and
// local-hardware binding hints from a StackKits-managed application control.
func registryApplicationMoveMeta(row controlplane.ServiceRuntime, managementState string) (string, string, bool) {
	if row.Source != serviceregistry.SourceStackKitsInventory || managementState != registryManagedState ||
		row.MutationLock.Locked() || strings.TrimSpace(row.ServerID) == "" {
		return "", "", false
	}
	identity := registryRuntimeIdentity(row)
	adapter := strings.TrimSpace(identity["adapter"])
	runtimeRef := strings.TrimSpace(identity["runtime_ref"])
	switch adapter {
	case moveAdapterApplicationCompose, moveAdapterStandaloneCompose, "komodo", "coolify":
		return runtimeRef, adapter, metadataIndicatesHostHardware(row.Metadata)
	default:
		return "", "", false
	}
}

func registryRuntimeIdentity(row controlplane.ServiceRuntime) map[string]string {
	identity := map[string]string{}
	switch raw := row.Metadata["runtime_identity"].(type) {
	case map[string]string:
		identity = raw
	case map[string]any:
		for key, value := range raw {
			if text, ok := value.(string); ok {
				identity[key] = text
			}
		}
	}
	return identity
}

// registryRuntimeRef is the runtime ref of a StackKits-managed application
// regardless of its lock and management state: a move holds its application
// paused, and the owner still has to find the move on it.
func registryRuntimeRef(row controlplane.ServiceRuntime) string {
	if row.Source != serviceregistry.SourceStackKitsInventory {
		return ""
	}
	return strings.TrimSpace(registryRuntimeIdentity(row)["runtime_ref"])
}

// metadataIndicatesHostHardware inspects observed service metadata for host
// device mounts, host networking, or local hardware bind mounts.
func metadataIndicatesHostHardware(metadata map[string]any) bool {
	if len(metadata) == 0 {
		return false
	}
	if strings.EqualFold(stringFromAnyMap(metadata, "network_mode"), "host") {
		return true
	}
	if hostNet, ok := metadata["host_network"].(bool); ok && hostNet {
		return true
	}
	for _, key := range []string{"host_devices", "devices"} {
		if hasNonEmptySliceOrString(metadata[key]) {
			return true
		}
	}
	for _, key := range []string{"bind_mounts", "mounts", "volumes"} {
		if sliceContainsDeviceMount(metadata[key]) {
			return true
		}
	}
	return false
}

func hasNonEmptySliceOrString(raw any) bool {
	switch value := raw.(type) {
	case string:
		return strings.TrimSpace(value) != ""
	case []string:
		return len(value) > 0
	case []any:
		return len(value) > 0
	default:
		return false
	}
}

func sliceContainsDeviceMount(raw any) bool {
	switch value := raw.(type) {
	case []string:
		for _, entry := range value {
			if strings.Contains(entry, "/dev/") || strings.Contains(entry, "/run/udev") {
				return true
			}
		}
	case []any:
		for _, entry := range value {
			switch item := entry.(type) {
			case string:
				if strings.Contains(item, "/dev/") || strings.Contains(item, "/run/udev") {
					return true
				}
			case map[string]any:
				src := firstNonEmptyString(stringFromAnyMap(item, "source"), stringFromAnyMap(item, "host_path"))
				if strings.HasPrefix(src, "/dev/") || strings.HasPrefix(src, "/run/udev") {
					return true
				}
			}
		}
	}
	return false
}

// registryStackRelocatable mirrors the relocation API's static admission of a
// source or destination StackKit: an Advanced deployment enrolled with its
// StackKits instance that is not being removed.
func registryStackRelocatable(stack controlplane.Stack) bool {
	if stack.DeletedAt != nil || strings.TrimSpace(stack.StackKitInstanceID) == "" {
		return false
	}
	if stringFromAnyMap(stack.Config, jobs.StackKitModeField) != jobs.StackKitModeAdvanced {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(stack.Status)) {
	case "destroyed", "destroying", "deleted":
		return false
	}
	return true
}

// registryServerMoveAgent is the approved StackKit lifecycle agent of a
// rollout-ready server, bound the way the relocation API binds it: the
// owner's approved worker of that StackKit, its runtime agent id, and the
// node ref its host name spells.
func registryServerMoveAgent(server registryServer, workersByID map[string]controlplane.Worker) (registryMoveAgent, bool) {
	if !server.RolloutReady || strings.TrimSpace(server.WorkerID) == "" {
		return registryMoveAgent{}, false
	}
	worker, ok := workersByID[server.WorkerID]
	if !ok || !worker.Approved || worker.StackID != server.KitDeploymentID {
		return registryMoveAgent{}, false
	}
	// The relocation handler refuses a binding without a server id, so the
	// board offers only a worker bound to exactly this server.
	if bound := strings.TrimSpace(stringFromAnyMap(worker.Capabilities, "server_id")); bound != server.ID {
		return registryMoveAgent{}, false
	}
	agent := registryMoveAgent{
		agentID: firstNonEmptyString(stringFromAnyMap(worker.Capabilities, "runtime_agent_id"), worker.ID),
		nodeRef: strings.TrimSpace(worker.Hostname),
	}
	return agent, agent.agentID != "" && agent.nodeRef != ""
}

// registryModernHomelab reports a deployment whose Home and joined Cloud server
// share one StackSpec.
func registryModernHomelab(stack controlplane.Stack) bool {
	return jobs.NormalizeStackKitRef(firstNonEmptyString(
		stringFromAnyMap(stack.RuntimeSummary, "stackkit_catalog_ref"),
		stringFromAnyMap(stack.Config, "stackkit_catalog_ref"),
		stringFromAnyMap(stack.Config, "stackkit"),
	)) == jobs.ModernHomelabStackKit
}

// registryServerRelocates reports a server whose Guard and StackKits release
// can move an application inside its own homelab.
func registryServerRelocates(worker controlplane.Worker) bool {
	var reported []string
	return roundTrip(worker.Capabilities["stackkit_capabilities"], &reported) && slices.Contains(reported, stackkitcommand.ApplicationRelocationCapability)
}

// cloudServerRefusal is why an application cannot run on the joined Cloud
// server of a Modern Homelab, in the order StackKits checks it: that server
// takes no application secrets, and only an application the catalog declares for
// a Cloud server.
func cloudServerRefusal(workloads map[string]map[string]any, catalog *stackkitrelease.UseCaseCatalog) (string, string, bool) {
	refs := make([]string, 0, len(workloads))
	for ref := range workloads {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	eligible := catalog != nil
	for _, ref := range refs {
		entry := workloads[ref]
		var binding stackkitrelease.UseCaseAlternative
		found := false
		if catalog != nil {
			binding, found = catalog.WorkloadBinding(ref, stringFromAnyMap(entry, "alternative"))
		}
		secrets, _ := entry["secretRefs"].(map[string]any)
		if len(secrets) != 0 || (binding.Configuration != nil && len(binding.Configuration.SecretRefs) != 0) {
			return moveCodeApplicationSecrets, fmt.Sprintf("%s keeps secrets of its own, and the joined Cloud server holds no application secrets.", ref), true
		}
		if !found || len(binding.Modules) == 0 {
			eligible = false
		}
		for _, module := range binding.Modules {
			eligible = eligible && catalog.ModuleCloudEligible(module.ID)
		}
	}
	if !eligible {
		return moveCodeNotCloudEligible, "The StackKits catalog does not offer this application on a Cloud server.", true
	}
	return "", "", false
}

func workloadPlacedOnNode(entry map[string]any, nodeRef string, totalNodes int) bool {
	placementMap, _ := entry["placement"].(map[string]any)
	refs, _ := placementMap["nodeRefs"].([]any)
	if len(refs) == 0 && totalNodes == 1 {
		return true
	}
	for _, ref := range refs {
		if text, ok := ref.(string); ok && strings.EqualFold(text, nodeRef) {
			return true
		}
	}
	return false
}

// registryInstalledWorkload resolves the runtime ref of an application
// control to the one installed workload of the StackKit's persisted desired
// spec that StackKits placed on nodeRef. Anything other than exactly one
// match leaves the application without a move.
func registryInstalledWorkload(stack controlplane.Stack, nodeRef, runtimeRef string) (string, map[string]any, bool) {
	spec, _ := stack.Config["stack_spec_v2"].(map[string]any)
	workloads, _ := spec["workloads"].(map[string]any)
	nodes, _ := spec["nodes"].([]any)
	match := ""
	var matchEntry map[string]any
	for workloadRef, raw := range workloads {
		if !strings.EqualFold(runtimeRef, workloadRef+"-"+nodeRef) {
			continue
		}
		entry, _ := raw.(map[string]any)
		if !workloadPlacedOnNode(entry, nodeRef, len(nodes)) {
			continue
		}
		if match != "" {
			return "", nil, false
		}
		match = workloadRef
		matchEntry = entry
	}
	if match == "" || stackkitcommand.ValidateApplicationTransferSelection("", []string{match}) != nil {
		return "", nil, false
	}
	return match, matchEntry, true
}

func isNativeTransferAdapter(adapter string) bool {
	switch strings.ToLower(strings.TrimSpace(adapter)) {
	case "", moveAdapterApplicationCompose, moveAdapterStandaloneCompose:
		return true
	default:
		return false
	}
}

func unsupportedAdapterReason(serviceAdapter string, workloadEntry map[string]any) (string, bool) {
	adapter := strings.TrimSpace(serviceAdapter)
	if adapter != "" && !isNativeTransferAdapter(adapter) {
		return fmt.Sprintf("Native transfer requires the standalone-compose adapter (current adapter: %s).", adapter), true
	}
	specAdapter := firstNonEmptyString(
		stringFromAnyMap(workloadEntry, "runtimeAdapterRef"),
		stringFromAnyMap(workloadEntry, "runtime_adapter_ref"),
	)
	if specAdapter != "" && !isNativeTransferAdapter(specAdapter) {
		return fmt.Sprintf("Native transfer requires the standalone-compose adapter (configured adapter: %s).", specAdapter), true
	}
	return "", false
}

type useCaseMoveMembership struct {
	useCaseID    string
	workloads    []string
	entries      map[string]map[string]any
	allOnNode    bool
	validUseCase bool
}

// registryWorkloadUseCase is the use case a workload of a StackKit's spec
// belongs to: its explicit marker, else the pinned catalog's use case that
// is or configures it.
func registryWorkloadUseCase(ref string, entry map[string]any, catalog *stackkitrelease.UseCaseCatalog) string {
	if explicit := firstNonEmptyString(
		stringFromAnyMap(entry, "useCase"),
		stringFromAnyMap(entry, "use_case"),
		stringFromAnyMap(entry, "goal"),
	); explicit != "" {
		return explicit
	}
	if catalog != nil {
		for _, uc := range catalog.UseCases {
			if strings.EqualFold(uc.ID, ref) {
				return uc.ID
			}
			for _, setting := range uc.Settings {
				if strings.EqualFold(strings.TrimSpace(setting.WorkloadRef), ref) {
					return uc.ID
				}
			}
		}
	}
	return ""
}

// useCaseMembershipForWorkload returns the multi-app use-case membership when
// multiple workloads in this stack belong to the same use case, so the
// Placement Board can move the whole use case coherently via --use-case.
func useCaseMembershipForWorkload(
	stack controlplane.Stack,
	nodeRef string,
	workloadRef string,
	workloadEntry map[string]any,
	catalog *stackkitrelease.UseCaseCatalog,
) (useCaseMoveMembership, bool) {
	spec, _ := stack.Config["stack_spec_v2"].(map[string]any)
	workloads, _ := spec["workloads"].(map[string]any)
	nodes, _ := spec["nodes"].([]any)
	if len(workloads) < 2 {
		return useCaseMoveMembership{}, false
	}

	useCaseFor := func(ref string, entry map[string]any) string {
		return registryWorkloadUseCase(ref, entry, catalog)
	}

	targetUseCase := useCaseFor(workloadRef, workloadEntry)
	if targetUseCase == "" {
		return useCaseMoveMembership{}, false
	}
	members := make([]string, 0, len(workloads))
	entries := make(map[string]map[string]any, len(workloads))
	allOnNode := true
	for ref, raw := range workloads {
		entry, _ := raw.(map[string]any)
		if strings.EqualFold(useCaseFor(ref, entry), targetUseCase) {
			members = append(members, ref)
			entries[ref] = entry
			if !workloadPlacedOnNode(entry, nodeRef, len(nodes)) {
				allOnNode = false
			}
		}
	}
	if len(members) <= 1 {
		return useCaseMoveMembership{}, false
	}
	sort.Strings(members)
	return useCaseMoveMembership{
		useCaseID:    targetUseCase,
		workloads:    members,
		entries:      entries,
		allOnNode:    allOnNode,
		validUseCase: stackkitcommand.ValidateApplicationTransferSelection(targetUseCase, nil) == nil,
	}, true
}

func combineResourceMinimums(base, extra placement.ServiceResourceMinimums) placement.ServiceResourceMinimums {
	base.RAMMiB += extra.RAMMiB
	base.DiskGiB += extra.DiskGiB
	if extra.HostMinRAMGB > base.HostMinRAMGB {
		base.HostMinRAMGB = extra.HostMinRAMGB
	}
	if extra.HostMinDiskGB > base.HostMinDiskGB {
		base.HostMinDiskGB = extra.HostMinDiskGB
	}
	return base
}

func isCloudServer(server registryServer, stackByID map[string]registryStack) bool {
	if strings.EqualFold(strings.TrimSpace(server.EnvironmentClass), "cloud") {
		return true
	}
	stack, ok := stackByID[server.KitDeploymentID]
	if !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(stack.ServerMode), "cloud") ||
		strings.TrimSpace(stack.LeaseProvider) != ""
}

func capacityIneligibilityReason(dest registryServerMoveFacts, need placement.ServiceResourceMinimums) (string, bool) {
	var shortages []string
	if dest.hasRAM {
		if need.HostMinRAMGB > 0 && float64(dest.totalRAMMiB)/1024 < need.HostMinRAMGB {
			shortages = append(shortages, fmt.Sprintf("RAM %.1f GiB total < %.1f GiB minimum", float64(dest.totalRAMMiB)/1024, need.HostMinRAMGB))
		} else if need.RAMMiB > 0 && dest.availRAMMiB < need.RAMMiB {
			shortages = append(shortages, fmt.Sprintf("RAM ~%d MiB available < %d MiB required", dest.availRAMMiB, need.RAMMiB))
		}
	}
	if dest.hasDisk {
		if need.HostMinDiskGB > 0 && dest.totalDiskGiB < need.HostMinDiskGB {
			shortages = append(shortages, fmt.Sprintf("disk %.1f GiB total < %.1f GiB minimum", dest.totalDiskGiB, need.HostMinDiskGB))
		} else if need.DiskGiB > 0 && dest.availDiskGiB < float64(need.DiskGiB) {
			shortages = append(shortages, fmt.Sprintf("disk ~%.1f GiB free < %d GiB required", dest.availDiskGiB, need.DiskGiB))
		}
	}
	if len(shortages) == 0 {
		return "", false
	}
	return "Insufficient capacity on destination (" + strings.Join(shortages, "; ") + ").", true
}
