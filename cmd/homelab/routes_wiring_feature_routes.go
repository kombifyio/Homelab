package main

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/kombifyio/homelab/internal/executionchannel"
	"github.com/kombifyio/homelab/internal/executioncustody"
	"github.com/kombifyio/homelab/internal/guardbootstrap"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	v2 "github.com/kombifyio/homelab/pkg/v2"
)

func registerFeatureRoutes(router *httpx.Router, deps routeDeps, state runtimeRouteState) {
	featureSvc := deps.featureSvc
	if featureSvc == nil {
		var err error
		featureSvc, err = initFeatureService(deps)
		if err != nil {
			fmt.Printf("⚠️  Feature flags init failed: %v\n", err)
			return
		}
	}
	if featureSvc == nil {
		return
	}
	routes.RegisterFeatureFlagRoutes(router, featureSvc)
	registerWizardRoutes(router, deps, featureSvc, state.runtimeActions.LeaseManager, state.managedRuntimeExpansion)
	recoveryIntent := managedLeaseRecoveryIntent{
		decommissioner: state.runtimeActions.LeaseDecommissioner,
	}
	monthlyRuntimeSvc := &monthlyruntime.Service{
		Leases: state.leaseSvc,
		Runtime: &monthlyruntime.NativeRuntimeClient{
			Servers: serverRuntimeControlPlaneStore(deps.v2),
		},
		Features:        featureSvc,
		CleanupReadback: deps.providerCleanupReadback,
		BackupStores:    backupStoreReadback(deps),
		Reconcile:       recoveryIntent,
		Addresses:       managedAddressDeregistrar{},
	}
	if deps.providerAdmission != nil {
		monthlyRuntimeSvc.SupportReplacementFence = deps.providerAdmission
	}
	if deps.v2 != nil && deps.v2.db != nil && deps.v2.db.DB != nil {
		runJournal := journal.New(deps.v2.db.DB, nil, journal.Options{Revision: deps.revision})
		monthlyRuntimeSvc.ObserveRunCleanup = func(ctx context.Context, cleanup monthlyruntime.ManagedRunCleanup) error {
			return runJournal.ObserveGuardCleanup(ctx, cleanup.TenantID, cleanup.OwnerID, runtimeidentity.LeaseServerID(cleanup.LeaseID), cleanup.AbsenceEvidenceRef)
		}
	}
	routes.RegisterMonthlyRuntimeRoutes(router, deps.startup.cfg.DeploymentMode, monthlyRuntimeSvc, state.managedRuntimeExpansion)
	deps.governedDecommission.bind(monthlyRuntimeSvc, backupCustody(deps), homeCopyProvider())
	homeRestoreRoutes := stackroutes.HomeRestoreRouteConfig{DeploymentMode: deps.startup.cfg.DeploymentMode, Orch: deps.orch}
	if deps.homeRestore != nil {
		restorer := deps.homeRestore.WithRuntime(monthlyRuntimeSvc, homeRestoreRelease, homeRestoreOrders(deps, state.runtimeActions))
		homeRestoreRoutes.Restorer, homeRestoreRoutes.CopyKeys = restorer, restorer
		deps.orch.ConfigureHomeRestoreSweep(restorer.Sweep)
	}
	if featureSvc != nil {
		homeRestoreRoutes.Flags = featureSvc
	}
	stackroutes.RegisterHomeRestoreRoutes(router, homeRestoreRoutes)
	memoryUpgradeRoutes := stackroutes.MemoryUpgradeRouteConfig{DeploymentMode: deps.startup.cfg.DeploymentMode, Flags: homeRestoreRoutes.Flags}
	if deps.providerAdmission != nil {
		memoryUpgradeRoutes.Upgrades = deps.providerAdmission
	}
	stackroutes.RegisterMemoryUpgradeRoutes(router, memoryUpgradeRoutes)
	state.runtimeActions.RuntimeTargetResolver = monthlyRuntimeTargetResolver(
		monthlyRuntimeSvc,
		serverRuntimeControlPlaneStore(deps.v2),
		deps.log,
	)
	if remote, ok := deps.providerResolution.(*executioncustody.Remote); ok {
		state.runtimeActions.RuntimeTargetResolver = remote
	}
	serverStore := serverRuntimeControlPlaneStore(deps.v2)
	managedChannel := &executionchannel.Channel{
		Servers: serverStore, Targets: state.runtimeActions.RuntimeTargetResolver,
		ManagementHosts: managementHostsFromOrigin(config.PublicOriginFromEnv()),
	}
	bindManagedDay2(monthlyRuntimeSvc, managedChannel)
	if remote, ok := deps.providerResolution.(*executioncustody.Remote); ok {
		monthlyRuntimeSvc.SSHAccess = remote
		monthlyRuntimeSvc.Reconnector = remote
		// Remote execution custody holds no node channel credential in this
		// process, so the operator panic stop is not composed (fail closed).
		monthlyRuntimeSvc.Quarantine = nil
	} else if serverStore != nil {
		// The managed Guard re-enrollment runs on the channel this process
		// holds; a native installation with remote execution custody has no
		// managed fleet to re-enroll and does not register it.
		applicationDB := deps.v2.db.DB
		routes.RegisterGuardReenrollRoute(router, routes.GuardReenrollRouteConfig{
			Channel: managedChannel,
			Issuer: func() (*guardbootstrap.EnrollmentIssuer, error) {
				return guardbootstrap.NewEnrollmentIssuer(applicationDB, nil)
			},
			Version: version,
		})
	}
	if monthlyRuntimeSvc.Quarantine != nil {
		routes.RegisterManagedRuntimePanicRoutes(router, routes.ManagedRuntimePanicRouteConfig{Controller: monthlyRuntimeSvc})
	}
	if serverStore != nil {
		// The billing hold lives on the canonical server and needs no node
		// channel, so it is composed with remote execution custody as well.
		monthlyRuntimeSvc.BillingHolds = managedChannel
		bindBillingExport(monthlyRuntimeSvc, deps)
		deps.billingHoldSweep.bind(monthlyRuntimeSvc)
		routes.RegisterManagedRuntimeBillingRoutes(router, routes.ManagedRuntimeBillingRouteConfig{Controller: monthlyRuntimeSvc})
	}
	if deps.providerAdmission != nil {
		var controlPlaneDB *sql.DB
		if deps.v2 != nil && deps.v2.db != nil {
			controlPlaneDB = deps.v2.db.DB
		}
		stepOps := &jobs.DefaultSupportReplacementStepOps{
			DB:                 deps.providerControlDB,
			ControlPlaneDB:     controlPlaneDB,
			Sender:             stackKitCommanderForDeployment(deps.startup.cfg.DeploymentMode, deps.startup.cfg.Server.Environment, deps.typedControl, deps.grpc.server),
			Decommissioner:     deps.providerActions.LeaseDecommissioner,
			Copies:             supportReplacementCopies(deps.homeRestore),
			Inventory:          managedStackKitInventoryBuilder(deps),
			OriginCertificates: composeOriginCertificates(deps.v2, deps.log),
		}
		deps.orch.ConfigureSupportReplacement(&jobs.SupportReplacementConfig{
			Store: providerControlSupportReplacementStore{admission: deps.providerAdmission, notices: applicationNotices(deps)},
			Ops:   stepOps,
		})
		routes.RegisterSupportReplacementRoutes(router, routes.SupportReplacementRouteConfig{
			Controller: routeSupportReplacementController{
				admission: deps.providerAdmission,
				orch:      deps.orch,
				ops:       stepOps,
				notices:   applicationNotices(deps),
			},
			Open: memoryUpgradeOperationsOpen(),
		})
	}
	activityStore, _ := any(serverStore).(controlplane.ActivityStore)
	var terminalBindingSigner routes.WorkerBindingSignerFactory
	if remote, ok := deps.providerActions.LeaseManager.(*executioncustody.Remote); ok {
		terminalBindingSigner = func(ctx context.Context, tenant, worker string) (routes.WorkerBindingSigner, error) {
			return remote.WorkerBindingSigner(ctx, tenant, worker)
		}
	}
	terminalWorkers := workerControlPlaneStore(deps.v2)
	terminalIdentities, _ := terminalWorkers.(routes.ServerTerminalIdentityReader)
	routes.RegisterServerTerminalRoutes(router, routes.ServerTerminalRouteConfig{
		Servers: serverStore, Services: serviceRuntimeControlPlaneStore(deps.v2), Targets: state.runtimeActions.RuntimeTargetResolver,
		Relay: state.terminalRelay, Wallet: walletControlPlaneStore(deps.v2), Activity: activityStore, KombifyWallet: deps.wallet,
		Posture: deps.guardPosture, Jobs: stackControlPlaneStores(deps.v2).Jobs,
		Features: deps.sharedFeatureService(), Workers: terminalWorkers, Identities: terminalIdentities, BindingSigner: terminalBindingSigner,
		Facts: state.terminalFacts,
		// Hosted: a terminal created through the Gateway attaches through it
		// from the app's own origin; self-hosted keeps its own origin.
		GatewayStreamBase: saasOnly(deps.startup.cfg.DeploymentMode.IsSaaS(), terminalGatewayStreamBase),
		AppOrigin:         saasOnly(deps.startup.cfg.DeploymentMode.IsSaaS(), config.PublicOriginFromEnv()),
	})
	deps.orch.ConfigureRuntimeActions(state.runtimeActions)
	deps.log.Info("monthly_runtime_routes_registered", "runtime_authority", "homelab_provider_control")

	// Create-stack ceiling check counts against the same lease authority the
	// lifecycle routes use (late-bound: CRUD routes register earlier).
	stackroutes.ConfigureManagedRuntimeLeaseLister(state.leaseSvc)

	if deps.startup.cfg.DeploymentMode.IsSaaS() {
		stackStores := stackControlPlaneStores(deps.v2)
		demoStores := routes.StackLifecycleStores{
			DeploymentMode: deps.startup.cfg.DeploymentMode,
			Stacks:         stackStores.Stacks,
			Workers:        workerControlPlaneStore(deps.v2),
			Jobs:           stackStores.Jobs,
			Registry:       serverRuntimeControlPlaneStore(deps.v2),
		}
		routes.RegisterDemoResetRoutes(router, state.leaseSvc, recoveryIntent, demoStores)
	}
	// Shares the demo-automation secret gate, so it is wired wherever that gate
	// is configured and stays fail-closed everywhere else.
	routes.RegisterRuntimeDiagnosticsRoutes(router)
}

func featureStateStore(deps routeDeps) features.Store {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		panic("featureStateStore: DATABASE_URL required — PocketBase fallback removed (PB retirement)")
	}
	return features.NewPostgresStore(deps.v2.db.DB)
}

func monthlyRuntimeTargetResolver(
	svc *monthlyruntime.Service,
	servers controlplane.ServerRuntimeStore,
	log *logger.Logger,
) jobs.ManagedRuntimeTargetResolver {
	if staticResolver := jobs.NewStaticManagedRuntimeTargetResolverFromEnv(); staticResolver != nil {
		log.Warn("monthly_runtime_static_target_resolver_enabled")
		return staticResolver
	}
	return jobs.NewMonthlyRuntimeTargetResolver(svc, servers)
}

func registerV2Routes(router *httpx.Router, deps routeDeps) {
	if deps.v2 == nil || deps.v2.server == nil {
		return
	}
	if deps.v2.session != nil {
		mergeLocalAuthHandlers(deps)
	}
	v2.RegisterHTTPX(router, deps.v2.server)
}
