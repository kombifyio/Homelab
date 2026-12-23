package serviceregistry

import (
	"fmt"
	"strings"
)

// DesiredState is the user-owned target for one managed service. It is
// independent of what the agent currently observes and of health evidence.
type DesiredState string

// ObservedState is the measured runtime state of the service process. It maps
// onto the StackKits runtime-observation service status vocabulary.
type ObservedState string

// HealthState is measured health evidence. It is deliberately independent of
// ObservedState: a running service can be unhealthy, and a stopped service has
// no health evidence at all.
type HealthState string

// ManagementState answers who owns the service definition. It is a separate
// axis from every measured dimension and from the inventory Source: Source says
// which pipeline reported the row, ManagementState says whether a declared
// target configuration exists for it at all.
//
//	managed  - rolled out by us through StackKits/PaaS. The declared target
//	           comes from the kit contract, so desired state and drift
//	           comparison are defined.
//	observed - discovered on a server we watch. There is no declared target, so
//	           desired state is not applicable and drift is undefined.
type ManagementState string

// MutationLockState is the owner-declared guardrail dimension. It is
// independent of every measured dimension on purpose: a locked service keeps
// running and keeps reporting its real observed state and health. The lock only
// answers whether the control plane may mutate the service.
//
//	unlocked - governed mutations are admissible.
//	locked   - every mutating operation is refused fail-closed, including the
//	           stack-scoped apply and drift_reconcile paths. Reads stay allowed.
type MutationLockState string

const (
	DesiredRunning DesiredState = "running"
	DesiredStopped DesiredState = "stopped"

	ObservedRunning  ObservedState = "running"
	ObservedStopped  ObservedState = "stopped"
	ObservedStarting ObservedState = "starting"
	ObservedError    ObservedState = "error"
	ObservedUnknown  ObservedState = "unknown"

	HealthHealthy     HealthState = "healthy"
	HealthUnhealthy   HealthState = "unhealthy"
	HealthStarting    HealthState = "starting"
	HealthNotRequired HealthState = "not-required"
	HealthUnknown     HealthState = "unknown"

	ManagementManaged  ManagementState = "managed"
	ManagementObserved ManagementState = "observed"

	MutationUnlocked MutationLockState = "unlocked"
	MutationLocked   MutationLockState = "locked"
)

// Inventory source vocabulary. `source` is the provenance axis: which pipeline
// last reported this row. It is deliberately NOT the management axis, and it is
// also not the StackKits evidence-provenance vocabulary
// (local-runtime|standard-process|verified-apply-evidence), which describes how
// strong an apply evidence record is and lives on the StackKits side.
const (
	// SourceObserved is a service discovered without a declared contract, and
	// the fail-closed default for a row whose provenance is unknown.
	SourceObserved = "observed"
	// SourceStackKitsInventory is an authenticated Guard runtime observation of
	// a StackKits-deployed service.
	SourceStackKitsInventory = "stackkits-inventory"
	// ComposeDaemonMeasurementV1 means Guard matched one regular container
	// to one daemon declaration in a complete Docker listing.
	ComposeDaemonMeasurementV1 = "compose-daemon/v1"
	ComposeDaemonEvidenceV1    = "compose_daemon_v1"
	// SourceStackKitOutputs is the StackKits apply/job output projection.
	SourceStackKitOutputs = "stackkit_outputs"
	// SourceHomelabRegistry is a user-declared service target created through
	// Homelab's registry API before StackKits has reported runtime evidence.
	// New declarations use the Homelab spelling; persisted legacy sources remain readable.
	SourceHomelabRegistry       = "homelab-registry"
	SourceHomelabRegistryLegacy = "techstack-registry"
	// SourceLegacyRegistryBackfill is the bounded read-through projection of
	// pre-aggregate registry rows.
	SourceLegacyRegistryBackfill = "legacy-registry-backfill"
)

// LegacyCustomServiceType is the legacy PocketBase marker for a service a user
// imported by hand. It never had a declared contract.
const LegacyCustomServiceType = "custom"

// ReasonDesiredStateNotApplicable is returned when a caller tries to declare a
// target state for a service that has no declared contract.
const ReasonDesiredStateNotApplicable = "desired_state_not_applicable_for_observed_service"

var managementStates = map[ManagementState]bool{
	ManagementManaged: true, ManagementObserved: true,
}

var mutationLockStates = map[MutationLockState]bool{
	MutationUnlocked: true, MutationLocked: true,
}

// WorkflowArchived is the terminal control-plane workflow state.
const WorkflowArchived = "archived"

var desiredStates = map[DesiredState]bool{
	DesiredRunning: true, DesiredStopped: true,
}

var observedStates = map[ObservedState]bool{
	ObservedRunning: true, ObservedStopped: true, ObservedStarting: true,
	ObservedError: true, ObservedUnknown: true,
}

var healthStates = map[HealthState]bool{
	HealthHealthy: true, HealthUnhealthy: true, HealthStarting: true,
	HealthNotRequired: true, HealthUnknown: true,
}

// ValidateDesiredState rejects values outside the user-owned target vocabulary.
func ValidateDesiredState(value string) error {
	state := DesiredState(strings.TrimSpace(value))
	if !desiredStates[state] {
		return fmt.Errorf("unknown service desired state %q", state)
	}
	return nil
}

// ValidateObservedState rejects values outside the measured runtime vocabulary.
func ValidateObservedState(value string) error {
	state := ObservedState(strings.TrimSpace(value))
	if !observedStates[state] {
		return fmt.Errorf("unknown service observed state %q", state)
	}
	return nil
}

// ValidateHealthState rejects values outside the measured health vocabulary.
func ValidateHealthState(value string) error {
	state := HealthState(strings.TrimSpace(value))
	if !healthStates[state] {
		return fmt.Errorf("unknown service health state %q", state)
	}
	return nil
}

// ValidateManagementState rejects values outside the ownership vocabulary.
func ValidateManagementState(value string) error {
	state := ManagementState(strings.TrimSpace(value))
	if !managementStates[state] {
		return fmt.Errorf("unknown service management state %q", state)
	}
	return nil
}

// ValidateSource rejects values outside the closed inventory-source vocabulary.
func ValidateSource(value string) error {
	if !isServiceSource(normalize(value)) {
		return fmt.Errorf("unknown service source %q", strings.TrimSpace(value))
	}
	return nil
}

// CanonicalSource projects a reported provenance onto the closed vocabulary. An
// unrecognized or absent provenance is `observed`: it proves nothing about a
// declared contract, so it must not claim one.
func CanonicalSource(value string) string {
	if normalized := normalize(value); isServiceSource(normalized) {
		return normalized
	}
	return SourceObserved
}

func isServiceSource(value string) bool {
	switch value {
	case SourceObserved, SourceStackKitsInventory, SourceStackKitOutputs, SourceHomelabRegistry, SourceHomelabRegistryLegacy, SourceLegacyRegistryBackfill:
		return true
	default:
		return false
	}
}

// ManagementStateForSource is THE rule that decides ownership for a service
// aggregate row. It is evaluated once at the write boundary and persisted;
// no reader recomputes it.
//
// Only the `observed` provenance means "discovered, no declared target". Every
// other source in the vocabulary is produced by a declared control-plane or
// StackKits/PaaS pipeline of ours, so a target contract exists.
func ManagementStateForSource(source string) ManagementState {
	if normalize(source) == string(ManagementObserved) {
		return ManagementObserved
	}
	return ManagementManaged
}

// ManagementStateForLegacyRecord is the same rule extended with the two legacy
// markers that predate the `source` column: a legacy `status` of `observed` and
// the hand-imported `custom` service type. It exists for exactly two callers -
// the PocketBase compatibility bridge, which has no source column at all, and
// the 074 backfill, which must reproduce the historical read-time derivation so
// no stored row changes meaning. Aggregate writes use ManagementStateForSource.
func ManagementStateForLegacyRecord(source, status, serviceType string) ManagementState {
	if ManagementStateForSource(source) == ManagementObserved {
		return ManagementObserved
	}
	if normalize(status) == string(ManagementObserved) || normalize(serviceType) == LegacyCustomServiceType {
		return ManagementObserved
	}
	return ManagementManaged
}

// CanonicalManagementState projects a reported ownership claim onto the
// vocabulary. Anything unreadable falls back to `observed`: claiming a contract
// we cannot prove would let drift comparison run against fiction.
func CanonicalManagementState(value string) ManagementState {
	state := ManagementState(normalize(value))
	if managementStates[state] {
		return state
	}
	return ManagementObserved
}

// CanonicalMutationLockState projects a stored or supplied lock value onto the
// closed vocabulary. An unknown value reads as unlocked, because a guardrail we
// cannot interpret must never silently block an owner's operations; the write
// boundary rejects unknown values before they can be stored.
func CanonicalMutationLockState(value string) MutationLockState {
	state := MutationLockState(normalize(value))
	if mutationLockStates[state] {
		return state
	}
	return MutationUnlocked
}

// MutationLockAdmitsMutation reports whether a governed mutating operation may
// proceed against a service in this lock state.
func MutationLockAdmitsMutation(state MutationLockState) bool {
	return CanonicalMutationLockState(string(state)) != MutationLocked
}

// DesiredStateApplicable reports whether a declared target state has any
// meaning for a service. Only a managed service has a kit contract to compare
// against, so drift comparison is defined for managed services only.
func DesiredStateApplicable(state ManagementState) bool {
	return CanonicalManagementState(string(state)) == ManagementManaged
}

// CanonicalDesiredState projects agent-reported and legacy intent onto the
// canonical target vocabulary. An unreadable or absent intent stays running,
// which is the column default the registry has always used.
func CanonicalDesiredState(value string) DesiredState {
	switch normalize(value) {
	case "stopped", "stop", "stopping", "exited", "dead", "down", "absent", WorkflowArchived:
		return DesiredStopped
	default:
		return DesiredRunning
	}
}

// CanonicalObservedState projects agent-reported runtime status onto the
// StackKits service status vocabulary. Anything that is not measured evidence
// becomes unknown rather than an optimistic green value.
func CanonicalObservedState(value string) ObservedState {
	switch normalize(value) {
	case "running", "ready", "up", "healthy", "reachable", "active", "observed":
		return ObservedRunning
	case "stopped", "stop", "exited", "dead", "down", WorkflowArchived:
		return ObservedStopped
	case "starting", "created", "restarting", "pending", "deploying", "initializing",
		"migrating", "pending_verification":
		return ObservedStarting
	case "failed", "error", "unhealthy", "crashed", "degraded":
		return ObservedError
	default:
		return ObservedUnknown
	}
}

// CanonicalHealthState projects measured health evidence onto the StackKits
// health vocabulary.
//
// runtimehealth reports `reachable` when a service endpoint answers (for
// example with a redirect or login gate) without a health probe having passed.
// That proves reachability, not health and not startup, so it projects to
// `unknown` (health not measured) instead of claiming healthy or staying
// permanently in `starting`.
func CanonicalHealthState(value string) HealthState {
	switch normalize(value) {
	case "healthy", "ok", "pass", "passing", "up":
		return HealthHealthy
	case "unhealthy", "error", "failed", "critical", "down":
		return HealthUnhealthy
	case "starting", "created", "restarting", "pending", "initializing", "deploying":
		return HealthStarting
	case "not-required", "not_required", "none", "disabled", "n/a":
		return HealthNotRequired
	default:
		return HealthUnknown
	}
}

// DeriveStatus returns the legacy services.status projection for one observed
// state. Status describes what the runtime is doing; it is never the health
// value. Callers must let a retained control-plane workflow state win.
func DeriveStatus(observed ObservedState) string {
	if !observedStates[observed] {
		return string(ObservedUnknown)
	}
	return string(observed)
}

// RetainedWorkflowState returns the control-plane workflow state held by a
// legacy status or migration status value, or an empty string when none is
// held. A retained workflow state always wins over the derived status
// projection and over measured access evidence. `archived` is terminal and
// therefore wins over any other retained value.
func RetainedWorkflowState(values ...string) string {
	held := ""
	for _, value := range values {
		normalized := normalize(value)
		if !isControlPlaneWorkflowState(normalized) {
			continue
		}
		if normalized == WorkflowArchived {
			return normalized
		}
		if held == "" {
			held = normalized
		}
	}
	return held
}

func isControlPlaneWorkflowState(value string) bool {
	switch value {
	case "migrating", "deploying", "pending_verification", WorkflowArchived:
		return true
	default:
		return false
	}
}

func normalize(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}
