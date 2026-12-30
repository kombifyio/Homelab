package main

import (
	"context"
	"fmt"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/executioncustody"
	"github.com/kombifyio/homelab/internal/managedstackkit"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/trust"
	storageauth "github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
	"os"
	"strings"
	"time"
)

func registerRuntimeInventoryRoutes(router *httpx.Router, deps routeDeps, state runtimeRouteState, inventoryPolicy routes.InventoryPolicy, actionCards *routes.ServiceActionCards) *routes.ManagedRuntimeExpansion {
	var metricWriter routes.WorkerMetricWriter
	if deps.monitor != nil && deps.monitor.tsdb != nil {
		metricWriter = deps.monitor.tsdb
	}
	stackStores := stackControlPlaneStores(deps.v2)
	deps.orch.ConfigureApplicationConnectorRefreshAuthorization(applicationConnectorRefreshAuthorization(deps.v2.authStore, inventoryPolicy, deps.startup.cfg.DeploymentMode.IsSaaS()))
	managedExpansion := routes.RegisterStackLifecycleRoutesWithStores(router, state.leaseSvc, nil, deps.featureSvc, routes.StackLifecycleStores{
		DeploymentMode: deps.startup.cfg.DeploymentMode,
		Stacks:         stackStores.Stacks,
		Workers:        workerControlPlaneStore(deps.v2),
		Jobs:           stackStores.Jobs,
		ManagedLeases:  state.runtimeActions.LeaseManager,
		Decommissioner: state.runtimeActions.LeaseDecommissioner,
	})
	workerStore := workerControlPlaneStore(deps.v2)
	if workerStore == nil {
		panic("registerRuntimeInventoryRoutes: DATABASE_URL required — PocketBase worker fallback removed (PB retirement)")
	}
	deps.log.Info("worker_routes_registered", "backend", "postgres")
	serverRuntimeStore := serverRuntimeControlPlaneStore(deps.v2)
	if serverRuntimeStore == nil {
		panic("registerRuntimeInventoryRoutes: DATABASE_URL required for canonical server registry")
	}
	serviceRuntimeStore := serviceRuntimeControlPlaneStore(deps.v2)
	if serviceRuntimeStore == nil {
		panic("registerRuntimeInventoryRoutes: DATABASE_URL required for canonical service registry")
	}
	maintenanceAuthority := bootMaintenanceOriginGateway(deps.log)
	maintenanceEntitlements := routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS())
	edgeConfig := deps.startup.cfg
	maintenanceKeys := make(map[string]string)
	keyID, nextKeyID := strings.TrimSpace(edgeConfig.EdgeAuthKeyID), strings.TrimSpace(edgeConfig.EdgeAuthNextKeyID)
	if keyID == "" {
		keyID = strings.TrimSpace(os.Getenv("EDGE_AUTH_KEY_ID"))
	}
	if nextKeyID == "" {
		nextKeyID = strings.TrimSpace(os.Getenv("EDGE_AUTH_KEY_ID_NEXT"))
	}
	if keyID == "" {
		keyID = "primary"
	}
	if nextKeyID == "" {
		nextKeyID = "next"
	}
	primarySecret, nextSecret := edgeConfig.EdgeAuthSecret, edgeConfig.EdgeAuthNextSecret
	if primarySecret == "" {
		primarySecret = os.Getenv("EDGE_AUTH_SECRET")
	}
	if nextSecret == "" {
		nextSecret = os.Getenv("EDGE_AUTH_SECRET_NEXT")
	}
	if primarySecret != "" {
		maintenanceKeys[keyID] = primarySecret
	}
	if nextSecret != "" && nextKeyID != keyID {
		maintenanceKeys[nextKeyID] = nextSecret
	}
	// A server retired because the owner confirmed it gone loses its agent connection
	// the way a detached one does. Without the gRPC listener (SaaS serves Guards
	// over HTTPS) there is no stream to end and the Guard is refused at its next
	// call; a method value of the nil server would panic and take the process down
	// (stable 0.42.19, 2026-10-22, from a stack destroy).
	var agentDisconnect func(string) error
	if deps.grpc.server != nil {
		agentDisconnect = deps.grpc.server.RemoveAgent
	}
	deps.orch.ConfigureOfflineServerDisconnect(agentDisconnect)
	maintenanceRoutes := routes.RegisterServerRuntimeRoutes(router, routes.ServerRuntimeRouteConfig{
		Store: serverRuntimeStore, PortInventory: deps.portInventory, Detacher: serverRuntimeStore,
		Policy: inventoryPolicy, AgentDisconnect: agentDisconnect, TerminalRelay: state.terminalRelay,
		WalletWithdraw: serverWalletWithdrawer(deps.wallet),
		Reach:          serverReachReader(deps),
		Posture:        serverPosture(deps), Workers: workerStore, RoundTrips: serverRoundTripReader(deps.typedControl), PostureEntitlements: routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS()),
		BindingRepair: routes.NewBindingRepairAuthority(trust.RouteStores{
			Stacks: stackStores.Stacks, Workers: workerStore, Jobs: stackStores.Jobs,
		}),
		Home: &routes.ServerHomeRouteConfig{
			Stacks: stackStores.Stacks, Homelabs: stackStores.Homelabs, Workers: workerStore, Jobs: stackStores.Jobs, Takeover: deps.orch,
		},
		CurrentMTLSCapabilities: currentMTLSStackKitCapabilities(deps.grpc),
		CurrentMTLSIdentity:     currentMTLSIdentity(deps.grpc),
		Network: &routes.ServerNetworkRouteConfig{
			Rebinder: deps.orch, Workers: workerStore, Jobs: stackStores.Jobs,
			Entitlements: routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS()),
		},
		// The dispatcher runs the Guard host operations (processes, containers,
		// one unit's journal, bounded container and service actions) on agents
		// that advertise stackkit.host-inspect.v1, stackkit.host-unit-journal.v1
		// or stackkit.host-operate.v1; without a
		// commander the routes are not registered.
		HostOperations: hostOperationsRouteConfig(deps, workerStore, stackStores.Stacks, actionCards),
		Drives:         driveRouteConfig(deps, workerStore, stackStores.Stacks, stackStores.Jobs),
		// The newest restore point is read from the Guard posture; making one
		// is the governed run-backup card of the managed service actions.
		RestorePoints: restorePointRouteConfig(deps, stackStores.Stacks, actionCards),
		RestoreDrills: restoreDrillRouteConfig(deps, actionCards),
		LastChanges:   lastChangeRouteConfig(deps, actionCards),
		Restores:      serverRestoreRouteConfig(deps, actionCards),
		HomeAddress:   homeAddressRouteConfig(deps, workerStore, stackStores.Stacks),
		HomeReach:     homeReachRouteConfig(deps, workerStore, stackStores),
		// The dispatcher runs `stackkit host` on agents that advertise
		// stackkit.host-maintenance.v1; without a commander it is nil and
		// maintenance stays inert.
		Maintenance: &routes.ServerMaintenanceRouteConfig{
			Dispatcher: jobs.HostMaintenanceDispatcherFor(deps.orch.StackKitCommander()),
			Jobs:       serverRuntimeStore, Services: serviceRuntimeStore, Events: serverRuntimeStore,
			Entitlements:                routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS()),
			AgentCapabilities:           serverAgentCapabilities(deps.grpc),
			ControlPlaneMachineIDDigest: servermaintenance.LocalMachineIDDigest(""),
			OriginAuthority:             maintenanceAuthority,
		},
	})
	// Device readiness reaches machines that are not enrolled yet, which only
	// a control plane inside the operator's own network can do. On a hosted
	// deployment the routes are not registered at all, and the same capability
	// reaches those machines through `homelab device` instead.
	routes.RegisterDeviceReadinessRoutes(router, routes.DeviceReadinessRouteConfig{
		LocalDeployment:  deps.startup.cfg.DeploymentMode != "saas",
		ControlPlaneHost: publicOriginHost(),
		Wallet:           walletSecretReferences(deps),
		Discovered:       deps.discovery,
		Entitled: func(ctx context.Context, ownerID, capability string) (bool, error) {
			if deps.featureSvc == nil {
				return false, fmt.Errorf("no entitlement source")
			}
			return deps.featureSvc.IsEnabled(ctx, capability, ownerID)
		},
	})
	// Availability is a projection over the same store's transition timeline;
	// it registers only when that store can serve a windowed read, so a
	// deployment without it loses the route rather than serving a blank one.
	if transitionWindows, ok := serverRuntimeStore.(interface {
		ListServerTransitionsSince(context.Context, string, string, time.Time, int) ([]controlplane.ServerStateTransition, error)
	}); ok {
		serviceTransitions, _ := any(serviceRuntimeStore).(routes.ServiceTransitionWindowReader)
		routes.RegisterAvailabilityRoutes(router, routes.AvailabilityRouteConfig{
			Store: serverRuntimeStore, Transitions: transitionWindows,
			Services: serviceRuntimeStore, ServiceTransitions: serviceTransitions,
		})
	}
	if engine := monitorAlertEngine(deps); engine != nil && serverRuntimeStore != nil {
		engine.SetSuppression(maintenanceAlertSuppression(serverRuntimeStore))
	}
	var managedPoolExecutor routes.ManagedPoolExecutor
	if deps.startup != nil {
		managedPoolExecutor = deps.startup.managedPoolExecutor
	}
	var holds appupdateauthority.PostgresStore
	if deps.v2 != nil && deps.v2.db != nil {
		holds.DB = deps.v2.db.DB
	}
	var repairRefusals func(context.Context, string, string) (map[string]string, error)
	if deps.v2 != nil && deps.v2.db != nil {
		repairRefusals = signals.NewPostgresOutbox(deps.v2.db.DB).ManagedRepairRefusals
	}
	hosted := deps.startup != nil && deps.startup.cfg != nil && deps.startup.cfg.DeploymentMode.IsSaaS()
	ownerDecides := actionCards != nil && actionCards.OwnerDecides
	var (
		serviceAdoptedEligibility routes.AdoptedRestartEligibilityChecker
		serviceAdoptedEscalator   routes.AdoptedHAEscalator
	)
	if !ownerDecides && maintenanceAuthority != nil {
		serviceAdoptedEligibility = maintenanceAuthority
		serviceAdoptedEscalator = maintenanceAuthority
	}
	var serviceIncidents incidents.Store
	if deps.v2 != nil && deps.v2.db != nil {
		serviceIncidents = incidents.NewPostgresStore(deps.v2.db.DB)
	}
	// Without a store of read-only connections no functional check can run.
	var (
		serviceFunctionalChecker rilactionexecution.FunctionalChecker
		serviceEffects           routes.AdoptedEffectReader
	)
	if deps.homeAssistantEnrollments != nil {
		checker := adoptedHomeAssistantFunctionalChecker{
			enrollments: deps.homeAssistantEnrollments, inventory: controlPlanePostgresStore(deps.v2), incidents: serviceIncidents,
		}
		serviceFunctionalChecker, serviceEffects = checker, checker
	}
	var serviceFeatures stackroutes.DecisionReceiptFeatures
	if deps.featureSvc != nil {
		serviceFeatures = deps.featureSvc
	}
	ownApplicationRecipes, _ := stackStores.Stacks.(controlplane.OwnApplicationRecipeStore)
	routes.RegisterServiceRuntimeRoutes(router, routes.ServiceRuntimeRouteConfig{
		Recipes:     ownApplicationRecipes,
		Features:    serviceFeatures,
		UpdateHolds: holds,
		Metrics:     deps.monitor.queryBackend,
		Policy:      inventoryPolicy,
		Store:       serviceRuntimeStore, Stacks: stackStores.Stacks, Servers: serverRuntimeStore, Jobs: stackStores.Jobs, Orchestrator: deps.orch,
		Page:                             servicePageStore(deps.v2),
		ActionCards:                      actionCards,
		ManagedPoolExecutor:              managedPoolExecutor,
		TerminalFacts:                    state.terminalFacts,
		RepairRefusals:                   repairRefusals,
		AdoptedRestartEligibility:        serviceAdoptedEligibility,
		RequireGatewayAdoptedEligibility: hosted,
		AdoptedEscalator:                 serviceAdoptedEscalator,
		Incidents:                        serviceIncidents,
		FunctionalChecker:                serviceFunctionalChecker,
		Effects:                          serviceEffects,
		Moves:                            deps.homeAssistantMoves,
		LocalReads:                       deps.homeAssistantEnrollments,
	})
	appWishes := routes.AppWishRouteConfig{Features: serviceFeatures}
	if deps.startup.cfg.DeploymentMode.IsSaaS() {
		if cloud, err := newManagedAppBudgetReader(); err == nil {
			appWishes.Store = cloudAppWishes{cloud}
		}
	}
	routes.RegisterAppWishRoutes(router, appWishes)
	inventoryReadStore, ok := serverRuntimeStore.(controlplane.InventoryReadStore)
	if !ok {
		panic("registerRuntimeInventoryRoutes: canonical server store lacks authorization-scoped inventory reads")
	}
	ownerStackSpecs, _ := stackStores.Stacks.(controlplane.OwnerStackSpecReader)
	var wikiCards routes.WikiCardReader
	var serviceRepairs *actions.PostgresAuthority
	if actionCards != nil {
		if authority, ok := actionCards.Authority.(*actions.PostgresAuthority); ok && authority != nil {
			wikiCards = authority
			serviceRepairs = authority
		}
	}
	reporter := routes.RegisterInventoryRoutes(router, routes.InventoryRouteConfig{
		ReadStore:                 inventoryReadStore,
		TerminalFacts:             state.terminalFacts,
		AgentActions:              deps.agentActions,
		JourneyJournal:            journal.New(deps.v2.db.DB, nil, journal.Options{Revision: deps.revision}),
		PortInventory:             deps.portInventory,
		CommandChannelUnsupported: actionCards.ChannelUnsupported,
		Policy:                    inventoryPolicy,
		Version:                   deps.version,
		RuntimeSummaryContext:     runtimeSummaryAuthorizationContext(deps.v2.authStore),
		ManagedServersHeld:        managedServersHeldCounter(deps.providerControlDB, deps.providerResolution),
		CreateProtection: func(ctx context.Context, tenant, provider, region string) (providercontrol.CreateProtection, error) {
			runtime, ok := deps.providerResolution.(interface {
				ReadCreateProtection(context.Context, string, string, string) (providercontrol.CreateProtection, error)
			})
			if !ok || runtime == nil {
				return providercontrol.CreateProtection{}, providercontrol.ErrProfileUnavailable
			}
			return runtime.ReadCreateProtection(ctx, tenant, provider, region)
		},
		CreateProtectionForOffering: func(ctx context.Context, tenant, provider, region, offeringID string) (providercontrol.CreateProtection, error) {
			runtime, ok := deps.providerResolution.(interface {
				ReadCreateProtectionForOffering(context.Context, string, string, string, string) (providercontrol.CreateProtection, error)
			})
			if !ok || runtime == nil {
				return providercontrol.CreateProtection{}, providercontrol.ErrProfileUnavailable
			}
			return runtime.ReadCreateProtectionForOffering(ctx, tenant, provider, region, offeringID)
		},
		Posture:           serverPosture(deps),
		HomesHavePlans:    deps.v2 != nil && deps.v2.saasMode,
		Alerts:            monitorAlertEngine(deps),
		Domains:           monitorDomains(deps),
		DriveHealth:       monitorDriveHealth(deps),
		Homelabs:          stackStores.Homelabs,
		WizardRuns:        stackStores.WizardRuns,
		Jobs:              stackStores.Jobs,
		OwnerStackSpecs:   ownerStackSpecs,
		MaintenanceOrigin: routes.MaintenanceOriginConfig{Keys: maintenanceKeys, Authority: maintenanceAuthority, Entitlements: maintenanceEntitlements},
		MaintenanceAction: maintenanceRoutes.Action,
		MaintenanceImpact: maintenanceRoutes.Impact,
		WikiCards:         wikiCards,
		ServiceRepairs:    serviceRepairs,
		Wiki: routes.WikiSourceConfig{
			Origin: os.Getenv("HOMELAB_WIKI_AGENT_ORIGIN"),
		},
	})
	if deps.wiki != nil {
		deps.wiki.reporter = reporter
	}
	var stackKitOperations routes.WorkerStackKitOperations
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		deps.log.Warn("managed_stackkit_operations_unavailable", "reason", "database_not_configured")
	} else {
		custody, custodyErr := backupstore.NewPostgresCustodyStore(deps.v2.db.DB, storageauth.GetEncryptor())
		if custodyErr != nil {
			deps.log.Warn("managed_stackkit_operations_unavailable", "reason", "encrypted_custody_not_configured", "error", custodyErr)
		} else {
			operations, operationsErr := managedstackkit.NewOperations(custody)
			if operationsErr != nil {
				deps.log.Warn("managed_stackkit_operations_unavailable", "reason", "operations_not_configured", "error", operationsErr)
			} else {
				stackKitOperations = operations
			}
		}
	}
	stackKitOperations = localHomeAssistantOperations(deps.startup.cfg, deps, stackKitOperations)
	routes.SetAgentBinaryVersion(version)
	var bindingSigner routes.WorkerBindingSignerFactory
	if remote, ok := deps.providerActions.LeaseManager.(*executioncustody.Remote); ok {
		bindingSigner = func(ctx context.Context, tenant, worker string) (routes.WorkerBindingSigner, error) {
			return remote.WorkerBindingSigner(ctx, tenant, worker)
		}
	}
	routes.RegisterWorkerRoutesWithStore(router, routes.WorkerRouteConfig{
		BindingSigner:        bindingSigner,
		MetricWriter:         metricWriter,
		ManagedRuntimeLeases: state.leaseSvc,
		Store:                workerStore,
		Servers:              serverRuntimeStore,
		Services:             serviceRuntimeStore,
		Registry:             registryControlPlaneStore(deps.v2),
		RIL:                  rilControlPlaneStore(deps.v2),
		AgentIdentityIssuer:  workerAgentIdentityIssuer(deps),
		TypedControl:         deps.typedControl,
		StackKitOperations:   stackKitOperations,
		RuntimeLogs:          workerRuntimeLogs(deps),
		PortObservations:     deps.portInventory,
		Reach:                workerReach(deps),
		Posture:              workerPosture(deps),
		Telemetry:            workerTelemetry(deps, metricWriter),
		Entitlements:         routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS()),
		NetworkRebinder:      deps.orch,
		ConnectorReconciler:  deps.orch,
		UserNotices:          userNoticeSink(deps),
		StackKitsUpdates:     deps.orch,
		ApplicationNotices:   applicationNotices(deps),
		TerminalRelay:        state.terminalRelay,
		SystemContext:        deps.v2.systemContext,
		ContainerPackages:    containerPackageReader(deps),
		MonitoringReconciler: deps.orch,
		Stacks:               stackStores.Stacks,
		OwnApplicationJobs:   stackStores.Jobs,
		ProxmoxHomeGraph:     deps.proxmoxHomeGraph,
		RollbackGaps:         deps.workflowEngine,
	})
	routes.RegisterStackOperationsRoutesWithStores(router, deps.monitor.queryBackend, deps.monitor.status, deps.monitor.alertEngine, deps.grpc.server, routes.StackOperationsRouteStores{
		Stacks:                    stackStores.Stacks,
		Servers:                   serverRuntimeStore,
		Services:                  serviceRuntimeStore,
		Workers:                   workerControlPlaneStore(deps.v2),
		Registry:                  registryControlPlaneStore(deps.v2),
		Jobs:                      stackStores.Jobs,
		Activity:                  stackStores.Activity,
		CommandChannelUnsupported: actionCards.ChannelUnsupported,
	}, state.leaseSvc)
	return managedExpansion
}
