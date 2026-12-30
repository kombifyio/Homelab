package routes

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/placement"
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
