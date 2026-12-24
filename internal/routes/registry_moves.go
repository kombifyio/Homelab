package routes

import (
	"fmt"
	"math"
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

// Move eligibility reason codes emitted in ineligible_destinations and warnings.
const (
	moveCodeUnsupportedAdapter        = "unsupported_adapter"
	moveCodeMultiAppUseCase           = "multi_app_use_case"
	moveCodeLocalHardwareBound        = "local_hardware_bound"
	moveCodeInsufficientCapacity      = "insufficient_capacity"
	moveCodeSameStackDeployment       = "same_stack_deployment"
	moveCodeDestinationNotRelocatable = "destination_not_relocatable"
	moveCodeServerNotReady            = "server_not_ready"
	// The three refusals of a move inside one Modern Homelab.
	moveCodeRelocationUnsupported = "relocation_unsupported"
	moveCodeApplicationSecrets    = "application_has_secrets"
	moveCodeNotCloudEligible      = "application_not_cloud_eligible"
	// moveCodeCommandChannelUnfenced is the code the relocation API answers
	// when it refuses the same move (jobs.NativeMoveCommandChannelReasonCode).
	moveCodeCommandChannelUnfenced   = jobs.NativeMoveCommandChannelReasonCode
	moveWarnDirectTransferNetworkReq = "direct_transfer_network_required"
	moveWarnEncryptedRelayTransport  = "encrypted_relay_transport"
	moveAdapterApplicationCompose    = "application-compose"
	moveAdapterStandaloneCompose     = "standalone-compose"
)

// registryServiceMove is the Placement Board's move of one application or a
// multi-app use case: the exact body identities of
// POST /api/v1/stacks/{kit_deployment_id}/relocations with engine native and
// either `workloads: [workload_ref]` (single app) or `use_case: <id>`
// (multi-app use case moved as a coherent unit), plus pre-drop eligibility
// gating metadata for blocked destinations and pre-flight warnings.
type registryServiceMove struct {
	WorkloadRef            string                              `json:"workload_ref"`
	UseCase                string                              `json:"use_case,omitempty"`
	UseCaseWorkloads       []string                            `json:"use_case_workloads,omitempty"`
	UseCaseServiceNames    []string                            `json:"use_case_service_names,omitempty"`
	SourceAgentID          string                              `json:"source_agent_id"`
	Destinations           []registryMoveDestination           `json:"destinations"`
	IneligibleDestinations []registryMoveIneligibleDestination `json:"ineligible_destinations,omitempty"`
	Warnings               []registryMoveWarning               `json:"warnings,omitempty"`
}

// registryMoveDestination is one server the relocation API admits as
// destination: a server of another of the owner's StackKits, or the other
// server of the same Modern Homelab.
type registryMoveDestination struct {
	KitDeploymentID string `json:"kit_deployment_id"`
	ServerID        string `json:"server_id"`
	AgentID         string `json:"agent_id"`
}

// registryMoveIneligibleDestination explains why a specific server column on
// the Placement Board cannot accept a drop of this service.
type registryMoveIneligibleDestination struct {
	KitDeploymentID string `json:"kit_deployment_id"`
	ServerID        string `json:"server_id"`
	Code            string `json:"code"`
	Reason          string `json:"reason"`
}

// registryMoveWarning is a non-blocking pre-flight notice shown before an
// operator confirms an admitted move (for example, direct TCP:8124 reachability
// when either node is behind NAT).
type registryMoveWarning struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	ServerID string `json:"server_id,omitempty"`
}

type registryMoveAgent struct {
	agentID string
	nodeRef string
}

type registryServerMoveFacts struct {
	server        registryServer
	cloud         bool
	relocatable   bool
	agent         registryMoveAgent
	hasAgent      bool
	totalRAMMiB   int
	availRAMMiB   int
	hasRAM        bool
	totalDiskGiB  float64
	availDiskGiB  float64
	hasDisk       bool
	publicIP      string
	hasRoutableIP bool
}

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

func isLocalHardwareBoundWorkload(service *registryService, workloadRef string, workloadEntry map[string]any) bool {
	if service.moveHostDeviceBound {
		return true
	}
	candidates := []string{
		workloadRef,
		service.Name,
		service.ApplicationKey,
		stringFromAnyMap(workloadEntry, "alternative"),
	}
	for _, candidate := range candidates {
		switch strings.ToLower(strings.TrimSpace(candidate)) {
		case "home-assistant", "homeassistant", "smart-home", "smarthome",
			"zigbee2mqtt", "zwave-js-ui", "esphome", "frigate", "matter-server":
			return true
		}
	}
	if workloadEntry != nil {
		if hostNet, ok := workloadEntry["hostNetwork"].(bool); ok && hostNet {
			return true
		}
		if strings.EqualFold(stringFromAnyMap(workloadEntry, "networkMode"), "host") {
			return true
		}
		if hasNonEmptySliceOrString(workloadEntry["devices"]) || hasNonEmptySliceOrString(workloadEntry["hostDevices"]) {
			return true
		}
	}
	return false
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

func buildServerMoveFacts(
	server registryServer,
	stackByID map[string]registryStack,
	relocatable map[string]controlplane.Stack,
	workersByID map[string]controlplane.Worker,
	canonicalByID map[string]controlplane.ServerRuntime,
) registryServerMoveFacts {
	facts := registryServerMoveFacts{
		server: server,
		cloud:  isCloudServer(server, stackByID),
	}
	if _, ok := relocatable[server.KitDeploymentID]; ok {
		facts.relocatable = true
		if agent, ok := registryServerMoveAgent(server, workersByID); ok {
			// A server of a Modern Homelab is the node it was bound to at the
			// setup, whatever its host is called.
			metadata := canonicalByID[server.ID].Metadata
			if node := stringFromAnyMap(metadata, "spec_node_id"); node != "" &&
				jobs.NormalizeStackKitRef(stringFromAnyMap(metadata, "stackkit")) == "modern-homelab" {
				agent.nodeRef = node
			}
			facts.agent = agent
			facts.hasAgent = true
		}
	}

	var host map[string]any
	if runtime, ok := canonicalByID[server.ID]; ok && runtime.Metadata != nil {
		host, _ = runtime.Metadata["host"].(map[string]any)
	}
	worker := workersByID[server.WorkerID]

	// Resolve RAM (MiB) from canonical host telemetry first, then worker capabilities.
	var totalRAMMiB float64
	if totalBytes, ok := float64FromAny(host["memory_total_bytes"]); ok && totalBytes > 0 {
		totalRAMMiB = totalBytes / (1024 * 1024)
	} else if ramMB, ok := float64FromAny(host["ram_mb"]); ok && ramMB > 0 {
		totalRAMMiB = ramMB
	} else if worker.RAMMB > 0 {
		totalRAMMiB = float64(worker.RAMMB)
	} else if ramMB, ok := float64FromAny(worker.Capabilities["ram_mb"]); ok && ramMB > 0 {
		totalRAMMiB = ramMB
	}
	if totalRAMMiB > 0 {
		facts.hasRAM = true
		facts.totalRAMMiB = int(math.Round(totalRAMMiB))
		availRAM := totalRAMMiB
		if usedBytes, ok := float64FromAny(host["memory_used_bytes"]); ok && usedBytes >= 0 {
			usedMiB := usedBytes / (1024 * 1024)
			availRAM = math.Max(0, totalRAMMiB-usedMiB)
		} else if memPct, ok := float64FromAny(host["memory_percent"]); ok && memPct >= 0 && memPct <= 100 {
			availRAM = totalRAMMiB * (1 - memPct/100)
		} else if memPct, ok := float64FromAny(worker.Resources["memory_percent"]); ok && memPct >= 0 && memPct <= 100 {
			availRAM = totalRAMMiB * (1 - memPct/100)
		}
		facts.availRAMMiB = int(math.Round(availRAM))
	}

	// Resolve Disk (GiB) from canonical host telemetry first, then worker capabilities.
	var totalDiskGiB float64
	if totalBytes, ok := float64FromAny(host["disk_total_bytes"]); ok && totalBytes > 0 {
		totalDiskGiB = totalBytes / (1024 * 1024 * 1024)
	} else if diskGB, ok := float64FromAny(host["disk_gb"]); ok && diskGB > 0 {
		totalDiskGiB = diskGB
	} else if worker.DiskGB > 0 {
		totalDiskGiB = float64(worker.DiskGB)
	} else if diskGB, ok := float64FromAny(worker.Capabilities["disk_gb"]); ok && diskGB > 0 {
		totalDiskGiB = diskGB
	}
	if totalDiskGiB > 0 {
		facts.hasDisk = true
		facts.totalDiskGiB = totalDiskGiB
		availDisk := totalDiskGiB
		if usedBytes, ok := float64FromAny(host["disk_used_bytes"]); ok && usedBytes >= 0 {
			usedGiB := usedBytes / (1024 * 1024 * 1024)
			availDisk = math.Max(0, totalDiskGiB-usedGiB)
		} else if diskPct, ok := float64FromAny(host["disk_percent"]); ok && diskPct >= 0 && diskPct <= 100 {
			availDisk = totalDiskGiB * (1 - diskPct/100)
		} else if diskPct, ok := float64FromAny(worker.Resources["disk_percent"]); ok && diskPct >= 0 && diskPct <= 100 {
			availDisk = totalDiskGiB * (1 - diskPct/100)
		}
		facts.availDiskGiB = availDisk
	}

	facts.publicIP = firstNonEmptyString(
		stringFromAnyMap(host, "public_ip"),
		stringFromAnyMap(worker.Capabilities, "public_ip"),
		worker.IP,
	)
	facts.hasRoutableIP = jobs.IsDirectlyRoutablePublicIP(facts.publicIP)
	return facts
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

// attachRegistryMoves gives each movable application card its native move:
// the installed workload, its source agent, admitted destinations, structured
// ineligible destinations with reasons, and pre-flight warnings.
// commandChannelFenced is false on an installation whose StackKits command
// channel cannot carry the move protocol: every destination is then reported
// ineligible with the code the relocation API would answer.
func attachRegistryMoves(
	payload *registryPayload,
	stacks []controlplane.Stack,
	workersByID map[string]controlplane.Worker,
	canonicalServers map[string][]controlplane.ServerRuntime,
	transferRelayActive bool,
	commandChannelFenced bool,
) {
	relocatable := map[string]controlplane.Stack{}
	for _, stack := range stacks {
		if registryStackRelocatable(stack) {
			relocatable[stack.ID] = stack
		}
	}
	stackByID := make(map[string]registryStack, len(payload.Stacks))
	for _, stack := range payload.Stacks {
		stackByID[stack.ID] = stack
	}
	canonicalByID := map[string]controlplane.ServerRuntime{}
	for _, list := range canonicalServers {
		for _, runtime := range list {
			canonicalByID[runtime.ID] = runtime
		}
	}

	serverFacts := make([]registryServerMoveFacts, 0, len(payload.Servers))
	factsByKey := make(map[string]registryServerMoveFacts, len(payload.Servers))
	for _, server := range payload.Servers {
		facts := buildServerMoveFacts(server, stackByID, relocatable, workersByID, canonicalByID)
		serverFacts = append(serverFacts, facts)
		factsByKey[server.KitDeploymentID+"\x00"+server.ID] = facts
	}
	sort.SliceStable(serverFacts, func(i, j int) bool {
		if serverFacts[i].server.KitDeploymentID != serverFacts[j].server.KitDeploymentID {
			return serverFacts[i].server.KitDeploymentID < serverFacts[j].server.KitDeploymentID
		}
		return serverFacts[i].server.ID < serverFacts[j].server.ID
	})

	var catalogPtr *stackkitrelease.UseCaseCatalog
	if resolved, err := stackkitrelease.ResolveUseCaseCatalog(); err == nil {
		catalogPtr = &resolved
	}

	type resolvedServiceWorkload struct {
		service       *registryService
		workloadRef   string
		workloadEntry map[string]any
		sourceFacts   registryServerMoveFacts
		stack         controlplane.Stack
	}
	resolvedByIndex := make(map[int]resolvedServiceWorkload, len(payload.Services))
	servicesByNodeWorkload := make(map[string]*registryService, len(payload.Services))
	for index := range payload.Services {
		service := &payload.Services[index]
		stack, ok := relocatable[service.KitDeploymentID]
		if !ok || service.moveRuntimeRef == "" {
			continue
		}
		sourceFacts, ok := factsByKey[service.KitDeploymentID+"\x00"+service.ServerID]
		if !ok || !sourceFacts.hasAgent {
			continue
		}
		workloadRef, workloadEntry, ok := registryInstalledWorkload(stack, sourceFacts.agent.nodeRef, service.moveRuntimeRef)
		if !ok {
			continue
		}
		resolvedByIndex[index] = resolvedServiceWorkload{
			service:       service,
			workloadRef:   workloadRef,
			workloadEntry: workloadEntry,
			sourceFacts:   sourceFacts,
			stack:         stack,
		}
		servicesByNodeWorkload[service.KitDeploymentID+"\x00"+service.ServerID+"\x00"+workloadRef] = service
	}

	for index := range payload.Services {
		resolved, ok := resolvedByIndex[index]
		if !ok {
			continue
		}
		service := resolved.service
		stack := resolved.stack
		sourceFacts := resolved.sourceFacts
		workloadRef := resolved.workloadRef
		workloadEntry := resolved.workloadEntry

		adapterReason, adapterBlocked := unsupportedAdapterReason(service.moveRuntimeAdapter, workloadEntry)
		membership, isMultiApp := useCaseMembershipForWorkload(stack, sourceFacts.agent.nodeRef, workloadRef, workloadEntry, catalogPtr)
		hardwareBound := isLocalHardwareBoundWorkload(service, workloadRef, workloadEntry)
		need := placement.EstimateServiceResourceMinimums(workloadRef, service.Type)

		move := registryServiceMove{
			WorkloadRef:   workloadRef,
			SourceAgentID: sourceFacts.agent.agentID,
			Destinations:  []registryMoveDestination{},
		}

		multiAppBlocked := false
		multiAppBlockedReason := ""
		if isMultiApp {
			if !membership.validUseCase || !membership.allOnNode {
				multiAppBlocked = true
				if !membership.allOnNode {
					multiAppBlockedReason = fmt.Sprintf("Use case %q spans multiple nodes in this StackKit deployment and cannot move as one unit from this node.", membership.useCaseID)
				} else {
					multiAppBlockedReason = fmt.Sprintf("Use case %q is not a transferable native use-case selection.", membership.useCaseID)
				}
			} else {
				move.UseCase = membership.useCaseID
				move.UseCaseWorkloads = append([]string(nil), membership.workloads...)
				memberNames := make([]string, 0, len(membership.workloads))
				need = placement.ServiceResourceMinimums{}
				for _, memberRef := range membership.workloads {
					memberEntry := membership.entries[memberRef]
					memberSvc := servicesByNodeWorkload[service.KitDeploymentID+"\x00"+service.ServerID+"\x00"+memberRef]
					memberType := ""
					memberAdapter := ""
					displayName := memberRef
					if memberSvc != nil {
						memberType = memberSvc.Type
						memberAdapter = memberSvc.moveRuntimeAdapter
						displayName = firstNonEmptyString(memberSvc.DisplayName, memberSvc.ApplicationName, memberSvc.Name, memberRef)
						if isLocalHardwareBoundWorkload(memberSvc, memberRef, memberEntry) {
							hardwareBound = true
						}
					} else if isLocalHardwareBoundWorkload(&registryService{Name: memberRef}, memberRef, memberEntry) {
						hardwareBound = true
					}
					if !adapterBlocked {
						if reason, blocked := unsupportedAdapterReason(memberAdapter, memberEntry); blocked {
							adapterBlocked = true
							adapterReason = reason
						}
					}
					need = combineResourceMinimums(need, placement.EstimateServiceResourceMinimums(memberRef, memberType))
					memberNames = append(memberNames, displayName)
				}
				move.UseCaseServiceNames = memberNames
			}
		}

		sourceLacksPublicIP := !sourceFacts.hasRoutableIP

		for _, dest := range serverFacts {
			if dest.server.KitDeploymentID == service.KitDeploymentID && dest.server.ID == service.ServerID {
				continue
			}
			if !commandChannelFenced {
				// The relocation API refuses every native move of this
				// installation before a job exists (APPLICATION-MOVE-UNWIND.md,
				// section 5.3), so no server is offered as a destination.
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeCommandChannelUnfenced,
					Reason:          "This installation's StackKits command channel does not enforce the execution fence a native move needs; no application can move yet.",
				})
				continue
			}
			sameHomelab := dest.server.KitDeploymentID == service.KitDeploymentID
			if sameHomelab && (!registryModernHomelab(stack) || (dest.hasAgent && !jobs.ModernRelocationNodes(sourceFacts.agent.nodeRef, dest.agent.nodeRef))) {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeSameStackDeployment,
					Reason:          "Already in the same StackKit deployment; inside one deployment an application moves only between the Home and the joined Cloud server of a Modern Homelab.",
				})
				continue
			}
			if !dest.relocatable {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeDestinationNotRelocatable,
					Reason:          "Destination server is not part of an enrolled Advanced StackKit deployment.",
				})
				continue
			}
			if !dest.hasAgent || dest.agent.agentID == sourceFacts.agent.agentID {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeServerNotReady,
					Reason:          "Destination server is not rollout-ready or its Guard agent is not connected.",
				})
				continue
			}
			toCloud := dest.cloud
			if sameHomelab {
				// Home and Cloud share one deployment record, so the node says
				// which of the two a server is.
				toCloud = dest.agent.nodeRef == jobs.ModernCloudNodeRef
				if !registryServerRelocates(workersByID[sourceFacts.server.WorkerID]) || !registryServerRelocates(workersByID[dest.server.WorkerID]) {
					move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
						KitDeploymentID: dest.server.KitDeploymentID,
						ServerID:        dest.server.ID,
						Code:            moveCodeRelocationUnsupported,
						Reason:          "Moving an application between the two servers of this homelab needs a newer StackKits release and Guard on both.",
					})
					continue
				}
			}
			if adapterBlocked {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeUnsupportedAdapter,
					Reason:          adapterReason,
				})
				continue
			}
			if multiAppBlocked {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeMultiAppUseCase,
					Reason:          multiAppBlockedReason,
				})
				continue
			}
			if hardwareBound && toCloud {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeLocalHardwareBound,
					Reason:          "Requires local host hardware or USB devices and cannot move to a Cloud VPS (use a local node or dedicated Home Assistant migration).",
				})
				continue
			}
			if sameHomelab && toCloud {
				moving := membership.entries
				if !isMultiApp {
					moving = map[string]map[string]any{workloadRef: workloadEntry}
				}
				if code, reason, refused := cloudServerRefusal(moving, catalogPtr); refused {
					move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
						KitDeploymentID: dest.server.KitDeploymentID,
						ServerID:        dest.server.ID,
						Code:            code,
						Reason:          reason,
					})
					continue
				}
			}
			if capReason, insufficient := capacityIneligibilityReason(dest, need); insufficient {
				move.IneligibleDestinations = append(move.IneligibleDestinations, registryMoveIneligibleDestination{
					KitDeploymentID: dest.server.KitDeploymentID,
					ServerID:        dest.server.ID,
					Code:            moveCodeInsufficientCapacity,
					Reason:          capReason,
				})
				continue
			}

			move.Destinations = append(move.Destinations, registryMoveDestination{
				KitDeploymentID: dest.server.KitDeploymentID,
				ServerID:        dest.server.ID,
				AgentID:         dest.agent.agentID,
			})

			if sourceLacksPublicIP || !dest.hasRoutableIP {
				if transferRelayActive {
					move.Warnings = append(move.Warnings, registryMoveWarning{
						Code:     moveWarnEncryptedRelayTransport,
						ServerID: dest.server.ID,
						Message:  "Encrypted HTTPS ciphertext relay transport will be used because one or both nodes do not report a directly routable public IP (NAT/LAN).",
					})
				} else {
					move.Warnings = append(move.Warnings, registryMoveWarning{
						Code:     moveWarnDirectTransferNetworkReq,
						ServerID: dest.server.ID,
						Message: fmt.Sprintf(
							"Direct node-to-node TCP:%d reachability is required for native transfer. One of the nodes does not report a directly routable public IP (NAT/LAN), so ensure direct connectivity before starting.",
							stackkitcommand.ApplicationTransferPort,
						),
					})
				}
			}
		}

		if len(move.Destinations) > 0 || len(move.IneligibleDestinations) > 0 {
			service.Move = &move
		}
	}
}
