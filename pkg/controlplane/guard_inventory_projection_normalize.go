package controlplane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func normalizeGuardInventoryProjection(command GuardInventoryProjection) (GuardInventoryProjection, error) {
	if command.DiscoveredServiceCount < 0 {
		return GuardInventoryProjection{}, fmt.Errorf("%w: Guard discovered service count cannot be negative", ErrConflict)
	}
	event, err := normalizeGuardProjectionEvent(command.Event)
	if err != nil {
		return GuardInventoryProjection{}, err
	}
	node, serviceSource, err := normalizeGuardProjectionNodeAndSource(command.Node, command.ServiceSource)
	if err != nil {
		return GuardInventoryProjection{}, err
	}
	if err = validateGuardProjectionBindings(event, node); err != nil {
		return GuardInventoryProjection{}, err
	}
	services, err := normalizeGuardProjectionServices(command.Services, event, node, serviceSource)
	if err != nil {
		return GuardInventoryProjection{}, err
	}
	if err := validateSecretFreeObservation(struct {
		Node     Node                              `json:"node"`
		Services []GuardInventoryServiceProjection `json:"services"`
	}{Node: node, Services: services}, "guard_projection"); err != nil {
		return GuardInventoryProjection{}, err
	}

	if err := validateGuardProjectionSnapshotServices(event, services); err != nil {
		return GuardInventoryProjection{}, err
	}

	event.Runtime.Metadata["service_projection_expected"] = int64(len(services))
	node.Metadata["manifest_observed"] = command.ManifestObserved
	node.Metadata["discovery_observed"] = command.DiscoveryObserved
	if command.DiscoveryComplete {
		node.Metadata["discovery_complete"] = true
	}
	node.Metadata["discovered_service_count"] = int64(command.DiscoveredServiceCount)
	delete(node.Metadata, "inventory_revision")

	return GuardInventoryProjection{
		Event: event, Node: node, Services: services,
		ManifestObserved: command.ManifestObserved, DiscoveryObserved: command.DiscoveryObserved,
		DiscoveryComplete:       command.DiscoveryComplete,
		DockerDiscoveryComplete: command.DockerDiscoveryComplete,
		DiscoveredServiceCount:  command.DiscoveredServiceCount, ServiceSource: serviceSource,
	}, nil
}

func normalizeGuardProjectionEvent(event ServerEvent) (ServerEvent, error) {
	trimGuardProjectionEventIdentity(&event)
	if err := validateGuardProjectionEventClaims(event); err != nil {
		return ServerEvent{}, err
	}
	event.ObservedAt = event.ObservedAt.UTC()
	event.Inventory = &ServerInventoryEvent{
		Source:    strings.TrimSpace(event.Inventory.Source),
		Inventory: cloneMap(event.Inventory.Inventory),
	}
	if event.Inventory.Source == "" {
		event.Inventory.Source = event.Source
	}
	if err := canonicalizeGuardProjectionEventPayload(&event); err != nil {
		return ServerEvent{}, err
	}
	return event, nil
}

func trimGuardProjectionEventIdentity(event *ServerEvent) {
	event.TenantID = strings.TrimSpace(event.TenantID)
	event.ServerID = strings.TrimSpace(event.ServerID)
	event.Authority = strings.TrimSpace(event.Authority)
	event.Source = strings.TrimSpace(event.Source)
	event.SourceID = strings.TrimSpace(event.SourceID)
	event.SourceEpoch = strings.TrimSpace(event.SourceEpoch)
	if event.Source == "" {
		event.Source = event.Authority
	}
}

// validateGuardProjectionEventClaims refuses an event that is not a complete,
// positioned Guard observation, or that tries to move control-plane state.
func validateGuardProjectionEventClaims(event ServerEvent) error {
	if event.ObservedAt.IsZero() {
		return fmt.Errorf("%w: Guard inventory observed_at is required", ErrConflict)
	}
	if event.Authority != ServerEventAuthorityGuard {
		return fmt.Errorf("%w: Guard inventory requires Guard authority", ErrConflict)
	}
	if guardProjectionEventMutatesControlState(event) {
		return fmt.Errorf("%w: Guard inventory cannot carry lifecycle or desired-state mutations", ErrConflict)
	}
	if event.TenantID == "" || event.ServerID == "" || event.SourceID == "" || event.SourceEpoch == "" || event.SourceSequence <= 0 || event.Generation <= 0 {
		return fmt.Errorf("%w: Guard inventory identity and source position are required", ErrConflict)
	}
	if event.Inventory == nil {
		return fmt.Errorf("%w: Guard inventory snapshot is required", ErrConflict)
	}
	return nil
}

func guardProjectionEventMutatesControlState(event ServerEvent) bool {
	return event.Runtime.LifecycleState != "" || event.Runtime.DesiredState != "" || event.Runtime.DecommissionedAt != nil ||
		event.Runtime.LifecycleReasonCode != "" || event.Runtime.DesiredReasonCode != "" ||
		event.ClearLifecycleReason || event.ClearDesiredReason
}

// canonicalizeGuardProjectionEventPayload rewrites evidence, inventory and
// runtime into their canonical, secret-free JSON form.
func canonicalizeGuardProjectionEventPayload(event *ServerEvent) error {
	var err error
	event.Evidence, err = canonicalGuardJSONMap(event.Evidence, "guard_projection.event.evidence")
	if err != nil {
		return err
	}
	event.Inventory.Inventory, err = canonicalGuardJSONMap(event.Inventory.Inventory, "guard_projection.event.inventory")
	if err != nil {
		return err
	}
	if err = normalizeGuardProjectionInventory(event); err != nil {
		return err
	}
	event.Runtime = normalizeGuardProjectionRuntime(event.Runtime)
	event.Runtime.Metadata, err = canonicalGuardJSONMap(event.Runtime.Metadata, "guard_projection.event.runtime.metadata")
	if err != nil {
		return err
	}
	for index := range event.Runtime.Channels {
		event.Runtime.Channels[index].Metadata, err = canonicalGuardJSONMap(event.Runtime.Channels[index].Metadata, fmt.Sprintf("guard_projection.event.runtime.channels[%d].metadata", index))
		if err != nil {
			return err
		}
	}
	return nil
}

func normalizeGuardProjectionInventory(event *ServerEvent) error {
	if rawServices, present := event.Inventory.Inventory["services"]; present {
		observed, ok := rawServices.([]any)
		if !ok {
			return fmt.Errorf("%w: Guard inventory services must be an array", ErrConflict)
		}
		sort.SliceStable(observed, func(i, j int) bool {
			left, _ := json.Marshal(observed[i])
			right, _ := json.Marshal(observed[j])
			return bytes.Compare(left, right) < 0
		})
		event.Inventory.Inventory["services"] = observed
	} else {
		event.Inventory.Inventory["services"] = []any{}
	}
	deployment, err := guardProjectionDeployment(event.Inventory.Inventory)
	if err != nil {
		return err
	}
	if _, supplied := deployment[guardProjectionEnvelopeKey]; supplied {
		return fmt.Errorf("%w: Guard projection envelope is repository-owned", ErrConflict)
	}
	event.Inventory.Inventory["deployment"] = deployment
	return nil
}

func normalizeGuardProjectionNodeAndSource(rawNode Node, rawServiceSource string) (Node, string, error) {
	node := normalizeGuardProjectionNode(rawNode)
	metadata, err := canonicalGuardJSONMap(node.Metadata, "guard_projection.node.metadata")
	if err != nil {
		return Node{}, "", err
	}
	node.Metadata = metadata
	serviceSource := strings.ToLower(strings.TrimSpace(rawServiceSource))
	if serviceSource == "" {
		return Node{}, "", fmt.Errorf("%w: Guard inventory service source is required", ErrConflict)
	}
	return node, serviceSource, nil
}

func validateGuardProjectionBindings(event ServerEvent, node Node) error {
	if event.Runtime.ID != event.ServerID || event.Runtime.TenantID != event.TenantID ||
		event.Runtime.WorkerID != event.SourceID ||
		(event.Runtime.NodeID != "" && event.Runtime.NodeID != event.ServerID) {
		return fmt.Errorf("%w: Guard event runtime bindings do not match the authenticated source", ErrConflict)
	}
	if node.ID != event.ServerID || node.TenantID != event.TenantID || node.StackID != event.Runtime.StackID ||
		node.WorkerID != event.SourceID || node.InstanceID != event.Runtime.InstanceID {
		return fmt.Errorf("%w: Guard node bindings do not match the server runtime", ErrConflict)
	}
	return nil
}

func normalizeGuardProjectionServices(
	candidates []GuardInventoryServiceProjection,
	event ServerEvent,
	node Node,
	serviceSource string,
) ([]GuardInventoryServiceProjection, error) {
	services := make([]GuardInventoryServiceProjection, 0, len(candidates))
	serviceIDs := make(map[string]struct{}, len(candidates))
	serviceIdentities := make(map[string]struct{}, len(candidates))
	for index, candidate := range candidates {
		projection, err := normalizeGuardInventoryServiceProjection(candidate, event, node, serviceSource, index)
		if err != nil {
			return nil, err
		}
		if _, duplicate := serviceIDs[projection.Legacy.ID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate Guard inventory service id %q", ErrConflict, projection.Legacy.ID)
		}
		identity := serviceRuntimeIdentity(projection.Runtime.StackID, projection.Runtime.ServerID, projection.Runtime.ServiceKey, projection.Runtime.ServiceInstance)
		if _, duplicate := serviceIdentities[identity]; duplicate {
			return nil, fmt.Errorf("%w: duplicate Guard inventory service identity", ErrConflict)
		}
		serviceIDs[projection.Legacy.ID] = struct{}{}
		serviceIdentities[identity] = struct{}{}
		services = append(services, projection)
	}
	sort.Slice(services, func(i, j int) bool {
		if services[i].Legacy.ID != services[j].Legacy.ID {
			return services[i].Legacy.ID < services[j].Legacy.ID
		}
		return serviceRuntimeIdentity(services[i].Runtime.StackID, services[i].Runtime.ServerID, services[i].Runtime.ServiceKey, services[i].Runtime.ServiceInstance) <
			serviceRuntimeIdentity(services[j].Runtime.StackID, services[j].Runtime.ServerID, services[j].Runtime.ServiceKey, services[j].Runtime.ServiceInstance)
	})
	return services, nil
}

func validateGuardProjectionSnapshotServices(event ServerEvent, services []GuardInventoryServiceProjection) error {
	if event.Runtime.StackID == "" {
		if len(services) != 0 {
			return fmt.Errorf("%w: unassigned Guard server cannot project stack services", ErrConflict)
		}
		return nil
	}
	if rawServices, present := event.Inventory.Inventory["services"]; present {
		observed, ok := rawServices.([]any)
		if !ok || len(observed) != len(services) {
			return fmt.Errorf("%w: Guard inventory snapshot and service projections differ", ErrConflict)
		}
	} else if len(services) != 0 {
		return fmt.Errorf("%w: Guard inventory snapshot omits projected services", ErrConflict)
	}
	return nil
}

func normalizeGuardInventoryServiceProjection(
	candidate GuardInventoryServiceProjection,
	event ServerEvent,
	node Node,
	serviceSource string,
	index int,
) (GuardInventoryServiceProjection, error) {
	legacy := trimGuardLegacyService(candidate.Legacy)
	runtime := trimGuardServiceRuntime(candidate.Runtime)
	if err := canonicalizeGuardServiceMaps(&legacy, &runtime, index); err != nil {
		return GuardInventoryServiceProjection{}, err
	}
	if !guardServiceIdentityAgrees(legacy, runtime) || !guardServicePlacementAgrees(legacy, runtime, event, node) {
		return GuardInventoryServiceProjection{}, fmt.Errorf("%w: Guard service projection %d has inconsistent identity bindings", ErrConflict, index)
	}
	// One Guard observation carries both halves of the service model: StackKit
	// services that have a declared contract and services merely discovered on
	// the host. The batch source is therefore the DEFAULT provenance, not a
	// uniform one. A row that declares its own provenance must stay inside the
	// closed vocabulary and both projections of the same physical row must
	// agree on it.
	declaredSource, sourceErr := guardInventoryServiceSource(legacy, runtime, serviceSource)
	if sourceErr != nil {
		return GuardInventoryServiceProjection{}, sourceErr
	}
	if legacy.MigrationStatus != "" || guardServiceRetainedControlState(legacy) != "" {
		return GuardInventoryServiceProjection{}, fmt.Errorf("%w: Guard service projection %q cannot declare control-plane lifecycle state", ErrConflict, legacy.ID)
	}
	legacy.Source = declaredSource
	runtime.Source = declaredSource
	if runtime.ObservedAt == nil || !runtime.ObservedAt.Equal(event.ObservedAt) {
		return GuardInventoryServiceProjection{}, fmt.Errorf("%w: Guard service projection %q observed_at does not match its event", ErrConflict, legacy.ID)
	}
	runtime.ObservedAt = cloneTime(&event.ObservedAt)
	return GuardInventoryServiceProjection{Legacy: legacy, Runtime: runtime}, nil
}

func trimGuardLegacyService(legacy Service) Service {
	legacy.ID = strings.TrimSpace(legacy.ID)
	legacy.TenantID = strings.TrimSpace(legacy.TenantID)
	legacy.InstanceID = strings.TrimSpace(legacy.InstanceID)
	legacy.StackID = strings.TrimSpace(legacy.StackID)
	legacy.NodeID = strings.TrimSpace(legacy.NodeID)
	legacy.ServiceKey = strings.ToLower(strings.TrimSpace(legacy.ServiceKey))
	legacy.Name = strings.TrimSpace(legacy.Name)
	legacy.Status = strings.TrimSpace(legacy.Status)
	legacy.Source = strings.ToLower(strings.TrimSpace(legacy.Source))
	legacy.URL = strings.TrimSpace(legacy.URL)
	legacy.MigrationStatus = strings.ToLower(strings.TrimSpace(legacy.MigrationStatus))
	legacy.CreatedAt = time.Time{}
	legacy.UpdatedAt = time.Time{}
	return legacy
}

func trimGuardServiceRuntime(runtime ServiceRuntime) ServiceRuntime {
	runtime.ID = strings.TrimSpace(runtime.ID)
	runtime.TenantID = strings.TrimSpace(runtime.TenantID)
	runtime.InstanceID = strings.TrimSpace(runtime.InstanceID)
	runtime.StackID = strings.TrimSpace(runtime.StackID)
	runtime.ServerID = strings.TrimSpace(runtime.ServerID)
	runtime.ServiceKey = strings.ToLower(strings.TrimSpace(runtime.ServiceKey))
	runtime.ServiceInstance = strings.ToLower(firstNonEmpty(strings.TrimSpace(runtime.ServiceInstance), "default"))
	runtime.Name = strings.TrimSpace(runtime.Name)
	runtime.DesiredState = strings.TrimSpace(runtime.DesiredState)
	runtime.ObservedState = strings.TrimSpace(runtime.ObservedState)
	runtime.HealthState = strings.TrimSpace(runtime.HealthState)
	runtime.StackKitVersion = strings.TrimSpace(runtime.StackKitVersion)
	runtime.Source = strings.ToLower(strings.TrimSpace(runtime.Source))
	runtime.CreatedAt = time.Time{}
	runtime.UpdatedAt = time.Time{}
	runtime.Capabilities = canonicalGuardStrings(runtime.Capabilities)
	return runtime
}

// canonicalizeGuardServiceMaps canonicalizes both halves of one service row
// and strips the repository-owned inventory revision.
func canonicalizeGuardServiceMaps(legacy *Service, runtime *ServiceRuntime, index int) error {
	var err error
	legacy.Metadata, err = canonicalGuardJSONMap(legacy.Metadata, fmt.Sprintf("guard_projection.services[%d].legacy.metadata", index))
	if err != nil {
		return err
	}
	runtime.Access, err = canonicalGuardJSONMap(runtime.Access, fmt.Sprintf("guard_projection.services[%d].runtime.access", index))
	if err != nil {
		return err
	}
	runtime.Metadata, err = canonicalGuardJSONMap(runtime.Metadata, fmt.Sprintf("guard_projection.services[%d].runtime.metadata", index))
	if err != nil {
		return err
	}
	delete(legacy.Metadata, "inventory_revision")
	delete(runtime.Metadata, "inventory_revision")
	return nil
}

func guardServiceIdentityAgrees(legacy Service, runtime ServiceRuntime) bool {
	return legacy.ID != "" && runtime.ID != "" && legacy.ID == runtime.ID &&
		legacy.ServiceKey != "" && runtime.ServiceKey != "" && legacy.ServiceKey == runtime.ServiceKey
}

// guardServicePlacementAgrees holds both halves to the tenant, stack, server
// and instance of the authenticated event.
func guardServicePlacementAgrees(legacy Service, runtime ServiceRuntime, event ServerEvent, node Node) bool {
	return event.Runtime.StackID != "" &&
		legacy.TenantID == event.TenantID && runtime.TenantID == event.TenantID &&
		legacy.StackID == event.Runtime.StackID && runtime.StackID == event.Runtime.StackID &&
		legacy.NodeID == node.ID && runtime.ServerID == event.ServerID &&
		legacy.InstanceID == event.Runtime.InstanceID && runtime.InstanceID == event.Runtime.InstanceID
}

// guardInventoryServiceSource resolves the provenance of one projected service.
// Both projections of a physical row must state the same provenance, an
// unstated one inherits the batch default, and anything outside the closed
// vocabulary is refused rather than folded: Guard is an authenticated source,
// so a provenance it cannot name is a contract violation, not a value to guess.
func guardInventoryServiceSource(legacy Service, runtime ServiceRuntime, batchSource string) (string, error) {
	declared := ""
	for _, candidate := range []string{legacy.Source, runtime.Source} {
		if candidate == "" {
			continue
		}
		if declared != "" && declared != candidate {
			return "", fmt.Errorf("%w: Guard service projection %q has inconsistent source", ErrConflict, legacy.ID)
		}
		declared = candidate
	}
	if declared == "" {
		return batchSource, nil
	}
	if err := serviceregistry.ValidateSource(declared); err != nil {
		return "", fmt.Errorf("%w: Guard service projection %q: %v", ErrConflict, legacy.ID, err)
	}
	return declared, nil
}

func normalizeGuardProjectionRuntime(runtime ServerRuntime) ServerRuntime {
	runtime.ID = strings.TrimSpace(runtime.ID)
	runtime.TenantID = strings.TrimSpace(runtime.TenantID)
	runtime.InstanceID = strings.TrimSpace(runtime.InstanceID)
	runtime.StackID = strings.TrimSpace(runtime.StackID)
	runtime.OwnerSubjectID = strings.TrimSpace(runtime.OwnerSubjectID)
	runtime.WorkerID = strings.TrimSpace(runtime.WorkerID)
	runtime.NodeID = strings.TrimSpace(runtime.NodeID)
	runtime.LeaseID = strings.TrimSpace(runtime.LeaseID)
	runtime.ProviderRef = strings.TrimSpace(runtime.ProviderRef)
	runtime.Name = strings.TrimSpace(runtime.Name)
	runtime.CreatedAt = time.Time{}
	runtime.UpdatedAt = time.Time{}
	runtime.LastHeartbeatAt = cloneTime(runtime.LastHeartbeatAt)
	runtime.SourceObservedAt = cloneTime(runtime.SourceObservedAt)
	runtime.DecommissionedAt = cloneTime(runtime.DecommissionedAt)
	runtime.Channels = cloneServerChannels(runtime.Channels)
	return runtime
}

func normalizeGuardProjectionNode(node Node) Node {
	node.ID = strings.TrimSpace(node.ID)
	node.TenantID = strings.TrimSpace(node.TenantID)
	node.InstanceID = strings.TrimSpace(node.InstanceID)
	node.StackID = strings.TrimSpace(node.StackID)
	node.WorkerID = strings.TrimSpace(node.WorkerID)
	node.Name = strings.TrimSpace(node.Name)
	node.Role = strings.TrimSpace(node.Role)
	node.Status = strings.TrimSpace(node.Status)
	node.Address = strings.TrimSpace(node.Address)
	node.CreatedAt = time.Time{}
	node.UpdatedAt = time.Time{}
	return node
}

func canonicalGuardStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func canonicalGuardJSONMap(value map[string]any, path string) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}
	if err := validateSecretFreeObservation(value, path); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not canonical JSON: %v", ErrConflict, path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("%w: %s is not canonical JSON: %v", ErrConflict, path, err)
	}
	return normalizeGuardJSONNumbers(decoded).(map[string]any), nil
}

func normalizeGuardJSONNumbers(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, nested := range typed {
			out[key] = normalizeGuardJSONNumbers(nested)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, nested := range typed {
			out[index] = normalizeGuardJSONNumbers(nested)
		}
		return out
	case json.Number:
		text := typed.String()
		if !strings.ContainsAny(text, ".eE") {
			if integer, err := strconv.ParseInt(text, 10, 64); err == nil {
				return integer
			}
		}
		if decimal, err := strconv.ParseFloat(text, 64); err == nil {
			return decimal
		}
		return text
	default:
		return typed
	}
}
