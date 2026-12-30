package routes

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

type serviceRuntimeResponse struct {
	Adoption               serviceAdoptionAvailability `json:"adoption"`
	OwnApplication         *serviceOwnApplication      `json:"own_application,omitempty"`
	ID                     string                      `json:"id"`
	KitDeploymentID        string                      `json:"kit_deployment_id"`
	ServerID               string                      `json:"server_id,omitempty"`
	TargetKind             string                      `json:"target_kind"`
	Placement              serviceRuntimePlacement     `json:"placement"`
	ServiceKey             string                      `json:"service_key"`
	ServiceInstance        string                      `json:"service_instance"`
	Name                   string                      `json:"name"`
	ApplicationKey         string                      `json:"application_key,omitempty"`
	ApplicationDisplayName string                      `json:"application_display_name,omitempty"`
	Role                   string                      `json:"role,omitempty"`
	Lifecycle              string                      `json:"lifecycle,omitempty"`
	OperationalImpact      string                      `json:"operational_impact,omitempty"`
	InternalAddress        string                      `json:"internal_address,omitempty"`
	RuntimeIdentity        map[string]string           `json:"runtime_identity,omitempty"`
	// ManagementState is the persisted ownership dimension. `desired_state` is
	// only a declared contract when this is `managed`; for an `observed` service
	// there is no declared target and drift comparison is undefined.
	ManagementState string `json:"management_state"`
	// MutationLock is the owner guardrail. It is orthogonal to the measured
	// dimensions: a locked service keeps running and keeps reporting its real
	// observed state, and only `allowed_actions` narrows.
	MutationLock    serviceRuntimeMutationLock `json:"mutation_lock"`
	DesiredState    string                     `json:"desired_state"`
	ObservedState   string                     `json:"observed_state"`
	Health          serviceRuntimeHealth       `json:"health"`
	StackKitVersion string                     `json:"stackkit_version,omitempty"`
	Access          map[string]any             `json:"access"`
	AllowedActions  []string                   `json:"allowed_actions"`
	// Catalog is set when the service is a recognized well-known application.
	Catalog *appcatalog.Entry `json:"catalog,omitempty"`
	// Version is omitted when nothing about the running version was measured.
	Version *serviceVersion `json:"version,omitempty"`
	// PlacementClass is the evidence-backed local, cloud, managed or unknown
	// class; unknown means no placement evidence is recorded.
	PlacementClass    string                 `json:"placement_class"`
	InventoryRevision int64                  `json:"inventory_revision"`
	EvidenceRef       string                 `json:"evidence_ref,omitempty"`
	Source            string                 `json:"source"`
	Provenance        map[string]interface{} `json:"provenance"`
	ActionGuard       map[string]any         `json:"action_guard,omitempty"`
	// Terminal is the owner's application terminal into this service's
	// container (design 9.2): the server's fact, then the service's own.
	// Absent for a read without a signed-in owner of the service's server.
	Terminal *terminalFact `json:"terminal,omitempty"`
	// AdoptedIncident is the problem case of exactly this adopted Home
	// Assistant installation. Only the reads of one service or application
	// carry it, and only for the owner of its server.
	AdoptedIncident *adoptedIncidentResponse `json:"adopted_incident,omitempty"`
	CreatedAt       time.Time                `json:"created_at"`
	UpdatedAt       time.Time                `json:"updated_at"`
}

func serviceMutationLockResponse(lock controlplane.ServiceMutationLock) serviceRuntimeMutationLock {
	state := serviceregistry.CanonicalMutationLockState(string(lock.State))
	if state != serviceregistry.MutationLocked {
		return serviceRuntimeMutationLock{State: string(state)}
	}
	return serviceRuntimeMutationLock{
		State: string(state), ReasonCode: lock.ReasonCode, Actor: lock.Actor, ChangedAt: lock.ChangedAt,
	}
}

// serviceRuntimeMutationLock is the read projection of the owner guardrail.
// `reason_code` and `actor` are only populated while locked.
type serviceRuntimeMutationLock struct {
	State      string     `json:"state"`
	ReasonCode string     `json:"reason_code,omitempty"`
	Actor      string     `json:"actor,omitempty"`
	ChangedAt  *time.Time `json:"changed_at,omitempty"`
}

type serviceRuntimeHealth struct {
	State      string     `json:"state"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	ReasonCode string     `json:"reason_code,omitempty"`
	// RepairRefusal says why kombify does not repair an unhealthy service any
	// further: "permission" (the repair was never started) or "failed" (every
	// attempt was used up). Only the server's owner reads it.
	RepairRefusal string `json:"repair_refusal,omitempty"`
}

// serviceRuntimePlacement is evidence-backed placement metadata. The
// managed_workload shape is intentionally data-only until a dedicated provider
// slice proves its SLA, backup, runtime and cleanup semantics.
type serviceRuntimePlacement struct {
	ProviderID         string                       `json:"provider_id,omitempty"`
	ManagedTargetRef   string                       `json:"managed_target_ref,omitempty"`
	ProviderReceiptRef string                       `json:"provider_receipt_ref,omitempty"`
	SLAPolicyRef       string                       `json:"sla_policy_ref,omitempty"`
	BackupPolicyRef    string                       `json:"backup_policy_ref,omitempty"`
	EvidenceRef        string                       `json:"evidence_ref,omitempty"`
	ObservedAt         *time.Time                   `json:"observed_at,omitempty"`
	Freshness          serverRuntimeTargetFreshness `json:"freshness"`
}

// response gates service state on the PERSISTED server connection dimension.
// The registry sweeper demotes stale/offline servers as durable writes, so the
// read path no longer recomputes heartbeat freshness inline; persisted state
// is returned and demoted servers mask their services as unknown.
func (h *serviceRuntimeHandlers) response(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime) serviceRuntimeResponse {
	return h.responseWithAdmission(context.Background(), service, server, h.readAdmission())
}

// readAdmission is the admission a read projection advertises from.
func (h *serviceRuntimeHandlers) readAdmission() func() (*agentpb.StackKitReleasePin, error) {
	if h.projectionAdmission != nil {
		return h.projectionAdmission
	}
	return h.applicationAdmission
}

// A list projects one current signed admission across its eligible rows. The
// closure belongs only to this read request; execution still admits afresh.
func (h *serviceRuntimeHandlers) responseForRequest(contexts ...context.Context) func(controlplane.ServiceRuntime, *controlplane.ServerRuntime) serviceRuntimeResponse {
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	if ctx.Value(stackedResolverKey{}) == nil {
		// One resolver for the whole list, so it reads each stack once.
		ctx = withStackedResolver(ctx, h.newStackedResolver())
	}
	admission := h.readAdmission()
	if admission != nil {
		admission = sync.OnceValues(admission)
	}
	terminal := h.serviceTerminalForRequest(ctx)
	refusal := h.repairRefusalForRequest(ctx)
	incident := h.adoptedIncidentForRequest(ctx)
	return func(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime) serviceRuntimeResponse {
		var response serviceRuntimeResponse
		if jobs.StageCandidateReleaseConfigured() {
			response = h.responseWithAdmission(ctx, service, server, func() (*agentpb.StackKitReleasePin, error) {
				return jobs.ApplicationAdoptionReleaseForStack(ctx, service.TenantID, service.StackID, true)
			})
		} else {
			response = h.responseWithAdmission(ctx, service, server, admission)
		}
		response.Terminal = terminal(service, server)
		response.Health.RepairRefusal = refusal(service, server, response.Health.State)
		response.AdoptedIncident = incident(service, server, response.AllowedActions)
		return response
	}
}

// repairRefusalForRequest answers why automatic repair did not start for an
// unhealthy service, for the signed-in owner of its server. A read without an
// unhealthy service costs no query.
func (h *serviceRuntimeHandlers) repairRefusalForRequest(ctx context.Context) func(controlplane.ServiceRuntime, *controlplane.ServerRuntime, string) string {
	ownerID := ""
	if subject := identity.FromContext(ctx); subject != nil && subject.IsAuthenticated() {
		ownerID = subject.UserID
	}
	byTenant := map[string]map[string]string{}
	var mu sync.Mutex
	return func(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, health string) string {
		if h.repairRefusals == nil || health != string(serviceregistry.HealthUnhealthy) || ownerID == "" ||
			server == nil || service.TenantID != server.TenantID || !serviceOnOwnedServer(service, server, ownerID) {
			return ""
		}
		mu.Lock()
		defer mu.Unlock()
		refusals, read := byTenant[server.TenantID]
		if !read {
			var err error
			if refusals, err = h.repairRefusals(ctx, server.TenantID, ownerID); err != nil {
				slog.Warn("managed_restart_refusals_unavailable", "error", err)
			}
			byTenant[server.TenantID] = refusals
		}
		return refusals[service.ID]
	}
}

// serviceTerminalForRequest projects each service's application terminal
// for the signed-in owner of the read, resolving each server's fact once. A
// read without a signed-in subject or the guard_terminal_relay flag, a
// service on a server the subject does not own and the demo account get
// none.
func (h *serviceRuntimeHandlers) serviceTerminalForRequest(ctx context.Context) func(controlplane.ServiceRuntime, *controlplane.ServerRuntime) *terminalFact {
	ownerID := ""
	if subject := identity.FromContext(ctx); subject != nil && subject.IsAuthenticated() {
		ownerID = subject.UserID
	}
	servers := &serverTerminalFactCache{ctx: ctx, facts: h.terminalFacts, ownerID: ownerID}
	// Without the guard_terminal_relay flag the read answers as before.
	shown := ownerID != "" && h.terminalFacts.shown(ctx, ownerID)
	return func(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime) *terminalFact {
		if !shown || server == nil || !serviceOnOwnedServer(service, server, ownerID) || serverTerminalDemoRestricted(ctx, server.TenantID, ownerID) {
			return nil
		}
		fact := serviceTerminalFact(service, server, servers.of(*server), terminalFreshAt(h.now(), service.ObservedAt))
		return &fact
	}
}
