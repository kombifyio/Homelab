package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"

	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/homerestore"
	"github.com/kombifyio/homelab/internal/ionospooltunnel"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/proxmoxhomegraph"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/enrollment"
	"github.com/kombifyio/homelab/pkg/failureknowledge"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/instance"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"github.com/kombifyio/homelab/pkg/tunnel"
	v2 "github.com/kombifyio/homelab/pkg/v2"
	"github.com/kombifyio/homelab/pkg/v2/auth/providers"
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
	terminalRelay            *terminalrelay.Hub
	rilSignalOutbox          *signals.PostgresOutbox
	rilSignalWorker          *signals.Worker
	homeAssistantEnrollments *homeassistant.EnrollmentStore
	// homeAssistantMoves is filled when the local move bindings are registered.
	homeAssistantMoves      *routes.HomeAssistantMigrationRoutes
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
	case "provision-reconcile":
		return true, runProvisionReconcile(ctx, args[2:])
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
