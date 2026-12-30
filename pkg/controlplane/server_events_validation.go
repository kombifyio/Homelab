package controlplane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

//nolint:gocyclo // The aggregate validator enumerates independent state invariants.
func validateServerEventHead(server ServerRuntime) error {
	if strings.TrimSpace(server.OwnerSubjectID) == "" {
		return fmt.Errorf("%w: server owner subject is required", ErrConflict)
	}
	if err := serverregistry.ValidateLifecycleState(server.LifecycleState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serverregistry.ValidateConnectionState(server.ConnectionState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serverregistry.ValidateHealthState(server.HealthState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serverregistry.ValidateDesiredState(server.DesiredState); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := serverregistry.ValidateRuntimeTarget(server.RuntimeTarget, server.LeaseID); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if server.LastOutcome == nil {
		if server.OutcomeChangedAt != nil {
			return fmt.Errorf("%w: server outcome timestamp requires a persisted outcome", ErrConflict)
		}
	} else {
		if server.OutcomeChangedAt == nil {
			return fmt.Errorf("%w: persisted server outcome requires a changed timestamp", ErrConflict)
		}
		if err := outcome.Validate(*server.LastOutcome); err != nil {
			return fmt.Errorf("%w: invalid persisted server outcome: %v", ErrConflict, err)
		}
	}
	for dimension, reason := range map[string]string{
		"lifecycle": server.LifecycleReasonCode,
		"desired":   server.DesiredReasonCode, "connection": server.ConnectionReasonCode,
		serverEventHealthDimension: server.HealthReasonCode,
	} {
		if reason != strings.TrimSpace(reason) || len(reason) > 128 {
			return fmt.Errorf("%w: server %s reason code must be trimmed and at most 128 bytes", ErrConflict, dimension)
		}
	}
	switch serverregistry.LifecycleState(strings.TrimSpace(server.LifecycleState)) {
	case serverregistry.LifecycleDecommissioning:
		if server.DesiredState != string(serverregistry.DesiredAbsent) {
			return fmt.Errorf("%w: decommissioning requires desired state absent", ErrConflict)
		}
		if server.DecommissionedAt != nil {
			return fmt.Errorf("%w: decommissioned timestamp requires terminal lifecycle evidence", ErrConflict)
		}
	case serverregistry.LifecycleDecommissioned:
		if server.DesiredState != string(serverregistry.DesiredAbsent) {
			return fmt.Errorf("%w: decommissioned requires desired state absent", ErrConflict)
		}
		if server.DecommissionedAt == nil {
			return fmt.Errorf("%w: decommissioned requires terminal timestamp evidence", ErrConflict)
		}
	default:
		if server.DecommissionedAt != nil {
			return fmt.Errorf("%w: decommissioned timestamp is only valid for terminal lifecycle", ErrConflict)
		}
	}
	return nil
}

func validateGuardBindings(current ServerRuntime, patch ServerRuntime) error {
	checks := []struct{ name, current, incoming string }{
		{"instance", current.InstanceID, patch.InstanceID},
		{"stack", current.StackID, patch.StackID},
		{"owner", current.OwnerSubjectID, patch.OwnerSubjectID},
		{"worker", current.WorkerID, patch.WorkerID},
		{"node", current.NodeID, patch.NodeID},
		{"lease", current.LeaseID, patch.LeaseID},
		{"provider", current.ProviderRef, patch.ProviderRef},
		{serverEventNameBinding, current.Name, patch.Name},
	}
	for _, check := range checks {
		if incoming := strings.TrimSpace(check.incoming); incoming != "" && incoming != strings.TrimSpace(check.current) {
			return fmt.Errorf("%w: Guard cannot change server %s binding", ErrConflict, check.name)
		}
	}
	return nil
}

//nolint:gocyclo // The authority validator enumerates the complete forbidden observation surface.
func validateControlPlaneObservationPatch(current *ServerRuntime, patch ServerRuntime, event ServerEvent) error {
	if event.Inventory != nil {
		return fmt.Errorf("%w: control plane cannot write Guard inventory", ErrConflict)
	}
	if current == nil {
		if patch.ConnectionReasonCode != "" || patch.HealthReasonCode != "" ||
			event.ClearConnectionReason || event.ClearHealthReason {
			return fmt.Errorf("%w: control plane cannot mutate Guard connection or health reasons", ErrConflict)
		}
		if connection := strings.TrimSpace(patch.ConnectionState); connection != "" && connection != string(serverregistry.ConnectionPending) {
			return fmt.Errorf("%w: initial connection state must be pending until Guard evidence arrives", ErrConflict)
		}
		if health := strings.TrimSpace(patch.HealthState); health != "" && health != string(serverregistry.HealthUnknown) {
			return fmt.Errorf("%w: initial health state must be unknown until Guard evidence arrives", ErrConflict)
		}
		if patch.LastHeartbeatAt != nil || len(patch.Channels) > 0 {
			return fmt.Errorf("%w: initial heartbeat and channels require Guard evidence", ErrConflict)
		}
		return nil
	}
	if registrySweeperDemotionPatch(event, patch) {
		return nil
	}
	if patch.ConnectionReasonCode != "" || patch.HealthReasonCode != "" ||
		event.ClearConnectionReason || event.ClearHealthReason {
		return fmt.Errorf("%w: control plane cannot mutate Guard connection or health reasons", ErrConflict)
	}
	if strings.TrimSpace(patch.ConnectionState) != "" || strings.TrimSpace(patch.HealthState) != "" ||
		patch.LastHeartbeatAt != nil || len(patch.Channels) > 0 {
		return fmt.Errorf("%w: control plane cannot mutate Guard observation state", ErrConflict)
	}
	return nil
}

// registrySweeperDemotionPatch admits the narrow control-plane write that ages
// Guard connection/health without occupying the Guard source sequence or
// rewriting LastHeartbeatAt. Binding-change events remain the only path that
// zeros the Guard checkpoint.
func registrySweeperDemotionPatch(event ServerEvent, patch ServerRuntime) bool {
	if strings.TrimSpace(event.Source) != serverregistry.SweeperSource {
		return false
	}
	if event.Inventory != nil || patch.LastHeartbeatAt != nil || len(patch.Channels) > 0 ||
		event.ClearConnectionReason || event.ClearHealthReason {
		return false
	}
	switch serverregistry.ConnectionState(strings.TrimSpace(patch.ConnectionState)) {
	case serverregistry.ConnectionStale, serverregistry.ConnectionOffline:
		return true
	default:
		return false
	}
}

//nolint:gocyclo // The schema validator enumerates admitted metadata, channel, and inventory fields.
func validateGuardObservationPayload(patch ServerRuntime, inventory *ServerInventoryEvent) error {
	allowedMetadata := map[string]bool{
		"agent_version": true, "authority": true, "domain": true, "endpoints": true,
		serverEventHostKey: true, "guard_inventory_material_digest": true,
		"inventory_observed_at": true, "inventory_source": true,
		"observed_host_state": true, "runtime_agent_id": true, "runtime_convergence": true,
		// The two provenance halves of the service model. Both are measured by
		// the Guard on the host, so they belong to observation authority: they
		// say whether a StackKit manifest was found and whether unmanaged
		// service discovery ran at all, which is what makes an empty service
		// set explainable rather than merely empty.
		"service_discovery_observed": true, "stackkit_manifest_observed": true,
		"service_projection_expected": true, "stackkit": true,
		"stackkit_mode": true, "stackkit_version": true,
		// Server maintenance facts the Guard measures on the host: the kernel
		// boot id, the domain-separated machine-id digest (never the raw id),
		// whether the agent can run the StackKits host commands, and whether
		// the Guard supports relayed interactive PTY terminals.
		"host_boot_id": true, "host_machine_id_sha256": true, "host_maintenance": true,
		"guard_terminal_relay": true,
		// The changing commands that had ended before the measurement began.
		"measured_after_commands": true,
		// How the authenticated request proved the Guard's identity (host_key
		// or legacy_bearer); the control plane derives it from the proof that
		// admitted the observation.
		"identity_binding": true,
	}
	for key, value := range patch.Metadata {
		if !allowedMetadata[strings.ToLower(strings.TrimSpace(key))] {
			return fmt.Errorf("%w: Guard metadata key %q is outside observation authority", ErrConflict, key)
		}
		if strings.EqualFold(strings.TrimSpace(key), "identity_binding") {
			if binding, _ := value.(string); binding != IdentityBindingHostKey && binding != IdentityBindingLegacyBearer {
				return fmt.Errorf("%w: Guard metadata identity_binding is outside the canonical values", ErrConflict)
			}
		}
	}
	if err := validateSecretFreeObservation(patch.Metadata, "metadata"); err != nil {
		return err
	}
	for _, channel := range patch.Channels {
		if !validGuardChannelType(channel.Type) || !validGuardChannelRole(channel.Role) || !validGuardChannelState(channel.State) {
			return fmt.Errorf("%w: Guard channel type, role, or state is outside the canonical schema", ErrConflict)
		}
		if strings.TrimSpace(channel.EndpointRef) != "" {
			return fmt.Errorf("%w: Guard channels must use server-side access references", ErrConflict)
		}
		for key, value := range channel.Metadata {
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "authenticated":
				if _, ok := value.(bool); !ok {
					return fmt.Errorf("%w: Guard channel authenticated metadata must be boolean", ErrConflict)
				}
			case "provenance":
				provenance, ok := value.(string)
				if !ok || !validGuardChannelProvenance(provenance) {
					return fmt.Errorf("%w: Guard channel provenance is not a canonical value", ErrConflict)
				}
			default:
				return fmt.Errorf("%w: Guard channel metadata key %q is not secret-free", ErrConflict, key)
			}
		}
		if err := validateSecretFreeObservation(channel.Metadata, "channel.metadata"); err != nil {
			return err
		}
	}
	if inventory != nil {
		for key := range inventory.Inventory {
			switch strings.ToLower(strings.TrimSpace(key)) {
			case serverEventHostKey, "services", "channels", "endpoints", "deployment", "runtime_convergence":
			default:
				return fmt.Errorf("%w: Guard inventory key %q is outside the canonical schema", ErrConflict, key)
			}
		}
		if err := validateSecretFreeObservation(inventory.Inventory, "inventory"); err != nil {
			return err
		}
	}
	return nil
}

func validateSecretFreeObservation(value any, path string) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%w: %s is not a JSON observation: %v", ErrConflict, path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var normalized any
	if err := decoder.Decode(&normalized); err != nil {
		return fmt.Errorf("%w: %s is not a JSON observation: %v", ErrConflict, path, err)
	}
	return validateSecretFreeJSON(normalized, path)
}

// SecretFreeLabels keeps the container labels an observation may carry and
// names the ones it leaves out. A container's author chooses its label names
// and values: one that reads like a secret (a router named
// "stackkit-photos-app-credential") must not refuse the whole inventory of its
// server.
func SecretFreeLabels(labels map[string]string) (kept map[string]string, omitted []string) {
	kept = make(map[string]string, len(labels))
	for key, value := range labels {
		if validateSecretFreeJSON(map[string]any{key: value}, "labels") != nil {
			omitted = append(omitted, key)
			continue
		}
		kept[key] = value
	}
	sort.Strings(omitted)
	return kept, omitted
}

//nolint:gocyclo // Recursive validation checks each supported JSON shape and secret pattern.
func validateSecretFreeJSON(value any, path string) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			normalized := strings.ToLower(strings.TrimSpace(key))
			for _, forbidden := range []string{"password", "passwd", "secret", "token", "credential", "private_key", "auth_hint"} {
				if strings.Contains(normalized, forbidden) {
					return fmt.Errorf("%w: %s.%s is not secret-free", ErrConflict, path, key)
				}
			}
			if err := validateSecretFreeJSON(nested, path+"."+key); err != nil {
				return err
			}
		}
	case []any:
		for index, nested := range typed {
			if err := validateSecretFreeJSON(nested, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
	case string:
		trimmed := strings.TrimSpace(typed)
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "-----begin ") && strings.Contains(lower, "private key-----") {
			return fmt.Errorf("%w: %s contains private key material", ErrConflict, path)
		}
		if parsed, err := url.Parse(trimmed); err == nil && parsed.IsAbs() &&
			(parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "") {
			return fmt.Errorf("%w: %s contains credential-bearing URL material", ErrConflict, path)
		}
	}
	return nil
}

func validGuardChannelProvenance(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "guard", "operator", "stackkit-access-manifest", "custom-domain", "lan", "kombify-relay", "tunnel":
		return true
	default:
		return false
	}
}

func validGuardChannelType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "guard-api", "grpc", "grpc-mtls", "ssh", "http", "https", "tunnel", "kombify-relay":
		return true
	default:
		return false
	}
}

func validGuardChannelRole(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "primary", "fallback":
		return true
	default:
		return false
	}
}

func validGuardChannelState(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(serverregistry.ConnectionConnected), "available", "ok", string(serverregistry.HealthHealthy),
		string(serverregistry.ConnectionDegraded), string(serverregistry.ConnectionStale),
		string(serverregistry.ConnectionOffline), "unavailable", string(serverregistry.HealthUnknown):
		return true
	default:
		return false
	}
}

func runtimeBindingsChanged(current ServerRuntime, patch ServerRuntime) bool {
	checks := [][2]string{
		{current.WorkerID, patch.WorkerID},
		{current.NodeID, patch.NodeID},
		{current.LeaseID, patch.LeaseID},
		{current.ProviderRef, patch.ProviderRef},
	}
	for _, check := range checks {
		if incoming := strings.TrimSpace(check[1]); incoming != "" && incoming != strings.TrimSpace(check[0]) {
			return true
		}
	}
	return false
}

func guardEventIsStale(current ServerRuntime, event ServerEvent) bool {
	if current.SourceEpoch == "" {
		return false
	}
	if current.SourceID != event.SourceID || current.SourceAuthority != ServerEventAuthorityGuard {
		return true
	}
	if current.SourceEpoch == event.SourceEpoch {
		return event.SourceSequence <= current.SourceSequence ||
			(current.SourceObservedAt != nil && event.ObservedAt.Before(*current.SourceObservedAt))
	}
	// A process restart starts a fresh epoch at sequence 1. Once accepted, a
	// delayed request from a superseded epoch (which necessarily has sequence
	// greater than 1, except its first request) cannot take ownership back.
	return event.SourceSequence != 1 ||
		(current.SourceObservedAt != nil && !event.ObservedAt.After(*current.SourceObservedAt))
}
