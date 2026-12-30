package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const (
	guardProjectionEnvelopeKey        = "_guard_projection"
	guardProjectionSchema             = "guard-inventory-projection/v1"
	guardServiceDiscoveryAbsentReason = "discovery_service_absent"

	guardServiceStateArchived            = "archived"
	guardServiceStateDeploying           = "deploying"
	guardServiceStateMigrating           = "migrating"
	guardServiceStatePendingVerification = "pending_verification"
)

// GuardInventoryServiceProjection binds the legacy compatibility row and the
// canonical measured runtime row produced from one Guard service observation.
// The two projections are committed together and must describe one identity.
type GuardInventoryServiceProjection struct {
	Legacy  Service
	Runtime ServiceRuntime
}

// GuardInventoryProjection is one authenticated Guard inventory observation
// and every registry projection derived from it. Implementations must commit
// the aggregate, snapshot, node, service rows, and authoritative prune as one
// atomic write.
type GuardInventoryProjection struct {
	Event                   ServerEvent
	Node                    Node
	Services                []GuardInventoryServiceProjection
	ManifestObserved        bool
	DiscoveryObserved       bool
	DiscoveryComplete       bool `json:",omitempty"`
	DockerDiscoveryComplete bool `json:",omitempty"`
	DiscoveredServiceCount  int
	ServiceSource           string
}

// GuardInventoryProjectionResult distinguishes an exact idempotent replay
// from a stale observation that was fenced without changing durable state.
type GuardInventoryProjectionResult struct {
	ServerEvent *ServerEventResult
	Replayed    bool
}

type guardInventoryRetainedServices struct {
	IDs           []string
	DiscoveredIDs []string
	UnverifiedIDs []string
	// absent holds the discovered IDs already recorded as absent, which a
	// reconciling inventory leaves as they are.
	absent map[string]bool
}

// A complete systemd scan can be the only probe on the host. A missing
// Docker CLI, an older Guard or an unknown platform cannot prove removal.
func (retained *guardInventoryRetainedServices) retainDiscovered(command GuardInventoryProjection, id, platform string) {
	if platform == "systemd" || (platform == "docker" && command.DockerDiscoveryComplete) {
		retained.DiscoveredIDs = append(retained.DiscoveredIDs, id)
	} else {
		retained.UnverifiedIDs = append(retained.UnverifiedIDs, id)
	}
}

func (retained guardInventoryRetainedServices) discoveredPresentIDs() []string {
	ids := make([]string, 0, len(retained.DiscoveredIDs))
	for _, id := range retained.DiscoveredIDs {
		if !retained.absent[id] {
			ids = append(ids, id)
		}
	}
	return ids
}

// GuardInventoryProjectionStore is the atomic persistence seam for a complete
// Guard inventory observation.
type GuardInventoryProjectionStore interface {
	ApplyGuardInventoryProjection(context.Context, GuardInventoryProjection) (*GuardInventoryProjectionResult, error)
}

type preparedGuardInventoryProjection struct {
	command GuardInventoryProjection
	digest  string
}

// prepareGuardInventoryProjection validates and canonicalizes the complete
// command before any adapter is allowed to mutate durable state.
func prepareGuardInventoryProjection(command GuardInventoryProjection) (*preparedGuardInventoryProjection, error) {
	normalized, err := normalizeGuardInventoryProjection(command)
	if err != nil {
		return nil, err
	}
	digest, err := guardInventoryProjectionDigest(normalized)
	if err != nil {
		return nil, err
	}
	deployment := normalized.Event.Inventory.Inventory["deployment"].(map[string]any)
	deployment[guardProjectionEnvelopeKey] = guardInventoryProjectionEnvelope(normalized, digest)
	normalized.Event.Inventory.Inventory["deployment"] = deployment
	return &preparedGuardInventoryProjection{command: normalized, digest: digest}, nil
}

func guardInventoryProjectionDigest(command GuardInventoryProjection) (string, error) {
	canonical := command
	canonical.Event.ExpectedRevision = 0
	canonical.Event.Runtime.CreatedAt = time.Time{}
	canonical.Event.Runtime.UpdatedAt = time.Time{}
	// Receipt-time LastHeartbeatAt is not part of the signed observation.
	// Including it would make an exact Guard replay diverge from the durable digest.
	canonical.Event.Runtime.LastHeartbeatAt = nil
	canonical.Node.CreatedAt = time.Time{}
	canonical.Node.UpdatedAt = time.Time{}
	if canonical.Event.Inventory != nil {
		canonical.Event.Inventory = &ServerInventoryEvent{
			Source: strings.TrimSpace(canonical.Event.Inventory.Source), Inventory: cloneMap(canonical.Event.Inventory.Inventory),
		}
		if deployment, ok := canonical.Event.Inventory.Inventory["deployment"].(map[string]any); ok {
			deployment = cloneGuardCanonicalMap(deployment)
			delete(deployment, guardProjectionEnvelopeKey)
			canonical.Event.Inventory.Inventory["deployment"] = deployment
		}
	}
	for index := range canonical.Services {
		canonical.Services[index].Legacy.CreatedAt = time.Time{}
		canonical.Services[index].Legacy.UpdatedAt = time.Time{}
		canonical.Services[index].Runtime.CreatedAt = time.Time{}
		canonical.Services[index].Runtime.UpdatedAt = time.Time{}
	}
	encoded, err := json.Marshal(struct {
		Schema  string                   `json:"schema"`
		Command GuardInventoryProjection `json:"command"`
	}{Schema: guardProjectionSchema, Command: canonical})
	if err != nil {
		return "", fmt.Errorf("%w: Guard inventory projection cannot be hashed: %v", ErrConflict, err)
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func guardInventoryProjectionEnvelope(command GuardInventoryProjection, digest string) map[string]any {
	return map[string]any{
		"schema":                    guardProjectionSchema,
		"digest":                    digest,
		"source_epoch":              command.Event.SourceEpoch,
		"source_sequence":           command.Event.SourceSequence,
		"generation":                command.Event.Generation,
		"manifest_observed":         command.ManifestObserved,
		"discovery_observed":        command.DiscoveryObserved,
		"discovery_complete":        command.DiscoveryComplete,
		"docker_discovery_complete": command.DockerDiscoveryComplete,
		"discovered_service_count":  command.DiscoveredServiceCount,
		"service_source":            command.ServiceSource,
	}
}

func guardInventoryServiceIDsBySource(command GuardInventoryProjection, source string) []string {
	source = strings.ToLower(strings.TrimSpace(source))
	ids := make([]string, 0, len(command.Services))
	for _, service := range command.Services {
		if strings.EqualFold(strings.TrimSpace(service.Runtime.Source), source) {
			ids = append(ids, service.Legacy.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

func guardInventoryDiscoveryCanReconcile(command GuardInventoryProjection) bool {
	// A complete listing can have zero unmanaged rows, for example when
	// every remaining container now matches the manifest. Partial listings
	// only speak for the services they actually report.
	if !command.DiscoveryObserved || !command.DiscoveryComplete {
		return false
	}
	count := 0
	for _, service := range command.Services {
		if service.Runtime.Source == serviceSourceObserved {
			count++
		}
	}
	return count == command.DiscoveredServiceCount
}

// guardComposeEvidence binds health transitions to the same worker, server
// generation, Compose selector and physical container. A name or an older
// Guard's first match cannot establish continuity across observations.
func guardComposeEvidence(command GuardInventoryProjection, service ServiceRuntime) map[string]any {
	if !command.ManifestObserved || !command.DockerDiscoveryComplete || service.Source != serviceregistry.SourceStackKitsInventory ||
		service.Metadata["lifecycle"] != "daemon" || service.Metadata["platform_type"] != "docker" {
		return nil
	}
	identity, _ := service.Metadata["runtime_identity"].(map[string]any)
	container := ServiceContainerIdentity(service)
	if identity["kind"] != "docker_compose_service" || identity["measurement"] != serviceregistry.ComposeDaemonMeasurementV1 ||
		container == "" || service.Metadata["platform_id"] != container || service.Metadata["container_id"] != container {
		return nil
	}
	event := command.Event
	fields := []string{serviceregistry.ComposeDaemonMeasurementV1, event.TenantID, event.Runtime.OwnerSubjectID,
		event.ServerID, event.SourceID, strconv.FormatInt(event.Generation, 10), service.StackID, service.ID,
		service.ServiceKey, stringFromMap(service.Metadata, "application_key"), container,
		stringFromMap(identity, "project"), stringFromMap(identity, "service"), stringFromMap(identity, "file")}
	for _, field := range fields {
		if strings.TrimSpace(field) == "" {
			return nil
		}
	}
	encoded, _ := json.Marshal(fields)
	digest := sha256.Sum256(encoded)
	return map[string]any{serviceregistry.ComposeDaemonEvidenceV1: hex.EncodeToString(digest[:])}
}

func guardDiscoveredServiceAbsentEvent(command GuardInventoryProjection, serviceID string) ServiceEvent {
	observedAt := command.Event.ObservedAt.UTC()
	return ServiceEvent{
		TenantID: command.Event.TenantID, ServiceID: serviceID,
		Authority: ServiceEventAuthorityGuard, Source: serviceSourceObserved,
		ObservedAt: observedAt, NodeID: command.Event.ServerID,
		Runtime: ServiceRuntime{
			ServerID: command.Event.ServerID, Source: serviceSourceObserved,
			ObservedState: string(serviceregistry.ObservedStopped),
			HealthState:   string(serviceregistry.HealthUnknown),
			ObservedAt:    &observedAt,
			Access: map[string]any{
				legacyServiceAccessModeKey:  legacyServiceRuntimeUnavailable,
				guardServiceAccessReasonKey: guardServiceDiscoveryAbsentReason,
			},
		},
		ReasonCode: guardServiceDiscoveryAbsentReason,
		Evidence: map[string]any{
			"discovery_observed": true,
			"source_sequence":    command.Event.SourceSequence,
		},
		EnforceIdentityBinding: true,
	}
}

func guardInventoryProjectionDigestFromInventory(inventory map[string]any) (string, bool) {
	deployment, ok := inventory["deployment"].(map[string]any)
	if !ok {
		return "", false
	}
	envelope, ok := deployment[guardProjectionEnvelopeKey].(map[string]any)
	if !ok || strings.TrimSpace(stringFromGuardJSON(envelope["schema"])) != guardProjectionSchema {
		return "", false
	}
	digest := strings.TrimSpace(stringFromGuardJSON(envelope["digest"]))
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+sha256.Size*2 {
		return "", false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(digest, "sha256:"))
	return digest, err == nil
}

func guardProjectionDeployment(inventory map[string]any) (map[string]any, error) {
	value, present := inventory["deployment"]
	if !present || value == nil {
		return map[string]any{}, nil
	}
	deployment, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: Guard inventory deployment must be an object", ErrConflict)
	}
	return deployment, nil
}

// guardInventoryProjectionAtRevision clones a prepared command and stamps the
// exact accepted inventory revision onto every reader-visible projection.
// Adapters call it only after the aggregate preparation has assigned the next
// revision, but before committing any child row.
func guardInventoryProjectionAtRevision(prepared *preparedGuardInventoryProjection, revision int64) GuardInventoryProjection {
	command := clonePreparedGuardInventoryProjection(prepared.command)
	command.Node.Metadata["inventory_revision"] = revision
	for index := range command.Services {
		command.Services[index].Legacy.Metadata["inventory_revision"] = revision
		command.Services[index].Runtime.Metadata["inventory_revision"] = revision
	}
	return command
}

func clonePreparedGuardInventoryProjection(command GuardInventoryProjection) GuardInventoryProjection {
	cloned := command
	cloned.Event.Evidence = cloneGuardCanonicalMap(command.Event.Evidence)
	cloned.Event.Runtime = *cloneServerRuntime(command.Event.Runtime)
	cloned.Event.Runtime.Metadata = cloneGuardCanonicalMap(command.Event.Runtime.Metadata)
	for index := range cloned.Event.Runtime.Channels {
		cloned.Event.Runtime.Channels[index].Metadata = cloneGuardCanonicalMap(command.Event.Runtime.Channels[index].Metadata)
	}
	if command.Event.Inventory != nil {
		cloned.Event.Inventory = &ServerInventoryEvent{
			Source:    command.Event.Inventory.Source,
			Inventory: cloneGuardCanonicalMap(command.Event.Inventory.Inventory),
		}
	}
	cloned.Node = *cloneNode(command.Node)
	cloned.Node.Metadata = cloneGuardCanonicalMap(command.Node.Metadata)
	cloned.Services = make([]GuardInventoryServiceProjection, len(command.Services))
	for index, service := range command.Services {
		cloned.Services[index] = GuardInventoryServiceProjection{
			Legacy:  *cloneService(service.Legacy),
			Runtime: *cloneServiceRuntime(service.Runtime),
		}
		cloned.Services[index].Legacy.Metadata = cloneGuardCanonicalMap(service.Legacy.Metadata)
		cloned.Services[index].Runtime.Access = cloneGuardCanonicalMap(service.Runtime.Access)
		cloned.Services[index].Runtime.Metadata = cloneGuardCanonicalMap(service.Runtime.Metadata)
	}
	return cloned
}

func cloneGuardCanonicalMap(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	return cloneGuardCanonicalValue(value).(map[string]any)
}

func cloneGuardCanonicalValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, nested := range typed {
			out[key] = cloneGuardCanonicalValue(nested)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, nested := range typed {
			out[index] = cloneGuardCanonicalValue(nested)
		}
		return out
	default:
		return typed
	}
}

func stringFromGuardJSON(value any) string {
	text, _ := value.(string)
	return text
}

func guardInventoryProjectionAtCurrentPosition(current ServerRuntime, event ServerEvent) bool {
	return current.SourceAuthority == ServerEventAuthorityGuard && current.Generation == event.Generation &&
		current.SourceID == event.SourceID && current.SourceEpoch == event.SourceEpoch && current.SourceSequence == event.SourceSequence
}

// validateGuardInventoryCanonicalServer proves that the authenticated
// projection still targets the exact control-plane binding held under the
// aggregate lock. Guard cannot fill missing authority fields or adopt a
// partially bound legacy server.
func validateGuardInventoryCanonicalServer(current ServerRuntime, command GuardInventoryProjection) error {
	event, binding := command.Event, command.Event.Runtime
	if current.TenantID != event.TenantID || current.ID != event.ServerID ||
		current.Generation != event.Generation || current.WorkerID == "" ||
		current.WorkerID != event.SourceID || current.WorkerID != binding.WorkerID {
		return fmt.Errorf("%w: Guard inventory does not match the canonical server authority", ErrConflict)
	}
	if current.StackID != binding.StackID {
		return fmt.Errorf("%w: Guard inventory canonical server stack binding is missing or different", ErrConflict)
	}
	checks := []struct {
		name         string
		current      string
		incoming     string
		requireBound bool
	}{
		{name: "instance", current: current.InstanceID, incoming: binding.InstanceID},
		{name: "owner", current: current.OwnerSubjectID, incoming: binding.OwnerSubjectID, requireBound: true},
		{name: "lease", current: current.LeaseID, incoming: binding.LeaseID},
		{name: "node", current: current.NodeID, incoming: binding.NodeID, requireBound: true},
		{name: "provider", current: current.ProviderRef, incoming: binding.ProviderRef},
	}
	for _, check := range checks {
		if check.requireBound {
			if check.current == "" || check.current != check.incoming {
				return fmt.Errorf("%w: Guard inventory canonical server %s binding is missing or different", ErrConflict, check.name)
			}
			continue
		}
		// Guard observes the host, not control-plane placement. It never learns
		// the provider ref, the instance id, or a lease it was not handed, so an
		// empty incoming value means "not asserted" and must not be read as a
		// request to clear or change the canonical binding. Asserting a
		// different non-empty value stays a conflict. This mirrors the generic
		// Guard admission path in validateGuardBindings; without it every
		// provider-bound server rejects Guard inventory forever.
		if check.incoming != "" && check.incoming != check.current {
			return fmt.Errorf("%w: Guard inventory canonical server %s binding is missing or different", ErrConflict, check.name)
		}
	}
	return nil
}

func guardServiceRetainedControlState(service Service) string {
	for _, state := range []string{service.MigrationStatus, service.Status} {
		switch strings.ToLower(strings.TrimSpace(state)) {
		case guardServiceStateMigrating, guardServiceStateDeploying,
			guardServiceStatePendingVerification, guardServiceStateArchived:
			return strings.ToLower(strings.TrimSpace(state))
		}
	}
	return ""
}

func guardServiceUnavailableAccess(state string) map[string]any {
	reason := "migration_in_progress"
	if state == guardServiceStateArchived {
		reason = "service_archived"
	}
	return map[string]any{"mode": "unavailable", "reason_code": reason}
}

// guardInventoryServerObservationEvent removes authenticated placement
// bindings after the complete projection has been validated and digested. The
// generic aggregate command therefore receives only fields owned by Guard and
// can neither create nor update control-plane identity bindings.
func guardInventoryServerObservationEvent(event ServerEvent) ServerEvent {
	observation := event
	observation.Runtime.InstanceID = ""
	observation.Runtime.StackID = ""
	observation.Runtime.OwnerSubjectID = ""
	observation.Runtime.WorkerID = ""
	observation.Runtime.NodeID = ""
	observation.Runtime.LeaseID = ""
	observation.Runtime.ProviderRef = ""
	observation.Runtime.Name = ""
	observation.Runtime.LifecycleState = ""
	observation.Runtime.DesiredState = ""
	observation.Runtime.LifecycleReasonCode = ""
	observation.Runtime.DesiredReasonCode = ""
	observation.Runtime.DecommissionedAt = nil
	observation.ClearLifecycleReason = false
	observation.ClearDesiredReason = false
	return observation
}

func guardInventoryServerObservationEventWithExpectedServices(event ServerEvent, expected int64) ServerEvent {
	observation := guardInventoryServerObservationEvent(event)
	observation.Runtime.Metadata = cloneGuardCanonicalMap(observation.Runtime.Metadata)
	observation.Runtime.Metadata["service_projection_expected"] = expected
	return observation
}
