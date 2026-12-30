package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	commonauthlocal "github.com/kombifyio/homelab/internal/gocommon/authlocal"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"net"
	"net/http"
	"os"
	"strings"
)

// Provider-control is a hosted extension. The neutral route wiring keeps the
// local inventory, StackKits, and auth surfaces intact while the private
// extension installs provider-only routes and error classification.
var (
	isProviderMutationActivationBlocked     = func(error) bool { return false }
	isProviderNativeDecommissionUnavailable = func(error) bool { return false }
	isProviderDecommissionPending           = func(*jobs.ManagedLeaseDecommissionResult, error) bool { return false }
	providerDecommissionRefusal             = func(error) *monthlyruntime.DecommissionRefusedError { return nil }
	registerProviderIncidentRoutes          = func(*httpx.Router, *sql.DB) {}
)

// managedLeaseRecoveryIntent hands decommission directly to the canonical
// provider-control application. A successful admission means either provider
// absence is already proven or a generation-bound provider operation is
// durable and discoverable by the provider-control reconciler. A generic wait
// or a closed mutation gate is not an admission receipt.
type managedLeaseRecoveryIntent struct {
	decommissioner jobs.ManagedLeaseDecommissioner
}

type managedLeaseDecommissionReadiness interface {
	ManagedLeaseDecommissionReady(context.Context) error
}

func (r managedLeaseRecoveryIntent) EnqueueProviderReconciliation(ctx context.Context, req monthlyruntime.ReconciliationRequest) error {
	if !r.DurableReconciliationReady() {
		return monthlyruntime.ErrReconciliationUnavailable
	}
	if strings.TrimSpace(req.TenantID) == "" ||
		strings.TrimSpace(req.OwnerID) == "" || strings.TrimSpace(req.LeaseID) == "" ||
		strings.TrimSpace(req.ResourceGenerationDigest) == "" {
		return fmt.Errorf("managed lease recovery intent requires exact tenant, owner, lease, and generation")
	}
	result, err := r.decommissioner.DecommissionManagedLeases(ctx, jobs.ManagedLeaseDecommissionRequest{
		StackID: strings.TrimSpace(req.StackID), TenantID: strings.TrimSpace(req.TenantID),
		OwnerID: strings.TrimSpace(req.OwnerID), LeaseID: strings.TrimSpace(req.LeaseID),
		ResourceGenerationDigest: strings.TrimSpace(req.ResourceGenerationDigest),
	})
	if err == nil {
		if result == nil {
			return errors.New("managed lease decommission returned no provider result")
		}
		for _, proof := range result.Proofs {
			if strings.TrimSpace(proof.TenantID) == strings.TrimSpace(req.TenantID) &&
				(strings.TrimSpace(req.StackID) == "" || strings.TrimSpace(proof.StackID) == strings.TrimSpace(req.StackID)) &&
				strings.TrimSpace(proof.LeaseID) == strings.TrimSpace(req.LeaseID) &&
				strings.TrimSpace(proof.ResourceGenerationDigest) == strings.TrimSpace(req.ResourceGenerationDigest) &&
				(proof.ObservedState == jobs.ManagedLeaseDecommissionObservedDecommissioned ||
					proof.ObservedState == jobs.ManagedLeaseDecommissionObservedNotFound) {
				return nil
			}
		}
		return errors.New("managed lease decommission returned no exact terminal provider-absence proof")
	}
	if isProviderDecommissionPending(result, err) {
		return nil
	}
	if refusal := providerDecommissionRefusal(err); refusal != nil {
		return refusal
	}
	if isProviderMutationActivationBlocked(err) ||
		isProviderNativeDecommissionUnavailable(err) {
		return fmt.Errorf("%w: %v", monthlyruntime.ErrReconciliationUnavailable, err)
	}
	return err
}

// managedAddressDeregistrar removes a released runtime's managed kombify.me
// addresses through the shared lifecycle helper and returns lease metadata
// evidence of their absence.
type managedAddressDeregistrar struct{}

func (managedAddressDeregistrar) DeregisterRuntimeAddresses(ctx context.Context, tenantID, ownerID, stackID, origin string) (map[string]string, error) {
	evidence, err := jobs.DeregisterManagedAddresses(ctx, jobs.ManagedAddressDeregistration{
		TenantID: tenantID, OwnerID: ownerID, StackID: stackID, TargetOrigin: origin,
	})
	if err != nil {
		return nil, err
	}
	metadata := map[string]string{}
	if status, _ := evidence["status"].(string); status != "" {
		metadata["kombify_me_addresses"] = status
	}
	if verifiedAt, _ := evidence["verified_at"].(string); verifiedAt != "" {
		metadata["kombify_me_addresses_verified_at"] = verifiedAt
	}
	return metadata, nil
}

func (r managedLeaseRecoveryIntent) DurableReconciliationReady() bool {
	_, ok := r.decommissioner.(managedLeaseDecommissionReadiness)
	return r.decommissioner != nil && ok
}

func coreHealthDependencies(cfg *config.Config, grpcSrv *grpcserver.Server, database *db.DB) *routes.HealthDependencies {
	deps := &routes.HealthDependencies{
		Edition:        cfg.Edition,
		DeploymentMode: cfg.DeploymentMode,
		DB:             database,
		BackupOwner:    scheduledBackupOwner(cfg),
	}
	if hostedServiceIdentityMissing(cfg) {
		deps.ServiceIdentity = &routes.ServiceIdentityStatus{State: "unavailable", MissingSetting: servicecall.EnvEd25519PrivateKey}
	}
	// Production may deliberately disable the separate gRPC listener when the
	// supported HTTPS Guard transport is in use. Only a listener that was
	// actually configured and started is a critical readiness dependency.
	if grpcSrv != nil {
		deps.GRPCRunning = func() bool { return true }
	}
	return deps
}

func registerCoreRoutes(router *httpx.Router, deps routeDeps, managedLeases jobs.ManagedLeaseManager) *routes.Metrics {
	cfg := deps.startup.cfg
	grpcSrv := deps.grpc.server
	var database *db.DB
	if deps.v2 != nil {
		database = deps.v2.db
	}
	healthDeps := coreHealthDependencies(cfg, grpcSrv, database)
	healthDeps.IONOSSharedPool = registerIONOSSharedPool(router, deps)
	healthDeps.FlyMachines = registerFlyMachines(router, deps)
	if deps.secondaryExecution != nil {
		healthDeps.ExecutionScope = deps.secondaryExecution.Snapshot
	}
	routes.RegisterHealthRoutesWithDeps(router, deps.version, deps.revision, deps.started, healthDeps)
	routes.RegisterInfoRoutes(router, database, deps.version, deps.revision, deps.started, cfg.Edition, cfg.DeploymentMode, cfg.Server.Environment)
	routes.RegisterInstanceRoutes(router, deps.startup.identity, deps.version)
	clientProfile := homelabClientConnectionProfileConfig(cfg, deps.startup.identity)
	routes.RegisterClientConnectionProfileRoute(router, clientProfile)
	routes.RegisterClientPairingRoutes(router, homelabClientPairingRouteConfig(clientProfile, deps.v2))
	routes.RegisterAndroidSatelliteRoutes(router, routes.AndroidSatelliteRouteConfig{
		Enabled: func(e *httpx.Event) bool {
			flags, present := edgeauth.FlagsFromContext(e.Request.Context())
			return present && (flags.Decision("homelab.android_edge_continuity") == edgeauth.FlagGranted || flags.Decision("homelab.android.edge.continuity") == edgeauth.FlagGranted)
		},
	})
	routes.RegisterEnrollmentRoutes(router, deps.startup.enrollmentResolver)
	routes.RegisterOpenAPIRoutes(router)
	routes.RegisterCapabilitiesRoutes(router, deps.version)
	routes.RegisterClientBootstrapRoutes(router, deps.version, cfg.Edition, cfg.DeploymentMode)
	routes.RegisterDataProfileRoutes(router, cfg.DeploymentMode)
	routes.RegisterDocsRedirectRoutes(router)
	stores := stackControlPlaneStores(deps.v2)
	stackroutes.ConfigureControlPlaneStores(stores)
	jobStores := routes.JobRouteStores{
		Stacks:   stores.Stacks,
		Jobs:     stores.Jobs,
		Services: serviceRuntimeControlPlaneStore(deps.v2),
	}
	stackKitCommander := stackKitCommanderForDeployment(cfg.DeploymentMode, cfg.Server.Environment, deps.typedControl, grpcSrv)
	transferRelay := deps.transferRelay
	if transferRelay != nil {
		routes.RegisterTransferRelayRoutes(router, transferRelay)
		deps.orch.ConfigureTransferRelay(transferRelay)
	}
	deps.orch.ConfigureManagedStackKitInventory(managedStackKitInventoryBuilder(deps))
	deps.orch.ConfigureFederationBindingIssuer(federationBindingIssuer())
	if deps.guardReach != nil {
		deps.orch.ConfigureCustomerRegistryIssuer(deps.guardReach.IssueCustomerRegistryGrant)
	}
	deps.orch.ConfigureHomeRestore(homeRestoreAuthority(deps.homeRestore))
	deps.orch.ConfigureAddressEnrollment(addressEnrollment(deps))
	deps.orch.ConfigureStackKitCommander(stackKitCommander)
	notificationOutbox := applicationNotices(deps)
	stackroutes.RegisterRuntimeRoutesWithModeAndFeatures(router, runtimeAuthStore(deps), deps.orch, cfg.DeploymentMode, deps.featureSvc, managedLeases, notificationOutbox)
	routes.RegisterDriftRoutesWithStores(router, deps.orch, routes.DriftRouteStores{
		Stacks: stores.Stacks,
		Drift:  stores.Drift,
	})
	routes.RegisterJobsSSERoutes(router, jobStores)
	if store := controlPlanePostgresStore(deps.v2); store != nil {
		routes.RegisterFailureSignatureRoutes(router, store)
		routes.RegisterFailureOutcomeRoutes(router, store)
		if cfg.DeploymentMode.IsSaaS() && cfg.Edition.IsSaaS() {
			routes.RegisterFailureTelemetryPreferenceRoutes(router, store)
		}
	}
	discoveryHandler := deps.discovery
	if discoveryHandler == nil {
		discoveryHandler = routes.NewDiscoveryHandlerForLAN(!cfg.DeploymentMode.IsSaaS()).WithWallet(walletSecretReferences(deps))
	}
	routes.RegisterDiscoveryRoutes(router, discoveryHandler)
	if deps.v2 != nil && deps.v2.db != nil {
		routes.RegisterSubstrateRoutes(router, deps.v2.db.DB)
		registerSubstrateAppliances(router, deps, managedLeases)
	}
	metrics := routes.RegisterMetricsRoutes(router)
	routes.RegisterAgentRoutesWithRuntimeLogs(router, grpcSrv, deps.grpc.runtimeLogs)
	routes.RegisterActivityRoutes(router, activityControlPlaneStore(deps.v2))
	var metricHistory controlplane.InventoryMonitoringReader
	if store := controlPlanePostgresStore(deps.v2); store != nil {
		metricHistory = store
	}
	routes.RegisterMonitoringRoutes(router, deps.monitor.queryBackend, deps.monitor.status, grpcSrv, metricHistory)
	routes.RegisterDomainMonitoringRoutes(router, deps.monitor.domainMonitor)
	deps.monitor.driveHealth = bootDriveHealth(deps)
	routes.RegisterDriveHealthRoutes(router, deps.monitor.driveHealth, defaultTenantForOnboarding(deps.v2))
	routes.RegisterAlertRoutes(router, deps.monitor.alertEngine)
	routes.RegisterRegistryRoutesWithStores(router, routes.RegistryRouteStores{
		Services:                serviceRuntimeControlPlaneStore(deps.v2),
		Page:                    registryPageStore(deps.v2),
		AllowLocalHomeAssistant: cfg.DeploymentMode.IsSelfHosted(),
		Stacks:                  stores.Stacks,
		Workers:                 workerControlPlaneStore(deps.v2),
		Registry:                registryControlPlaneStore(deps.v2),
		Jobs:                    stores.Jobs,
		// Canonical serverregistry state backs Node placement in Registry Services.
		Servers:             serverRuntimeControlPlaneStore(deps.v2),
		Wallet:              walletSecretReferences(deps),
		TransferRelayActive: transferRelay != nil,
		// The board offers a move only on a channel the relocation API accepts.
		NativeMoveChannelFenced:   jobs.NativeMoveCommandChannelSupported(stackKitCommander),
		CommandChannelUnsupported: !rilactionexecution.GovernedCommandsSupported(stackKitCommander),
	})
	if deps.wallet != nil {
		routes.RegisterSystemAccountRefusal(router)
	} else {
		routes.RegisterRuntimeSystemAccountRoutes(router)
	}
	registerLocalHomeAssistantMigrations(router, cfg, deps, managedLeases, stores.Stacks)
	var walletLocalReauth routes.WalletLocalReauth
	if cfg.DeploymentMode.IsSelfHosted() {
		localAuth, err := newLocalAuthService(deps)
		if err != nil {
			deps.log.Error("wallet_local_reauth_unavailable", "error", err)
		} else {
			walletLocalReauth = newWalletLocalReauth(cfg.DeploymentMode, localAuth)
		}
	}
	if deps.wallet != nil {
		// The kombify Wallet owns credentials: the legacy wallet_items routes fail closed.
		routes.RegisterWalletRefusal(router)
	} else {
		routes.RegisterWalletRoutesWithConfig(router, routes.WalletRouteConfig{
			Store:        walletControlPlaneStore(deps.v2),
			Activity:     activityControlPlaneStore(deps.v2),
			LocalReauth:  walletLocalReauth,
			DeviceReauth: newWalletLocalDeviceReauth(deps),
		})
	}
	memoryAvailability, _ := managedLeases.(interface{ IONOSStandardMemoryAvailable(context.Context) error })
	if err := routes.RegisterUnifierRoutes(router, workerControlPlaneStore(deps.v2), deps.featureSvc, memoryAvailability, cfg.DeploymentMode); err != nil {
		fmt.Printf("⚠️  Unifier routes failed: %v\n", err)
	}
	trustWorkerStore := workerControlPlaneStore(deps.v2)
	routes.RegisterTrustRoutesWithStores(router, routes.TrustRouteStores{
		Stacks:  stores.Stacks,
		Workers: trustWorkerStore,
		Jobs:    stores.Jobs,
	})
	routes.RegisterRuntimeAuthRoutesWithConfig(router, cfg.DeploymentMode, cfg.Edition, routes.AuthRouteConfig{
		Runtime:               runtimeAuthStore(deps),
		PortalSession:         portalSession(deps.v2, cfg.IsProduction()),
		LocalSetupProvisioner: localSetupProvisioner(deps),
		LocalOwnerStore:       optionalLocalOwnerStore(deps),
		WalletSource:          deps.walletSource,
	})
	registerLocalDeviceSessionRoute(router, deps)
	routes.RegisterInternalRoutes(router, cfg.DeploymentMode)
	routes.RegisterNotificationsRoutes(router)
	registerHouseholdRoutes(router, deps)
	registerDataSubjectRoute(router, deps)
	registerAccountExportRoute(router, deps)
	if deps.v2 != nil && deps.v2.db != nil {
		registerProviderIncidentRoutes(router, deps.v2.db.DB)
	}
	return metrics
}

const (
	localDeviceSessionPath   = "/api/v1/auth/device-session"
	localDeviceTokenEnv      = "HOMELAB_LOCAL_DEVICE_TOKEN"
	localDeviceSessionHeader = "X-Homelab-Device-Token"
	localDeviceProvider      = "windows-device"
	localDeviceEmail         = "windows-device@local.invalid"
)

func registerLocalDeviceSessionRoute(router *httpx.Router, deps routeDeps) {
	registerLocalDeviceSessionRouteWithStore(router, deps, nil)
}

func registerLocalDeviceSessionRouteWithStore(router *httpx.Router, deps routeDeps, store commonauthlocal.Store) {
	registerLocalDeviceProofRoutes(router, deps, store)
	router.POST(localDeviceSessionPath, func(e *httpx.Event) error {
		// Positive gate: the route exists only in the local posture on a
		// self-hosted deployment with a provisioned device token. Everything
		// else — production, development, staging, SaaS, missing token — 404s.
		expectedToken := strings.TrimSpace(os.Getenv(localDeviceTokenEnv))
		if !localDeviceSessionAvailable(deps, expectedToken) {
			return httpx.NotFound(e, "Local device session is not available")
		}
		if !localDeviceSessionLoopback(e.Request) {
			return httpx.Forbidden(e, "Local device session requires a loopback request")
		}
		if !localDeviceSessionAttempts.allow() {
			return httpx.Error(e, http.StatusTooManyRequests, ksapi.ErrCodeRateLimited, "Too many failed device token attempts", nil)
		}
		if !localDeviceTokenMatches(e.Request.Header.Get(localDeviceSessionHeader), expectedToken) {
			localDeviceSessionAttempts.fail()
			return httpx.Unauthorized(e, "Invalid local device token")
		}
		localDeviceSessionAttempts.reset()
		return issueLocalDeviceSession(e, deps, store, expectedToken, nil)
	})
}

func localDeviceSessionLoopback(r *http.Request) bool {
	if r == nil {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
