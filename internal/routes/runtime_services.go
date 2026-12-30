package routes

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
)

type ServiceRuntimeRouteConfig struct {
	// Features reads own_application_creation; nil keeps creation off.
	Features    stacks.DecisionReceiptFeatures
	UpdateHolds appupdateauthority.PostgresStore
	Metrics     monitoring.MetricsQueryBackend
	Policy      InventoryPolicy
	Store       controlplane.ServiceRuntimeStore
	Stacks      controlplane.StackStore
	Servers     controlplane.ServerRuntimeStore
	Jobs        controlplane.JobStore
	// Recipes keeps the app recipes the tenant proved; nil knows none.
	Recipes controlplane.OwnApplicationRecipeStore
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
	// AdoptedRestartEligibility checks Gateway K40 retry interlock eligibility
	// for adopted-application restarts without affecting native StackKits services.
	AdoptedRestartEligibility AdoptedRestartEligibilityChecker
	// RequireGatewayAdoptedEligibility fails closed in hosted mode when Gateway
	// K40 eligibility is required but AdoptedRestartEligibility is nil.
	RequireGatewayAdoptedEligibility bool
	// AdoptedEscalator dispatches idempotent adopted-HA escalations to Gateway K40.
	AdoptedEscalator AdoptedHAEscalator
	// Incidents tracks deduplicated adopted-HA episodes and pending escalations.
	Incidents incidents.Store
	// FunctionalChecker is the read-only check that may close a case of an
	// adopted Home Assistant that recovered without a restart; nil keeps it open.
	FunctionalChecker rilactionexecution.FunctionalChecker
	// Effects reads what the owner may name as proof that an adopted Home
	// Assistant works; nil offers nothing.
	Effects AdoptedEffectReader
	// Moves are the owner's Home Assistant moves; nil without a local executor.
	Moves *HomeAssistantMigrationRoutes
	// LocalReads keeps the one confirmed question to an adopted Home Assistant
	// that needs no access token of it; nil offers none.
	LocalReads *homeassistant.EnrollmentStore
}

type serviceActionOrchestrator interface {
	EnqueueStackKitLifecycle(context.Context, jobs.StackKitLifecycleRequest) (string, error)
	// StackKitLifecycleJobQueued reports whether this process still holds the
	// job in its queue; a durable pending job it does not hold was lost to a
	// restart and must be enqueued again.
	StackKitLifecycleJobQueued(jobID string) bool
}

type serviceRuntimeHandlers struct {
	features             stacks.DecisionReceiptFeatures
	recipes              controlplane.OwnApplicationRecipeStore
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
	releaseCatalog func(ctx context.Context, tenantID, stackID string) (stackkitrelease.AdvancedOperationsCatalog, error)
	actionCards    *ServiceActionCards
	// commandChannelUnsupported serves a projector without cards.
	commandChannelUnsupported        bool
	hostEligibility                  *HostOperationEligibility
	managedPoolEnabled               func() bool
	managedPoolExecutor              ManagedPoolExecutor
	adoptedEligibility               AdoptedRestartEligibilityChecker
	requireGatewayAdoptedEligibility bool
	adoptedEscalator                 AdoptedHAEscalator
	incidents                        incidents.Store
	functionalChecker                rilactionexecution.FunctionalChecker
	effects                          AdoptedEffectReader
	moves                            *HomeAssistantMigrationRoutes
	localReads                       *homeassistant.EnrollmentStore
}

func RegisterServiceRuntimeRoutes(r *httpx.Router, cfg ServiceRuntimeRouteConfig) {
	if cfg.Store == nil || cfg.Stacks == nil || cfg.Servers == nil {
		panic("RegisterServiceRuntimeRoutes: service, stack and server stores required")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	h := serviceRuntimeHandlers{
		store: cfg.Store, stacks: cfg.Stacks, servers: cfg.Servers, jobs: cfg.Jobs, page: cfg.Page, now: cfg.Now,
		orch: cfg.Orchestrator, actionCards: cfg.ActionCards, terminalFacts: cfg.TerminalFacts, repairRefusals: cfg.RepairRefusals,
		adoptedEligibility: cfg.AdoptedRestartEligibility, requireGatewayAdoptedEligibility: cfg.RequireGatewayAdoptedEligibility,
		adoptedEscalator: cfg.AdoptedEscalator, incidents: cfg.Incidents, functionalChecker: cfg.FunctionalChecker, effects: cfg.Effects, moves: cfg.Moves, localReads: cfg.LocalReads,
	}
	h.policy, h.features, h.recipes = cfg.Policy, cfg.Features, cfg.Recipes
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
	r.GET("/api/v1/existing-home-assistant", h.listExistingHomeAssistant)
	r.GET("/api/v1/services/{serviceId}/adoption-draft", h.readAdoptionDraft)
	r.POST("/api/v1/services/{serviceId}/adoption-plans", h.prepareAdoption)
	r.GET("/api/v1/services/{serviceId}/adoption-plans/{planId}", h.readAdoption)
	r.POST("/api/v1/services/{serviceId}/adoption-plans/{planId}/execute", h.executeAdoption)
	r.POST("/api/v1/services/{serviceId}/adoption-plans/{planId}/withdraw", h.withdrawAdoption)
	r.GET("/api/v1/services/{serviceId}/adoption-consent", h.readAdoptedConsent)
	r.POST("/api/v1/services/{serviceId}/adoption-consent", h.approveAdoptedConsent)
	r.POST("/api/v1/services/{serviceId}/adoption-consent/narrow", h.narrowAdoptedConsent)
	r.GET("/api/v1/services/{serviceId}/expected-effect", h.readExpectedEffect)
	r.POST("/api/v1/services/{serviceId}/expected-effect", h.confirmExpectedEffect)
	r.DELETE("/api/v1/services/{serviceId}/expected-effect", h.removeExpectedEffect)
	r.GET("/api/v1/services/{serviceId}/local-read", h.readLocalRead)
	r.POST("/api/v1/services/{serviceId}/local-read", h.offerLocalRead)
	r.PUT("/api/v1/services/{serviceId}/local-read", h.connectLocalRead)
	r.DELETE("/api/v1/services/{serviceId}/local-read", h.removeLocalRead)
	r.POST("/api/v1/services/{serviceId}/release", h.releaseAdoption)
	r.POST("/api/v1/services/{serviceId}/stack-it/original", h.originalStackIt)
	r.POST("/api/v1/services/{serviceId}/own-application/operations", h.startOwnApplicationOperation)
	r.GET("/api/v1/services/{serviceId}/own-application/operations/{jobId}", h.readOwnApplicationOperation)
	r.POST("/api/v1/services/{serviceId}/own-application/operations/{jobId}/execute", h.executeOwnApplicationOperation)
	r.PUT("/api/v1/services/{serviceId}/own-application/profile", h.setOwnApplicationProfile)
	r.POST("/api/v1/services/{serviceId}/setup", h.startApplicationSetup)
	r.GET("/api/v1/services/{serviceId}/setup/{jobId}", h.readApplicationSetup)
	r.POST("/api/v1/servers/{serverId}/own-applications/trials", h.tryOwnApplication)
	r.POST("/api/v1/servers/{serverId}/own-applications/reviews", h.reviewOwnApplicationCreation)
	r.GET("/api/v1/servers/{serverId}/own-applications/operations/{jobId}", h.readOwnApplicationCreation)
	r.POST("/api/v1/servers/{serverId}/own-applications/operations/{jobId}/execute", h.executeOwnApplicationCreation)
	r.GET("/api/v1/own-applications/recipes", h.listOwnApplicationRecipes)
	r.GET("/api/v1/own-applications/recipes/{recipeKey}", h.getOwnApplicationRecipe)
	r.POST("/api/v1/own-applications/recipe-drafts", h.draftOwnApplicationRecipe)
	r.POST("/api/v1/own-applications/mcp-bundles/verify-activation", h.verifyMcpBundleActivation)
	r.POST("/api/v1/own-applications/mcp-bundles/teardown", h.startMcpBundleTeardown)
}
