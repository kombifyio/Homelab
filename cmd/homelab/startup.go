package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	commonauthflow "github.com/kombifyio/homelab/internal/gocommon/authflow"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	commonobservability "github.com/kombifyio/homelab/internal/gocommon/observability"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/internal/frontend"
	"github.com/kombifyio/homelab/internal/homerestore"
	"github.com/kombifyio/homelab/internal/ionospooltunnel"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/proxmoxhomegraph"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/internal/routes/sessionreauth"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/internal/systemwallet"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/artifactdelivery"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/diskcustody"
	"github.com/kombifyio/homelab/pkg/enrollment"
	"github.com/kombifyio/homelab/pkg/failureknowledge"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/fulllocal"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/instance"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/telemetry"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"github.com/kombifyio/homelab/pkg/tunnel"
	v2 "github.com/kombifyio/homelab/pkg/v2"
	"github.com/kombifyio/homelab/pkg/v2/auth/providers"
	"github.com/kombifyio/homelab/pkg/v2/auth/session"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

type startupContext struct {
	poolTunnel          *ionospooltunnel.Tunnel
	managedPoolExecutor routes.ManagedPoolExecutor
	cfg                 *config.Config
	identity            instance.Identity
	enrollmentResolver  *enrollment.Resolver
	enrollment          enrollment.Enrollment
}

type v2Boot struct {
	db              *db.DB
	edgeReplayGuard edgeauth.ReplayGuard
	// dbRefusal is why db stayed nil; boot reports it instead of a generic
	// "database required", which hid the real refusal behind stdout logs.
	dbRefusal error
	// systemDB is the hosted techstack_runtime_system pool. Work without an
	// Edge-signed context reaches it only through systemContext; native Local
	// and Guard have none and keep their single product-native login.
	systemDB              *db.DB
	advancedIssuerCustody *db.DB
	server                *v2.Server
	session               *authsession.Manager
	browserSessions       *sessionpolicy.Browser
	registry              *providers.Registry
	authStore             controlplane.AuthStore
	serverEventProjector  controlplane.ServerEventProjector
	guardFailureProjector controlplane.GuardFailureProjector
	failureTelemetry      *failureknowledge.Telemetry
	cookieName            string
	defaultTenant         string
	saasMode              bool
	// backgroundLock serializes the single-instance background loops across
	// replicas that overlap during a rolling deploy. Nil runs them unlocked.
	backgroundLock *backgroundlock.Locker
}

type grpcBoot struct {
	runtimeLogs    *grpcserver.RuntimeLogStore
	server         *grpcserver.Server
	identityIssuer routes.WorkerAgentIdentityIssuer
	addr           string
}

type monitoringBoot struct {
	tsdb          *monitoring.MonitorTSDB
	queryBackend  monitoring.MetricsQueryBackend
	remote        *monitoring.HTTPPromQLBackend
	status        routes.MonitoringStatusMetadata
	alertEngine   *monitoring.AlertEngine
	alertNotifier monitoring.Notifier
	driveHealth   *monitoring.DriveHealthService
	notifyOutbox  *notifications.Outbox
	domainMonitor *stackrouting.DomainMonitor
	dataDir       string
}

type routeDeps struct {
	// terminalRelay is the process's Guard terminal relay hub.
	terminalRelay           *terminalrelay.Hub
	rilSignalWorker         *signals.Worker
	startup                 *startupContext
	orch                    *orchestrator.Orchestrator
	grpc                    *grpcBoot
	tunnel                  *tunnel.RegistryURLResolver
	monitor                 *monitoringBoot
	v2                      *v2Boot
	workflowEngine          *workflow.Engine
	log                     *logger.Logger
	version                 string
	revision                string
	started                 time.Time
	featureSvc              *features.Service
	providerCleanupReadback monthlyruntime.CleanupReadbackSource
	providerResolution      any
	providerActions         jobs.RuntimeActions
	providerAdmission       *providercontrol.NativeAdmission
	// providerControlDB is the dedicated provider-control runtime pool; nil
	// when provider control is disabled.
	providerControlDB *sql.DB
	typedControl      *agentcontrol.Hub
	portInventory     *portinventory.PostgresAuthority
	// guardReach is nil unless kombify Guard reach is enabled for a connected
	// edition.
	guardReach *guardreach.Service
	// proxmoxHomeGraph projects Proxmox hypervisor hosts and VMs into Cloud
	// Home Graph via Gateway on substrate connect and VM rollout.
	proxmoxHomeGraph *proxmoxhomegraph.Projector
	// guardPosture is nil when posture is switched off.
	guardPosture *guardposture.Service
	// feed is nil without the Postgres control plane.
	feed *companionFeedBoot
	// wallet is the central kombify Wallet client, nil while the deployment
	// keeps credentials in the legacy wallet (walletSource).
	wallet             *kombifywallet.Client
	walletSource       kombifywallet.Source
	secondaryExecution *config.SecondaryExecution
	// governedDecommission hands the monthly-runtime service to the
	// data-subject participant, which is registered before the service exists.
	governedDecommission *governedDecommissionBinding
	// homeRestore is the authority for homes that come back after their managed
	// server is lost; nil on an installation without remote copies.
	homeRestore *homerestore.Service
	// restoreChecks repeats the restore test of every home and runs one on
	// request; nil on an installation that cannot run it.
	restoreChecks *backupjobs.RestoreChecker
	// billingHoldSweep schedules the day-30 billing export expiry once the
	// monthly-runtime service is composed; nil outside the hosted edition.
	billingHoldSweep *billingHoldExpirySweep
	transferRelay    *routes.TransferRelayStore
	// discovery is the one LAN discovery record, set by buildRouter.
	discovery *routes.DiscoveryHandler
	// agentActions is the owner's per-server switch for changes by agents,
	// set by buildRouter; REST and MCP share it.
	agentActions *routes.AgentActionGate
	wiki         *wikiReporting
}

func providerControlSQL(database *db.DB) *sql.DB {
	if database == nil {
		return nil
	}
	return database.DB
}

type runtimeRouteState struct {
	leaseSvc                *vmleases.Service
	runtimeActions          jobs.RuntimeActions
	managedRuntimeExpansion *routes.ManagedRuntimeExpansion
	terminalRelay           *terminalrelay.Hub
	// terminalFacts carries the server terminal routes' application terminal
	// fact to the service reads and the runtime summary.
	terminalFacts *routes.ServerTerminalFacts
}

type shutdownHandles struct {
	background      *backgroundRuntimeLifecycle
	providerControl *providerControlLifecycle
	// automaticUpdates enqueues application updates; nil without a release feed.
	automaticUpdates *backgroundRuntimeLifecycle
	transferRelay    *routes.TransferRelayStore
}

type providerRuntimeState struct {
	database        *db.DB
	runner          providerRuntimeRunner
	actions         jobs.RuntimeActions
	admission       *providercontrol.NativeAdmission
	cleanupReadback monthlyruntime.CleanupReadbackSource
	resolution      any
}

// Hosted provider-control composition is an optional private extension. The
// public self-host build keeps this hook as a no-op so local control-plane
// startup remains dependency-closed without a second provider implementation.
var composeHostedProviderRuntime = func(
	context.Context,
	*sql.DB,
	config.Edition,
	*logger.Logger,
	*notifications.Outbox,
	*orchestrator.Orchestrator,
	*workflow.Engine,
) (providerRuntimeState, error) {
	return providerRuntimeState{}, nil
}

var runHostedProviderControlBootstrap = func(context.Context) error {
	return fmt.Errorf("provider-control bootstrap is unavailable in the self-hosted build")
}

// runProviderImageMode is the private Guard image custody tool
// (provider_image.go); the self-host edition carries no provider adapters and
// leaves it nil.
var runProviderImageMode func(context.Context, []string) error

func runHomelab(ctx context.Context) error {
	const defaultHTTPAddr = ":5260"
	if err := monthlyruntime.ValidateProviderCatalog(); err != nil {
		return err
	}
	// The data protection profile is read before any mode, client or telemetry
	// exporter exists: under Full Local nothing may be sent before the egress
	// guard is in place, and an unreadable profile refuses the start.
	dataProfile, err := fulllocal.Boot()
	if err != nil {
		return err
	}
	if len(os.Args) > 1 && os.Args[1] == "own-app" {
		return runOwnApplicationDraft(ctx, os.Args[2:])
	}
	if isStackKitOperationsProcessMode(os.Args) {
		return runStackKitOperationsProcess(ctx)
	}
	if isGuardExecutorMode(os.Args) {
		return runGuardExecutor(ctx, os.Args[2:])
	}
	if isGuardLayoutMode(os.Args) {
		return runGuardLayout(ctx, os.Args[3:])
	}
	if isGuardTerminalMode(os.Args) {
		return runGuardTerminal(os.Args[3:])
	}
	if isGuardHostBaselineMode(os.Args) {
		return runGuardHostBaseline(ctx, os.Args[3:])
	}
	if len(os.Args) > 1 && os.Args[1] == "provider-image" {
		if runProviderImageMode == nil {
			return errors.New("provider-image: this edition has no commercial provider adapters")
		}
		return runProviderImageMode(ctx, os.Args[2:])
	}

	// Agent/worker mode: the same binary runs as the node-side daemon
	// (kombify Guard) instead of the control plane.
	if isAgentMode(os.Args) {
		return runAgentMode(ctx, os.Args[2:])
	}

	// Device mode: `homelab device probe|prepare` is the operator-side
	// executor for a machine that is not enrolled yet. It talks to the machine
	// over SSH and to nothing else, so it runs before any control plane exists.
	if isDeviceMode(os.Args) {
		return runDeviceMode(ctx, os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "substrate" {
		return runSubstrateMode(ctx, os.Args[2:])
	}
	// Client update mode: the Windows shell stages signed updates through the
	// installed runtime binary without starting a control plane.
	if isClientUpdateMode(os.Args) {
		return runClientUpdateMode(ctx, os.Args[2:])
	}

	// Native cloud auth mode: `homelab login` / `homelab logout` run the
	// interactive RFC 8628/8252 flows (ADR-033 D1 CLI-first,
	// DESKTOP-FOUNDATION-STANDARD.md §5.4) and exit.
	if isLoginMode(os.Args) {
		return runLoginMode(ctx, os.Args[1:])
	}

	// API client mode: `homelab api ...` runs the commands generated from the
	// OpenAPI contract (API-FIRST-STANDARD section 9) and exits.
	if isAPIMode(os.Args) {
		return runAPIMode(ctx, os.Args[2:])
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
	// A malformed Ed25519 service key stops the control plane here; it never
	// degrades to the shared HS256 secret.
	if err := serviceauth.Check(); err != nil {
		log.Error("service_auth_ed25519_invalid", "error", err)
		return fmt.Errorf("service auth: %w", err)
	}
	reportHostedServiceIdentity(startup.cfg, log)
	secondaryExecution := config.NewSecondaryExecution()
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
	orchCfg.KombifyWallet = walletClient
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
	backupRetention := composeBackupRetention(v2Boot, log)
	orchCfg.BackupDecommissioner = backupRetention.decommissioner()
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
	tunnelResolver := bootTunnelResolver(startup.cfg, log)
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
			return err
		}
		if grpcState.server != nil {
			// A typed result the mTLS listener accepts is the agent's
			// Connected round-trip evidence, as on the HTTPS hub.
			grpcState.server.SetStackKitRoundTripRecorder(typedControl.RecordMTLSRoundTrip)
		}
	}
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
	serverOwnerFGAProjector, serverOwnerFGAEvents := bootServerOwnerFGAProjection(startup.cfg, v2Boot, log)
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
	if notificationOutbox != nil || serverOwnerFGAEvents != nil {
		projector := serverEventHintProjector{hints: changeHints, fgaOwners: serverOwnerFGAEvents}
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
	rilSignalOutbox, rilSignalWorker := bootRILSignalRuntime(v2Boot, startup.cfg.Edition, buildRevision, log)
	if rilSignalWorker != nil {
		v2Boot.guardFailureProjector = rilSignalOutbox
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
	householdWorker := bootHouseholdWorkerProcess(v2Boot, startup.cfg.Edition, log)
	monitorState := stableBootComponent(func() *monitoringBoot {
		var dbPool *sql.DB
		if v2Boot != nil && v2Boot.db != nil {
			dbPool = v2Boot.db.DB
		}
		return bootMonitoring(startup.cfg, grpcState.server, log, dbPool, notificationOutbox, rilSignalOutbox)
	})
	if monitorState == nil {
		monitorState = &monitoringBoot{}
	}
	monitorState.domainMonitor = bootDomainMonitor(v2Boot, notificationOutbox, log)
	feed := bootCompanionFeed(v2Boot, orch, notificationOutbox, grpcState.server, guardPosture, log)
	workflowEngine := bootWorkflowEngine(v2Boot, log)
	providerState := providerRuntimeState{}
	{
		providerState, err = composeHostedProviderRuntime(
			ctx,
			v2Boot.db.DB,
			startup.cfg.Edition,
			log,
			notificationOutbox,
			orch,
			workflowEngine,
		)
		if err != nil {
			return err
		}
	}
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
	var proxmoxHomeGraph *proxmoxhomegraph.Projector
	if v2Boot != nil && v2Boot.db != nil && startup.cfg.Edition.IsSaaS() {
		if gw := bootProxmoxHomeGraphGateway(log); gw != nil {
			proxmoxHomeGraph = proxmoxhomegraph.New(v2Boot.db.DB, gw, v2Boot.systemContext, log)
		}
	}
	deps := routeDeps{
		rilSignalWorker:         rilSignalWorker,
		startup:                 startup,
		orch:                    orch,
		grpc:                    grpcState,
		tunnel:                  tunnelResolver,
		monitor:                 monitorState,
		v2:                      v2Boot,
		workflowEngine:          workflowEngine,
		log:                     log,
		version:                 version,
		revision:                buildRevision,
		started:                 startTime,
		providerCleanupReadback: providerState.cleanupReadback,
		providerResolution:      providerState.resolution,
		providerActions:         providerState.actions,
		providerAdmission:       providerState.admission,
		providerControlDB:       providerControlSQL(providerDatabase),
		typedControl:            typedControl,
		portInventory:           portInventory,
		guardReach:              guardReach,
		proxmoxHomeGraph:        proxmoxHomeGraph,
		terminalRelay:           terminalRelay,
		guardPosture:            guardPosture,
		feed:                    feed,
		wallet:                  walletClient,
		walletSource:            walletSource,
		secondaryExecution:      secondaryExecution,
		transferRelay:           transferRelay,
		billingHoldSweep:        newBillingHoldExpirySweep(v2Boot, log),
		restoreChecks:           composeRestoreChecker(v2Boot, orch, monitorState.notifyOutbox, orchCfg.AdvancedIssuer != nil, log),
	}

	deps.wiki = newWikiReporting(deps)
	// One feature service serves the routes and the backup admission below.
	deps.sharedFeatureService()
	router, err := buildRouter(deps)
	if err != nil {
		return err
	}
	var lanBridge *localLANBridge
	if startup.cfg.IsLocal() && startup.cfg.DeploymentMode.IsSelfHosted() {
		lanBridge = newLocalLANBridge(router, startup.cfg.Server.DataDir, tunnelResolver, log)
		routes.RegisterLocalLANBridgeRoutes(router, lanBridge)
		if restoreErr := lanBridge.Restore(ctx); restoreErr != nil {
			log.Warn("local_lan_bridge_restore_failed", "error", restoreErr)
		}
	}

	// Validate canonical wallet custody before generating any bootstrap secret,
	// then create the remaining bounded PocketBase auth-compatibility records.
	if err := systemwallet.ValidateCustody(startup.cfg.DeploymentMode, log); err != nil {
		log.Error("wallet_custody_invalid", "error", err)
		return err
	}
	if config.RunsSharedWork() {
		if err := bootstrapCanonicalAuth(ctx, deps); err != nil {
			return err
		}
	}
	secondaryExecution.StartupSuppressed()

	registrySweeper := bootServerRegistrySweeper(v2Boot, monitorState, log)
	jobReclaimer := bootJobExecutionReclaimer(v2Boot, orch, monitorState, log)
	if observer := jobExecutionDeferObserver(monitorState); observer != nil {
		orch.Queue().SetExecutionDeferObserver(observer)
	}
	backupScanner := composeBackupScanner(&deps)
	serverMaintenance := bootServerMaintenanceLoop(v2Boot, orch, log)
	driftScheduler := bootDriftScheduler(v2Boot, startup.cfg, orch, log)
	handles := startRuntimeLifecycle(ctx, startup.cfg, orch, grpcState, monitorState, workflowEngine, rilSignalWorker, guardReach, providerState.runner, registrySweeper, jobReclaimer, backupScanner, backupRetention, serverMaintenance, driftScheduler, log, secondaryExecution)
	handles.transferRelay = transferRelay
	deps.wiki.start(handles.background, orch)
	if remoteCopies := composeRemoteCopyReconciler(v2Boot, log); remoteCopies != nil {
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
	if householdWorker != nil {
		handles.background.run(householdWorker.Run)
	}
	if serverOwnerFGAProjector != nil {
		handles.background.run(serverOwnerFGAProjector.Run)
	}
	if serverOwnerFGAEvents != nil {
		handles.background.run(serverOwnerFGAEvents.Run)
	}
	if feed != nil && feed.digest != nil {
		handles.background.run(feed.digest.Run)
	}
	if config.RunsSharedWork() {
		if probe := bootGuardRoundTripProbe(startup.cfg, v2Boot, orch, typedControl, grpcState, log); probe != nil {
			handles.background.run(probe.Run)
		}
	}

	addr := startup.cfg.Server.ListenAddr
	if addr == "" {
		addr = defaultHTTPAddr
	}
	srv := httpx.NewServer(router, httpx.ServerConfig{Addr: addr})
	printStartup(addr, deps)

	return serveWithGracefulShutdown(ctx, srv, func() {
		if lanBridge != nil {
			if bridgeErr := lanBridge.Shutdown(context.Background()); bridgeErr != nil {
				log.Warn("local_lan_bridge_shutdown_failed", "error", bridgeErr)
			}
		}
		stopRuntimeLifecycle(orch, grpcState, tunnelResolver, monitorState, providerDatabase, v2Boot, handles)
		providerDatabase = nil
	}, log)
}

// serveWithGracefulShutdown starts the httpx server and blocks until the
// context is cancelled or a termination signal is received, then drains the
// server and runs the provided cleanup.
func serveWithGracefulShutdown(ctx context.Context, srv *httpx.Server, cleanup func(), log *logger.Logger) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Start() }()

	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-serveErr:
		cleanup()
		return err
	case <-signalCtx.Done():
		log.Info("shutdown_signal_received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("http_shutdown_error", "error", err)
		}
		cleanup()
		return nil
	}
}

func applyDefaultServeHTTP(args []string, defaultHTTPAddr string) []string {
	if len(args) < 2 || args[1] != "serve" {
		return args
	}
	for _, arg := range args {
		if arg == "--http" || strings.HasPrefix(arg, "--http=") {
			return args
		}
	}
	out := append([]string{}, args[:2]...)
	out = append(out, "--http="+defaultHTTPAddr)
	out = append(out, args[2:]...)
	return out
}

func handleEarlyCommand(ctx context.Context, args []string) (bool, error) {
	if len(args) <= 1 {
		return false, nil
	}
	switch args[1] {
	case "local-database":
		return true, runLocalDatabase(ctx, args[2:])
	case "owner":
		return true, runOwnerBootstrap(ctx, args[2:])
	case "version":
		fmt.Printf("kombifyHomelab v%s\n", version)
		fmt.Println("The Hybrid Infrastructure Unifier")
		fmt.Printf("Go: %s\n", runtime.Version())
		return true, nil
	case "advanced-issuer-bootstrap":
		return true, runAdvancedIssuerBootstrap(ctx)
	case "execution-serve":
		return true, runExecutionServer(ctx)
	case "backup-worker":
		return true, runBackupWorker(ctx)
	case "execution-verify":
		return true, runExecutionVerification(ctx)
	case "execution-qualify":
		return true, runExecutionQualification(ctx)
	case "backup-worker-journey":
		return true, runBackupWorkerJourney(ctx)
	case "disk-custody-verify":
		return true, runDiskCustodyVerify(ctx, args[2:])
	case "hosted-state-check":
		return true, runHostedStateCheck()
	case "database-delivery":
		return true, runDatabaseDelivery(ctx, args[2:])
	case "provider-control-bootstrap":
		if err := runHostedProviderControlBootstrap(ctx); err != nil {
			return true, err
		}
		fmt.Println("provider-control runtime authority installed and verified")
		return true, nil
	case "guard-tenant-rebind":
		return true, runGuardTenantRebind(ctx, args[2:])
	case "managed-runtime-retenant":
		return true, runManagedRuntimeRetenant(ctx, args[2:])
	case "default-tenant-move":
		return true, runDefaultTenantMove(ctx, args[2:])
	case "support-ionos-memory-replacement":
		return true, runSupportIONOSMemoryReplacement(ctx, args[2:])
	case "wallet-migration":
		return true, runWalletMigration(ctx, args[2:])
	case "wallet":
		return true, runWallet(args[2:])
	default:
		return false, nil
	}
}

// homelabPBDataDirFromEnv returns the runtime state directory (agent CA,
// agent gRPC TLS): an existing legacy pb_data directory is kept, a fresh
// install uses the neutral state directory and never creates pb_data.
func homelabPBDataDirFromEnv() string {
	return config.StateDirFromEnv()
}

func homelabSentryEnvironment() string {
	if env := strings.TrimSpace(os.Getenv("SENTRY_ENVIRONMENT")); env != "" {
		return env
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HOMELAB_ENV"))) {
	case "development", "dev", "local":
		return "dev"
	default:
		return "prod"
	}
}

func homelabSentryRelease() string {
	if release := v2FirstEnv("SENTRY_RELEASE", "HOMELAB_RELEASE", "HOMELAB_BUILD_REVISION", "RENDER_GIT_COMMIT", "GIT_COMMIT"); release != "" {
		return release
	}
	if revision := strings.TrimSpace(buildRevision); revision != "" && revision != "dev" {
		return revision
	}
	return ""
}

// validateHostedEphemeralState is the preventing control for the
// disk-independent hosted runtime (platform-fl2jyt): the primary hosted
// (Stable) runtime keeps durable custody in Postgres, so its state
// directory must be ephemeral and its instance identity explicitly pinned.
// A configuration that points state back at the persistent /data mount, or
// that omits HOMELAB_INSTANCE_ID (which would mint a fresh identity on
// every ephemeral boot), fails closed here instead of silently depending
// on the disk again. Secondary channels keep their own posture.
func validateHostedEphemeralState(cfg *config.Config) error {
	if !hostedRuntime(cfg) || config.SecondaryChannel() {
		return nil
	}
	if strings.TrimSpace(os.Getenv(instance.PinEnv)) == "" {
		return fmt.Errorf("hosted runtime requires %s: instance identity must be stable and explicit without a persistent data directory", instance.PinEnv)
	}
	// The image default for the data root is the self-host volume, and the
	// entrypoint falls back to it while this process would fall back to a
	// relative "state": a hosted boot must take the root the environment
	// contract pins, never a default.
	if strings.TrimSpace(os.Getenv("HOMELAB_DATA_DIR")) == "" {
		return fmt.Errorf("hosted runtime requires HOMELAB_DATA_DIR: the ephemeral state root must be pinned by the environment contract, not left to an image default")
	}
	// Every path the hosted runtime writes counts, not only the data root: a
	// HOMELAB_STATE_DIR/HOMELAB_TSDB_DIR/HOMELAB_RUNTIME_LOG_PATH override
	// pointing at the mount would reintroduce the dependence while the data
	// directory itself looks ephemeral. HOMELAB_SPEC_BASE_DIR is the base of
	// the stack work directories and spec files a provision or deploy writes,
	// STACKKITS_LOG_DIR the log root the entrypoint creates and repairs, and
	// the temporary directory stages every job's work. The effective values
	// are checked, defaults included: a descendant of an ephemeral root that is
	// itself a link onto the mount is the same dependence.
	stateDir := config.StateDirFromEnv()
	runtimeLog := orDefault(cfg.Server.RuntimeLogPath, joinStatePath(cfg.Server.DataDir, "runtime-logs.jsonl"))
	specBase := orDefault(os.Getenv("HOMELAB_SPEC_BASE_DIR"), joinStatePath(cfg.Server.DataDir, "stacks"))
	logRoot := orDefault(os.Getenv("STACKKITS_LOG_DIR"), joinStatePath(stateDir, "stackkits", "logs"))
	paths := []struct{ name, path string }{
		{"data directory", cfg.Server.DataDir},
		{"data directory override", os.Getenv("HOMELAB_DATA_DIR")},
		{"state directory", stateDir},
		// The helpers trim these two; the entrypoint does not, so the raw
		// spelling is checked as well.
		{"state directory override", os.Getenv("HOMELAB_STATE_DIR")},
		{"legacy state directory override", os.Getenv("HOMELAB_PB_DATA_DIR")},
		{"TSDB directory", cfg.Monitoring.TSDBDir},
		{"runtime log path", runtimeLog},
		{"stack spec base directory", specBase},
		{"StackKits log directory", logRoot},
		{"temporary directory", os.TempDir()},
	}
	for _, p := range paths {
		if p.path == "" {
			continue
		}
		// Refused rather than reinterpreted: some writers trim a configured
		// value before using it (the state directory, the runtime-log spool,
		// the job spec base) while the entrypoint keeps it verbatim, so a
		// padded value is two different directories and neither is a hosted
		// state path to guess about.
		if trimmed := strings.TrimSpace(p.path); trimmed != p.path {
			return fmt.Errorf("hosted runtime %s %q carries surrounding whitespace; a hosted state path must name its directory exactly", p.name, p.path)
		}
		resolved, err := resolveHostedStatePath(p.path)
		if err != nil {
			return fmt.Errorf("hosted runtime %s %q cannot be resolved against %s: %w", p.name, p.path, hostedStateMount, err)
		}
		if resolved == hostedStateMount || strings.HasPrefix(resolved, hostedStateMount+"/") {
			return fmt.Errorf("hosted runtime %s %q depends on the persistent %s mount; use the ephemeral state directory pinned by the environment contract", p.name, p.path, hostedStateMount)
		}
	}
	return nil
}

// runHostedStateCheck runs the ephemeral-state rule alone, before this
// process opens a server, a worker or the database. The unified entrypoint
// calls it before it creates or repairs any state directory, so a hosted
// configuration that points state at the persistent mount refuses before the
// first byte lands on it (platform-fl2jyt).
//
// Exit statuses are the contract the entrypoint reads: 0 admits the boot (also
// for a self-hosted edition, which this rule does not cover), 2 means a state
// path resolves onto the persistent mount and the boot must stop before the
// first directory is created, and 1 means the rule could not be evaluated.
func runHostedStateCheck() error {
	cfg, err := config.Load("")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := validateHostedEphemeralState(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "hosted_state_mount_dependence: %v\n", err)
		os.Exit(hostedStateDependentStatus)
	}
	fmt.Println("hosted_state_ephemeral_ok")
	return nil
}

// hostedStateDependentStatus is the exit status that refuses the boot.
const hostedStateDependentStatus = 2

// hostedStateMount is the persistent disk mount the hosted runtime must not
// depend on (platform-fl2jyt).
const hostedStateMount = "/data"

// resolveHostedStatePath returns the absolute path a configured state path
// denotes, with the links the kernel would follow when the file is opened. The
// rule stays sound by refusing the one thing a hosted state path never needs: a
// ".." component, which is the only way a lexical reading and the kernel can
// disagree once links are involved. Every existing component is then inspected,
// a link is followed in place, and the first missing component ends the walk —
// nothing below it exists, so a later create only makes plain directories. A
// dangling link is followed to its target, where a create would land. The
// configured value is used exactly as its writer uses it: surrounding
// whitespace is a real pathname character to the writers that keep it, so
// trimming here would check a different directory than the one written.
func resolveHostedStatePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	trimmed := path
	if !filepath.IsAbs(trimmed) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		trimmed = wd + string(filepath.Separator) + trimmed
	}
	for followed := 0; followed <= maxHostedStateLinks; followed++ {
		// Checked on every round: a link target may introduce a ".." of its own.
		if err := rejectParentComponents(trimmed); err != nil {
			return "", err
		}
		next, linked, err := resolveFirstSymlink(trimmed)
		if err != nil {
			return "", err
		}
		if !linked {
			return filepath.Clean(trimmed), nil
		}
		trimmed = next
	}
	return "", fmt.Errorf("%q resolves through more than %d symlinks", path, maxHostedStateLinks)
}

// rejectParentComponents refuses a ".." component. A hosted state path is
// configured, never relative, so this costs nothing real and removes the one
// case where a lexical reading and the kernel disagree once links are involved.
func rejectParentComponents(path string) error {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." {
			return fmt.Errorf("%q carries a parent component; a hosted state path must name its directory directly", path)
		}
	}
	return nil
}

// maxHostedStateLinks bounds resolution the way the kernel bounds symlink
// following; past it the path is refused instead of guessed.
const maxHostedStateLinks = 255

// resolveFirstSymlink replaces the first symlinked component of an absolute
// path with its link target and keeps every component after it, so the caller
// can resolve a chain one link at a time. A ".." component is refused, and the
// walk stops at the first missing component. It reports false when the path
// holds no link to follow.
func resolveFirstSymlink(path string) (string, bool, error) {
	parts := strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator))
	var resolved []string
	for index, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", false, fmt.Errorf("%q carries a \"..\" component; a hosted state path must be absolute and direct", path)
		}
		resolved = append(resolved, part)
		current := string(filepath.Separator) + strings.Join(resolved, string(filepath.Separator))
		info, err := os.Lstat(current)
		if err != nil {
			// The first missing component ends the walk: nothing deeper
			// exists, so nothing deeper can be a link, and a create below it
			// makes plain directories. Any other error (permission, I/O) is
			// not proof of absence and never admits the path.
			if errors.Is(err, fs.ErrNotExist) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("inspect %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", false, err
		}
		if !filepath.IsAbs(target) {
			parent := string(filepath.Separator) + strings.Join(resolved[:len(resolved)-1], string(filepath.Separator))
			target = parent + string(filepath.Separator) + target
		}
		if rest := parts[index+1:]; len(rest) > 0 {
			target = target + string(filepath.Separator) + strings.Join(rest, string(filepath.Separator))
		}
		return target, true, nil
	}
	return "", false, nil
}

// joinStatePath joins a state path without cleaning its components, so a link
// followed by ".." keeps the meaning the kernel gives it.
func joinStatePath(base string, leaves ...string) string {
	joined := strings.TrimSuffix(base, string(filepath.Separator))
	for _, leaf := range leaves {
		joined += string(filepath.Separator) + leaf
	}
	return joined
}

// orDefault returns the override exactly as its writer uses it, or the value it
// defaults to when the override is empty.
func orDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func loadStartupContext(log *logger.Logger) (*startupContext, error) {
	cfg, err := config.Load("")
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateLocalPosture(); err != nil {
		return nil, err
	}
	if err := validateHostedEphemeralState(cfg); err != nil {
		return nil, err
	}
	identity, err := instance.NewResolver(cfg.Server.DataDir).Load()
	if err != nil {
		return nil, fmt.Errorf("load instance identity: %w", err)
	}
	log.Info("instance_identity_loaded", "instance_id", identity.ID, "created_at", identity.CreatedAt.Format(time.RFC3339))

	resolver := enrollment.NewResolver(cfg.Server.DataDir, identity.ID)
	record, err := resolver.Load()
	if err != nil {
		return nil, fmt.Errorf("load enrollment record: %w", err)
	}
	log.Info("enrollment_loaded", "instance_id", record.InstanceID, "mode", string(record.Mode))

	return &startupContext{
		cfg:                cfg,
		identity:           identity,
		enrollmentResolver: resolver,
		enrollment:         record,
	}, nil
}

func bootCanonicalV2(ctx context.Context, cfg *config.Config, log *logger.Logger) *v2Boot {
	boot := &v2Boot{}
	if !v2EnabledFromEnv() {
		return boot
	}
	boot.defaultTenant = v2DefaultTenantIDFromEnv()
	boot.saasMode = cfg.DeploymentMode.IsSaaS()
	if endpoint, _, err := fulllocal.OTLPTraceEndpoint(os.Getenv, fulllocal.Active()); err == nil && endpoint != "" &&
		boot.saasMode && cfg.Edition.IsSaaS() && !fulllocal.Active() {
		origin := strings.TrimSpace(os.Getenv("HOMELAB_FAILURE_TELEMETRY_CLOUD_ORIGIN"))
		if origin == "" && cfg.Edition != config.EditionPreview && !config.SecondaryChannel() {
			origin = "https://kombify.io"
		}
		telemetry, terr := failureknowledge.NewTelemetry(origin)
		if terr != nil {
			log.Warn("failure_telemetry_disabled", "reason", failureTelemetryDisabledReason(terr))
		} else {
			boot.failureTelemetry = telemetry
		}
	}

	options := []v2.Option{}
	boot.db, boot.dbRefusal = openV2DB(ctx, cfg, log)
	if boot.db != nil {
		options = append(options, v2.WithDB(boot.db))
		boot.authStore = controlplane.NewPostgresStore(boot.db.DB)
	}

	boot.cookieName = v2SessionCookieNameFromEnv()
	options = append(options, v2.WithSessionCookieName(boot.cookieName))
	configureV2Auth(ctx, cfg, log, boot, &options)
	boot.server = v2.NewServer(options...)
	return boot
}

// failureTelemetryDisabledReason is a fixed code. The underlying error is
// never logged: a parse failure must not echo key material.
func failureTelemetryDisabledReason(err error) string {
	var disabled *failureknowledge.Disabled
	if errors.As(err, &disabled) {
		switch disabled.Reason {
		case failureknowledge.ReasonMissingEd25519SigningKey,
			failureknowledge.ReasonInvalidEd25519SigningKey,
			failureknowledge.ReasonInvalidOrigin:
			return disabled.Reason
		}
	}
	return "disabled"
}

func openV2DB(ctx context.Context, cfg *config.Config, log *logger.Logger) (*db.DB, error) {
	if !hostedRuntime(cfg) {
		if err := checkNativeServingCustody(); err != nil {
			log.Error("v2_db_runtime_role_refused", "error", err)
			return nil, err
		}
	}
	dbCfg, err := db.ConfigFromEnv()
	if err != nil {
		log.Error("v2_db_config_invalid", "error", err)
		return nil, err
	}
	if dbCfg.Backend != db.StoreBackendPostgres {
		return nil, nil
	}
	// Hosted runtimes never run DDL and serve only through a bounded
	// application login (D-2026-10-22-02), in production and in the
	// non-production instance alike (D-2026-10-22-04).
	posture := db.RuntimeRoleLocalOwner
	if err := db.VerifyHostedRuntimeMigrationMode(); err != nil {
		log.Error("v2_db_runtime_role_refused", "error", err)
		return nil, err
	}
	if hostedRuntime(cfg) {
		posture = db.RuntimeRoleHosted
		dbCfg = db.ApplyHostedApplicationPoolLimits(dbCfg)
	}
	opened, err := db.Open(dbCfg)
	if err != nil {
		log.Error("v2_db_open_failed", "error", err)
		return nil, err
	}
	if err := db.VerifyRuntimeRolePosture(ctx, opened.DB, posture); err != nil {
		log.Error("v2_db_runtime_role_refused", "error", err)
		_ = opened.Close()
		return nil, err
	}
	if err := opened.Migrate(ctx); err != nil {
		log.Error("v2_db_migrate_failed", "error", err)
		_ = opened.Close()
		return nil, err
	}
	log.Info("v2_db_ready", "backend", string(opened.Backend()))
	return opened, nil
}

// hostedRuntime is every hosted Homelab: the SaaS deployment, its Preview
// and Early Access release channels and any non-production deployment on
// kombify-stg-pg.
func hostedRuntime(cfg *config.Config) bool {
	return config.SecondaryChannel() || (cfg != nil && cfg.DeploymentMode.IsSaaS())
}

func ensureDefaultControlPlaneTenant(ctx context.Context, cfg *config.Config, boot *v2Boot) error {
	const (
		selfHostedTenantKind = "self_hosted"
		saasTenantKind       = "saas"
		activeStatus         = "active"
	)
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return fmt.Errorf("control-plane database is required")
	}
	tenantID := strings.TrimSpace(boot.defaultTenant)
	if tenantID == "" {
		tenantID = v2DefaultTenantIDFromEnv()
		boot.defaultTenant = tenantID
	}
	tenantKind := selfHostedTenantKind
	if cfg != nil && cfg.DeploymentMode.IsSaaS() {
		tenantKind = saasTenantKind
	}
	if !config.RunsSharedWork() {
		if cfg != nil && cfg.DeploymentMode.IsSaaS() {
			// Hosted secondary HTTP resolves each verified identity's tenant
			// at login/request time. An unrelated global default row is not
			// an admission prerequisite, and this boot creates none.
			return nil
		}
		_, err := controlplane.NewPostgresStore(boot.db.DB).GetTenant(ctx, tenantID)
		return err
	}
	_, err := controlplane.NewPostgresStore(boot.db.DB).EnsureTenant(ctx, controlplane.Tenant{
		ID: tenantID, DisplayName: tenantID, Kind: tenantKind, Status: activeStatus,
	})
	return err
}

func configureV2Auth(ctx context.Context, cfg *config.Config, log *logger.Logger, boot *v2Boot, options *[]v2.Option) {
	secret := strings.TrimSpace(os.Getenv("HOMELAB_V2_SESSION_SECRET"))
	if secret == "" {
		return
	}
	sessionCfg := sessionpolicy.BrowserSessionConfig(
		v2SessionAudienceFromEnv(),
		[]byte(secret),
	)
	mgr, err := session.NewManager(sessionCfg)
	if err != nil {
		log.Error("v2_session_manager_invalid", "error", err)
		return
	}

	boot.session = mgr
	*options = append(*options, v2.WithSession(mgr))
	browserSessions, err := sessionpolicy.NewBrowser(sessionCfg, mgr, boot.cookieName, cfg.IsProduction())
	if err != nil {
		log.Error("v2_browser_session_policy_invalid", "error", err)
		return
	}
	if boot.saasMode {
		browserSessions.SetHomeTenant(personTenantID)
	}
	boot.browserSessions = browserSessions

	registry, source, err := v2AuthRegistry(ctx, boot.db)
	if err != nil {
		log.Error("v2_auth_provider_invalid", "error", err)
		return
	}
	registry, enabled := gatedV2Registry(cfg, log, registry)
	if !enabled || registry == nil || registry.Len() == 0 {
		return
	}

	boot.registry = registry
	defaultProviderID := v2DefaultProviderID(registry)
	sharedRegistry, err := registry.ToOIDCClientRegistry()
	if err != nil {
		log.Error("v2_auth_provider_registry_invalid", "error", err)
		return
	}
	var authStore controlplane.AuthStore
	if boot.db != nil && boot.db.DB != nil {
		authStore = controlplane.NewPostgresStore(boot.db.DB)
	}
	boot.authStore = authStore
	// SaaS logins resolve the tenant the Gateway signs for the same identity,
	// so standalone sessions land on the same tenant as Gateway requests
	// (one-truth rule). Self-hosted keeps the requested/default tenant flow.
	var tenantResolver commonauthflow.TenantResolver
	if boot.saasMode {
		tenantResolver = v2CloudTenantResolver(boot.defaultTenant)
	}
	userUpsert := v2CloudUserUpsert(authStore, boot.saasMode, boot.defaultTenant, newAdministrationEntitlements())
	// The store of the sign-in's own Gateway API tokens (device_enroll.go): nil
	// unless this deployment asks for that audience (HOMELAB_V2_AUTH_API_AUDIENCE).
	gatewayIssuer := ""
	if provider, providerErr := sharedRegistry.Get(defaultProviderID); providerErr == nil {
		gatewayIssuer = strings.TrimSpace(provider.Issuer())
	}
	gatewayTokens := newInteractiveGatewayTokens(gatewayIssuer, &http.Client{Timeout: deviceExchangeTimeout})
	authFlow, err := commonauthflow.NewService(commonauthflow.Config{
		PublicBaseURL:       config.PublicOriginFromEnv(),
		Providers:           sharedRegistry,
		Sessions:            mgr,
		StateSecret:         []byte(secret),
		DefaultProviderID:   defaultProviderID,
		DefaultTenantID:     boot.defaultTenant,
		DefaultReturnTo:     "/dashboard",
		LoginErrorPath:      "/login",
		CallbackPath:        config.CanonicalAuthCallbackPath,
		SessionCookieName:   boot.cookieName,
		SessionCookieSecure: cfg.IsProduction(),
		TenantResolver:      tenantResolver,
		UserUpsert:          userUpsert,
		// The sign-in's own Gateway API token, kept only while it carries the fresh
		// interactive authentication a device enrollment needs (device_enroll.go,
		// v2 §4). Nil unless this deployment asks for that audience.
		Exchanger: newRotatingOIDCCodeExchanger(nil, v2FirstEnv(homelabAuthCloudClientSecretNext)).
			withGatewayTokens(gatewayTokens),
	})
	if err != nil {
		log.Error("v2_auth_flow_invalid", "error", err)
		return
	}
	nativeLogin, nativeAttempts := newNativeLoginHandlers(boot, config.PublicOriginFromEnv(), gatewayTokens)
	var deviceSignInHandler, deviceGatewayTokenHandler, deviceEnrollHandler, homeNodePairingHandler http.Handler
	if provider, providerErr := sharedRegistry.Get(defaultProviderID); providerErr == nil {
		deviceSignInHandler = newDeviceSignInHandler(boot, provider, tenantResolver, userUpsert,
			config.PublicOriginFromEnv(), cfg.IsProduction())
		deviceGatewayTokenHandler = newDeviceGatewayTokenHandler(boot, provider, config.PublicOriginFromEnv())
		deviceEnrollHandler = newDeviceEnrollHandler(boot, provider, config.PublicOriginFromEnv(), gatewayTokens)
		homeNodePairingHandler = newHomeNodePairingHandler(boot, provider, config.PublicOriginFromEnv())
	}
	var refuseSilent func(*http.Request, string) (string, bool)
	if nativeAttempts != nil {
		refuseSilent = nativeAttempts.refuse
	}
	*options = append(*options, v2.WithAuthHandlers(v2.AuthHandlers{
		Providers: authFlow.ProvidersHandler(),
		Login: v2AuthBindLoginState(
			v2AuthForwardLoginPrompt(
				v2AuthPublicOriginHandler(authFlow.LoginHandler(), config.PublicOriginFromEnv()),
				config.CanonicalAuthCallbackPath, cfg.IsProduction(),
			),
			config.CanonicalAuthCallbackPath, cfg.IsProduction(),
		),
		Callback: v2AuthSilentRefusal(
			gatewayTokens.captureLogin(boot.browserSessions.WrapLogin(v2AuthRequireLoginStateBinding(
				v2AuthPublicOriginHandler(authFlow.CallbackHandler(), config.PublicOriginFromEnv()),
				config.CanonicalAuthCallbackPath, "/login", cfg.IsProduction(),
			)), boot.browserSessions, boot.cookieName),
			config.CanonicalAuthCallbackPath, cfg.IsProduction(), refuseSilent,
		),
		Logout:             boot.browserSessions.WrapLogin(authFlow.LogoutHandler()),
		NativeStart:        nativeLogin.NativeStart,
		NativeHandoff:      nativeLogin.NativeHandoff,
		NativeRedeem:       nativeLogin.NativeRedeem,
		DeviceSignIn:       deviceSignInHandler,
		DeviceGatewayToken: deviceGatewayTokenHandler,
		DeviceEnroll:       deviceEnrollHandler,
		HomeNodePairing:    homeNodePairingHandler,
	}))
	log.Info("v2_auth_enabled", "providers", registry.Len(), "source", source, "default_provider", defaultProviderID, "default_tenant", boot.defaultTenant)
}

func v2AuthPublicOriginHandler(next http.Handler, publicOrigin string) http.Handler {
	if next == nil {
		return nil
	}
	origin := config.SanitizeOrigin(v2AuthPublicOrigin(publicOrigin))
	if origin == "" {
		return next
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isRenderPreviewAuthHost(r) {
			next.ServeHTTP(w, r)
			return
		}
		req := r.Clone(r.Context())
		req.Host = parsed.Host
		req.URL.Scheme = parsed.Scheme
		req.URL.Host = parsed.Host
		req.Header = r.Header.Clone()
		req.Header.Set("X-Forwarded-Proto", parsed.Scheme)
		req.Header.Set("X-Forwarded-Host", parsed.Host)
		next.ServeHTTP(w, req)
	})
}

func v2AuthPublicOrigin(publicOrigin string) string {
	if origin := renderPreviewPublicOriginFromEnv(); origin != "" {
		return origin
	}
	return publicOrigin
}

func renderPreviewPublicOriginFromEnv() string {
	edition := strings.ToLower(strings.TrimSpace(v2FirstEnv("KOMBIFY_EDITION", "PUBLIC_KOMBIFY_EDITION")))
	if edition != string(config.EditionPreview) {
		return ""
	}
	for _, key := range []string{
		"RENDER_EXTERNAL_URL",
		"RENDER_PREVIEW_ORIGIN",
		"RENDER_PREVIEW_URL",
		"HOMELAB_RENDER_PREVIEW_ORIGIN",
		"HOMELAB_RENDER_PREVIEW_URL",
	} {
		origin := config.SanitizeOrigin(os.Getenv(key))
		if isRenderPreviewOrigin(origin) {
			return origin
		}
	}
	return ""
}

func isRenderPreviewAuthHost(r *http.Request) bool {
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	return isRenderPreviewHost(host)
}

func isRenderPreviewOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return isRenderPreviewHost(parsed.Host)
}

func isRenderPreviewHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(host, ":"); i > -1 {
		host = host[:i]
	}
	return strings.Contains(host, "-pr-") && strings.HasSuffix(host, ".onrender.com")
}

func v2DefaultTenantIDFromEnv() string {
	defaultTenantID := v2FirstEnv("HOMELAB_V2_DEFAULT_TENANT_ID", "HOMELAB_AUTH_CLOUD_PROJECT_ID")
	if defaultTenantID == "" {
		return "default"
	}
	return defaultTenantID
}

func gatedV2Registry(cfg *config.Config, log *logger.Logger, registry *providers.Registry) (*providers.Registry, bool) {
	registry, gateResult := applySelfHostedCloudLoginGate(cfg.DeploymentMode, registry)
	if !gateResult.Enabled {
		log.Info("v2_auth_cloud_login_disabled", "reason", gateResult.Reason)
		return nil, false
	}
	return registry, true
}

func bootTunnelResolver(cfg *config.Config, log *logger.Logger) *tunnel.RegistryURLResolver {
	tunnelCfg := tunnel.DefaultConfig()
	tunnelCfg.OperatorAddress = cfg.DeploymentMode.IsSelfHosted() && !cfg.IsLocal()
	if customURL := os.Getenv("HOMELAB_REGISTRY_URL"); customURL != "" {
		tunnelCfg.Mode = tunnel.NetworkModeCustom
		tunnelCfg.CustomURL = customURL
	} else if mode := os.Getenv("HOMELAB_NETWORK_MODE"); mode != "" {
		tunnelCfg.Mode = tunnel.NetworkMode(mode)
	}
	return tunnel.NewRegistryURLResolver(tunnelCfg, log)
}

func bootAgentGRPC(cfg *config.Config, boot *v2Boot, log *logger.Logger) (*grpcBoot, error) {
	state := &grpcBoot{addr: v2FirstEnv("HOMELAB_GRPC_ADDR")}
	if state.addr == "" {
		state.addr = ":5263"
	}
	certFile := os.Getenv("HOMELAB_TLS_CERT")
	keyFile := os.Getenv("HOMELAB_TLS_KEY")
	caFile := os.Getenv("HOMELAB_TLS_CA")

	// When no operator-supplied TLS files are set, try the self-managed agent
	// CA: production activates only with a deployment-supplied persistent CA; dev
	// opts in via HOMELAB_AGENT_CA_SELF_MANAGED. This turns kombify Guard
	// mTLS on without hand-provisioned certificates.
	var selfManagedCM *auth.CertManager
	if certFile == "" && keyFile == "" && caFile == "" {
		cm, enabled, caErr := agentCAFromEnv(cfg, homelabPBDataDirFromEnv())
		if caErr != nil {
			return state, fmt.Errorf("agent self-managed CA: %w", caErr)
		}
		if enabled {
			commonName, sans := grpcServerCommonNameAndSANs()
			tlsDir := filepath.Join(homelabPBDataDirFromEnv(), "agent-grpc-tls")
			cf, kf, af, wErr := writeSelfManagedServerTLS(cm, commonName, sans, tlsDir)
			if wErr != nil {
				return state, fmt.Errorf("agent self-managed TLS: %w", wErr)
			}
			certFile, keyFile, caFile = cf, kf, af
			selfManagedCM = cm
			log.Info("agent_grpc_self_managed_ca",
				"message", "agent gRPC using self-managed CA",
				"server_cn", commonName,
				"sans", strings.Join(sans, ","),
			)
		}
	}

	if err := agentMTLSConfigOK(cfg, certFile, keyFile, caFile); err != nil {
		return state, err
	}
	if !shouldStartAgentGRPC(cfg, certFile, keyFile, caFile) {
		log.Warn("agent_grpc_disabled_mtls_missing",
			"message", "agent gRPC disabled in production because no mTLS certificates are configured (set HOMELAB_TLS_* files or the self-managed CA via HOMELAB_AGENT_CA_CERT/KEY)",
			"required_env", "HOMELAB_TLS_CERT, HOMELAB_TLS_KEY, HOMELAB_TLS_CA or HOMELAB_AGENT_CA_CERT, HOMELAB_AGENT_CA_KEY",
		)
		return state, nil
	}

	requireMTLS := shouldRequireAgentMTLS(cfg, certFile, keyFile, caFile)
	grpcSrv, err := grpcserver.New(grpcserver.Config{
		ListenAddr:            state.addr,
		CertFile:              certFile,
		KeyFile:               keyFile,
		CAFile:                caFile,
		RequireMTLS:           requireMTLS,
		QueueMaxSize:          cfg.Server.GRPCQueueMaxSize,
		QueueOverflowStrategy: cfg.Server.GRPCQueueOverflowStrategy,
		QueueWarningThreshold: cfg.Server.GRPCQueueWarningThreshold,
		RuntimeLogPath:        cfg.Server.RuntimeLogPath,
		RuntimeLogMaxEntries:  cfg.Server.RuntimeLogMaxEntries,
		RequestContext:        boot.systemContext,
	}, log)
	if err != nil {
		if requireMTLS {
			return state, fmt.Errorf("create gRPC server with required mTLS: %w", err)
		}
		fmt.Printf("⚠️  gRPC server creation failed: %v (agents will not be able to connect)\n", err)
		return state, nil
	}
	state.server = grpcSrv
	if selfManagedCM != nil {
		// Wire the CA so Register enforces revocation and cert validation
		// against the self-managed CA.
		grpcSrv.SetCertManager(selfManagedCM)
	}
	enrollmentStoreWired := wireAgentEnrollmentStore(grpcSrv, boot, log)
	state.identityIssuer = editionAgentIdentityIssuer(cfg.Edition, grpcSrv, selfManagedCM, enrollmentStoreWired)
	if state.identityIssuer == nil && selfManagedCM != nil && cfg.Edition != config.EditionSelfHostOSS {
		log.Warn("agent_grpc_identity_issuance_disabled_hosted", "edition", string(cfg.Edition))
	}
	return state, nil
}

func wireAgentEnrollmentStore(grpcSrv *grpcserver.Server, boot *v2Boot, log *logger.Logger) bool {
	if grpcSrv == nil || boot == nil || boot.db == nil {
		return false
	}
	grpcSrv.SetEnrollmentStore(grpcserver.NewPostgresAgentEnrollmentStore(boot.db))
	if boot.defaultTenant != "" {
		grpcSrv.SetDefaultTenant(boot.defaultTenant)
	}
	log.Info("agent_enrollment_store_wired", "backend", "postgres", "default_tenant", boot.defaultTenant)
	return true
}

// configuredAgentIdentityIssuer exposes the optional gRPC certificate issuer
// only when the same server has both a signing CA and its durable enrollment
// store. SaaS commonly runs the HTTPS Guard while a separately configured gRPC
// listener has transport certificates but no agent-signing CA. Passing that
// partially configured server to worker registration makes the optional mTLS
// bundle fail the otherwise valid HTTPS enrollment.
// editionAgentIdentityIssuer returns the gRPC agent identity issuer for an
// edition. Hosted Guards authenticate only through the host-key path: a gRPC
// client certificate is not bound to that key and its hub carries the older
// stackkit command class, so a copied certificate would bypass the Guard
// binding and journal (Guard finding F-14). Only a self-hosted edition issues
// one, and only with complete minting authority.
func editionAgentIdentityIssuer(
	edition config.Edition,
	grpcSrv *grpcserver.Server,
	certManager *auth.CertManager,
	enrollmentStoreWired bool,
) routes.WorkerAgentIdentityIssuer {
	if edition != config.EditionSelfHostOSS {
		return nil
	}
	return configuredAgentIdentityIssuer(grpcSrv, certManager, enrollmentStoreWired)
}

func configuredAgentIdentityIssuer(
	grpcSrv *grpcserver.Server,
	certManager *auth.CertManager,
	enrollmentStoreWired bool,
) routes.WorkerAgentIdentityIssuer {
	if grpcSrv == nil || certManager == nil || !enrollmentStoreWired {
		return nil
	}
	return grpcSrv
}

// buildRouter constructs the httpx.Router, installs the global middleware
// chain, and registers every route group. It is the PB-free replacement for the
// OnServe-bound bindRoutes/bindGlobalMiddleware path.
func buildRouter(deps routeDeps) (*httpx.Router, error) {
	inventoryPolicy, err := inventoryPolicyFromEnvironment(deps.startup.cfg.DeploymentMode)
	if err != nil {
		return nil, fmt.Errorf("initialize inventory authorization: %w", err)
	}
	router := httpx.NewRouter()
	deps.governedDecommission = &governedDecommissionBinding{}
	deps.homeRestore = composeHomeRestore(deps)
	// One discovery record serves the discovery routes and device readiness:
	// an agent's pre-enrollment SSH reaches only a device the person's own scan
	// found (platform-x21l30).
	deps.discovery = routes.NewDiscoveryHandlerForLAN(!deps.startup.cfg.DeploymentMode.IsSaaS()).WithWallet(walletSecretReferences(deps))
	if deps.agentActions, err = agentActionGate(deps.v2); err != nil {
		return nil, err
	}
	bindGlobalMiddleware(router, deps)
	deps.sharedFeatureService()
	state, err := registerVMLeaseRoutes(router, deps)
	if err != nil {
		return nil, err
	}
	metrics := registerCoreRoutes(router, deps, state.runtimeActions.LeaseManager)
	deps.workflowEngine.SetObserver(metrics)
	actionCards := registerRILRoutes(router, deps, inventoryPolicy)
	state.managedRuntimeExpansion = registerRuntimeInventoryRoutes(router, deps, state, inventoryPolicy, actionCards)
	registerNetworkRoutes(router, deps)
	registerFeatureRoutes(router, deps, state)
	registerV2Routes(router, deps)
	registerFrontendFallback(router, deps)
	return router, nil
}

func registerFrontendFallback(router *httpx.Router, deps routeDeps) {
	handler, ok := frontend.Handler(routes.ClientBootstrapJSON(deps.version, deps.startup.cfg.Edition, deps.startup.cfg.DeploymentMode))
	if !ok {
		return
	}
	deps.log.Info("embedded_frontend_registered")
	router.SetNotFound(func(e *httpx.Event) error {
		if !frontendFallbackEligible(e.Request) {
			return httpx.NotFound(e, "Not found")
		}
		handler.ServeHTTP(e.Response, e.Request)
		return nil
	})
}

func frontendFallbackEligible(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	if p == "" {
		return true
	}
	if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/_internal/") {
		return false
	}
	switch p {
	case "/api", "/metrics", "/health", "/healthz", "/livez", "/readyz", "/openapi.json", "/install.sh", "/install.ps1":
		return false
	default:
		return true
	}
}

func bindGlobalMiddleware(router *httpx.Router, deps routeDeps) {
	cfg := deps.startup.cfg
	tenantguard.Configure(cfg.DeploymentMode.IsSaaS())
	if deps.v2 != nil {
		sessionreauth.Configure(deps.v2.cookieName, cfg.IsProduction())
	}
	router.BindFunc(func(e *httpx.Event) (err error) {
		defer func() {
			if r := recover(); r != nil {
				_ = httpx.InternalError(e, "internal server error")
				err = nil
			}
		}()
		return e.Next()
	})
	router.BindFunc(middleware.SentryMiddleware)
	router.BindFunc(middleware.OTelMiddleware)
	router.BindFunc(middleware.GzipMiddleware)
	router.BindFunc(func(e *httpx.Event) error {
		middleware.ApplyRequestSecurityHeaders(e.Response.Header(), e.Request, cfg.DeploymentMode)
		return e.Next()
	})
	router.BindFunc(middleware.RequestIDMiddleware)
	bindCORS(router, cfg)
	if deps.v2 != nil && deps.v2.browserSessions != nil {
		router.BindFunc(func(e *httpx.Event) error {
			admitted := false
			deps.v2.browserSessions.DeviceSessionMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { admitted = true })).ServeHTTP(e.Response, e.Request)
			if !admitted {
				return nil
			}
			return e.Next()
		})
	}
	if hostedRuntime(cfg) && deps.v2 != nil && deps.v2.db != nil {
		router.BindFunc(middleware.EdgeIdentityMiddlewareWithReplayGuard(cfg, deps.v2.edgeReplayGuard))
	} else {
		// Native installations and isolated routers without a database.
		router.BindFunc(middleware.EdgeIdentityMiddlewareFromConfig(cfg))
	}
	router.BindFunc(runtimeSystemRouteAdmission(deps.v2))
	router.BindFunc(secondaryTransportAdmission)
	router.BindFunc(v2SessionIdentityMiddleware(deps.v2))
	router.BindFunc(testIdentityAdmission)
	router.BindFunc(func(e *httpx.Event) error {
		if cfg.DeploymentMode.IsSaaS() {
			middleware.ApplyLocalCloudFrame(e.Response.Header(), e.Request)
		}
		return e.Next()
	})
	router.BindFunc(secondaryHTTPAdmission)
	deps.secondaryExecution.HTTPInstalled()
	bindRateLimiter(router, cfg)
	bindCSRF(router, cfg)
	router.BindFunc(deps.agentActions.Middleware)
}

func v2SessionIdentityMiddleware(boot *v2Boot) func(*httpx.Event) error {
	return func(e *httpx.Event) error {
		if config.SecondaryChannel() && secondaryPublicPath(e.Request.URL.Path) {
			return e.Next()
		}
		if boot == nil || boot.session == nil || e == nil || e.Request == nil {
			return e.Next()
		}
		if id := identity.FromContext(e.Request.Context()); id != nil && id.IsAuthenticated() {
			if boot.saasMode && (operatortenant.IsReserved(id.OrgID) || isBreakglassSubject(id.UserID)) {
				return operatorDataRefusal()
			}
			// Refuse before any projection write: a signed edge tenant on the
			// other side of the test boundary never gains a row.
			if err := testidentity.Admit(id.UserID, id.OrgID); err != nil {
				return testIdentityRefusal(err)
			}
			// A hosted identity never probes a shared fallback tenant (platform-5oo7ft).
			membership, lookupErr := enrichIdentityFromMembership(e.Request.Context(), boot.authStore, id,
				hostedMembershipTenants(boot.saasMode, id.UserID, boot.defaultTenant, id.OrgID, boot.defaultTenant, sharedFallbackTenantID)...)
			if err := membershipLookupFault(id.OrgID, lookupErr); err != nil {
				return err
			}
			// Edge-signed tenants are authoritative per request: never rebind
			// them to another tenant; an unrecoverable projection failure is
			// answered with the retryable re-auth signal (a fresh login
			// re-mints the projection through v2CloudUserUpsert).
			membership, projectionErr := resolveIdentityTenantProjection(e, boot, id, membership, false)
			if projectionErr != nil {
				logger.Default().Error("tenant_identity_projection_failed", "error", projectionErr, "tenant_id", id.OrgID)
				return sessionProjectionFailure(e, id.OrgID, projectionErr)
			}
			ctx := identity.NewContext(e.Request.Context(), id)
			ctx = contextWithMembershipAuthorization(ctx, membership)
			e.Request = e.Request.WithContext(ctx)
			return e.Next()
		}
		token, ok := v2SessionTokenFromRequest(e.Request, boot.cookieName)
		if !ok {
			return e.Next()
		}
		claims, err := boot.session.Verify(token)
		if err != nil {
			// A session cookie that no longer yields a session is a session
			// that needs renewal, never a sign-in error: any 401 this request
			// earns becomes the renewal signal (AUTHENTICATION.md §6). A
			// rejected Authorization bearer keeps its ordinary 401.
			if v2SessionTokenFromCookie(e.Request) {
				e.Request = e.Request.WithContext(httpx.WithSessionRenewalReason(e.Request.Context(), httpx.SessionRenewalReasonSessionExpired))
			}
			return e.Next()
		}
		id := identityFromV2SessionClaims(claims)
		if boot.saasMode {
			// A session issued while an organization still named the tenant means
			// the person's own home, like every new sign-in.
			id.OrgID = personTenantID(id.OrgID, id.UserID)
		}
		if boot.saasMode && (operatortenant.IsReserved(id.OrgID) || isBreakglassSubject(id.UserID)) {
			if !hostedOperatorSession(claims) || !operatorSessionPath(e.Request.Method, e.Request.URL.Path) {
				return operatorDataRefusal()
			}
			// Operator authentication never reads or projects a user membership.
			boot.browserSessions.Renew(e.Response, e.Request)
			ctx := identity.NewContext(e.Request.Context(), id)
			e.Request = e.Request.WithContext(authsession.WithClaims(ctx, claims))
			return e.Next()
		}
		membership, lookupErr := enrichV2SessionIdentityFromMembership(e.Request.Context(), boot.authStore, boot.defaultTenant, boot.saasMode, claims, id)
		if errors.Is(lookupErr, errSessionProjectionStore) {
			return sessionProjectionFailure(e, id.OrgID, lookupErr)
		}
		if err := membershipLookupFault(id.OrgID, lookupErr); err != nil {
			return err
		}
		// Session claims are login-time snapshots, not per-request authority:
		// when their tenant no longer projects, the recovery ladder may rebind
		// the identity the same way a fresh login would.
		membership, err = resolveIdentityTenantProjection(e, boot, id, membership, true)
		if err != nil {
			logger.Default().Error("tenant_identity_projection_failed", "error", err, "tenant_id", id.OrgID)
			return sessionProjectionFailure(e, id.OrgID, err)
		}
		hydrateIdentityTenantFromMembership(id, membership)
		boot.browserSessions.Renew(e.Response, e.Request)
		ctx := identity.NewContext(e.Request.Context(), id)
		ctx = authsession.WithClaims(ctx, claims)
		if v2SessionTokenFromCookie(e.Request) {
			ctx = boot.browserSessions.WithSignIn(ctx, e.Request)
		}
		ctx = contextWithMembershipAuthorization(ctx, membership)
		e.Request = e.Request.WithContext(ctx)
		return e.Next()
	}
}

var errSessionProjectionStore = errors.New("session projection store unavailable")

func sessionProjectionFailure(e *httpx.Event, tenantID string, err error) error {
	if errors.Is(err, errSessionProjectionStore) {
		return sessionreauth.StoreUnavailable(e, tenantID, err)
	}
	return sessionreauth.Denial(e, tenantID, err)
}

// resolveIdentityTenantProjection is the shared middleware seam that turns a
// signed identity into a projected control-plane tenant. It hydrates the
// tenant, applies the owner fallback, projects it, and - when the initial
// projection has no eligible membership - attempts the server-side recovery
// ladder. Store faults stop recovery and preserve the session for a retry.
func resolveIdentityTenantProjection(
	e *httpx.Event,
	boot *v2Boot,
	id *identity.Identity,
	membership *controlplane.Membership,
	allowTenantRebind bool,
) (*controlplane.Membership, error) {
	hydrateIdentityTenantFromMembership(id, membership)
	applyOwnerTenantFallback(id, boot.saasMode)
	// A hosted identity bound to a shared fallback tenant is neither projected
	// nor rebound: the session ends and a fresh sign-in resolves the person's
	// own tenant (platform-5oo7ft).
	if hostedSharedTenantRefused(boot.saasMode, id.UserID, id.OrgID, boot.defaultTenant) {
		return nil, errSharedTenantRefused
	}
	projected, err := ensureIdentityTenantProjection(e.Request.Context(), boot.authStore, id, membership)
	if err == nil {
		hydrateIdentityTenantFromMembership(id, projected)
		return projected, nil
	}
	if !allowTenantRebind || errors.Is(err, errSessionProjectionStore) {
		return nil, err
	}
	failedTenant := strings.TrimSpace(id.OrgID)
	recovered, rung, recoveryErr := recoverIdentityTenantProjection(e.Request.Context(), boot, id)
	if recoveryErr != nil {
		return nil, recoveryErr
	}
	hydrateIdentityTenantFromMembership(id, recovered)
	sessionreauth.RecordRecovered(e, failedTenant, id.OrgID, rung)
	return recovered, nil
}

// recoverIdentityTenantProjection is the server-side re-projection ladder for
// a signature-valid session whose tenant projection failed (e.g. its tenant
// rows were removed by a migration or the runtime-db incident 2026-08-12).
// It never invents access: it only rebinds the identity to the canonical
// per-user owner tenant, the one a fresh login resolves.
func recoverIdentityTenantProjection(ctx context.Context, boot *v2Boot, id *identity.Identity) (*controlplane.Membership, string, error) {
	if boot == nil || id == nil || !id.IsAuthenticated() {
		return nil, "", fmt.Errorf("identity is not recoverable")
	}
	failedTenant := strings.TrimSpace(id.OrgID)
	candidate := *id
	// SaaS: owner-tenant fallback - bootstrap the user's personal tenant,
	// mirroring applyOwnerTenantFallback for tenant-less identities.
	if boot.saasMode {
		if userID := strings.TrimSpace(id.UserID); userID != "" {
			candidate.OrgID = canonicalOwnerTenantID(userID)
			if projected, err := ensureIdentityTenantProjection(ctx, boot.authStore, &candidate, nil); err == nil {
				id.OrgID = candidate.OrgID
				return projected, "owner_tenant_bootstrap", nil
			} else if errors.Is(err, errSessionProjectionStore) {
				return nil, "", err
			}
		}
	}
	return nil, "", fmt.Errorf("session tenant %q is not recoverable server-side", failedTenant)
}

// ensureIdentityTenantProjection makes the signed Edge organization a real
// Postgres tenant before any tenant-scoped runtime write occurs. Cloud login
// historically created only the shared fallback membership; copying that
// membership into the signed organization preserves its role/entitlements
// while keeping stacks, servers, leases, and services owner-isolated.
func ensureIdentityTenantProjection(ctx context.Context, store controlplane.AuthStore, id *identity.Identity, membership *controlplane.Membership) (*controlplane.Membership, error) {
	const activeStatus = "active"

	if store == nil || id == nil || !id.IsAuthenticated() {
		return membership, nil
	}
	tenantID := strings.TrimSpace(id.OrgID)
	if tenantID == "" {
		return membership, nil
	}
	if operatortenant.IsReserved(tenantID) {
		return nil, operatortenant.ErrReserved
	}
	// No path projects a test identity into a real tenant, or a real person
	// into a test tenant (D-2026-10-22-02).
	if err := testidentity.Admit(id.UserID, tenantID); err != nil {
		return nil, err
	}
	if membership == nil {
		subjectID := strings.TrimSpace(id.UserID)
		if demoguard.IsDemoUser(subjectID) && demoguard.IsDemoTenant(tenantID) {
			return bootstrapIdentityTenantProjection(ctx, store, id, tenantID, subjectID)
		}
		if isOwnerTenantID(tenantID, subjectID) {
			// Owner tenant (applyOwnerTenantFallback): materialize the user's
			// personal tenant on first contact, mirroring the demo bootstrap.
			return bootstrapIdentityTenantProjection(ctx, store, id, tenantID, subjectID)
		}
		return nil, fmt.Errorf("signed edge tenant %q has no eligible control-plane membership", tenantID)
	}
	if strings.TrimSpace(membership.TenantID) == tenantID {
		return membership, nil
	}
	if _, err := store.UpsertTenant(ctx, controlplane.Tenant{
		ID: tenantID, ExternalOrgID: tenantID, DisplayName: tenantID, Kind: "saas", Status: activeStatus,
	}); err != nil {
		return nil, fmt.Errorf("%w: upsert signed edge tenant: %w", errSessionProjectionStore, err)
	}
	projected := *membership
	projected.ID = tenantID + ":" + strings.TrimSpace(id.UserID)
	projected.TenantID = tenantID
	projected.UserID = strings.TrimSpace(id.UserID)
	projected.Status = activeStatus
	created, err := store.UpsertMembership(ctx, projected)
	if err != nil {
		return nil, fmt.Errorf("%w: project cloud membership into signed edge tenant: %w", errSessionProjectionStore, err)
	}
	return created, nil
}

// bootstrapIdentityTenantProjection materializes tenant + user + membership
// for identities whose tenant has no control-plane rows yet: the demo tenant
// and the per-user owner tenant (applyOwnerTenantFallback).
func bootstrapIdentityTenantProjection(
	ctx context.Context,
	store controlplane.AuthStore,
	id *identity.Identity,
	tenantID string,
	subjectID string,
) (*controlplane.Membership, error) {
	const activeStatus = "active"

	if _, err := store.UpsertTenant(ctx, controlplane.Tenant{
		ID: tenantID, ExternalOrgID: tenantID, DisplayName: tenantID, Kind: "saas", Status: activeStatus,
	}); err != nil {
		return nil, fmt.Errorf("%w: bootstrap tenant: %w", errSessionProjectionStore, err)
	}
	if _, err := store.UpsertUser(ctx, controlplane.User{
		ID: subjectID, PrimaryEmail: strings.TrimSpace(id.Email), Status: activeStatus,
	}); err != nil {
		return nil, fmt.Errorf("%w: bootstrap user: %w", errSessionProjectionStore, err)
	}
	membership, err := store.UpsertMembership(ctx, controlplane.Membership{
		ID:          tenantID + ":" + subjectID,
		TenantID:    tenantID,
		UserID:      subjectID,
		RoleKey:     "member",
		ProviderKey: "cloud",
		SubjectID:   subjectID,
		Status:      activeStatus,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: bootstrap membership: %w", errSessionProjectionStore, err)
	}
	return membership, nil
}

// v2SessionTokenFromCookie reports whether v2SessionTokenFromRequest took the
// token from the browser session cookie rather than an Authorization bearer.
func v2SessionTokenFromCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	parts := strings.SplitN(h, " ", 2)
	return len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == ""
}

func v2SessionTokenFromRequest(r *http.Request, cookieName string) (string, bool) {
	if r == nil {
		return "", false
	}
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		parts := strings.SplitN(h, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			if token := strings.TrimSpace(parts[1]); token != "" {
				return token, true
			}
		}
	}
	if strings.TrimSpace(cookieName) == "" {
		cookieName = v2SessionCookieNameFromEnv()
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	token := strings.TrimSpace(cookie.Value)
	return token, token != ""
}

func identityFromV2SessionClaims(claims *authsession.Claims) *identity.Identity {
	if claims == nil {
		return &identity.Identity{}
	}
	var roles []string
	for _, role := range strings.Split(claims.Role, ",") {
		if role = strings.TrimSpace(role); role != "" {
			roles = append(roles, role)
		}
	}
	return &identity.Identity{
		UserID: v2SessionOwnerID(claims),
		OrgID:  v2SessionTenantID(claims),
		Email:  strings.TrimSpace(claims.Email),
		Roles:  roles,
	}
}

func enrichV2SessionIdentityFromMembership(ctx context.Context, store controlplane.AuthStore, defaultTenant string, saasMode bool, claims *authsession.Claims, id *identity.Identity) (*controlplane.Membership, error) {
	if claims == nil {
		return nil, nil
	}
	claimedTenant, claimedOrg := claims.TenantID, claims.OrgID
	if saasMode {
		// An older session's organization membership is no source for the
		// person's own home: its role is not carried over.
		claimedTenant, claimedOrg = personTenantID(claimedTenant, id.UserID), personTenantID(claimedOrg, id.UserID)
	}
	// A hosted session never probes a shared fallback tenant; one whose own
	// tenant is shared finds no membership and is refused at projection, so
	// the person signs in again (platform-5oo7ft).
	return enrichIdentityFromMembership(ctx, store, id, hostedMembershipTenants(saasMode, id.UserID, defaultTenant,
		id.OrgID, claimedTenant, claimedOrg, defaultTenant, sharedFallbackTenantID)...)
}

// Preserve the established membership semantics for stable and preview:
// blank status is active, otherwise compare active case-insensitively.
func activeMembership(membership *controlplane.Membership) bool {
	if membership == nil {
		return false
	}
	status := strings.TrimSpace(membership.Status)
	return status == "" || strings.EqualFold(status, "active")
}

// membershipLookupFault refuses a membership read that stopped because the
// caller left, the deadline fired, or the store failed. That result is not a
// missing membership: it must not clear the session or ask for reprojection,
// and it must not continue as an authenticated request. It names the service
// fault with 503, never a sign-in matter (workspace AUTHENTICATION.md §6).
func membershipLookupFault(tenantID string, err error) error {
	if err == nil {
		return nil
	}
	logger.Default().Warn("membership_lookup_failed", "error", err, "tenant_id", tenantID)
	return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Membership lookup did not finish", nil)
}

func enrichIdentityFromMembership(ctx context.Context, store controlplane.AuthStore, id *identity.Identity, tenantIDs ...string) (*controlplane.Membership, error) {
	if store == nil || id == nil || !id.IsAuthenticated() || strings.TrimSpace(id.UserID) == "" {
		return nil, nil
	}
	tenantIDs = uniqueNonEmptyStrings(tenantIDs...)
	if len(tenantIDs) == 0 {
		return nil, nil
	}
	// A Gateway context token is bound by the database to one subject and org.
	// After that tenant has no membership, probing legacy/default tenants would
	// turn their expected absence into ErrContextMismatch and reject every
	// request from a signed-in owner whose personal membership is not projected
	// yet. The owner-tenant projection below remains the recovery path.
	if tenantdb.ContextTokenFromContext(ctx) != "" {
		tenantIDs = tenantIDs[:1]
	}
	for _, tenantID := range tenantIDs {
		membership, err := store.GetMembership(ctx, tenantID, id.UserID)
		// Absence is an answer; a store fault is not. Falling through to a nil
		// membership would make the session middleware clear the cookie of a
		// signed-in person over a database hiccup.
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return nil, err
		}
		if membership == nil || !activeMembership(membership) {
			continue
		}
		appendMembershipRole(id, membership)
		return membership, nil
	}
	return nil, nil
}

// applyOwnerTenantFallback resolves a SaaS identity without any tenant scope
// onto its own subject (owner tenant). This is the deterministic last rung
// shared by the gateway and browser-session paths: a user without an
// organization claim and without any control-plane membership resolves the
// SAME tenant on every surface (one-truth rule) instead of silently seeing
// the legacy path, the shared default tenant, or a fail-closed denial.
func applyOwnerTenantFallback(id *identity.Identity, saasMode bool) {
	if !saasMode || id == nil || !id.IsAuthenticated() {
		return
	}
	if strings.TrimSpace(id.OrgID) != "" {
		return
	}
	if userID := strings.TrimSpace(id.UserID); userID != "" {
		id.OrgID = canonicalOwnerTenantID(userID)
	}
}

func hydrateIdentityTenantFromMembership(id *identity.Identity, membership *controlplane.Membership) {
	if id == nil || membership == nil {
		return
	}
	if strings.TrimSpace(id.OrgID) != "" {
		return
	}
	if tenantID := strings.TrimSpace(membership.TenantID); tenantID != "" {
		id.OrgID = tenantID
	}
}

// appendMembershipRole is the one place a stored membership role enters the
// identity. A membership that came from kombify Cloud sign-in never contributes
// a role, whatever its stored role_key says: a kombify platform role must not
// count as owner or administrator, and rows written before Cloud sign-in
// stopped storing it may still carry one. Only the local owner membership of a
// self-hosted installation (provider "local") brings its role.
func appendMembershipRole(id *identity.Identity, membership *controlplane.Membership) {
	if membership == nil || strings.EqualFold(strings.TrimSpace(membership.ProviderKey), "cloud") {
		return
	}
	appendIdentityRole(id, membership.RoleKey)
}

func appendIdentityRole(id *identity.Identity, role string) {
	if id == nil {
		return
	}
	role = strings.TrimSpace(role)
	if role == "" {
		return
	}
	for _, existing := range id.Roles {
		if strings.EqualFold(strings.TrimSpace(existing), role) {
			return
		}
	}
	id.Roles = append(id.Roles, role)
}

func uniqueNonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, value)
	}
	return out
}

// v2SessionOwnerID returns the canonical control-plane user id carried by the
// session subject. The OIDC subject is used directly as the user id (see
// v2CloudUserUpsert).
func v2SessionOwnerID(claims *authsession.Claims) string {
	if claims == nil {
		return ""
	}
	return strings.TrimSpace(claims.Subject)
}

func v2SessionTenantID(claims *authsession.Claims) string {
	if claims == nil {
		return ""
	}
	if subject := v2SessionOwnerID(claims); subject != "" && demoguard.IsDemoUser(subject) {
		if tenantID := demoguard.DemoTenantID(); tenantID != "" {
			return tenantID
		}
	}
	orgID := strings.TrimSpace(claims.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(claims.TenantID)
	}
	return orgID
}

// v2CloudUserUpsert persists the authenticated cloud identity into the Postgres
// control plane (techstack_users + techstack_memberships) at login time,
// replacing the retired PocketBase users/user_links collections. The OIDC
// subject is the canonical user id; the membership carries the provider link
// (provider_key=cloud, subject_id=<oidc subject>). Auth is now a single
// Postgres-backed authority. The membership lands only under the tenant
// resolved by the login-time TenantResolver; cloud identities never gain a
// second membership in a shared fallback tenant.
func v2CloudUserUpsert(authStore controlplane.AuthStore, saasMode bool, configuredDefault string, entitlements cloudEntitlementReader) commonauthflow.UserUpsert {
	if authStore == nil {
		return nil
	}
	return func(ctx context.Context, claims *oidcclient.Claims, resolvedTenant string, _ string) error {
		if claims == nil {
			return fmt.Errorf("cloud user claims are required")
		}
		subject := strings.TrimSpace(claims.Subject)
		if subject == "" {
			return fmt.Errorf("cloud user subject is required")
		}
		email := strings.TrimSpace(claims.Email)
		if email == "" {
			return fmt.Errorf("cloud user email is required")
		}
		tenantID := strings.TrimSpace(resolvedTenant)
		if tenantID == "" {
			return fmt.Errorf("resolved cloud tenant is required")
		}
		if operatortenant.IsReserved(tenantID) {
			return operatortenant.ErrReserved
		}
		// A shared fallback tenant ("default" or the configured default) is never
		// a hosted person's home: a membership there lets every member read every
		// other member's Homelab objects (platform-5oo7ft). Only test and demo
		// identities may still land in it.
		if hostedSharedTenantRefused(saasMode, subject, tenantID, configuredDefault) {
			return errSharedTenantRefused
		}
		const activeStatus = "active"
		tenantRecord := controlplane.Tenant{ID: tenantID}
		if saasMode {
			tenantRecord = controlplane.Tenant{
				ID: tenantID, DisplayName: tenantID, Kind: "saas", Status: activeStatus,
			}
			if strings.HasPrefix(tenantID, orgTenantPrefix) {
				tenantRecord.ExternalOrgID = tenantID
			}
		}
		if _, err := authStore.UpsertTenant(ctx, tenantRecord); err != nil {
			return fmt.Errorf("upsert tenant: %w", err)
		}
		if _, err := authStore.UpsertUser(ctx, controlplane.User{
			ID:           subject,
			PrimaryEmail: email,
			DisplayName:  strings.TrimSpace(claims.Name),
			Metadata:     map[string]any{"email_verified": claims.Raw["email_verified"] == true},
		}); err != nil {
			return fmt.Errorf("upsert cloud user: %w", err)
		}
		// A kombify platform role is no membership role: every Cloud sign-in is a
		// plain member of its tenant and the role claim is not stored.
		membershipMetadata := map[string]any{}
		// The membership fallback grants come from Administration's committed projection, never from
		// a token claim. An unreadable projection persists none (fail closed); the next login retries.
		if saasMode && entitlements != nil {
			granted, err := entitlements.Current(ctx, subject, tenantID)
			switch {
			case err != nil:
				slog.Warn("cloud_membership_entitlements_unavailable", "error", err)
			case len(granted) > 0:
				membershipMetadata["entitlements"] = granted
			}
		}
		if _, err := authStore.UpsertMembership(ctx, controlplane.Membership{
			ID:          tenantID + ":" + subject,
			TenantID:    tenantID,
			UserID:      subject,
			RoleKey:     "member",
			ProviderKey: "cloud",
			SubjectID:   subject,
			Metadata:    membershipMetadata,
		}); err != nil {
			return fmt.Errorf("upsert cloud membership: %w", err)
		}
		return nil
	}
}

// contextWithMembershipAuthorization retains server-owned membership grants
// for Inventory authorization. Membership metadata is never a flag decision.
func contextWithMembershipAuthorization(ctx context.Context, membership *controlplane.Membership) context.Context {
	if ctx == nil || membership == nil {
		return ctx
	}
	entitlements := stringSliceFromAny(membership.Metadata["entitlements"])
	if len(entitlements) == 0 {
		return ctx
	}
	// Membership grants are persisted, not Edge-signed: they go into their
	// own bucket so provider-mutating consumers (capacity policy, job authority
	// snapshots) keep failing closed without a verified v2 envelope, while
	// Inventory reads may accept the fallback explicitly.
	if _, ok := middleware.MembershipEntitlementsFromContext(ctx); !ok {
		ctx = middleware.WithMembershipEntitlements(ctx, entitlements...)
	}
	return ctx
}

func stringSliceFromAny(value any) []string {
	switch v := value.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out
	default:
		return nil
	}
}

func bindCSRF(router *httpx.Router, cfg *config.Config) {
	csrfCfg := middleware.DefaultCSRFConfig()
	csrfCfg.Secure = cfg.IsProduction()
	csrfCfg.IgnorePaths = append(csrfCfg.IgnorePaths,
		"/api/v1/health/live",
		"/api/v1/health/ready",
		"/api/v1/health/startup",
		"/api/v1/openapi.yaml",
		localDeviceSessionPath,
		localDeviceChallengePath,
		localDeviceProofPath,
		// The one-click Home Node pairing carries the session cookies, but a
		// cross-site page cannot forge it: it refuses a foreign Origin and needs
		// a JSON body and a DPoP header, which no cross-origin request sends
		// without a preflight this server's CORS policy refuses.
		trust.HomeNodePairingPath,
		// The desktop client's Gateway API token, for the same reasons.
		deviceGatewayTokenPath,
		"/live",
		"/ready",
		"/startup",
	)
	csrfCfg.IgnorePrefixes = append(csrfCfg.IgnorePrefixes,
		"/api/v1/agent/",
		"/api/v1/internal/",
	)
	csrf := middleware.NewCSRFMiddleware(csrfCfg)
	router.BindFunc(csrf.HTTPXMiddleware())
	router.GET("/api/v1/csrf", func(e *httpx.Event) error {
		middleware.CSRFTokenEndpoint(csrfCfg.Secure)(e.Response, e.Request)
		return nil
	})
}

func bindCORS(router *httpx.Router, cfg *config.Config) {
	corsOrigins, corsWarnings := cfg.ValidateCORSOrigins()
	for _, warning := range corsWarnings {
		fmt.Printf("⚠️  CORS: %s\n", warning)
	}
	// local is prod-hard for CORS: only explicitly configured origins, no
	// dev-default merge.
	if !cfg.IsProduction() && !cfg.IsLocal() {
		corsOrigins = mergeCORSOrigins(config.DefaultCORSOrigins(), corsOrigins)
	}
	router.BindFunc(httpx.CORS(httpx.CORSConfig{
		AllowOrigins:     corsOrigins,
		AllowMethods:     []string{"GET", "HEAD", "PUT", "PATCH", "POST", "DELETE"},
		AllowHeaders:     []string{"Accept", "Accept-Language", "Content-Type", "Authorization", "X-CSRF-Token", "X-SSH-Fingerprint", localDeviceSessionHeader, localDeviceProofHeader},
		AllowCredentials: !hasWildcardOrigin(corsOrigins),
		ExposeHeaders:    []string{"X-CSRF-Token", "X-Request-ID", "X-Correlation-ID", "X-Trace-ID", httpx.SessionRenewalHeader},
		MaxAge:           600,
	}))
}

func mergeCORSOrigins(groups ...[]string) []string {
	out := make([]string, 0)
	for _, group := range groups {
		for _, origin := range group {
			if normalized, ok := normalizeCORSOrigin(origin); ok && !containsOrigin(out, normalized) {
				out = append(out, normalized)
			}
		}
	}
	return out
}

// normalizeCORSOrigin trims and sanitizes a single CORS origin. The wildcard
// "*" is preserved verbatim; any other value is run through SanitizeOrigin.
// The bool is false when the origin is empty or fails sanitization.
func normalizeCORSOrigin(origin string) (string, bool) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return "", false
	}
	if origin == "*" {
		return origin, true
	}
	origin = config.SanitizeOrigin(origin)
	if origin == "" {
		return "", false
	}
	return origin, true
}

func containsOrigin(origins []string, candidate string) bool {
	for _, origin := range origins {
		if origin == candidate {
			return true
		}
	}
	return false
}

func hasWildcardOrigin(origins []string) bool {
	for _, origin := range origins {
		if strings.TrimSpace(origin) == "*" {
			return true
		}
	}
	return false
}

func bindRateLimiter(router *httpx.Router, cfg *config.Config) {
	// Each replica runs its own token bucket; divide the configured aggregate
	// budget so scaling out does not multiply the effective allowance.
	replicas := 1
	if cfg != nil && cfg.Server.Replicas > 1 {
		replicas = cfg.Server.Replicas
	}
	mutationRate, mutationBurst := middleware.ReplicaBudget(cfg.Server.RateLimitRPS, cfg.Server.RateLimitBurst, replicas)
	mutationLimiter := middleware.NewRateLimiter(mutationRate, mutationBurst)
	readRate := max(cfg.Server.RateLimitRPS*4, 40)
	readBurst := max(cfg.Server.RateLimitBurst*4, 80)
	readRate, readBurst = middleware.ReplicaBudget(readRate, readBurst, replicas)
	readLimiter := middleware.NewRateLimiter(readRate, readBurst)
	// A service bucket that names no principal carries every user that service
	// acts for (Cloud, the Gateway): it is sized for platform load, ten times a
	// person's budget, so one busy hour of the platform never reads as abuse.
	serviceMutationRate, serviceMutationBurst := middleware.ReplicaBudget(max(cfg.Server.RateLimitRPS*10, 100), max(cfg.Server.RateLimitBurst*10, 200), replicas)
	serviceMutationLimiter := middleware.NewRateLimiter(serviceMutationRate, serviceMutationBurst)
	serviceReadRate, serviceReadBurst := middleware.ReplicaBudget(max(cfg.Server.RateLimitRPS*40, 400), max(cfg.Server.RateLimitBurst*40, 800), replicas)
	serviceReadLimiter := middleware.NewRateLimiter(serviceReadRate, serviceReadBurst)
	// A Guard fetches one Guard release as a few dozen slices as fast as its
	// line allows, so they stay out of the general budget, which the page beside
	// it needs. The handler bounds the requests and the bytes of each signed-in
	// server. Here nobody has signed in yet: this only stops a flood, and holds
	// many servers behind one address.
	artifactRate, artifactBurst := middleware.ReplicaBudget(agentArtifactFloodRPS, agentArtifactFloodBurst, replicas)
	artifactLimiter := middleware.NewRateLimiter(artifactRate, artifactBurst)
	portalRate := cfg.Server.RateLimitRPS
	if portalRate < 2 {
		portalRate = 2
	}
	portalBurst := cfg.Server.RateLimitBurst
	if portalBurst < 8 {
		portalBurst = 8
	}
	portalRate, portalBurst = middleware.ReplicaBudget(portalRate, portalBurst, replicas)
	portalExchangeLimiter := middleware.NewRateLimiter(portalRate, portalBurst)
	router.BindFunc(func(e *httpx.Event) error {
		if portalExchangeRequest(e.Request) {
			if !portalExchangeLimiter.Allow(middleware.RequestRateLimitKey(e.Request)) {
				e.Response.Header().Set("Retry-After", "1")
				return httpx.Error(e, 429, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
			}
			return e.Next()
		}
		if rateLimitBypassEligible(e.Request) {
			return e.Next()
		}
		if agentArtifactRequest(e.Request) {
			if !artifactLimiter.Allow(middleware.RequestRateLimitKey(e.Request)) {
				e.Response.Header().Set("Retry-After", "1")
				return httpx.Error(e, 429, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
			}
			return e.Next()
		}
		key := middleware.RequestRateLimitKey(e.Request)
		shared := middleware.IsSharedServiceRateLimitKey(key)
		limiter := mutationLimiter
		if shared {
			limiter = serviceMutationLimiter
		}
		if e.Request.Method == http.MethodGet || e.Request.Method == http.MethodHead {
			// Dashboard projections intentionally fan out across owner-scoped stacks,
			// servers, services, and operations. Keep those reads rate-limited, but do
			// not let a valid page refresh consume the stricter mutation budget.
			limiter = readLimiter
			if shared {
				limiter = serviceReadLimiter
			}
		}
		if !limiter.Allow(key) {
			e.Response.Header().Set("Retry-After", "1")
			return httpx.Error(e, 429, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
		}
		return e.Next()
	})
}

func rateLimitBypassEligible(r *http.Request) bool {
	if frontendFallbackEligible(r) {
		return true
	}
	if r == nil {
		return false
	}
	// The embedded portal exchange verifies a short-lived, signed kombify Cloud
	// token in its handler. It must not share the anonymous page-bootstrap
	// bucket: a normal iframe loads enough state in parallel to exhaust that
	// bucket before its first authenticated session can be established.
	if portalExchangeRequest(r) {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/auth/mode", "/api/v1/auth/stack-identity", "/api/v1/client/bootstrap", "/api/v2/whoami", "/api/v2/auth/providers":
		return true
	default:
		return false
	}
}

const (
	agentArtifactFloodRPS   = 800
	agentArtifactFloodBurst = 6000
)

// agentArtifactRequest names the Guard's authenticated release downloads.
func agentArtifactRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost {
		return false
	}
	for _, prefix := range []string{"/api/v1/agent/binary/", "/api/v1/agent/stackkit-release/", "/api/v1/agent/release-evidence/"} {
		if strings.HasPrefix(r.URL.Path, prefix) {
			return true
		}
	}
	return false
}

func portalExchangeRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/portal-verify"
}

// bootTransferRelay wires the single-use encrypted ciphertext transfer relay.
// On Render (Render Download Prohibition, CI-CD-PLATFORM-STANDARD.md), local
// in-process relay is never activated and HOMELAB_TRANSFER_RELAY_BASE_URL never
// defaults to HOMELAB_PUBLIC_ORIGIN: the relay stays inactive until an external
// non-Render relay (such as https://api.kombify.io/v1/internal/transfer-relay)
// and dedicated Homelab->Gateway service auth are configured. Off Render
// (local/self-hosted), empty HOMELAB_TRANSFER_RELAY_BASE_URL keeps defaulting
// to HOMELAB_PUBLIC_ORIGIN for the in-process relay.
func bootTransferRelay(log *logger.Logger) *routes.TransferRelayStore {
	explicitURL := strings.TrimSpace(os.Getenv("HOMELAB_TRANSFER_RELAY_BASE_URL"))
	publicOrigin := config.PublicOriginFromEnv()
	dedicatedSecret := strings.TrimSpace(os.Getenv(guardReachSecretEnv))

	if artifactdelivery.OnRender() {
		if explicitURL == "" {
			if log != nil {
				log.Warn(
					"transfer_relay_disabled",
					"reason", "render_downloads_forbidden_external_relay_unconfigured",
					"hint", "set HOMELAB_TRANSFER_RELAY_BASE_URL to a non-Render relay such as https://api.kombify.io/v1/internal/transfer-relay",
				)
			}
			return nil
		}
		if routes.TransferRelayPointsToRender(explicitURL, publicOrigin) {
			if log != nil {
				log.Warn(
					"transfer_relay_disabled",
					"reason", "render_downloads_forbidden_self_origin",
				)
			}
			return nil
		}
		relay := routes.NewTransferRelayStore(routes.TransferRelayConfig{
			BaseURL:       explicitURL,
			Remote:        true,
			ServiceSecret: dedicatedSecret,
		})
		if relay == nil && log != nil {
			log.Warn(
				"transfer_relay_disabled",
				"reason", "remote_relay_configuration_or_service_auth_invalid",
			)
		}
		return relay
	}

	if explicitURL != "" && routes.IsRemoteTransferRelayURL(explicitURL) {
		relay := routes.NewTransferRelayStore(routes.TransferRelayConfig{
			BaseURL:       explicitURL,
			Remote:        true,
			ServiceSecret: dedicatedSecret,
		})
		if relay == nil && log != nil {
			log.Warn(
				"transfer_relay_disabled",
				"reason", "remote_relay_configuration_or_service_auth_invalid",
			)
		}
		return relay
	}

	baseURL := explicitURL
	if baseURL == "" {
		baseURL = publicOrigin
	}
	if baseURL == "" {
		return nil
	}
	return routes.NewTransferRelayStore(routes.TransferRelayConfig{BaseURL: baseURL})
}

func printStartup(addr string, deps routeDeps) {
	fmt.Printf("🚀 kombifyHomelab v%s - The Hybrid Infrastructure Unifier\n", deps.version)
	fmt.Printf("   API:            http://%s/api/\n", addr)
	fmt.Printf("   V2 Health:      http://%s/api/v2/health\n", addr)
	fmt.Printf("   Health:         http://%s/api/v1/health\n", addr)
	fmt.Printf("   Health (k8s):   http://%s/api/v1/health/live, /ready\n", addr)
	fmt.Printf("   OpenAPI:        http://%s/api/v1/openapi.yaml\n", addr)
	fmt.Printf("   Capabilities:   http://%s/api/v1/capabilities\n", addr)
	fmt.Printf("   Instance:       http://%s/api/v1/instance (id=%s)\n", addr, deps.startup.identity.ID)
	fmt.Printf("   Metrics:        http://%s/metrics\n", addr)
	fmt.Printf("   Unifier:        http://%s/api/v1/unifier/\n", addr)
	fmt.Printf("   Discovery:      http://%s/api/v1/discovery/\n", addr)
	fmt.Printf("   Trust:          http://%s/api/v1/trust/\n", addr)
	fmt.Printf("   Agents:         http://%s/api/v1/agents\n", addr)
	fmt.Printf("   System Accts:   http://%s/api/v1/system-accounts/{role}/reset\n", addr)
	fmt.Printf("   Features:       http://%s/api/v1/features\n", addr)
	fmt.Printf("   Monitoring:     http://%s/api/v1/monitor/\n", addr)
	fmt.Printf("   Tunnel:         http://%s/api/v1/tunnel/\n", addr)
}
