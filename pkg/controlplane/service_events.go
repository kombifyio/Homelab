package controlplane

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const (
	// ServiceEventAuthorityControlPlane owns user intent: desired state,
	// identity bindings, and the control-plane workflow columns.
	ServiceEventAuthorityControlPlane = "control-plane"
	// ServiceEventAuthorityGuard owns authenticated runtime observations only.
	ServiceEventAuthorityGuard = "guard"

	serviceDimensionDesired    = "desired"
	serviceDimensionObserved   = "observed"
	serviceDimensionHealth     = "health"
	serviceDimensionManagement = "management"
	serviceDimensionLock       = "mutation_lock"

	serviceInstanceDefault = "default"
	serviceSourceObserved  = serviceregistry.SourceObserved
	serviceEvidenceSource  = "source"
)

// ServiceStateTransition is one immutable, per-dimension state change of a
// service aggregate. It mirrors ServerStateTransition and is only ever written
// for a dimension that actually changed.
type ServiceStateTransition struct {
	ID         int64
	TenantID   string
	ServiceID  string
	Dimension  string
	FromState  string
	ToState    string
	ReasonCode string
	Source     string
	ObservedAt time.Time
	Evidence   map[string]any
	CreatedAt  time.Time
}

// ServiceEvent is an authority-labeled mutation against one service aggregate.
//
// Guard events carry measured observation only; they may seed desired state
// when the aggregate is created but can never mutate an existing intent.
// Control-plane events carry intent and identity but never observation.
type ServiceEvent struct {
	TenantID  string
	ServiceID string
	// ExpectedRevision is a strict compare-and-swap assertion when set: zero
	// means "the aggregate must not exist yet". A nil value accepts whatever
	// revision the aggregate row lock produced, because a measured observation
	// cannot know the revision it is racing and is already serialized by that
	// lock.
	ExpectedRevision *int64
	ExpectedServerID string
	Authority        string
	Source           string
	ObservedAt       time.Time
	// Runtime is a partial patch. Empty string fields are "not asserted" and
	// retain the stored value.
	Runtime ServiceRuntime
	// NodeID, URL, and MigrationStatus are the legacy compatibility columns of
	// the same physical row. They are written by the same boundary so no caller
	// has to touch the services table directly.
	NodeID          string
	URL             string
	MigrationStatus string
	ReasonCode      string
	Evidence        map[string]any
	// EnforceIdentityBinding rejects an event whose identity bindings differ
	// from the stored aggregate instead of silently rebinding the row.
	EnforceIdentityBinding bool
	// FreshnessOnlyUnchanged treats a command that changes nothing but
	// freshness (observed_at and the inventoryMaterialDigest freshness keys)
	// as an unchanged replay. The Guard inventory projection sets it: the
	// snapshot of the row's inventory revision carries that freshness instead
	// (serviceInventorySeenAtSQL).
	FreshnessOnlyUnchanged bool
	// KeepsIntent marks a control-plane event that changes what kombify may do
	// and not what the service should be. A command already on its way still has
	// its receipt recorded; without this it would count as a newer intent.
	KeepsIntent bool
}

// ServiceEventResult reports the exact write the boundary performed. Applied is
// false when the command was a byte-identical replay: the head keeps its
// revision and no transition row is written.
type ServiceEventResult struct {
	Service     *ServiceRuntime
	Revision    int64
	Status      string
	Transitions []ServiceStateTransition
	Applied     bool
}

// serviceAggregateHead is the stored service row, including the legacy
// compatibility columns that are not part of the canonical runtime projection.
type serviceAggregateHead struct {
	Runtime         ServiceRuntime
	Revision        int64
	Status          string
	MigrationStatus string
	NodeID          string
	URL             string
	Exists          bool
}

type preparedServiceEvent struct {
	head        serviceAggregateHead
	transitions []ServiceStateTransition
	applied     bool
}

func prepareServiceEvent(current *serviceAggregateHead, event ServiceEvent, now time.Time) (*preparedServiceEvent, error) {
	event = normalizeServiceEvent(event, now)
	if err := validateServiceEventEnvelope(event); err != nil {
		return nil, err
	}
	if err := validateCurrentServiceEvent(current, event); err != nil {
		return nil, err
	}

	next := baseServiceHead(current, event, now)
	applyServicePatch(&next, current, event)
	applyServiceMutationLock(&next, event, now)
	syncServiceMaterialRevision(&next, current)
	if err := validateServiceDesiredIntentApplies(next, event); err != nil {
		return nil, err
	}
	if err := validateServiceEventHead(next); err != nil {
		return nil, err
	}
	transitions := serviceEventTransitions(current, next, event)
	if len(transitions) == 0 && current != nil && current.Exists && (serviceHeadUnchanged(*current, next) ||
		(event.Authority == ServiceEventAuthorityGuard && event.FreshnessOnlyUnchanged && serviceHeadUnchangedButFreshness(*current, next))) {
		return &preparedServiceEvent{head: *current, applied: false}, nil
	}
	mechanicalRestamp := len(transitions) == 0 && current != nil && current.Exists &&
		event.Authority == ServiceEventAuthorityGuard && event.FreshnessOnlyUnchanged &&
		serviceHeadMechanicalInventoryRestamp(*current, next)
	next.Revision++
	if event.Authority == ServiceEventAuthorityControlPlane && !event.KeepsIntent && (ServiceContainerIdentity(next.Runtime) != "" || next.Runtime.Metadata["application_adoption"] != nil || event.Runtime.DesiredState != "") {
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata["application_intent_revision"] = next.Revision
	}
	if mechanicalRestamp {
		materialRevision := current.Revision
		if curMat, ok := inventoryMetadataInt64(current.Runtime.Metadata, ServiceMaterialRevisionKey); ok && curMat > 0 && curMat <= current.Revision {
			materialRevision = curMat
		}
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata[ServiceMaterialRevisionKey] = materialRevision
	} else if next.Runtime.Metadata != nil {
		delete(next.Runtime.Metadata, ServiceMaterialRevisionKey)
	}
	next.Runtime.UpdatedAt = now.UTC()
	return &preparedServiceEvent{head: next, transitions: transitions, applied: true}, nil
}

func normalizeServiceEvent(event ServiceEvent, now time.Time) ServiceEvent {
	event.TenantID = strings.TrimSpace(event.TenantID)
	event.ServiceID = strings.TrimSpace(event.ServiceID)
	event.Authority = strings.TrimSpace(event.Authority)
	event.Source = strings.TrimSpace(event.Source)
	event.ReasonCode = strings.TrimSpace(event.ReasonCode)
	if event.Source == "" {
		event.Source = event.Authority
	}
	if event.ObservedAt.IsZero() {
		event.ObservedAt = now.UTC()
	} else {
		event.ObservedAt = event.ObservedAt.UTC()
	}
	return event
}

func validateServiceEventEnvelope(event ServiceEvent) error {
	if event.TenantID == "" || event.ServiceID == "" {
		return fmt.Errorf("controlplane: service event tenant and service id required")
	}
	if event.Authority != ServiceEventAuthorityControlPlane && event.Authority != ServiceEventAuthorityGuard {
		return fmt.Errorf("%w: unsupported service event authority %q", ErrConflict, event.Authority)
	}
	if len(event.Source) > 128 || len(event.ReasonCode) > 128 {
		return fmt.Errorf("%w: service event source and reason code are bounded to 128 bytes", ErrConflict)
	}
	patch := event.Runtime
	if trimmed := strings.TrimSpace(patch.TenantID); trimmed != "" && trimmed != event.TenantID {
		return fmt.Errorf("%w: service event tenant does not match runtime patch", ErrConflict)
	}
	if trimmed := strings.TrimSpace(patch.ID); trimmed != "" && trimmed != event.ServiceID {
		return fmt.Errorf("%w: service event id does not match runtime patch", ErrConflict)
	}
	if event.Authority == ServiceEventAuthorityControlPlane &&
		(strings.TrimSpace(patch.ObservedState) != "" || strings.TrimSpace(patch.HealthState) != "") {
		return fmt.Errorf("%w: control plane cannot mutate measured service observation", ErrConflict)
	}
	if event.Authority == ServiceEventAuthorityGuard && serviceregistry.PlacementIntentPresent(patch.Placement) {
		return fmt.Errorf("%w: Guard cannot mutate service placement", ErrConflict)
	}
	// The mutation lock is an owner guardrail, not an observation. Guard reports
	// what it measures and must never assert or clear it, and an unknown lock
	// value is rejected here rather than silently normalized away.
	if lock := strings.TrimSpace(string(patch.MutationLock.State)); lock != "" {
		if event.Authority != ServiceEventAuthorityControlPlane {
			return fmt.Errorf("%w: Guard cannot mutate the service mutation lock", ErrConflict)
		}
		if string(serviceregistry.CanonicalMutationLockState(lock)) != strings.ToLower(lock) {
			return fmt.Errorf("%w: unsupported service mutation lock state %q", ErrConflict, lock)
		}
	}
	if len(patch.MutationLock.ReasonCode) > 128 || len(patch.MutationLock.Actor) > 256 {
		return fmt.Errorf("%w: service mutation lock reason and actor are bounded", ErrConflict)
	}
	return nil
}

func validateCurrentServiceEvent(current *serviceAggregateHead, event ServiceEvent) error {
	if err := validateServiceEventRevision(current, event); err != nil {
		return err
	}
	if expected := event.ExpectedServerID; expected != "" &&
		(current == nil || !current.Exists || current.Runtime.ServerID != expected ||
			serviceregistry.NormalizePlacement(current.Runtime.ServerID, current.Runtime.Placement).TargetKind != serviceregistry.TargetKindServer) {
		return fmt.Errorf("%w: service placement changed", ErrConflict)
	}
	if current != nil && current.Exists {
		if current.Runtime.TenantID != event.TenantID || current.Runtime.ID != event.ServiceID {
			return fmt.Errorf("%w: service event aggregate identity mismatch", ErrConflict)
		}
		if event.EnforceIdentityBinding {
			if err := validateServiceIdentityBinding(*current, event); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateServiceEventRevision(current *serviceAggregateHead, event ServiceEvent) error {
	if event.ExpectedRevision == nil {
		return nil
	}
	if current == nil || !current.Exists {
		if *event.ExpectedRevision != 0 {
			return fmt.Errorf("%w: expected service revision %d for creation", ErrConflict, *event.ExpectedRevision)
		}
		return nil
	}
	if *event.ExpectedRevision != current.Revision {
		return fmt.Errorf("%w: service revision is %d, expected %d", ErrConflict, current.Revision, *event.ExpectedRevision)
	}
	return nil
}

// validateServiceIdentityBinding proves the command still targets the exact
// stored identity. It mirrors the tenant-bound upsert guard the Guard
// inventory projection used before the aggregate owned the write.
//
//nolint:gocyclo // The binding guard enumerates every identity column of the row.
func validateServiceIdentityBinding(current serviceAggregateHead, event ServiceEvent) error {
	patch := event.Runtime
	if stack := strings.TrimSpace(patch.StackID); stack != "" && stack != current.Runtime.StackID {
		return fmt.Errorf("%w: service identity belongs to another stack", ErrConflict)
	}
	if node := strings.TrimSpace(event.NodeID); node != "" && current.NodeID != "" && node != current.NodeID {
		return fmt.Errorf("%w: service identity belongs to another node", ErrConflict)
	}
	if server := strings.TrimSpace(patch.ServerID); server != "" && current.Runtime.ServerID != "" &&
		server != current.Runtime.ServerID {
		return fmt.Errorf("%w: service identity belongs to another server", ErrConflict)
	}
	if key := normalizeServiceState(patch.ServiceKey); key != "" && key != normalizeServiceState(current.Runtime.ServiceKey) {
		return fmt.Errorf("%w: service identity belongs to another service key", ErrConflict)
	}
	if instance := normalizeServiceState(patch.ServiceInstance); instance != "" &&
		instance != normalizeServiceState(current.Runtime.ServiceInstance) {
		return fmt.Errorf("%w: service identity belongs to another service instance", ErrConflict)
	}
	if source := normalizeServiceState(patch.Source); source != "" && normalizeServiceState(current.Runtime.Source) != "" &&
		source != normalizeServiceState(current.Runtime.Source) {
		return fmt.Errorf("%w: service identity belongs to another inventory source", ErrConflict)
	}
	if serviceregistry.PlacementIntentPresent(patch.Placement) &&
		!serviceregistry.PlacementEqual(current.Runtime.ServerID, current.Runtime.Placement, patch.Placement) {
		return fmt.Errorf("%w: service identity belongs to another runtime target", ErrConflict)
	}
	return nil
}

// ServiceContainerIdentity requires the collector's full immutable container ID.
// Runtime names and short Docker IDs cannot retain an ownership binding.
// Control-plane projections on a stacked own application's row.
const (
	// ServicePackageAssessmentKey holds the package vulnerability assessment.
	ServicePackageAssessmentKey = "package_assessment"
	// ServiceMonitoringRegistrationKey holds the monitoring registration.
	ServiceMonitoringRegistrationKey = "monitoring_registration"
	// ServiceOwnApplicationProfileKey holds what the owner says about an own
	// application: its name, icon, summary and links.
	ServiceOwnApplicationProfileKey = "own_application_profile"
)

func ServiceContainerIdentity(service ServiceRuntime) string {
	id, _ := service.Metadata["container_id"].(string)
	if id == "" {
		raw, _ := json.Marshal(service.Metadata["runtime_identity"])
		var identity struct {
			ContainerID string `json:"container_id"`
		}
		_ = json.Unmarshal(raw, &identity)
		id = identity.ContainerID
	}
	if len(id) != 64 || id != strings.ToLower(id) {
		return ""
	}
	if _, err := hex.DecodeString(id); err != nil {
		return ""
	}
	return id
}

func sameServiceContainer(left, right ServiceRuntime) bool {
	id := ServiceContainerIdentity(left)
	return id != "" && id == ServiceContainerIdentity(right)
}

// ServiceApplicationConsentKey holds the household owner's consent an adopted
// application is operated under. Only the control plane writes it.
const ServiceApplicationConsentKey = "application_consent"

// ServiceExpectedEffectKey holds the effect the household owner named as proof
// that an adopted application works. Only the control plane writes it.
const ServiceExpectedEffectKey = "application_expected_effect"

// ServiceMaterialRevisionKey holds the aggregate revision of the last change
// to a service row other than a mechanical Guard inventory_revision restamp.
// Only the aggregate boundary writes it; Guard and callers never supply it.
const ServiceMaterialRevisionKey = "service_material_revision"

// ServiceMaterialRevision returns the revision of the last material change to
// the service head (excluding mechanical Guard inventory_revision restamps).
// Rows without the marker fall back to head.Revision.
func ServiceMaterialRevision(head *ServiceEventResult) int64 {
	if head == nil {
		return 0
	}
	if head.Service != nil {
		if rev, ok := inventoryMetadataInt64(head.Service.Metadata, ServiceMaterialRevisionKey); ok && rev > 0 && rev <= head.Revision {
			return rev
		}
	}
	return head.Revision
}

func syncServiceMaterialRevision(next *serviceAggregateHead, current *serviceAggregateHead) {
	if next.Runtime.Metadata == nil {
		if current == nil || !current.Exists || current.Runtime.Metadata[ServiceMaterialRevisionKey] == nil {
			return
		}
		next.Runtime.Metadata = map[string]any{}
	}
	if current != nil && current.Exists {
		if rev, ok := inventoryMetadataInt64(current.Runtime.Metadata, ServiceMaterialRevisionKey); ok && rev > 0 && rev <= current.Revision {
			next.Runtime.Metadata[ServiceMaterialRevisionKey] = rev
			return
		}
	}
	delete(next.Runtime.Metadata, ServiceMaterialRevisionKey)
}

func retainApplicationAdoption(next *serviceAggregateHead, current *serviceAggregateHead, event ServiceEvent) {
	if event.Authority != ServiceEventAuthorityGuard {
		return
	}
	// Observation metadata never supplies control-plane ownership or replay
	// markers, even when it happens to contain similarly named fields.
	// A Guard reports runtime facts, never connector projection or replay
	// authority. Retain only the control-plane projection for the same source.
	delete(next.Runtime.Metadata, "application_connector_retirement")
	for _, key := range []string{"application_connector", "application_connector_job_id", "application_connector_projection_revision"} {
		delete(next.Runtime.Metadata, key)
	}
	if current != nil && sameServiceContainer(current.Runtime, event.Runtime) && current.Runtime.Source == serviceregistry.SourceStackKitsInventory && event.Runtime.Source == current.Runtime.Source && current.Runtime.StackID == event.Runtime.StackID && current.Runtime.ServerID == event.Runtime.ServerID && connectorServiceImage(current.Runtime) == connectorServiceImage(event.Runtime) && connectorServiceImage(current.Runtime) != "" {
		for _, key := range []string{"application_connector", "application_connector_job_id", "application_connector_projection_revision"} {
			if value := current.Runtime.Metadata[key]; value != nil {
				next.Runtime.Metadata[key] = value
			}
		}
	}
	// A replacement has no connector authority, even if the same image
	// comes back. Keep only the prior operation identifier for withdrawal
	// on this exact declared service. Never refresh or use that old grant.
	if current != nil && sameDeclaredServiceIntent(current.Runtime, event.Runtime) && next.Runtime.Metadata["application_connector"] == nil {
		prior := current.Runtime.Metadata
		retire, _ := prior["application_connector_retirement"].(string)
		if projection, ok := prior["application_connector"].(map[string]any); ok && projection["status"] == "active" {
			retire, _ = prior["application_connector_job_id"].(string)
		}
		if retire != "" {
			next.Runtime.Metadata["application_connector_retirement"] = retire
		}
	}
	delete(next.Runtime.Metadata, "application_adoption")
	delete(next.Runtime.Metadata, "application_adoption_id")
	delete(next.Runtime.Metadata, "application_adoption_job_id")
	delete(next.Runtime.Metadata, ServiceApplicationConsentKey)
	delete(next.Runtime.Metadata, ServiceExpectedEffectKey)
	delete(next.Runtime.Metadata, "application_intent_revision")
	// The Stack it record of an original container (own-application
	// adoption) belongs to the control plane, for that exact container only.
	delete(next.Runtime.Metadata, "own_application_adoption")
	delete(next.Runtime.Metadata, "own_application_adoption_job_id")
	if current != nil && sameServiceContainer(current.Runtime, event.Runtime) && current.Runtime.Metadata["own_application_adoption"] != nil {
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata["own_application_adoption"] = current.Runtime.Metadata["own_application_adoption"]
		next.Runtime.Metadata["own_application_adoption_job_id"] = current.Runtime.Metadata["own_application_adoption_job_id"]
	}
	// The last own-application status of a row StackKits runs as an own
	// application is the control plane's projection of a signed node answer;
	// it survives the container replacement of a tag update or a restart.
	delete(next.Runtime.Metadata, "own_application_status")
	if current != nil && current.Runtime.Metadata["own_application_status"] != nil {
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata["own_application_status"] = current.Runtime.Metadata["own_application_status"]
	}
	// So is its profile: the owner's words about the application, never what a
	// container reports about itself.
	delete(next.Runtime.Metadata, ServiceOwnApplicationProfileKey)
	if current != nil && current.Runtime.Metadata[ServiceOwnApplicationProfileKey] != nil {
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata[ServiceOwnApplicationProfileKey] = current.Runtime.Metadata[ServiceOwnApplicationProfileKey]
	}
	// The package assessment of a stacked own application belongs to the
	// control plane and to the exact container it read; a replaced container
	// is assessed again. Its monitoring registration is the projection of the
	// node's last reconcile and survives a container replacement.
	delete(next.Runtime.Metadata, ServicePackageAssessmentKey)
	if current != nil && sameServiceContainer(current.Runtime, event.Runtime) && current.Runtime.Metadata[ServicePackageAssessmentKey] != nil {
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata[ServicePackageAssessmentKey] = current.Runtime.Metadata[ServicePackageAssessmentKey]
	}
	delete(next.Runtime.Metadata, ServiceMonitoringRegistrationKey)
	if current != nil && current.Runtime.Metadata[ServiceMonitoringRegistrationKey] != nil {
		if next.Runtime.Metadata == nil {
			next.Runtime.Metadata = map[string]any{}
		}
		next.Runtime.Metadata[ServiceMonitoringRegistrationKey] = current.Runtime.Metadata[ServiceMonitoringRegistrationKey]
	}
	// Declared service intent belongs to the canonical declaration, independently
	// of the observed container. Retain only the stored marker, never Guard input;
	// application adoption below still requires the exact immutable container.
	if current != nil && sameDeclaredServiceIntent(current.Runtime, event.Runtime) {
		if intent := current.Runtime.Metadata["application_intent_revision"]; intent != nil {
			next.Runtime.Metadata["application_intent_revision"] = intent
		}
	}
	if current == nil || !sameServiceContainer(current.Runtime, event.Runtime) {
		if current != nil && current.Runtime.Metadata["application_adoption"] != nil {
			next.Runtime.Capabilities = []string{}
		}
		return
	}
	if next.Runtime.Metadata == nil {
		next.Runtime.Metadata = map[string]any{}
	}
	if intent := current.Runtime.Metadata["application_intent_revision"]; intent != nil {
		next.Runtime.Metadata["application_intent_revision"] = intent
	}
	if current.Runtime.Metadata["application_adoption"] != nil {
		next.Runtime.Metadata["application_adoption"] = current.Runtime.Metadata["application_adoption"]
		if adoptionID := current.Runtime.Metadata["application_adoption_id"]; adoptionID != nil {
			next.Runtime.Metadata["application_adoption_id"] = adoptionID
		}
		next.Runtime.Metadata["application_adoption_job_id"] = current.Runtime.Metadata["application_adoption_job_id"]
		if consent := current.Runtime.Metadata[ServiceApplicationConsentKey]; consent != nil {
			next.Runtime.Metadata[ServiceApplicationConsentKey] = consent
		}
		if effect := current.Runtime.Metadata[ServiceExpectedEffectKey]; effect != nil {
			next.Runtime.Metadata[ServiceExpectedEffectKey] = effect
		}
		next.Runtime.Capabilities = append([]string(nil), current.Runtime.Capabilities...)
	}
}

func sameDeclaredServiceIntent(current, observed ServiceRuntime) bool {
	return current.Source == serviceregistry.SourceStackKitsInventory && observed.Source == current.Source && current.ManagementState == "managed" &&
		current.TenantID != "" && observed.TenantID == current.TenantID && current.StackID != "" && observed.StackID == current.StackID &&
		current.ServerID != "" && observed.ServerID == current.ServerID && current.ServiceKey != "" && observed.ServiceKey == current.ServiceKey &&
		current.ServiceInstance != "" && observed.ServiceInstance == current.ServiceInstance
}

// validateServiceDesiredIntentApplies fails a declared target state closed when
// the service has no declared contract to compare it against. Inventing a
// desired state for a discovered foreign service would make drift detection
// report against fiction, so the write is refused with a reason code instead.
func validateServiceDesiredIntentApplies(head serviceAggregateHead, event ServiceEvent) error {
	if event.Authority != ServiceEventAuthorityControlPlane {
		return nil
	}
	if strings.TrimSpace(event.Runtime.DesiredState) == "" {
		return nil
	}
	if serviceregistry.DesiredStateApplicable(serviceregistry.ManagementState(head.Runtime.ManagementState)) {
		return nil
	}
	return fmt.Errorf(
		"%w: %s: service %q is observed, not managed, so it has no declared desired state",
		ErrConflict, serviceregistry.ReasonDesiredStateNotApplicable, head.Runtime.ID,
	)
}
