package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

type ServiceRuntimeRouteConfig struct {
	UpdateHolds appupdateauthority.PostgresStore
	Metrics     monitoring.MetricsQueryBackend
	Policy      InventoryPolicy
	Store       controlplane.ServiceRuntimeStore
	Stacks      controlplane.StackStore
	Servers     controlplane.ServerRuntimeStore
	Jobs        controlplane.JobStore
	// Page reads what the service and application lists need in one tenant
	// transaction, from the same database as the stores above; nil reads them
	// one by one.
	Page                 controlplane.ServicePageReader
	Now                  func() time.Time
	Orchestrator         serviceActionOrchestrator
	ApplicationAdmission func() (*agentpb.StackKitReleasePin, error)
	// UpdateChecker answers registry update questions for observed container
	// images; nil uses the public-registry checker.
	UpdateChecker *appcatalog.UpdateChecker
	// Enricher resolves Tier-0 catalog metadata and optional Tier-1 Connected
	// enrichment; nil uses appcatalog.NewDefaultEnricher().
	Enricher *appcatalog.Enricher
	// StackKitReleaseVersion reports the StackKits release this control plane
	// pins, the target of the `update` action; nil resolves the configured pin.
	StackKitReleaseVersion func() string
	// ActionCards is the governed action-card path the executor-bound
	// actions (restart, update) enter; without it they are unavailable.
	ActionCards *ServiceActionCards
	// HostEligibility is the node eligibility of the host primitives' card
	// admission (the same rules as the owner's host routes).
	HostEligibility *HostOperationEligibility
	// ManagedPoolEnabled reports whether the curated Managed Apps shared pool is
	// enabled; nil checks HOMELAB_IONOS_SHARED_POOL_ENABLED.
	ManagedPoolEnabled func() bool
	// ManagedPoolExecutor dispatches tenant-scoped IONOS Shared Pool commands
	// when managed migration execution is requested; nil fails closed with 503.
	ManagedPoolExecutor ManagedPoolExecutor
	// TerminalFacts is the server-level application terminal fact behind each
	// service's `terminal` (design 9.2); nil reads it as not connected.
	TerminalFacts *ServerTerminalFacts
	// RepairRefusals maps the owner's services to why automatic repair did not
	// start; nil reports none.
	RepairRefusals func(ctx context.Context, tenantID, ownerID string) (map[string]string, error)
}

type serviceActionOrchestrator interface {
	EnqueueStackKitLifecycle(context.Context, jobs.StackKitLifecycleRequest) (string, error)
	// StackKitLifecycleJobQueued reports whether this process still holds the
	// job in its queue; a durable pending job it does not hold was lost to a
	// restart and must be enqueued again.
	StackKitLifecycleJobQueued(jobID string) bool
}

type serviceRuntimeHandlers struct {
	terminalFacts        *ServerTerminalFacts
	repairRefusals       func(ctx context.Context, tenantID, ownerID string) (map[string]string, error)
	holds                appupdateauthority.PostgresStore
	metrics              monitoring.MetricsQueryBackend
	policy               InventoryPolicy
	store                controlplane.ServiceRuntimeStore
	stacks               controlplane.StackStore
	servers              controlplane.ServerRuntimeStore
	jobs                 controlplane.JobStore
	page                 controlplane.ServicePageReader
	pagePause            pageReadPause
	now                  func() time.Time
	orch                 serviceActionOrchestrator
	mu                   sync.Mutex
	connectorAdmission   func() (jobs.ConnectorRelease, error)
	applicationAdmission func() (*agentpb.StackKitReleasePin, error)
	// projectionAdmission answers adoption availability on reads; nil uses
	// applicationAdmission. Execution always uses applicationAdmission.
	projectionAdmission func() (*agentpb.StackKitReleasePin, error)
	// stackItAdmission admits Stack it per stack; nil uses the stack's
	// target release (jobs.ApplicationStackReleaseForStack).
	stackItAdmission func(ctx context.Context, tenant, stack string, read bool) (*agentpb.StackKitReleasePin, error)
	// updates and stackKitRelease are optional; without them a service reports
	// no registry or release comparison instead of an invented one.
	updates         *appcatalog.UpdateChecker
	enricher        *appcatalog.Enricher
	stackKitRelease func() string
	// releaseCatalog resolves the stack's pinned release catalog; nil reads
	// the cached target release (jobs.CachedTargetStackKitReleaseForStack).
	releaseCatalog      func(ctx context.Context, tenantID, stackID string) (stackkitrelease.AdvancedOperationsCatalog, error)
	actionCards         *ServiceActionCards
	hostEligibility     *HostOperationEligibility
	managedPoolEnabled  func() bool
	managedPoolExecutor ManagedPoolExecutor
}

type serviceActionRequest struct {
	expectedServerID          string
	Action                    string `json:"action"`
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	Limit                     int32  `json:"limit,omitempty"`
	Cursor                    string `json:"cursor,omitempty"`
	// Version and Digest select the application release of an `update` whose
	// fact is `application_update` (one application, not the stack) or the
	// database version of one whose fact is `database_upgrade`;
	// AcknowledgeUntested accepts an untested release on the owner's own
	// responsibility, and AdvisoryID names the high advisory a security fix
	// closes (offered in every update setting).
	Version             string `json:"version,omitempty"`
	Digest              string `json:"digest,omitempty"`
	AcknowledgeUntested bool   `json:"acknowledge_untested,omitempty"`
	AdvisoryID          string `json:"advisory_id,omitempty"`
	// TestFault (verify | rollback) forces the failure of an application
	// update after it started, for a fixture journey: only a named test
	// identity in its test tenant may set it (applicationUpdate), and the
	// issued capability carries it signed. It is deliberately not part of the
	// published contract or any tool schema.
	TestFault string `json:"test_fault,omitempty"`
	// OperationID names the release operation an application update
	// returned (application_update_outcome.operation_id) that
	// rollback_update returns from or accept_update finalizes.
	OperationID string `json:"operation_id,omitempty"`
}

type serviceActionResponse struct {
	JobID string `json:"job_id"`
	// ActionCardID is set when the action runs as a governed action card;
	// JobID is then that card's execution identity.
	ActionCardID string `json:"action_card_id,omitempty"`
	ServiceID    string `json:"service_id"`
	Action       string `json:"action"`
	Status       string `json:"status"`
}

type serviceLogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
}

type serviceLogsResponse struct {
	ServiceID  string            `json:"service_id"`
	JobID      string            `json:"job_id,omitempty"`
	Status     string            `json:"status"`
	Entries    []serviceLogEntry `json:"entries"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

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
	Terminal  *terminalFact `json:"terminal,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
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

type serviceApplicationAccess struct {
	Kind    string `json:"kind"`
	Address string `json:"address,omitempty"`
	OpenURL string `json:"open_url,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type serviceApplicationResponse struct {
	ID              string                   `json:"application_id"`
	KitDeploymentID string                   `json:"kit_deployment_id"`
	ServerID        string                   `json:"server_id"`
	ApplicationKey  string                   `json:"application_key"`
	DisplayName     string                   `json:"display_name"`
	Status          string                   `json:"status"`
	Access          serviceApplicationAccess `json:"access"`
	Components      []serviceRuntimeResponse `json:"components"`
	ObservedAt      *time.Time               `json:"observed_at,omitempty"`
	System          bool                     `json:"system"`
	Provenance      map[string]any           `json:"provenance"`
	// AllowedActions is the union of the actions its components offer.
	AllowedActions []string `json:"allowed_actions"`
	// Catalog, Version and PlacementClass describe the primary component: the
	// recognized application component, else the first running one.
	Catalog        *appcatalog.Entry `json:"catalog,omitempty"`
	Version        *serviceVersion   `json:"version,omitempty"`
	PlacementClass string            `json:"placement_class"`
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

func RegisterServiceRuntimeRoutes(r *httpx.Router, cfg ServiceRuntimeRouteConfig) {
	if cfg.Store == nil || cfg.Stacks == nil || cfg.Servers == nil {
		panic("RegisterServiceRuntimeRoutes: service, stack and server stores required")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	h := serviceRuntimeHandlers{store: cfg.Store, stacks: cfg.Stacks, servers: cfg.Servers, jobs: cfg.Jobs, page: cfg.Page, now: cfg.Now, orch: cfg.Orchestrator, actionCards: cfg.ActionCards, terminalFacts: cfg.TerminalFacts, repairRefusals: cfg.RepairRefusals}
	h.policy = cfg.Policy
	h.metrics = cfg.Metrics
	if configurable, ok := cfg.Orchestrator.(interface {
		ConfigureApplicationOperationAuthorization(func(context.Context, string, string, string) error)
	}); ok {
		configurable.ConfigureApplicationOperationAuthorization(func(ctx context.Context, tenantID, ownerID, serverID string) error {
			scope := inventoryScope{tenantID: tenantID, ownerID: ownerID}
			if middleware.JobWithoutPlan(ctx) {
				return authorizeOwnerServerWithoutPlan(ctx, cfg.Policy, cfg.Servers, scope, serverID)
			}
			return authorizeOwnerServerOperate(ctx, cfg.Policy, cfg.Servers, scope, serverID)
		})
	}
	if configurable, ok := cfg.Orchestrator.(interface {
		ConfigureUseCaseInspectionAuthorization(func(context.Context, string, string, string) error)
	}); ok && cfg.Policy != nil {
		inventory := &inventoryApplication{policy: cfg.Policy}
		configurable.ConfigureUseCaseInspectionAuthorization(func(ctx context.Context, tenantID, ownerID, serverID string) error {
			_, err := inventory.authorize(ctx, inventoryScope{tenantID: tenantID, ownerID: ownerID}, InventoryActionRead, controlplane.InventoryReadTargetServer, serverID)
			if errors.Is(err, ErrInventoryAccessDenied) {
				// The settings belong to a change of the homelab: its owner
				// without a plan reads that, not a bare denial.
				if operate := authorizeOwnerServerOperate(ctx, cfg.Policy, cfg.Servers, inventoryScope{tenantID: tenantID, ownerID: ownerID}, serverID); errors.Is(operate, ErrInventoryPlanRequired) {
					return operate
				}
			}
			return err
		})
	}
	h.applicationAdmission = cfg.ApplicationAdmission
	if h.applicationAdmission == nil {
		h.applicationAdmission = jobs.ApplicationAdoptionRelease
		h.projectionAdmission = jobs.CachedApplicationAdoptionRelease
	}
	h.holds = cfg.UpdateHolds
	h.updates = cfg.UpdateChecker
	if h.updates == nil {
		h.updates = appcatalog.NewUpdateChecker()
	}
	h.enricher = cfg.Enricher
	if h.enricher == nil {
		h.enricher = appcatalog.NewDefaultEnricher()
	}
	h.stackKitRelease = cfg.StackKitReleaseVersion
	if h.stackKitRelease == nil {
		h.stackKitRelease = pinnedStackKitRelease()
	}
	h.managedPoolEnabled = cfg.ManagedPoolEnabled
	if h.managedPoolEnabled == nil {
		h.managedPoolEnabled = defaultManagedPoolEnabled
	}
	h.managedPoolExecutor = cfg.ManagedPoolExecutor
	r.GET("/api/v1/services", h.list)
	r.GET("/api/v1/services/{serviceId}", h.get)
	r.GET("/api/v1/services/{serviceId}/automatic-update-holds", h.updateHolds)
	r.POST("/api/v1/services/{serviceId}/automatic-update-holds/release", h.updateHolds)
	r.GET("/api/v1/services/{serviceId}/enrichment", h.getServiceEnrichment)
	r.GET("/api/v1/services/{serviceId}/managed-migration/eligibility", h.managedMigrationEligibility)
	r.POST("/api/v1/services/{serviceId}/managed-migration", h.planManagedMigration)
	r.POST("/api/v1/catalog/enrich", h.enrichCatalog)
	r.GET("/api/v1/services/{serviceId}/metrics", h.serviceMetrics)
	r.GET("/api/v1/service-applications", h.listApplications)
	r.GET("/api/v1/service-applications/{applicationId}", h.getApplication)
	r.POST("/api/v1/registry/services/{serviceId}/actions", h.action)
	r.POST("/api/v1/registry/services/{serviceId}/logs", h.requestLogs)
	r.GET("/api/v1/registry/services/{serviceId}/logs", h.logs)
	r.POST("/api/v1/registry/services/{serviceId}/pilot-log", h.pilotLog)
	r.GET("/api/v1/services/{serviceId}/connector", h.readConnector)
	r.POST("/api/v1/services/{serviceId}/connector", h.setupConnector)
	r.POST("/api/v1/services/{serviceId}/connector/verify", h.verifyConnector)
	r.POST("/api/v1/services/{serviceId}/adoption-plans", h.prepareAdoption)
	r.GET("/api/v1/services/{serviceId}/adoption-plans/{planId}", h.readAdoption)
	r.POST("/api/v1/services/{serviceId}/adoption-plans/{planId}/execute", h.executeAdoption)
	r.POST("/api/v1/services/{serviceId}/release", h.releaseAdoption)
	r.POST("/api/v1/services/{serviceId}/stack-it/original", h.originalStackIt)
	r.POST("/api/v1/services/{serviceId}/own-application/operations", h.startOwnApplicationOperation)
	r.GET("/api/v1/services/{serviceId}/own-application/operations/{jobId}", h.readOwnApplicationOperation)
	r.POST("/api/v1/services/{serviceId}/own-application/operations/{jobId}/execute", h.executeOwnApplicationOperation)
}

func (h *serviceRuntimeHandlers) listApplications(e *httpx.Event) error {
	applications, err := h.applicationReadModel(e)
	if err != nil {
		return err
	}
	return httpx.Success(e, http.StatusOK, applications)
}

func (h *serviceRuntimeHandlers) getApplication(e *httpx.Event) error {
	want := strings.TrimSpace(e.Request.PathValue("applicationId"))
	if want == "" {
		return httpx.BadRequest(e, "Application ID is required", nil)
	}
	applications, err := h.applicationReadModel(e)
	if err != nil {
		return err
	}
	for _, application := range applications {
		if application.ID == want {
			return httpx.Success(e, http.StatusOK, application)
		}
	}
	return httpx.NotFound(e, "Application not found")
}

func (h *serviceRuntimeHandlers) applicationReadModel(e *httpx.Event) ([]serviceApplicationResponse, error) {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return nil, httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.service-applications.read")
	if tenantErr != nil {
		return nil, tenantErr
	}
	stackID := strings.TrimSpace(e.Request.URL.Query().Get("kit_deployment_id"))
	serverID := strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	page := h.readPage(e, tenantID, stackID)
	ownedStacks, err := h.ownedStackIDs(e, page, tenantID, ownerID, isInstanceOwner)
	if err != nil {
		return nil, err
	}
	if stackID != "" && !ownedStacks[stackID] {
		return nil, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Stack not found", nil)
	}
	rows, err := h.pageRuntimes(e, page, tenantID, stackID)
	if err != nil {
		return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	servers, err := h.serverMap(e, page, tenantID, stackID)
	if err != nil {
		return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	rows = projectDeclaredServiceControls(rows, servers)
	grouped := make(map[string]*serviceApplicationResponse)
	response := h.responseForRequest(h.withStackedRows(withOwnApplicationNames(e.Request.Context(), rows), rows))
	for _, row := range rows {
		if !ownedStacks[row.StackID] || serviceLeftOutOfLists(row) {
			continue
		}
		server := servers[row.ServerID]
		if serviceregistry.NormalizePlacement(row.ServerID, row.Placement).TargetKind == serviceregistry.TargetKindServer &&
			(server == nil || controlplane.ServerHiddenFromCurrentInventory(*server)) {
			continue
		}
		if server != nil {
			row.ServerID = server.ID
		}
		if serverID != "" && row.ServerID != serverID {
			continue
		}
		key := applicationKeyForService(row)
		id := runtimeidentity.ApplicationID(row.StackID, row.ServerID, key)
		if id == "" {
			continue
		}
		application := grouped[id]
		if application == nil {
			application = &serviceApplicationResponse{
				ID: id, KitDeploymentID: row.StackID, ServerID: row.ServerID, ApplicationKey: key,
				DisplayName: applicationDisplayName(row, key), Status: monitoringStatusUnknown,
				Access: serviceApplicationAccess{Kind: serviceAccessUnavailable, Reason: "no_reachable_address_reported"},
				System: key == "system", Provenance: map[string]any{"definition_authority": serviceStackKits, "runtime_authority": serviceRuntimeAuthority},
			}
			grouped[id] = application
		}
		component := response(row, servers[row.ServerID])
		application.Components = append(application.Components, component)
		application.Status = aggregateApplicationStatus(application.Status, component.Health.State, component.ObservedState)
		if row.ObservedAt != nil && (application.ObservedAt == nil || row.ObservedAt.After(*application.ObservedAt)) {
			observed := row.ObservedAt.UTC()
			application.ObservedAt = &observed
		}
	}
	result := make([]serviceApplicationResponse, 0, len(grouped))
	for _, application := range grouped {
		// Stable: components with one name keep the inventory row order, so the
		// access choice below never depends on which sidecar happened to sort last.
		sort.SliceStable(application.Components, func(i, j int) bool { return application.Components[i].Name < application.Components[j].Name })
		primary := primaryApplicationComponent(application.Components)
		application.Access = applicationAccessFor(application.Components)
		application.AllowedActions = applicationActionUnion(application.Components)
		application.Catalog, application.Version, application.PlacementClass = primary.Catalog, primary.Version, primary.PlacementClass
		result = append(result, *application)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].System != result[j].System {
			return !result[i].System
		}
		return result[i].DisplayName < result[j].DisplayName
	})
	return result, nil
}

// primaryApplicationComponent picks the component that speaks for its
// application: a recognized, non-infrastructure, non-database component first,
// then any recognized one, then the first running one, then the first.
func primaryApplicationComponent(components []serviceRuntimeResponse) serviceRuntimeResponse {
	if len(components) == 0 {
		return serviceRuntimeResponse{PlacementClass: placementClassUnknown}
	}
	best, bestRank := components[0], -1
	for _, component := range components {
		if rank := applicationComponentRank(component); rank > bestRank {
			best, bestRank = component, rank
		}
	}
	return best
}

// applicationComponentRank orders the components of one application by how
// well they speak for it: a recognized non-infrastructure, non-database
// component (3), any recognized one (2), a running one (1), the rest (0).
func applicationComponentRank(component serviceRuntimeResponse) int {
	switch {
	case component.Catalog != nil && !component.Catalog.Infra && component.Catalog.Category != "database":
		return 3
	case component.Catalog != nil:
		return 2
	case component.ObservedState == string(serviceregistry.ObservedRunning):
		return 1
	}
	return 0
}

func aggregateApplicationStatus(current, health, observed string) string {
	health = strings.ToLower(strings.TrimSpace(health))
	observed = strings.ToLower(strings.TrimSpace(observed))
	rank := func(state string) int {
		switch state {
		case runtimeHealthDegraded:
			return 5
		case "starting":
			return 4
		case "healthy":
			return 3
		case "running":
			return 2
		case "stopped":
			return 1
		default:
			return 0
		}
	}
	candidate := monitoringStatusUnknown
	switch {
	case health == "unhealthy" || health == "failed" || health == "error" ||
		observed == "unhealthy" || observed == "failed" || observed == "error":
		candidate = runtimeHealthDegraded
	case health == "starting" || observed == "starting":
		candidate = "starting"
	case health == "healthy":
		candidate = "healthy"
	case observed == "running":
		candidate = "running"
	case observed == "stopped":
		candidate = "stopped"
	}
	if rank(candidate) > rank(current) {
		return candidate
	}
	return current
}

// applicationAccessFor derives the one access an application shows from all of
// its components, independent of the order they arrive in. A public address of
// any component wins; without one, the internal address of the component that
// best speaks for the application (applicationComponentRank) is used, so an app
// links to its web UI and not to the port of a database or cache sidecar that
// merely sorts after it. Any non-database, non-infrastructure component ranks
// the same (an unrecognized one carries the generic catalog entry), so equal
// ranks prefer an address that carries a scheme, which Guard emits only when it
// proves a web UI, over a bare host:port; after that the first component in the
// given order wins.
func applicationAccessFor(components []serviceRuntimeResponse) serviceApplicationAccess {
	var public, internal serviceApplicationAccess
	publicRank, internalScore := -1, -1
	for _, component := range components {
		rank := applicationComponentRank(component)
		if address := publicApplicationAddress(component.Access); address != "" {
			if rank > publicRank {
				public, publicRank = serviceApplicationAccess{Kind: "public", Address: address, OpenURL: address}, rank
			}
			continue
		}
		address := boundedInternalServiceAddress(component.InternalAddress)
		if address == "" {
			continue
		}
		// Rank decides; a proven scheme only breaks a tie.
		score := rank * 2
		if lower := strings.ToLower(address); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			score++
		}
		if score > internalScore {
			internal, internalScore = serviceApplicationAccess{Kind: "internal", Address: address, Reason: "internal_address_only"}, score
		}
	}
	switch {
	case publicRank >= 0:
		return public
	case internalScore >= 0:
		return internal
	}
	return serviceApplicationAccess{Kind: serviceAccessUnavailable, Reason: "no_reachable_address_reported"}
}

// publicApplicationAddress is the address a component's access contract allows
// to be opened from outside the node: an observed direct URL or a relay URL.
func publicApplicationAddress(access map[string]any) string {
	address := stringFromAnyMap(access, serviceAccessURLKey)
	switch stringFromAnyMap(access, serviceAccessModeKey) {
	case serviceAccessDirect:
		return safeObservedDirectServiceURL(address)
	case serviceAccessRelay:
		return safeKombifyRelayURL(address)
	}
	return ""
}

// action changes one managed service. A log read is not an action: it has
// its own read operation, requestLogs.
func (h *serviceRuntimeHandlers) action(e *httpx.Event) error {
	return h.serviceRequest(e, "homelab.services.actions", decodeServiceActionRequest)
}

// requestLogs asks the service's agent for a fresh bounded log page. It runs
// the same inventory-bound, idempotent read job the action endpoint used to
// queue for `logs`, so the change and the read are separate operations.
func (h *serviceRuntimeHandlers) requestLogs(e *httpx.Event) error {
	return h.serviceRequest(e, "homelab.services.logs", decodeServiceLogsRequest)
}

func (h *serviceRuntimeHandlers) serviceRequest(
	e *httpx.Event,
	scope string,
	decode func(*httpx.Event) (string, string, serviceActionRequest, bool, error),
) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, scope)
	if tenantErr != nil {
		return tenantErr
	}
	if h.orch == nil || h.jobs == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed service control is unavailable", nil)
	}
	serviceID, idempotencyKey, request, lockAction, requestErr := decode(e)
	if requestErr != nil {
		return requestErr
	}
	if faultErr := refuseApplicationTestFault(e, request, ownerID, tenantID); faultErr != nil {
		return faultErr
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load service", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && !isInstanceOwner && stack.OwnerSubjectID != ownerID) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to authorize service", nil)
	}
	// The Gateway pins an action and a log request of a server-bound caller to
	// the server it verified (`expected_server_id`, see
	// inventoryMCPServerBoundOperations); a service placed elsewhere is refused
	// before anything is queued.
	request.expectedServerID = e.Request.URL.Query().Get("expected_server_id")
	if err := rejectServiceOffPinnedServer(e, service, request.expectedServerID); err != nil {
		return err
	}
	if lockAction {
		return h.applyMutationLock(e, tenantID, ownerID, service, request.Action, request.expectedServerID)
	}
	if request.Action == serviceActionUpdate && request.Version != "" {
		return h.applicationUpdate(e, tenantID, ownerID, idempotencyKey, service, stack, request)
	}
	if applicationReleaseCloseStep(request.Action) != "" {
		return h.applicationReleaseClose(e, tenantID, ownerID, idempotencyKey, service, stack, request)
	}
	digest := serviceActionDigest(request.expectedServerID, []string{
		tenantID, serviceID, request.Action, strconv.FormatInt(request.ExpectedInventoryRevision, 10),
		strconv.FormatInt(int64(request.Limit), 10), request.Cursor,
	})
	// Every agent-executed mutation is one governed action card; `logs` is
	// the only action that stays a (read) job.
	useCard := serviceActionUsesCard(request.Action)
	var lifecycleRequest jobs.StackKitLifecycleRequest
	if useCard {
		if err := h.authorizeServiceAction(e, tenantID, ownerID, service, request.Action); err != nil {
			return err
		}
		if keyErr := h.refuseKeyHeldByServiceActionJob(e, tenantID, ownerID, idempotencyKey); keyErr != nil {
			return keyErr
		}
		// Replay before validating the target: a lost-response retry must
		// return the existing card even though the first attempt already
		// moved the inventory revision, locked the service or lost its agent
		// connection.
		if replayed, replayErr := h.replayServiceActionCard(e, tenantID, ownerID, idempotencyKey, digest, service, request.Action); replayed || replayErr != nil {
			return replayErr
		}
	} else {
		lifecycleRequest = jobs.StackKitLifecycleRequest{
			StackID: stack.ID, StackKitInstanceID: stack.StackKitInstanceID, TenantID: tenantID, OwnerID: ownerID,
			Operation: jobs.StackKitLifecycleServiceLogs, ServiceKey: serviceActionControlKey(service),
			LogTail: request.Limit, LogCursor: request.Cursor, ServiceID: service.ID,
			DurableJobID: jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey), ServiceActionDigest: digest,
		}
		if replayed, replayErr := h.replayServiceAction(e, tenantID, service, request.Action, lifecycleRequest); replayed || replayErr != nil {
			return replayErr
		}
	}
	// Fail-closed: an owner guardrail refuses every agent-executed mutation.
	// Reads stay open, so `logs` is still how an owner inspects a frozen service.
	if service.MutationLock.Locked() && serviceMutatingActions[request.Action] {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", map[string]any{
			"reason":                 "service_locked",
			"mutation_lock":          serviceMutationLockResponse(service.MutationLock),
			"unlock_required_action": serviceActionUnfreeze,
		})
	}
	if sources := serviceGroupLockSources(*service); len(sources) != 0 && serviceMutatingActions[request.Action] {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Application control is locked", map[string]any{
			"reason_code": "application_control_locked", "unlock_required_action": serviceActionUnfreeze, "unlock_service_ids": sources,
		})
	}
	target, targetErr := h.validateServiceActionTarget(e, tenantID, service, stack, request)
	if targetErr != nil {
		return targetErr
	}
	if maintenanceErr := refuseDuringServerMaintenance(e, h.servers, tenantID, controlplane.ServerMaintenanceScope{
		ServerID: target.server.ID, AgentID: target.server.WorkerID,
	}); maintenanceErr != nil {
		return maintenanceErr
	}
	if request.Action == serviceActionUpdate {
		// An update is the stack upgrade to the pinned StackKits release. It
		// rewrites every service of the stack, so a locked sibling refuses it.
		if lockedErr := h.refuseLockedStackServices(e, tenantID, stack.ID); lockedErr != nil {
			return lockedErr
		}
	}
	if useCard {
		return h.executeServiceActionCard(e, tenantID, ownerID, idempotencyKey, digest, service, stack, target.server, request.Action)
	}
	lifecycleRequest.AgentID = target.server.WorkerID
	lifecycleRequest.StackKit = target.stackKit
	return h.enqueueServiceAction(e, tenantID, stack.ID, service, request.Action, lifecycleRequest)
}

// authorizeServiceAction is the plan gate of one governed service action. A
// backup is part of no plan, and neither is an update of the home that brings a
// security fix for this server.
func (h *serviceRuntimeHandlers) authorizeServiceAction(e *httpx.Event, tenantID, ownerID string, service *controlplane.ServiceRuntime, action string) error {
	ctx := e.Request.Context()
	switch {
	case action == serviceActionBackup:
		return nil
	case action != serviceActionUpdate && adoptedApplication(service):
		// An adopted application's power action operates the owner's server.
		if err := authorizeOwnerServerOperate(ctx, h.policy, h.servers, inventoryScope{tenantID: tenantID, ownerID: ownerID}, service.ServerID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
		return nil
	}
	refusal := tenantguard.RequireChangePlan(ctx, tenantID, ownerID)
	if refusal != nil && action == serviceActionUpdate {
		if updates, ok := h.orch.(homeUpdatesWithoutPlan); ok && homeUpdateWithoutPlan(ctx, updates, h.servers, tenantID, ownerID, service.ServerID) {
			return nil
		}
	}
	return refusal
}

// homeUpdatesWithoutPlan knows whether a server's pending StackKits release is a
// security update of the home, which needs no plan.
type homeUpdatesWithoutPlan interface {
	StackKitsUpdateWithoutPlan(ctx context.Context, tenantID, ownerID, workerID, targetRelease string) bool
}

func homeUpdateWithoutPlan(ctx context.Context, updates homeUpdatesWithoutPlan, servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}, tenantID, ownerID, serverID string) bool {
	if updates == nil || servers == nil {
		return false
	}
	server, err := servers.GetServerRuntime(ctx, tenantID, strings.TrimSpace(serverID))
	return err == nil && server != nil && updates.StackKitsUpdateWithoutPlan(ctx, tenantID, ownerID, strings.TrimSpace(server.WorkerID), "")
}

// replayServiceAction answers a retry from the stored job receipt. The job id
// is derived from tenant, principal and Idempotency-Key, and the stored
// receipt must match the request fingerprint, so a replay never crosses scopes
// and a different body under the same key stays a conflict. Only a durable
// pending job that this process no longer queues falls through, so the
// validated enqueue path can rebuild a job lost to a restart.
func (h *serviceRuntimeHandlers) replayServiceAction(
	e *httpx.Event,
	tenantID string,
	service *controlplane.ServiceRuntime,
	action string,
	lifecycleRequest jobs.StackKitLifecycleRequest,
) (bool, error) {
	existing, err := h.jobs.GetJob(e.Request.Context(), tenantID, lifecycleRequest.DurableJobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	if !jobs.MatchesStackKitServiceActionReceipt(existing.Result, lifecycleRequest) {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
	}
	if strings.EqualFold(existing.State, "pending") && !h.orch.StackKitLifecycleJobQueued(existing.ID) {
		return false, nil
	}
	return true, httpx.Success(e, http.StatusAccepted, serviceActionResponse{
		JobID: existing.ID, ServiceID: service.ID, Action: action, Status: serviceActionJobStatus(existing.State),
	})
}

type serviceActionTarget struct {
	server   *controlplane.ServerRuntime
	stackKit string
}

func decodeServiceActionRequest(e *httpx.Event) (string, string, serviceActionRequest, bool, error) {
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if serviceID == "" || idempotencyKey == "" || len(idempotencyKey) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Service ID and a bounded Idempotency-Key are required", nil)
	}
	var request serviceActionRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Request body must contain one JSON document", nil)
	}
	request.Action = strings.ToLower(strings.TrimSpace(request.Action))
	if request.Action == serviceActionLogs {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Logs are a read: request them with POST /api/v1/registry/services/{serviceId}/logs", nil)
	}
	if !serviceActionVocabulary[request.Action] {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Action must be start, stop, restart, update, rollback_update, accept_update, backup, freeze, or unfreeze", nil)
	}
	lockAction := request.Action == serviceActionFreeze || request.Action == serviceActionUnfreeze
	// The guardrail is a control-plane fact, not an observation of the runtime.
	// Binding it to an inventory revision would imply a runtime guarantee we do
	// not make - and would make a service unlockable exactly when its agent is
	// unreachable, which is when an owner most wants to freeze it.
	if lockAction && request.ExpectedInventoryRevision != 0 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "expected_inventory_revision is not applicable to freeze and unfreeze", nil)
	}
	if request.Limit != 0 || strings.TrimSpace(request.Cursor) != "" {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "limit and cursor belong to the logs request", nil)
	}
	request.Version, request.Digest, request.AdvisoryID = strings.TrimSpace(request.Version), strings.TrimSpace(request.Digest), strings.TrimSpace(request.AdvisoryID)
	request.TestFault = strings.TrimSpace(request.TestFault)
	request.OperationID = strings.TrimSpace(request.OperationID)
	// The request digest joins its parts with NUL, so no part may carry one.
	for _, part := range []string{request.Version, request.Digest, request.AdvisoryID, request.TestFault, request.OperationID} {
		if strings.ContainsRune(part, 0) {
			return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
		}
	}
	if request.TestFault != "" && (request.Action != serviceActionUpdate || request.Version == "" || !jobs.ValidApplicationTestFault(request.TestFault)) {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "test_fault is verify or rollback and only valid for an application update", nil)
	}
	if request.Action != serviceActionUpdate && (request.Version != "" || request.Digest != "" || request.AcknowledgeUntested || request.AdvisoryID != "") {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "version, digest, acknowledge_untested and advisory_id are only valid for update", nil)
	}
	if (applicationReleaseCloseStep(request.Action) != "") != (request.OperationID != "") || len(request.OperationID) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "rollback_update and accept_update name exactly the operation_id the application update returned", nil)
	}
	if (request.Version == "") != (request.Digest == "") || (request.Version == "" && (request.AcknowledgeUntested || request.AdvisoryID != "")) ||
		len(request.Version) > 128 || len(request.Digest) > 80 || len(request.AdvisoryID) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "An application update names one version with its digest", nil)
	}
	return serviceID, idempotencyKey, request, lockAction, nil
}

// serviceLogsRequest is the body of the log read; it names no action.
type serviceLogsRequest struct {
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	Limit                     int32  `json:"limit,omitempty"`
	Cursor                    string `json:"cursor,omitempty"`
}

func decodeServiceLogsRequest(e *httpx.Event) (string, string, serviceActionRequest, bool, error) {
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if serviceID == "" || idempotencyKey == "" || len(idempotencyKey) > 128 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Service ID and a bounded Idempotency-Key are required", nil)
	}
	var body serviceLogsRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Request body must contain one JSON document", nil)
	}
	request := serviceActionRequest{
		Action: serviceActionLogs, ExpectedInventoryRevision: body.ExpectedInventoryRevision,
		Limit: body.Limit, Cursor: strings.TrimSpace(body.Cursor),
	}
	if request.Limit == 0 {
		request.Limit = 100
	}
	if request.Limit < 1 || request.Limit > 200 || len(request.Cursor) > 2048 {
		return "", "", serviceActionRequest{}, false, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Service logs require limit 1..200 and a bounded cursor", nil)
	}
	return serviceID, idempotencyKey, request, false, nil
}

func (h *serviceRuntimeHandlers) validateServiceActionTarget(
	e *httpx.Event,
	tenantID string,
	service *controlplane.ServiceRuntime,
	stack *controlplane.Stack,
	request serviceActionRequest,
) (serviceActionTarget, error) {
	if strings.TrimSpace(stack.StackKitInstanceID) == "" {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service StackKit instance identity is unavailable", nil)
	}
	placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	if placement.TargetKind != serviceregistry.TargetKindServer {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service runtime target is not server-bound", map[string]any{"target_kind": placement.TargetKind})
	}
	server, err := h.servers.GetServerRuntime(e.Request.Context(), tenantID, service.ServerID)
	if err != nil || server == nil {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service server is unavailable", map[string]any{inventoryReasonCodeField: serviceActionReasonServerOffline})
	}
	if request.ExpectedInventoryRevision <= 0 || request.ExpectedInventoryRevision != server.InventoryRevision || metadataInt64(service.Metadata, "inventory_revision") != server.InventoryRevision {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Inventory revision is stale", map[string]any{inventoryReasonCodeField: serviceActionReasonChanged, "current_inventory_revision": server.InventoryRevision})
	}
	if service.ObservedAt == nil || h.now().UTC().Sub(service.ObservedAt.UTC()) > runtimehealth.FreshHeartbeatWindow {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service observation is stale", map[string]any{inventoryReasonCodeField: serviceActionReasonServerOffline})
	}
	if server.ConnectionState != string(serverregistry.ConnectionConnected) && server.ConnectionState != string(serverregistry.ConnectionDegraded) {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service agent is not connected", map[string]any{inventoryReasonCodeField: serviceActionReasonServerOffline})
	}
	// Validated against the same projection the read model advertises, so the
	// advertised and the enforced capability set cannot drift apart.
	if request.Action == serviceActionUpdate && request.Version != "" {
		// An application update: its policy runs on a fresh fact in
		// applicationUpdate (admitApplicationUpdate).
	} else if applicationReleaseCloseStep(request.Action) != "" {
		// Closing an update's release operation admits itself
		// (applicationReleaseClose); the node binds it to the use case.
	} else if request.Action == serviceActionUpdate {
		if !updateAllowed(*service, h.serviceVersionFor(e.Request.Context(), *service, server, true), server) {
			return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", map[string]any{"reason_code": "service_update_unavailable"})
		}
	} else if request.Action == serviceActionBackup {
		if !backupAllowed(*service, server) {
			return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", map[string]any{"reason_code": "service_backup_unavailable"})
		}
	} else if request.Action == serviceActionOwnApplication {
		// An own-application step admits itself (ownApplicationTarget).
	} else if !containsString(serviceRuntimeAllowedActions(service.Capabilities, service.MutationLock.Locked()), request.Action) {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", nil)
	}
	stackKit := serviceActionKitName(service.StackKitVersion)
	if stackKit == "" {
		stackKit = firstNonEmptyString(stackString(stack, "stackkit_catalog_ref"), stackString(stack, "stackkit_foundation"), stringFromAnyMap(stack.Config, "stackkit"), stringFromAnyMap(stack.Config, "kit"))
	}
	return serviceActionTarget{server: server, stackKit: stackKit}, nil
}

func (h *serviceRuntimeHandlers) enqueueServiceAction(
	e *httpx.Event,
	tenantID, stackID string,
	service *controlplane.ServiceRuntime,
	action string,
	lifecycleRequest jobs.StackKitLifecycleRequest,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, getErr := h.jobs.GetJob(e.Request.Context(), tenantID, lifecycleRequest.DurableJobID); getErr == nil {
		if !jobs.MatchesStackKitServiceActionReceipt(existing.Result, lifecycleRequest) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
		}
		if !strings.EqualFold(existing.State, "pending") {
			return httpx.Success(e, http.StatusAccepted, serviceActionResponse{
				JobID: existing.ID, ServiceID: service.ID, Action: action, Status: serviceActionJobStatus(existing.State),
			})
		}
	} else if !errors.Is(getErr, controlplane.ErrNotFound) {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	if conflictID, conflictErr := h.activeServiceActionJob(e.Request.Context(), tenantID, stackID, service.ID, lifecycleRequest.DurableJobID); conflictErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
	} else if conflictID != "" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive, "job_id": conflictID})
	}
	// A governed mutation of this service or a stack-wide update or backup
	// executing on the action-card path holds the service as well.
	if action != serviceActionLogs {
		key := serviceActionControlKey(service)
		if jobs.HomeAssistantComponent(service) && jobs.IsApplicationConnectorLifecycleOperation(lifecycleRequest.Operation) {
			key = lifecycleRequest.ServiceKey
		}
		if cardID, cardErr := h.activeServiceMutationCard(e.Request.Context(), tenantID, stackID, key, ""); cardErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
		} else if cardID != "" {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive, "action_card_id": cardID})
		}
	}
	jobID, err := h.orch.EnqueueStackKitLifecycle(e.Request.Context(), lifecycleRequest)
	if err != nil {
		if errors.Is(err, controlplane.ErrServiceOperationBusy) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive})
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		if errors.Is(err, controlplane.ErrConflict) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to enqueue managed service action", map[string]any{"reason": err.Error()})
	}
	return httpx.Success(e, http.StatusAccepted, serviceActionResponse{
		JobID: jobID, ServiceID: service.ID, Action: action, Status: "queued",
	})
}

// rejectServiceOffPinnedServer refuses a request pinned to expectedServerID
// when the service is not placed on exactly that server. An empty pin admits
// the owner-wide request unchanged.
func rejectServiceOffPinnedServer(e *httpx.Event, service *controlplane.ServiceRuntime, expectedServerID string) error {
	if expectedServerID == "" {
		return nil
	}
	placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	if placement.TargetKind != serviceregistry.TargetKindServer || service.ServerID != expectedServerID {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service placement changed", map[string]any{"reason_code": "service_server_changed"})
	}
	return nil
}

func serviceActionDigest(expectedServerID string, parts []string) string {
	if expectedServerID != "" {
		parts = append(parts, expectedServerID)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:])
}

// applyMutationLock asserts or clears the owner guardrail. It is executed
// entirely in the control plane: no job is enqueued and no agent is contacted,
// because the lock does not change what runs on the node - it changes what this
// control plane is willing to do to it. That is also why it deliberately skips
// the connection, freshness and inventory-revision preconditions of the
// agent-executed actions: an owner must be able to freeze a service whose agent
// is unreachable.
//
// Idempotency needs no separate ledger here. The aggregate write boundary is
// change-only, so a repeated freeze writes nothing and reports the same state;
// the required Idempotency-Key is kept for contract symmetry with the
// agent-executed actions.
func (h *serviceRuntimeHandlers) applyMutationLock(
	e *httpx.Event,
	tenantID, ownerID string,
	service *controlplane.ServiceRuntime,
	action, expectedServerID string,
) error {
	writer, ok := h.store.(controlplane.ServiceMutationLockStore)
	if !ok {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service lock control is unavailable", nil)
	}
	state := serviceregistry.MutationLocked
	reasonCode := "owner_locked"
	actor := ownerID
	if action == serviceActionUnfreeze {
		state, reasonCode, actor = serviceregistry.MutationUnlocked, "owner_unlocked", ""
	}
	if _, err := writer.SetServiceMutationLock(e.Request.Context(), tenantID, service.ID, expectedServerID,
		controlplane.ServiceMutationLock{State: state, ReasonCode: reasonCode, Actor: actor},
		reasonCode,
	); err != nil {
		if errors.Is(err, controlplane.ErrConflict) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service lock was concurrently changed", nil)
		}
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Service not found")
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to apply the service lock", nil)
	}
	return httpx.Success(e, http.StatusOK, serviceActionResponse{
		ServiceID: service.ID, Action: action, Status: "completed",
	})
}

func serviceActionJobStatus(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "pending", "waiting":
		return "queued"
	case "running", "completed", "failed", "cancelled", "canceled":
		return strings.ToLower(strings.TrimSpace(state))
	default:
		return "queued"
	}
}

func (h *serviceRuntimeHandlers) activeServiceActionJob(ctx context.Context, tenantID, stackID, serviceID, excludeJobID string) (string, error) {
	serviceJobs, ok := h.jobs.(controlplane.ServiceOperationJobStore)
	if !ok {
		return "", errors.New("complete service operation store is unavailable")
	}
	return serviceJobs.FindUnresolvedServiceJob(ctx, tenantID, stackID, serviceID, excludeJobID)
}

func (h *serviceRuntimeHandlers) logs(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.logs")
	if tenantErr != nil {
		return tenantErr
	}
	if h.jobs == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service logs are unavailable", nil)
	}
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	if serviceID == "" {
		return httpx.BadRequest(e, "Service ID is required", nil)
	}
	limit := 100
	if raw := strings.TrimSpace(e.Request.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			return httpx.BadRequest(e, "limit must be between 1 and 200", nil)
		}
		limit = parsed
	}
	cursor := strings.TrimSpace(e.Request.URL.Query().Get("cursor"))
	if len(cursor) > 2048 {
		return httpx.BadRequest(e, "cursor is too long", nil)
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load service", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && !isInstanceOwner && stack.OwnerSubjectID != ownerID) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to authorize service", nil)
	}
	// A server-bound read answers only while the service is on the pinned
	// server, and only with a page that server's agent collected: a page
	// collected before a relocation (another agent, or none recorded) is
	// skipped, so it never crosses to a lease of the new server.
	pinnedServerID := e.Request.URL.Query().Get("expected_server_id")
	if err := rejectServiceOffPinnedServer(e, service, pinnedServerID); err != nil {
		return err
	}
	pinnedAgentID := ""
	if pinnedServerID != "" {
		if h.servers == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service logs are unavailable", nil)
		}
		server, serverErr := h.servers.GetServerRuntime(e.Request.Context(), tenantID, pinnedServerID)
		if errors.Is(serverErr, controlplane.ErrNotFound) || (serverErr == nil && strings.TrimSpace(server.WorkerID) == "") {
			return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service placement changed", map[string]any{"reason_code": "service_server_changed"})
		}
		if serverErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to load service logs", nil)
		}
		pinnedAgentID = strings.TrimSpace(server.WorkerID)
	}
	rows, err := h.jobs.ListJobsByStack(e.Request.Context(), tenantID, service.StackID, 100)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to load service logs", nil)
	}
	for _, row := range rows {
		receipt, _ := row.Result["service_action_receipt"].(map[string]any)
		if stringFromAnyMap(receipt, "service_id") != serviceID || stringFromAnyMap(receipt, "action") != "logs" ||
			stringFromAnyMap(receipt, "log_cursor") != cursor {
			continue
		}
		if strings.EqualFold(row.State, "pending") || strings.EqualFold(row.State, "running") || strings.EqualFold(row.State, "waiting") {
			return httpx.Success(e, http.StatusAccepted, serviceLogsResponse{
				ServiceID: serviceID, JobID: row.ID, Status: serviceActionJobStatus(row.State), Entries: []serviceLogEntry{},
			})
		}
		if pinnedAgentID != "" && strings.TrimSpace(stringFromAnyMap(row.Result, "agent_id")) != pinnedAgentID {
			continue
		}
		// The newest request decides. A collection that ended without a page is
		// no empty log and no reason to show an older page as the current one.
		if !strings.EqualFold(row.State, "completed") {
			return httpx.Success(e, http.StatusOK, serviceLogsResponse{
				ServiceID: serviceID, JobID: row.ID, Status: "failed", Entries: []serviceLogEntry{},
			})
		}
		page, _ := row.Result["service_logs"].(map[string]any)
		entries := sanitizedServiceLogEntries(page["entries"], limit)
		return httpx.Success(e, http.StatusOK, serviceLogsResponse{
			ServiceID: serviceID, JobID: row.ID, Status: "completed", Entries: entries,
			NextCursor: firstNonEmptyString(stringFromAnyMap(page, "nextCursor"), stringFromAnyMap(page, "next_cursor")),
		})
	}
	return httpx.Success(e, http.StatusOK, serviceLogsResponse{ServiceID: serviceID, Status: "empty", Entries: []serviceLogEntry{}})
}

func sanitizedServiceLogEntries(value any, limit int) []serviceLogEntry {
	rows, _ := value.([]any)
	entries := make([]serviceLogEntry, 0, min(len(rows), limit))
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		timestamp, err := time.Parse(time.RFC3339Nano, stringFromAnyMap(row, "timestamp"))
		if err != nil {
			continue
		}
		message := strings.TrimSpace(secrets.Redact(stringFromAnyMap(row, "message")))
		if len(message) > 16*1024 {
			message = message[:16*1024]
		}
		entries = append(entries, serviceLogEntry{Timestamp: timestamp.UTC(), Message: message})
		if len(entries) == limit {
			break
		}
	}
	return entries
}

func metadataInt64(values map[string]any, key string) int64 {
	switch value := values[key].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case json.Number:
		parsed, _ := value.Int64()
		return parsed
	case string:
		parsed, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return parsed
	}
	return 0
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func (h *serviceRuntimeHandlers) list(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.list")
	if tenantErr != nil {
		return tenantErr
	}
	stackID := strings.TrimSpace(e.Request.URL.Query().Get("kit_deployment_id"))
	serverID := strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	page := h.readPage(e, tenantID, stackID)
	ownedStacks, err := h.ownedStackIDs(e, page, tenantID, ownerID, isInstanceOwner)
	if err != nil {
		return err
	}
	if stackID != "" && !ownedStacks[stackID] {
		return httpx.NotFound(e, "Stack not found")
	}
	rows, err := h.pageRuntimes(e, page, tenantID, stackID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.list.runtimes", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	servers, serverMapErr := h.serverMap(e, page, tenantID, stackID)
	if serverMapErr != nil {
		httpx.RecordDependencyFailure(e, "services.list.server_map", serverMapErr)
		// The server aggregate is the placement authority. Returning an empty
		// map here would turn a tenant/FGA/store outage into a false offline
		// service fleet, so preserve it as a typed unavailable state instead.
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	rows = projectDeclaredServiceControls(rows, servers)
	items := make([]serviceRuntimeResponse, 0, len(rows))
	response := h.responseForRequest(h.withStackedRows(withOwnApplicationNames(e.Request.Context(), rows), rows))
	for _, row := range rows {
		if !ownedStacks[row.StackID] || serviceLeftOutOfLists(row) {
			continue
		}
		server := servers[row.ServerID]
		if serviceregistry.NormalizePlacement(row.ServerID, row.Placement).TargetKind == serviceregistry.TargetKindServer &&
			(server == nil || controlplane.ServerHiddenFromCurrentInventory(*server)) {
			continue
		}
		canonicalID := row.ServerID
		if server != nil {
			canonicalID = server.ID
		}
		if serverID != "" && canonicalID != serverID {
			continue
		}
		items = append(items, response(row, server))
	}
	validator := make([]serviceRuntimeResponse, len(items))
	for i, item := range items {
		validator[i] = item.withoutElapsedCounters()
	}
	return httpx.ConditionalSuccess(e, items, validator)
}

// withoutElapsedCounters clears `placement.freshness.age_seconds`, the clock
// minus a timestamp the response also carries (`health.observed_at`, or
// `placement.observed_at` for a managed workload). It is served as-is but
// excluded from the response validator, because it changes every second and
// would make a conditional read of an unchanged service never match.
func (r serviceRuntimeResponse) withoutElapsedCounters() serviceRuntimeResponse {
	r.Placement.Freshness.AgeSeconds = nil
	return r
}

func (h *serviceRuntimeHandlers) get(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	serviceID := strings.TrimSpace(e.Request.PathValue("serviceId"))
	if serviceID == "" {
		return httpx.BadRequest(e, "Service ID is required", nil)
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.services.read")
	if tenantErr != nil {
		return tenantErr
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.get.runtime", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && !isInstanceOwner && stack.OwnerSubjectID != ownerID) {
		return httpx.NotFound(e, "Service not found")
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "services.get.stack", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service authorization is unavailable", nil)
	}
	var server *controlplane.ServerRuntime
	if serviceregistry.NormalizePlacement(service.ServerID, service.Placement).TargetKind == serviceregistry.TargetKindServer {
		server, err = h.servers.GetServerRuntime(e.Request.Context(), tenantID, service.ServerID)
		if err != nil || server == nil {
			// A server-bound service without readable server authority is not an
			// offline service. Keep the API honest about the unavailable inventory.
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service server inventory is unavailable", nil)
		}
	}
	item := h.responseForRequest(e.Request.Context())(*service, server)
	return httpx.ConditionalSuccess(e, item, item.withoutElapsedCounters())
}

// readPage reads the whole list in one transaction. After a failure the caller
// reads part by part, as without a page reader, and answers as those reads do.
func (h *serviceRuntimeHandlers) readPage(e *httpx.Event, tenantID, stackID string) *controlplane.ServicePage {
	if h.page == nil || h.pagePause.active() {
		return nil
	}
	page, err := h.page.ReadServicePage(e.Request.Context(), tenantID, stackID)
	if err != nil {
		h.pagePause.note(err)
		httpx.RecordDependencyFailure(e, "services.list.page", err)
		return nil
	}
	return page
}

func (h *serviceRuntimeHandlers) pageRuntimes(e *httpx.Event, page *controlplane.ServicePage, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
	if page != nil {
		return page.Runtimes, nil
	}
	return h.store.ListServiceRuntimes(e.Request.Context(), tenantID, stackID, "")
}

func (h *serviceRuntimeHandlers) ownedStackIDs(e *httpx.Event, page *controlplane.ServicePage, tenantID, ownerID string, isInstanceOwner bool) (map[string]bool, error) {
	var stacks []controlplane.Stack
	if page != nil {
		stacks = page.Stacks
	} else {
		var err error
		if stacks, err = h.stacks.ListStacksByTenant(e.Request.Context(), tenantID); err != nil {
			httpx.RecordDependencyFailure(e, "services.owned_stacks", err)
			return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service authorization is unavailable", nil)
		}
	}
	result := make(map[string]bool, len(stacks))
	for _, stack := range stacks {
		if isInstanceOwner || stack.OwnerSubjectID == ownerID {
			result[stack.ID] = true
		}
	}
	return result, nil
}

func (h *serviceRuntimeHandlers) serverMap(e *httpx.Event, page *controlplane.ServicePage, tenantID, stackID string) (map[string]*controlplane.ServerRuntime, error) {
	var rows []controlplane.ServerRuntime
	if page != nil {
		rows = page.Servers
	} else {
		var err error
		if rows, err = h.servers.ListServerRuntimesByTenant(e.Request.Context(), tenantID, stackID); err != nil {
			return nil, err
		}
	}
	result := make(map[string]*controlplane.ServerRuntime, len(rows))
	for i := range rows {
		result[rows[i].ID] = &rows[i]
		if rows[i].NodeID != "" {
			result[rows[i].NodeID] = &rows[i]
		}
	}
	return result, nil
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

func (h *serviceRuntimeHandlers) responseWithAdmission(ctx context.Context, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, admission func() (*agentpb.StackKitReleasePin, error)) serviceRuntimeResponse {
	if server != nil {
		service.ServerID = server.ID
	}
	placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	observedState, healthState := service.ObservedState, service.HealthState
	reasonCode := ""
	access := sanitizedServiceAccess(service.Access)
	locked := service.MutationLock.Locked()
	allowedActions := serviceRuntimeAllowedActions(service.Capabilities, locked)
	switch placement.TargetKind {
	case serviceregistry.TargetKindServer:
		connection := string(serverregistry.ConnectionOffline)
		if server != nil {
			connection = server.ConnectionState
		}
		if connection != string(serverregistry.ConnectionConnected) && connection != string(serverregistry.ConnectionDegraded) {
			observedState, healthState, reasonCode = monitoringStatusUnknown, monitoringStatusUnknown, "server_connection_"+connection
		}
	case serviceregistry.TargetKindUnknown:
		observedState, healthState, reasonCode = monitoringStatusUnknown, monitoringStatusUnknown, "service_placement_unknown"
		allowedActions = []string{}
	case serviceregistry.TargetKindManagedWorkload:
		// Provider-native controls are not implemented by this release. Preserve
		// measured state but do not advertise server/StackKit actions.
		allowedActions = []string{}
	}
	// A placement that supports no action at all must still be able to clear an
	// owner guardrail it acquired earlier, otherwise the lock is a trap.
	if locked && !containsString(allowedActions, serviceActionUnfreeze) {
		allowedActions = append(allowedActions, serviceActionUnfreeze)
	}
	adoption := h.adoptionAvailability(ctx, service, admission)
	managementState := string(serviceregistry.CanonicalManagementState(service.ManagementState))
	ownApplication := h.ownApplicationProjection(ctx, service, server, observedState)
	versionService := service
	if ownApplication != nil {
		// StackKits runs this container as an own application: it is managed
		// by construction even though the Guard discovered it as a container.
		// Promote before serviceVersionFor so stacked apps are never stamped
		// UpdateMode: "adopt_required" and evaluate update/CVE metadata properly.
		managementState = string(serviceregistry.ManagementManaged)
		versionService.ManagementState = managementState
	}
	version := h.serviceVersionFor(ctx, versionService, server, false)
	// Serve the key and name the application read model actually groups by: an
	// observed row persisted before recognition carries the agent's `system`
	// placeholder, and a row stamped with its StackKit platform project would
	// otherwise name every service of the kit after the kit.
	grouping := resolveServiceApplication(service)
	applicationKey, applicationName := grouping.Key, applicationDisplayName(service, grouping.Key)
	if placement.TargetKind == serviceregistry.TargetKindServer {
		// Advertised from the same rules the endpoints enforce: update runs the
		// stack upgrade, adopt starts the adoption plan of an observed service.
		if updateAllowed(service, version, server) || applicationUpdateAllowed(service, version, server, func() bool {
			return h.catalogDispatches(ctx, service.TenantID, service.StackID, applicationUpdateCatalogOperation)
		}) || h.databaseMoveAllowed(ctx, service, version, server) {
			allowedActions = append(allowedActions, serviceActionUpdate)
		}
		if backupAllowed(service, server) {
			allowedActions = append(allowedActions, serviceActionBackup)
		}
		if (adoption.ExecutionAvailable || (adoption.StackIt != nil && adoption.StackIt.Available)) && !locked && serviceregistry.CanonicalManagementState(service.ManagementState) == serviceregistry.ManagementObserved {
			allowedActions = append(allowedActions, serviceActionAdopt)
		}
		sort.Strings(allowedActions)
	}
	if reasonCode != "" {
		access = serviceAccess(serviceAccessUnavailable, "", "", reasonCode, "")
	} else if observedState == string(serviceregistry.ObservedRunning) && healthState == string(serviceregistry.HealthUnknown) {
		// Says something about the health only: an app behind the sign-in answers
		// with its sign-in page, so its health stays unmeasured and its address
		// can still be opened.
		reasonCode = "health_not_measured"
	} else if healthState == string(serviceregistry.HealthUnhealthy) {
		reasonCode = addressFailureReason(service)
	}
	placementFreshness := h.placementFreshness(placement, service.ObservedAt)
	provenance := map[string]interface{}{
		"definition_authority": serviceStackKits, "runtime_authority": serviceRuntimeAuthority, "observation_source": service.Source,
	}
	if control := stringFromAnyMap(service.Metadata, serviceControlKey); control != "" {
		provenance[serviceControlKey] = control
		provenance[serviceControlID] = stringFromAnyMap(service.Metadata, serviceControlID)
		provenance["control_scope"] = "application"
		provenance["control_application_key"] = applicationKey
	}
	for _, key := range []string{serviceAddressID, servicePartOf} {
		if other := stringFromAnyMap(service.Metadata, key); other != "" {
			provenance[key] = other
		}
	}
	var actionGuard map[string]any
	if sources := serviceGroupLockSources(service); len(sources) != 0 {
		actionGuard = map[string]any{"reason_code": "application_control_locked", "unlock_required_action": serviceActionUnfreeze, "unlock_service_ids": sources}
	}
	if counterpart := stringFromAnyMap(service.Metadata, serviceSupersededBy); counterpart != "" {
		provenance[serviceSupersededBy] = counterpart
		allowedActions = []string{}
		if locked {
			allowedActions = append(allowedActions, serviceActionUnfreeze)
		}
	}
	if backfill, _ := service.Metadata["backfill"].(bool); backfill {
		provenance["migration_mode"] = "read_through_backfill"
	}
	return serviceRuntimeResponse{
		ID: service.ID, KitDeploymentID: service.StackID, ServerID: service.ServerID,
		TargetKind: string(placement.TargetKind),
		Placement: serviceRuntimePlacement{
			ProviderID: placement.ProviderID, ManagedTargetRef: placement.ManagedTargetRef,
			ProviderReceiptRef: placement.ProviderReceiptRef, SLAPolicyRef: placement.SLAPolicyRef,
			BackupPolicyRef: placement.BackupPolicyRef, EvidenceRef: placement.EvidenceRef,
			ObservedAt: placement.ObservedAt, Freshness: placementFreshness,
		},
		ServiceKey: service.ServiceKey, ServiceInstance: service.ServiceInstance,
		Name:                   service.Name,
		ApplicationKey:         applicationKey,
		ApplicationDisplayName: applicationName,
		Catalog:                serviceCatalogEntry(service),
		Version:                version,
		PlacementClass:         servicePlacementClass(placement, server),
		Role:                   stringFromAnyMap(service.Metadata, "role"),
		Lifecycle:              stringFromAnyMap(service.Metadata, "lifecycle"),
		OperationalImpact:      stringFromAnyMap(service.Metadata, "operational_impact"),
		InternalAddress:        personServiceAddress(stringFromAnyMap(service.Metadata, "internal_address")),
		RuntimeIdentity:        stringMapFromAny(service.Metadata["runtime_identity"]),
		Adoption:               adoption,
		OwnApplication:         ownApplication,
		ManagementState:        managementState,
		MutationLock:           serviceMutationLockResponse(service.MutationLock),
		DesiredState:           service.DesiredState, ObservedState: observedState,
		Health:          serviceRuntimeHealth{State: healthState, ObservedAt: service.ObservedAt, ReasonCode: reasonCode},
		StackKitVersion: service.StackKitVersion, Access: access,
		AllowedActions: allowedActions, Source: service.Source,
		InventoryRevision: metadataInt64(service.Metadata, "inventory_revision"),
		EvidenceRef:       stringFromAnyMap(service.Metadata, "evidence_ref"),
		Provenance:        provenance,
		ActionGuard:       actionGuard,
		CreatedAt:         service.CreatedAt, UpdatedAt: service.UpdatedAt,
	}
}

// addressFailureReason tells an application whose address does not answer from
// one with a broken or stopped container, for which it is empty: after a start
// the first may only not be ready yet.
func addressFailureReason(service controlplane.ServiceRuntime) string {
	const notAnswering = "address_not_answering"
	health, _ := mapFromJSONAny(service.Metadata["health"])
	if stringFromAnyMap(health, "source") == "http-probe" {
		return notAnswering
	}
	container := stringFromAnyMap(service.Metadata, "reported_status")
	switch state := runtimehealth.DeriveServiceState(runtimehealth.ServerHealthy, container, health, nil); {
	case stringFromAnyMap(service.Metadata, "container_id") == "" || state == runtimehealth.ServiceUnhealthy:
		return ""
	case state == runtimehealth.ServiceStarting:
		return "container_starting"
	case container == string(serviceregistry.ObservedRunning):
		return notAnswering
	}
	return ""
}

// placementFreshness reports how old the evidence behind a placement is. The
// placement shapes are disjoint (migration 076): a server placement carries no
// placement evidence of its own, because the server binding is the placement
// and the service's runtime observation on that server is its evidence. A
// managed workload carries its own evidence reference and observation time.
// Anything else stays unknown.
func (h *serviceRuntimeHandlers) placementFreshness(placement serviceregistry.Placement, serviceObservedAt *time.Time) serverRuntimeTargetFreshness {
	var observedAt *time.Time
	switch placement.TargetKind {
	case serviceregistry.TargetKindServer:
		observedAt = serviceObservedAt
	case serviceregistry.TargetKindManagedWorkload:
		if placement.EvidenceRef != "" {
			observedAt = placement.ObservedAt
		}
	}
	if observedAt == nil || observedAt.IsZero() {
		return serverRuntimeTargetFreshness{State: "unknown"}
	}
	seconds := max(int64(h.now().UTC().Sub(observedAt.UTC()).Seconds()), 0)
	return serverRuntimeTargetFreshness{State: "recorded", AgeSeconds: &seconds}
}

func stringMapFromAny(value any) map[string]string {
	result := map[string]string{}
	values, _ := value.(map[string]any)
	if direct, ok := value.(map[string]string); ok {
		return boundedStringMap(direct, 16, 128, 1024)
	}
	for key, item := range values {
		if text, ok := item.(string); ok {
			result[key] = text
		}
	}
	return boundedStringMap(result, 16, 128, 1024)
}

func sanitizedServiceAccess(access map[string]any) map[string]any {
	mode := stringFromAnyMap(access, serviceAccessModeKey)
	switch mode {
	case serviceAccessDirect:
		if address := safePublicServiceURL(stringFromAnyMap(access, serviceAccessURLKey)); address != "" {
			return serviceAccess(mode, address, boundedAccessValue(access, serviceAccessProfileRefKey), "", "")
		}
		observed, _ := boolValueFromAny(access[serviceAccessObservedKey])
		if observed && stringFromAnyMap(access, serviceAccessSourceKey) == serviceStackKitManifest {
			if address := safeObservedDirectServiceURL(stringFromAnyMap(access, serviceAccessURLKey)); address != "" {
				return serviceAccess(mode, address, boundedAccessValue(access, serviceAccessProfileRefKey), "", "")
			}
		}
	case serviceAccessRelay:
		address := safeKombifyRelayURL(stringFromAnyMap(access, serviceAccessURLKey))
		routeID := boundedAccessValue(access, "route_id")
		if address != "" && routeID != "" {
			return serviceAccess(mode, address, boundedAccessValue(access, serviceAccessProfileRefKey), "", routeID)
		}
	}
	return serviceAccess(serviceAccessUnavailable, "", "", firstNonEmptyString(boundedAccessValue(access, "reason_code"), "invalid_access_contract"), "")
}

func boundedAccessValue(access map[string]any, key string) string {
	value := strings.TrimSpace(stringFromAnyMap(access, key))
	if len(value) > 256 {
		return value[:256]
	}
	return value
}

// serviceActionKitName extracts the kit name from a service's StackKit
// identity. The inventory records either "kit@version" or only the bare
// version ("5.1.0"); a bare version names no kit, and handing it to the local
// execution binding made every action on a cloud-kit service fail with "no
// local execution binding is known for StackKit \"5.1.0\"".
func serviceActionKitName(identity string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(identity), "@")
	name = strings.TrimSpace(name)
	if name == "" || (name[0] >= '0' && name[0] <= '9') {
		return ""
	}
	return name
}
