package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	commonobservability "github.com/kombifyio/homelab/internal/gocommon/observability"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/homerestore"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/proxmoxhomegraph"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/systemwallet"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/auth/serverownerfga"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/diskcustody"
	"github.com/kombifyio/homelab/pkg/fulllocal"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/telemetry"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

const defaultHTTPAddr = ":5260"

func runHomelab(ctx context.Context) error {
	if err := monthlyruntime.ValidateProviderCatalog(); err != nil {
		return err
	}
	// The data protection profile is read before any mode, client or telemetry
	// exporter exists: under Full Local nothing may be sent before the egress
	// guard is in place, and an unreadable profile refuses the start.
	dataProfile, profileErr := fulllocal.Boot()
	if profileErr != nil {
		return profileErr
	}
	if handled, err := dispatchHostCommand(ctx); handled {
		return err
	}
	if handled, err := dispatchClientCommand(ctx); handled {
		return err
	}
	os.Args = applyDefaultServeHTTP(os.Args, defaultHTTPAddr)
	if handled, err := handleEarlyCommand(ctx, os.Args); handled {
		return err
	}
	if handled, err := superviseNativePostgres(ctx); handled {
		return err
	}
	if err := checkPublicBackupCustody(); err != nil {
		return err
	}
	if err := checkAdvancedIssuerProcessCustody(); err != nil {
		return err
	}

	// Full Local retains the same OTel pipeline with a homelab-only exporter
	// transport (D-2026-10-24-01); an absent endpoint keeps export disabled.
	otelShutdown, otelErr := telemetry.Init(ctx, "kombify-homelab", version)
	if otelErr != nil {
		return fmt.Errorf("initialize telemetry: %w", otelErr)
	}
	defer func() { _ = otelShutdown(context.Background()) }()
	sentryShutdown := initErrorReporting(commonobservability.Config{
		Service:     "kombify-homelab",
		DSN:         strings.TrimSpace(os.Getenv("SENTRY_DSN")),
		Environment: homelabSentryEnvironment(),
		Release:     homelabSentryRelease(),
	})
	defer sentryShutdown()

	log := logger.Default()
	startup, err := loadStartupContext(log)
	if err != nil {
		return err
	}
	if err := fulllocal.CheckEdition(startup.cfg.Edition); err != nil {
		return err
	}
	log.Info("data_profile_ready", "profile", dataProfile.Describe(), "res", string(dataProfile.Res), "ret", string(dataProfile.Ret), "loc", string(dataProfile.Loc))
	deps := routeDeps{startup: startup, log: log}
	if err := prepareControlPlane(&deps); err != nil {
		return err
	}
	return runControlPlane(ctx, &deps)
}

func dispatchHostCommand(ctx context.Context) (bool, error) {
	if len(os.Args) > 1 && os.Args[1] == "own-app" {
		return true, runOwnApplicationDraft(ctx, os.Args[2:])
	}
	if isStackKitOperationsProcessMode(os.Args) {
		return true, runStackKitOperationsProcess(ctx)
	}
	if isGuardExecutorMode(os.Args) {
		return true, runGuardExecutor(ctx, os.Args[2:])
	}
	if isGuardLayoutMode(os.Args) {
		return true, runGuardLayout(ctx, os.Args[3:])
	}
	if isGuardTerminalMode(os.Args) {
		return true, runGuardTerminal(os.Args[3:])
	}
	if isGuardHostBaselineMode(os.Args) {
		return true, runGuardHostBaseline(ctx, os.Args[3:])
	}
	if len(os.Args) > 1 && os.Args[1] == "clean-start" {
		return true, runCleanStart(ctx, os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "provider-image" {
		if runProviderImageMode == nil {
			return true, errors.New("provider-image: this edition has no commercial provider adapters")
		}
		return true, runProviderImageMode(ctx, os.Args[2:])
	}
	return false, nil
}

func dispatchClientCommand(ctx context.Context) (bool, error) {
	// Agent/worker mode: the same binary runs as the node-side daemon
	// (kombify Guard) instead of the control plane.
	if isAgentMode(os.Args) {
		return true, runAgentMode(ctx, os.Args[2:])
	}

	// Device mode: `homelab device probe|prepare` is the operator-side
	// executor for a machine that is not enrolled yet. It talks to the machine
	// over SSH and to nothing else, so it runs before any control plane exists.
	if isDeviceMode(os.Args) {
		return true, runDeviceMode(ctx, os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "substrate" {
		return true, runSubstrateMode(ctx, os.Args[2:])
	}
	// Client update mode: the Windows shell stages signed updates through the
	// installed runtime binary without starting a control plane.
	if isClientUpdateMode(os.Args) {
		return true, runClientUpdateMode(ctx, os.Args[2:])
	}

	// Native cloud auth mode: `homelab login` / `homelab logout` run the
	// interactive RFC 8628/8252 flows (ADR-033 D1 CLI-first,
	// DESKTOP-FOUNDATION-STANDARD.md §5.4) and exit.
	if isLoginMode(os.Args) {
		return true, runLoginMode(ctx, os.Args[1:])
	}

	// API client mode: `homelab api ...` runs the commands generated from the
	// OpenAPI contract (API-FIRST-STANDARD section 9) and exits.
	if isAPIMode(os.Args) {
		return true, runAPIMode(ctx, os.Args[2:])
	}
	return false, nil
}

func prepareControlPlane(deps *routeDeps) error {
	startup, log := deps.startup, deps.log
	// A malformed Ed25519 service key stops the control plane here; it never
	// degrades to the shared HS256 secret.
	if err := serviceauth.Check(); err != nil {
		log.Error("service_auth_ed25519_invalid", "error", err)
		return fmt.Errorf("service auth: %w", err)
	}
	reportHostedServiceIdentity(startup.cfg, log)
	deps.secondaryExecution = config.NewSecondaryExecution()
	// Where credentials live is decided once, before anything else boots. A
	// kombify source with an incomplete configuration refuses to start; there
	// is no fallback to the legacy wallet.
	walletClient, walletSource, err := kombifywallet.Boot(startup.cfg.DeploymentMode, os.Getenv)
	if err != nil {
		log.Error("wallet_source_invalid", "error", err)
		return err
	}
	stackroutes.ConfigureKombifyWallet(walletClient)
	log.Info("wallet_source_ready", "source", string(walletSource))
	// Native supervision has already supplied a bounded child connection.
	if strings.TrimSpace(os.Getenv(db.EnvDatabaseURL)) == "" {
		return fmt.Errorf("canonical PostgreSQL database is required: configure %s before starting the supported runtime", db.EnvDatabaseURL)
	}
	deps.wallet, deps.walletSource = walletClient, walletSource
	return nil
}

func connectControlPlane(ctx context.Context, deps *routeDeps) error {
	startup, log := deps.startup, deps.log
	// Control-plane Postgres is the source of truth (PB retirement). Connect and
	// run pkg/db migrations fail-closed: without DATABASE_URL the runtime cannot
	// serve the control-plane API.
	v2Boot := bootCanonicalV2(ctx, startup.cfg, log)
	if v2Boot.db == nil || v2Boot.db.DB == nil {
		if v2Boot.dbRefusal != nil {
			return fmt.Errorf("control-plane database refused: %w", v2Boot.dbRefusal)
		}
		return fmt.Errorf("control-plane database is required: set %s with a Postgres DSN (PocketBase control-plane fallback removed)", db.EnvDatabaseURL)
	}
	if hostedRuntime(startup.cfg) {
		guard, err := middleware.NewEdgeReplayGuard(ctx, v2Boot.db.DB, startup.cfg.EdgeSignatureWindow)
		if err != nil {
			return fmt.Errorf("hosted edge replay protection: %w", err)
		}
		v2Boot.edgeReplayGuard = guard
	}
	if err := bootRuntimeSystemDatabase(ctx, startup.cfg, v2Boot); err != nil {
		log.Error("runtime_system_database_refused", "error", err)
		return fmt.Errorf("runtime system database: %w", err)
	}
	deps.v2 = v2Boot
	return nil
}

// These workers share the lifetime of the control plane but are not HTTP dependencies.
type controlPlaneWorkers struct {
	backupRetention *backupRetention
	household       *householdWorkerProcess
	ownerProjector  *serverregistry.PlatformProjector
	ownerEvents     *serverownerfga.EventDispatcher
}

func runControlPlane(ctx context.Context, deps *routeDeps) error {
	if err := connectControlPlane(ctx, deps); err != nil {
		return err
	}
	startup, log, v2Boot := deps.startup, deps.log, deps.v2
	// Boot, background loops, the orchestrator and its jobs carry no
	// Edge-signed context: from here they run as system work. HTTP requests
	// derive from their own base context and never inherit this route.
	ctx = v2Boot.systemContext(ctx)
	// The loops are system work, so their lock session uses the pool system
	// transactions use: the hosted system login, or the single Local login.
	// Both address the one pinned database every replica shares.
	v2Boot.backgroundLock = backgroundlock.New(tenantcontext.Database(ctx, v2Boot.db.DB))
	tenantErr := ensureDefaultControlPlaneTenant(ctx, startup.cfg, v2Boot)
	if tenantErr != nil {
		return fmt.Errorf("bootstrap control-plane tenant: %w", tenantErr)
	}

	var workers controlPlaneWorkers
	orchCfg := configureOrchestrator(ctx, deps, &workers)
	grpcState, err := configureAgentIngress(deps)
	if err != nil {
		return err
	}
	deps.grpc = grpcState
	// Runtime logs belong to both HTTP and gRPC ingress. Preview deliberately
	// has no shared gRPC listener, but its admitted installer must retain logs.
	grpcState.runtimeLogs = grpcState.server.RuntimeLogStore()
	if grpcState.runtimeLogs == nil {
		grpcState.runtimeLogs, err = grpcserver.OpenRuntimeLogStore(startup.cfg.Server.RuntimeLogPath, startup.cfg.Server.RuntimeLogMaxEntries)
		if err != nil {
			log.Warn("runtime_log_store_memory_fallback", "error", err, "persistence", "memory_only")
			grpcState.runtimeLogs, err = grpcserver.OpenRuntimeLogStore("", startup.cfg.Server.RuntimeLogMaxEntries)
			if err != nil {
				return fmt.Errorf("open in-memory runtime log store: %w", err)
			}
		}
		defer func() {
			if closeErr := grpcState.runtimeLogs.Close(); closeErr != nil {
				log.Warn("runtime_log_store_close_failed", "error", closeErr)
			}
		}()
	}
	outbox := configureJobObservers(deps, &workers)
	configureRuntimeMonitoring(ctx, deps, &workers, outbox)
	provider, err := composeHostedProviderRuntime(ctx, v2Boot.db.DB, startup.cfg.Edition, log, outbox, deps.orch, deps.workflowEngine)
	if err != nil {
		return err
	}
	return serveControlPlane(ctx, deps, &workers, orchCfg, provider)
}

func configureOrchestrator(ctx context.Context, deps *routeDeps, workers *controlPlaneWorkers) *orchestrator.Config {
	startup, log, v2Boot := deps.startup, deps.log, deps.v2
	controlStores := stackControlPlaneStores(v2Boot)
	applicationReleases := routes.ConfigureApplicationReleases(v2Boot.db.DB)
	orchCfg := orchestrator.DefaultConfig()
	orchCfg.BaseContext = ctx
	if applicationReleases != nil {
		orchCfg.AutomaticUpdates = appupdateauthority.NewPostgresStore(v2Boot.db.DB, controlplane.NewPostgresStore(v2Boot.db.DB), applicationReleases)
	}
	if scheduledBackupOwner(startup.cfg) == backupOwnerPrivateWorker {
		orchCfg.JobTypeFilter = func(kind jobs.JobType) bool { return kind != jobs.JobTypeBackup }
	}
	orchCfg.StackStore = controlStores.Stacks
	orchCfg.JobStore = controlStores.Jobs
	orchCfg.WorkerStore = workerControlPlaneStore(v2Boot)
	orchCfg.WalletStore = walletControlPlaneStore(v2Boot)
	orchCfg.KombifyWallet = deps.wallet
	if authority, ok, authorityErr := kombifywallet.HostAuthorityFromEnv(os.Getenv); authorityErr != nil {
		log.Error("wallet_host_delivery_authority_invalid", "error", authorityErr)
	} else if ok {
		orchCfg.WalletHostAuthority = &authority
	}
	orchCfg.DriftStore = controlStores.Drift
	orchCfg.ActivityStore = controlStores.Activity
	orchCfg.RegistryStore = registryControlPlaneStore(v2Boot)
	orchCfg.RoutingStore = controlStores.Routing
	// Spec-file custody runs detached from any request: it is system work.
	orchCfg.SpecFiles = diskcustody.SpecFiles{DB: tenantcontext.Database(ctx, v2Boot.db.DB)}
	startDiskCustodyImport(ctx, v2Boot.db.DB, log)
	startLeftoverDiskVerify(ctx, startup.cfg, v2Boot.db.DB, log)
	startDiskCustodyReseal(ctx, v2Boot.db.DB, log)
	portInventory := portinventory.NewPostgresAuthority(v2Boot.db.DB)
	orchCfg.PortInventory = portInventory
	// Removing a stack whose owner server is gone reads that server and ends its
	// custody through the canonical server store, with the owner's confirmation.
	if serverStore := controlPlanePostgresStore(v2Boot); serverStore != nil {
		orchCfg.OfflineServers = serverStore
	}
	if ledger := remoteCopyLedger(v2Boot, log); ledger != nil {
		orchCfg.RemoteCopies, orchCfg.RestoreChecks = ledger, ledger
	}
	workers.backupRetention = composeBackupRetention(v2Boot, log)
	orchCfg.BackupDecommissioner = workers.backupRetention.decommissioner()
	orchCfg.AdvancedIssuer = advancedCapabilityIssuer(ctx, startup.cfg, v2Boot, log)
	orchCfg.OriginCertificates = composeOriginCertificates(v2Boot, log)
	orch := orchestrator.New(orchCfg, log)
	typedControl := agentcontrol.NewHub(v2Boot.db.DB)
	// An unresolved Guard outcome is shown as needing an operator after this
	// time; it is never released by the clock.
	if after, parseErr := time.ParseDuration(strings.TrimSpace(os.Getenv("HOMELAB_GUARD_OUTCOME_NEEDS_OPERATOR_AFTER"))); parseErr == nil {
		typedControl.SetNeedsOperatorAfter(after)
	}
	typedControl.OnSettled(orch.ObserveSettledCommand)
	deps.orch, deps.typedControl, deps.portInventory = orch, typedControl, portInventory
	return orchCfg
}

func configureAgentIngress(deps *routeDeps) (*grpcBoot, error) {
	startup, log, v2Boot := deps.startup, deps.log, deps.v2
	var err error
	deps.tunnel = bootTunnelResolver(startup.cfg, log)
	if monthlyruntime.LocalManagedRuntimeE2EAllowed() {
		log.Warn("local_managed_runtime_e2e_gate_open",
			"message", "managed monthly runtimes can be created without SaaS entitlements; test lanes only",
			"environment", startup.cfg.Server.Environment)
	}
	grpcState := &grpcBoot{}
	if config.RunsSharedWork() {
		grpcState, err = bootAgentGRPC(startup.cfg, v2Boot, log)
		if err != nil {
			log.Error("agent_mtls_config_invalid", "error", err)
			return nil, err
		}
		if grpcState.server != nil {
			// A typed result the mTLS listener accepts is the agent's
			// Connected round-trip evidence, as on the HTTPS hub.
			grpcState.server.SetStackKitRoundTripRecorder(deps.typedControl.RecordMTLSRoundTrip)
		}
	}
	return grpcState, nil
}

func configureJobObservers(deps *routeDeps, workers *controlPlaneWorkers) *notifications.Outbox {
	startup, log, v2Boot, orch := deps.startup, deps.log, deps.v2, deps.orch
	workers.ownerProjector, workers.ownerEvents = bootServerOwnerFGAProjection(startup.cfg, v2Boot, log)
	notificationOutbox := bootProductNotificationOutbox(v2Boot, startup.cfg.Edition, log)
	var changeHints changeHintAnnouncer
	if notificationOutbox != nil {
		// Change hints reuse the engine destination of the notification outbox;
		// they are best-effort and fire only after the change is committed.
		changeHints = notifications.NewHintAnnouncer(notifications.NewEngineFromEnv(), log.Logger)
		notificationOutbox.DescribeApplicationChanges(routes.ApplicationChange)
		updates := stackKitLifecycleNotifier{outbox: notificationOutbox, releaseChanges: orch.StackKitsReleaseChanges,
			restoring: func(ctx context.Context, tenantID, stackID, jobID string) (homerestore.Stop, error) {
				return homerestore.StoppedRestore(ctx, v2Boot.db.DB, tenantID, stackID, jobID)
			}}
		orch.AddTerminalJobObserver(updates)
		orch.ConfigureLateHomeReturns(updates.ObserveLateHomeReturn, updates.ObserveHomeChangeNotReturned)
		// The owner's application move notices (topic application.move,
		// APPLICATION-MOVE-UNWIND.md section 11): terminal observer and reclaimer.
		orch.ConfigureApplicationMoveNotices(notificationOutbox)
		orch.AddTerminalJobObserver(destroyJobFailureNotifier{outbox: notificationOutbox})
		orch.AddTerminalJobObserver(terminalJobHintObserver{hints: changeHints})
	}
	if notificationOutbox != nil || workers.ownerEvents != nil {
		projector := serverEventHintProjector{hints: changeHints, fgaOwners: workers.ownerEvents}
		if notificationOutbox != nil {
			projector.outbox = notificationOutbox
		}
		v2Boot.serverEventProjector = projector
	}
	if store := controlPlanePostgresStore(v2Boot); store != nil {
		orch.AddTerminalJobObserver(guardHeartbeatTimeoutProjector{store: store})
		orch.AddTerminalJobObserver(appliedStateProjector{store: store})
		if notificationOutbox != nil {
			// homelab.on_use_case_ready, once a use case a wizard run added
			// finished rolling out (internal/usecaseready).
			orch.AddTerminalJobObserver(useCaseReadyNotifier{outbox: notificationOutbox, store: store})
		}
	}
	return notificationOutbox
}

func configureRuntimeMonitoring(ctx context.Context, deps *routeDeps, workers *controlPlaneWorkers, notificationOutbox *notifications.Outbox) {
	startup, log, v2Boot, orch := deps.startup, deps.log, deps.v2, deps.orch
	rilSignalOutbox, rilSignalWorker := bootRILSignalRuntime(v2Boot, startup.cfg.Edition, buildRevision, log)
	switch {
	case rilSignalWorker != nil:
		v2Boot.guardFailureProjector = rilSignalOutbox
	case rilSignalOutbox != nil:
		// Keep local adopted-HA incident projection active even when no
		// outbound publisher worker is configured, without enqueuing unclaimed
		// managed-recovery rows.
		v2Boot.guardFailureProjector = adoptedHAOnlyFailureProjector{outbox: rilSignalOutbox}
	}
	// One terminal relay hub for the process: the routes relay sessions
	// through it, and every path that revokes a Guard, the reach
	// reconciler's included, disconnects that Guard's relay.
	terminalRelay := terminalrelay.NewHub()
	guardReach := bootGuardReach(v2Boot, startup.cfg.Edition, orch, terminalRelay, log)
	guardPosture := stableBootComponent(func() *guardposture.Service { return bootGuardPosture(ctx, v2Boot, orch, notificationOutbox, log) })
	if config.RunsSharedWork() {
		routes.StartGuardReleaseRefresher(ctx)
	}
	workers.household = bootHouseholdWorkerProcess(v2Boot, startup.cfg.Edition, log)
	monitorState := stableBootComponent(func() *monitoringBoot {
		var dbPool *sql.DB
		if v2Boot != nil && v2Boot.db != nil {
			dbPool = v2Boot.db.DB
		}
		return bootMonitoring(startup.cfg, deps.grpc.server, log, dbPool, notificationOutbox, rilSignalOutbox)
	})
	if monitorState == nil {
		monitorState = &monitoringBoot{}
	}
	monitorState.domainMonitor = bootDomainMonitor(v2Boot, notificationOutbox, log)
	deps.feed = bootCompanionFeed(v2Boot, orch, notificationOutbox, deps.grpc.server, guardPosture, log)
	deps.workflowEngine = bootWorkflowEngine(v2Boot, log)
	deps.rilSignalOutbox = rilSignalOutbox
	deps.rilSignalWorker, deps.terminalRelay, deps.guardReach = rilSignalWorker, terminalRelay, guardReach
	deps.guardPosture, deps.monitor = guardPosture, monitorState
	configureFirstSetup(deps)
}

func serveControlPlane(ctx context.Context, deps *routeDeps, workers *controlPlaneWorkers, orchCfg *orchestrator.Config, providerState providerRuntimeState) error {
	startup, log, v2Boot, orch := deps.startup, deps.log, deps.v2, deps.orch
	providerDatabase := providerState.database
	// Until ownership transfers to the shutdown lifecycle below, every later
	// startup error must close the dedicated pool.
	defer func() {
		if providerDatabase != nil {
			_ = providerDatabase.Close()
		}
	}()

	defer func() {
		if startup.poolTunnel != nil {
			startup.poolTunnel.Close()
		}
	}()
	transferRelay := bootTransferRelay(log)
	if transferRelay != nil {
		defer transferRelay.Close()
	}
	deps.transferRelay = transferRelay
	configureRuntimeRoutes(deps, providerState, orchCfg)
	router, err := buildRouter(*deps)
	if err != nil {
		return err
	}
	lanBridge := restoreLANBridge(ctx, router, deps)
	if err := bootstrapRuntimeAccess(ctx, deps); err != nil {
		return err
	}
	handles := startControlPlaneWorkers(ctx, deps, workers, orchCfg, providerState.runner)

	addr := startup.cfg.Server.ListenAddr
	if addr == "" {
		addr = defaultHTTPAddr
	}
	srv := httpx.NewServer(router, httpx.ServerConfig{Addr: addr})
	printStartup(addr, *deps)

	return serveWithGracefulShutdown(ctx, srv, func() {
		if lanBridge != nil {
			if bridgeErr := lanBridge.Shutdown(context.Background()); bridgeErr != nil {
				log.Warn("local_lan_bridge_shutdown_failed", "error", bridgeErr)
			}
		}
		stopRuntimeLifecycle(orch, deps.grpc, deps.tunnel, deps.monitor, providerDatabase, v2Boot, handles)
		providerDatabase = nil
	}, log)
}

func configureRuntimeRoutes(deps *routeDeps, provider providerRuntimeState, orchCfg *orchestrator.Config) {
	startup, log, v2Boot := deps.startup, deps.log, deps.v2
	var proxmoxHomeGraph *proxmoxhomegraph.Projector
	if v2Boot != nil && v2Boot.db != nil && startup.cfg.Edition.IsSaaS() {
		if gw := bootProxmoxHomeGraphGateway(log); gw != nil {
			proxmoxHomeGraph = proxmoxhomegraph.New(v2Boot.db.DB, gw, v2Boot.systemContext, log)
		}
	}
	deps.version, deps.revision, deps.started = version, buildRevision, startTime
	deps.providerCleanupReadback = provider.cleanupReadback
	deps.providerResolution = provider.resolution
	deps.providerActions = provider.actions
	deps.providerAdmission = provider.admission
	deps.providerControlDB = providerControlSQL(provider.database)
	deps.proxmoxHomeGraph = proxmoxHomeGraph
	deps.billingHoldSweep = newBillingHoldExpirySweep(v2Boot, log)
	deps.restoreChecks = composeRestoreChecker(v2Boot, deps.orch, deps.monitor.notifyOutbox, orchCfg.AdvancedIssuer != nil, log)
	deps.wiki = newWikiReporting(*deps)
	// One feature service serves the routes and the backup admission below.
	deps.sharedFeatureService()
}

func restoreLANBridge(ctx context.Context, router *httpx.Router, deps *routeDeps) *localLANBridge {
	startup, log := deps.startup, deps.log
	var lanBridge *localLANBridge
	if startup.cfg.IsLocal() && startup.cfg.DeploymentMode.IsSelfHosted() {
		lanBridge = newLocalLANBridge(router, startup.cfg.Server.DataDir, deps.tunnel, log)
		routes.RegisterLocalLANBridgeRoutes(router, lanBridge)
		if restoreErr := lanBridge.Restore(ctx); restoreErr != nil {
			log.Warn("local_lan_bridge_restore_failed", "error", restoreErr)
		}
	}
	return lanBridge
}

func bootstrapRuntimeAccess(ctx context.Context, deps *routeDeps) error {
	startup, log := deps.startup, deps.log
	// Validate canonical wallet custody before generating any bootstrap secret,
	// then create the remaining bounded PocketBase auth-compatibility records.
	if err := systemwallet.ValidateCustody(startup.cfg.DeploymentMode, log); err != nil {
		log.Error("wallet_custody_invalid", "error", err)
		return err
	}
	if config.RunsSharedWork() {
		if err := bootstrapCanonicalAuth(ctx, *deps); err != nil {
			return err
		}
	}
	deps.secondaryExecution.StartupSuppressed()
	return nil
}

func startControlPlaneWorkers(ctx context.Context, deps *routeDeps, workers *controlPlaneWorkers, orchCfg *orchestrator.Config, provider providerRuntimeRunner) *shutdownHandles {
	startup, log, v2Boot, orch, monitorState := deps.startup, deps.log, deps.v2, deps.orch, deps.monitor
	registrySweeper := bootServerRegistrySweeper(v2Boot, monitorState, log)
	jobReclaimer := bootJobExecutionReclaimer(v2Boot, orch, monitorState, log)
	if observer := jobExecutionDeferObserver(monitorState); observer != nil {
		orch.Queue().SetExecutionDeferObserver(observer)
	}
	backupScanner := composeBackupScanner(deps)
	serverMaintenance := bootServerMaintenanceLoop(v2Boot, orch, log)
	driftScheduler := bootDriftScheduler(v2Boot, startup.cfg, orch, log)
	handles := startRuntimeLifecycle(ctx, startup.cfg, orch, deps.grpc, monitorState, deps.workflowEngine, deps.rilSignalWorker,
		deps.guardReach, provider, registrySweeper, jobReclaimer, backupScanner, workers.backupRetention, serverMaintenance,
		driftScheduler, log, deps.secondaryExecution)
	handles.transferRelay = deps.transferRelay
	deps.wiki.start(handles.background, orch)
	var remoteCopyOutbox *notifications.Outbox
	if monitorState != nil {
		remoteCopyOutbox = monitorState.notifyOutbox
	}
	if remoteCopies := composeRemoteCopyReconciler(v2Boot, remoteCopyOutbox, log); remoteCopies != nil {
		handles.background.run(remoteCopies.Run)
	}
	if openDrills := composeOpenDrillCloser(v2Boot, orch, log); openDrills != nil {
		handles.background.run(openDrills.Run)
	}
	if deps.restoreChecks != nil {
		handles.background.run(deps.restoreChecks.Run)
	}
	if sweeper := bootLinkRenewalSweeper(v2Boot, orch, log); sweeper != nil {
		handles.background.run(sweeper.Run)
	}
	if deps.billingHoldSweep != nil {
		handles.background.run(deps.billingHoldSweep.Run)
	}
	startSharedMaintenance(ctx, deps, orchCfg, handles)
	workers.startProjections(deps, handles)
	return handles
}

func startSharedMaintenance(ctx context.Context, deps *routeDeps, orchCfg *orchestrator.Config, handles *shutdownHandles) {
	log, v2Boot, orch := deps.log, deps.v2, deps.orch
	if config.RunsSharedWork() && v2Boot.db != nil && v2Boot.db.DB != nil {
		if v2Boot.edgeReplayGuard != nil {
			handles.background.run(func(ctx context.Context) {
				middleware.PruneEdgeNonces(ctx, v2Boot.db.DB)
			})
		}
		handles.background.run(func(ctx context.Context) {
			actions.RunIssuedLeaseReaper(ctx, v2Boot.db.DB, v2Boot.backgroundLock)
		})
		handles.background.run(func(ctx context.Context) {
			runDeletedStackBindingReconciliation(ctx, controlPlanePostgresStore(v2Boot), v2Boot.backgroundLock, log)
		})
		// Without a release feed or a capability issuer there is nothing this
		// installation may update by itself.
		if orchCfg.AutomaticUpdates != nil && orchCfg.AdvancedIssuer != nil {
			handles.automaticUpdates = newBackgroundRuntimeLifecycle(ctx)
			handles.automaticUpdates.run(func(ctx context.Context) {
				if err := orch.RunAutomaticApplicationUpdates(ctx, v2Boot.backgroundLock); err != nil && !errors.Is(err, context.Canceled) {
					log.Warn("automatic_application_updates_unavailable", "error", err)
				}
			})
		}
	}
}

func (workers *controlPlaneWorkers) startProjections(deps *routeDeps, handles *shutdownHandles) {
	if workers.household != nil {
		handles.background.run(workers.household.Run)
	}
	if workers.ownerProjector != nil {
		handles.background.run(workers.ownerProjector.Run)
	}
	if workers.ownerEvents != nil {
		handles.background.run(workers.ownerEvents.Run)
	}
	if deps.feed != nil && deps.feed.digest != nil {
		handles.background.run(deps.feed.digest.Run)
	}
	if config.RunsSharedWork() {
		if probe := bootGuardRoundTripProbe(deps.startup.cfg, deps.v2, deps.orch, deps.typedControl, deps.grpc, deps.log); probe != nil {
			handles.background.run(probe.Run)
		}
	}
}
