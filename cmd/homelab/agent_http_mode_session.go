package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/internal/substrate"
	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/agent/hostidentity"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/devicereadiness"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/sdnotify"
)

func runEnrolledHTTPAgentMode(runCtx context.Context, stop context.CancelFunc, cfg *agentModeConfig, log *slog.Logger, manager *hostidentity.Manager) (result error) {
	if manager != nil && manager.Record().State == hostidentity.StateRevoked {
		decommissionRevokedGuard(manager, cfg, log)
		return holdUntilStopped(runCtx, hostidentity.ErrRevoked, log, cfg.progress)
	}
	if manager == nil {
		return errors.New("guard identity custody is required")
	}
	custodyRoot, err := manager.OpenCustodyRoot()
	if err != nil {
		return fmt.Errorf("retain Guard custody: %w", err)
	}
	defer custodyRoot.Close()
	// A tenant rebind that became ready before the last stop moves the
	// enrollment and the journal before either is read.
	if err := applyReadyGuardTenantRebind(manager, custodyRoot, cfg.enrollmentFile, log); err != nil {
		return err
	}
	enrollment, err := resolveHTTPAgentEnrollmentWithIdentity(cfg, manager)
	if err != nil {
		return err
	}
	// Before any request: a LAN-paired Guard reaches its control plane only
	// through the pinned bridge key.
	if err := pinPrivateLAN(enrollment); err != nil {
		return fmt.Errorf("pin the private LAN bridge: %w", err)
	}
	sdnotify.Status("establishing kombify Guard identity")
	identity := establishGuardIdentity(runCtx, manager, enrollment, log, cfg.progress)
	if identity.held != nil {
		if runCtx.Err() != nil {
			return nil
		}
		if guardTenantRebindRestart(manager, identity.held) {
			return hostidentity.ErrTenantRebindReady
		}
		if errors.Is(identity.held, hostidentity.ErrRevoked) {
			decommissionRevokedGuard(manager, cfg, log)
		}
		return holdUntilStopped(runCtx, identity.held, log, cfg.progress)
	}
	if identity.client != nil && !identity.offline {
		go identity.client.Maintain(runCtx, identityMaintenanceInterval)
	}
	// A revocation observed while running stops every loop and any command in
	// flight; the Guard then idles until it is paired again.
	execCtx, cancelExec := context.WithCancel(runCtx)
	defer cancelExec()
	if manager != nil {
		go watchIdentityRevocation(execCtx, manager, cancelExec)
		go watchGuardTenantRebind(execCtx, manager, cancelExec)
	}
	// An identity started offline that the control plane then refuses holds
	// the Guard like a refusal at start.
	offlineHeld := make(chan error, 1)
	if identity.offline {
		go settleOfflineIdentity(execCtx, identity.client, log, func(err error) {
			offlineHeld <- err
			cancelExec()
		})
	}
	defer func() {
		if revoked := guardIdentityRevoked(manager); revoked && runCtx.Err() == nil {
			log.Error("guard_identity_revoked_stopping_execution")
			decommissionRevokedGuard(manager, cfg, log)
			result = holdUntilStopped(runCtx, hostidentity.ErrRevoked, log, cfg.progress)
			return
		}
		// A ready tenant rebind stops the service; its restart applies it.
		if runCtx.Err() == nil && manager.TenantRebindReady() {
			log.Warn("guard_tenant_rebind_restarting")
			result = hostidentity.ErrTenantRebindReady
			return
		}
		select {
		case held := <-offlineHeld:
			if runCtx.Err() == nil {
				result = holdUntilStopped(runCtx, held, log, cfg.progress)
			}
		default:
		}
	}()
	guardHTTP := identity.httpClient(15 * time.Second)
	downloadHTTP := identity.httpClient(5 * time.Minute)
	sdnotify.Status("connected to the control plane")
	_, hypervisorErr := os.Stat("/etc/pve/local")
	if enrollment.GuardRole == "substrate" {
		if hypervisorErr != nil {
			return errors.New("substrate enrollment requires a Proxmox host")
		}
		// The substrate executor uses only the locally configured API token.
		// No StackKits executor or package convergence runs on the hypervisor:
		// only the Guard's own executable converges, from the first accepted
		// heartbeat on, which is also what confirms an update trial.
		var substrateClient *httpguard.Client
		selfUpdate := guardexec.NewSubstrateSelfUpdate(guardexec.Options{
			Version: version, StateDir: envDefault("HOMELAB_GUARD_EXECUTOR_STATE_DIR", ""), Log: log,
		})
		guardConfig := httpguard.Config{
			HeartbeatURL: enrollment.HeartbeatURL, InventoryURL: enrollment.InventoryURL,
			AgentToken: enrollment.AgentToken, RuntimeAgentID: enrollment.RuntimeAgentID,
			ServerID: enrollment.ServerID, TenantID: enrollment.TenantID,
			OwnerID: enrollment.OwnerID, StackID: enrollment.StackID,
			AgentVersion: version, Interval: cfg.heartbeatInterval, Logger: log,
			Collector:  httpguard.NewSystemCollector(httpguard.SystemCollectorConfig{HostHardware: (&localHardwareCache{observe: devicereadiness.ObserveLocalHardware}).current}),
			HTTPClient: guardHTTP, OnProgress: cfg.progress,
			TenantRebind: guardTenantRebindCustody{manager: manager, identity: identity.client, tenantID: enrollment.TenantID, runtimeAgentID: enrollment.RuntimeAgentID},
			Posture: func() *guardbinding.Posture {
				status := guardexec.ReadUpdateStatus(selfUpdate.HandoffDir())
				return &guardbinding.Posture{Mode: guardbinding.PostureLegacyRoot, UpdateState: status.State, UpdateVersion: status.Version, UpdateReason: status.Reason}
			},
			OnFirstHeartbeat: func() {
				if err := guardexec.ConfirmTrial(selfUpdate.HandoffDir(), version, time.Now()); err != nil {
					log.Warn("guard_update_trial_confirmation_failed", "error", err.Error())
				}
				go convergeSubstrateGuard(execCtx, stop, selfUpdate, substrateClient.HoldWorker, agentpkg.HomelabRuntimeConvergenceConfig{
					URL:            derivedAgentBinaryURL(enrollment.HeartbeatURL),
					AgentToken:     enrollment.AgentToken,
					RuntimeAgentID: enrollment.RuntimeAgentID,
					TenantID:       enrollment.TenantID,
					AgentPath:      envDefault("HOMELAB_AGENT_EXECUTABLE_PATH", "/usr/local/bin/homelab"),
					Version:        version,
					HTTPClient:     downloadHTTP,
				}, stackKitRuntimeConvergenceInterval, log)
			},
		}
		localConfigPath := envDefault("HOMELAB_SUBSTRATE_CONFIG", "/var/lib/kombify/substrate.json")
		localConfig, localErr := substrate.LoadConfig(localConfigPath)
		if localErr == nil {
			native, nativeErr := substrate.NewClient(localConfig)
			if nativeErr != nil {
				return nativeErr
			}
			guardConfig.Collector = substrateInventoryCollector{base: guardConfig.Collector, client: native, config: localConfig, accelerator: &localAcceleratorCache{observe: devicereadiness.ObserveLocalAccelerator}}
			guardConfig.WorkerExecutor = substrate.Executor{Client: native, WorkerID: enrollment.RuntimeAgentID, TenantID: enrollment.TenantID}
			guardConfig.WorkerCommandURL = strings.TrimSuffix(enrollment.CommandURL, "/commands/next") + "/provider/next"
			guardConfig.WorkerResultURL = strings.TrimSuffix(enrollment.CommandResultURL, "/commands/result") + "/provider/result"
		} else if !errors.Is(localErr, os.ErrNotExist) {
			return localErr
		} else {
			log.Info("substrate_execution_pending_local_configuration")
		}
		var err error
		substrateClient, err = httpguard.New(guardConfig)
		if err != nil {
			return err
		}
		return substrateClient.Run(execCtx)
	}
	if hypervisorErr == nil {
		return errors.New("proxmox requires an explicit substrate enrollment")
	}
	execution := selectGuardExecution(runCtx, log)
	// After a tenant rebind the privileged executor adopts the canonical
	// tenant's binding keys from the signed rotation, or it would refuse every
	// binding signed after the move.
	rotateExecutorBindingPins(runCtx, execution, manager, log)
	tryMigration := func(ctx context.Context) bool {
		return execution.mode == guardModeLegacyRoot && guardLayoutMigrationEligible("") &&
			signedGuardReleaseAvailable(ctx, downloadHTTP, enrollment, log) && migrateGuardLayout(ctx, log)
	}
	// Signed layout migration is package convergence. Start it after the first
	// authenticated heartbeat, with the existing convergence readiness fence.
	manifestPaths := splitNonEmpty(cfg.accessManifest)
	// terminalRelayCapable is whether the terminal relay runs: it is
	// advertised as guard.terminal.v2 only then.
	terminalRelayCapable := &atomic.Bool{}
	home := execution.home()
	collector := httpguard.NewSystemCollector(httpguard.SystemCollectorConfig{
		AccessManifestFiles: manifestPaths,
		HomeAccessManifest:  home.accessManifest,
		ReadManifest:        execution.manifestReader(),
		// The machine's own hardware (CPU level, GPU, disk, chassis) is read from
		// procfs and sysfs and repeated only every half hour in the background.
		HostHardware: (&localHardwareCache{observe: devicereadiness.ObserveLocalHardware}).current,
		PublicIP:     cfg.publicIP,
		// Unmanaged service discovery is on by default: a host without a
		// StackKit must still report what it is actually running. The kill
		// switch exists so a fleet operator can silence host probes without
		// waiting for an agent release.
		// The HTTP fingerprint only reaches the host's own published container
		// ports; its switch silences those requests on its own.
		Discovery: httpguard.DiscoveryConfig{
			Disabled:           !envBoolDefault("HOMELAB_AGENT_SERVICE_DISCOVERY", true),
			DisableFingerprint: !envBoolDefault("HOMELAB_AGENT_SERVICE_FINGERPRINT", true),
			Probe:              execution.dockerProbe(),
			TerminalProbe:      execution.terminalEligibilityProbe(),
			StartsProbe:        execution.containerStartsProbe(),
			RuntimeProbe:       execution.containerRuntimeProbe(),
		},
	})
	interval := cfg.heartbeatInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	stackKitReleaseURL := firstCLIValue(enrollment.StackKitReleaseURL, enrollment.ChannelBootstrap.StackKitReleaseURL, derivedAgentReleaseURL(enrollment.HeartbeatURL))
	stackKitExecutor := execution.runtime
	homelabRuntimeConfig := agentpkg.HomelabRuntimeConvergenceConfig{
		URL:            derivedAgentBinaryURL(enrollment.HeartbeatURL),
		AgentToken:     enrollment.AgentToken,
		RuntimeAgentID: enrollment.RuntimeAgentID,
		TenantID:       enrollment.TenantID,
		AgentPath:      envDefault("HOMELAB_AGENT_EXECUTABLE_PATH", "/usr/local/bin/homelab"),
		OperationsPath: envDefault("HOMELAB_OPERATIONS_EXECUTABLE_PATH", "/usr/local/libexec/homelab-stackkit-operations"),
		Version:        version,
		HTTPClient:     downloadHTTP,
	}
	stackKitRuntimeConfig := agentpkg.StackKitRuntimeBootstrapConfig{
		URL: stackKitReleaseURL, AgentToken: enrollment.AgentToken,
		RuntimeAgentID: enrollment.RuntimeAgentID, TenantID: enrollment.TenantID,
		// The StackKits runtime is hundreds of MB; five minutes fail a slow line.
		HTTPClient: identity.httpClient(30 * time.Minute),
	}
	backups := execution.interruptedBackups(custodyRoot, log)
	updateJobs := &guardUpdateJobs{log: log}
	var runtimeReady atomic.Bool
	runtimeConvergence := runtimeconvergence.NewTracker(time.Now().UTC())
	relay, err := newAgentRelayLifecycle(execCtx, cfg, enrollment.RuntimeAgentID, log)
	if err != nil {
		return err
	}
	defer relay.Stop()
	client, err := httpguard.New(httpguard.Config{
		HeartbeatURL:     enrollment.HeartbeatURL,
		InventoryURL:     enrollment.InventoryURL,
		CommandURL:       enrollment.CommandURL,
		CommandResultURL: enrollment.CommandResultURL,
		AgentToken:       enrollment.AgentToken,
		RuntimeAgentID:   enrollment.RuntimeAgentID,
		ServerID:         enrollment.ServerID,
		TenantID:         enrollment.TenantID,
		OwnerID:          enrollment.OwnerID,
		StackID:          enrollment.StackID,
		LeaseID:          enrollment.LeaseID,
		AgentVersion:     version,
		Interval:         interval,
		Collector:        collector,
		// Once the control plane's key is pinned, a command binding without
		// its signature is refused.
		BindingSigningKeys: enrollment.BindingSigningKeys,
		// A revocation the identity transport observed denies the next effect
		// at once, without waiting for the revocation watcher to stop the loop.
		AuthorityRevoked: func() bool { return guardIdentityRevoked(manager) },
		// Only a privileged executor without NoNewPrivileges whose pinned
		// StackKits ships `stackkit host` advertises host maintenance.
		HostMaintenanceCapabilities: stackKitExecutor.HostMaintenanceCapabilities,
		ApplicationCapabilities:     stackKitExecutor.ApplicationCapabilities,
		InstalledUpdateSupport:      stackKitExecutor.InstalledUpdateSupport,
		TerminalRelayCapable:        terminalRelayCapable.Load,
		CommandExecutor: currentStackKitCommandExecutor{
			runtime: stackKitExecutor,
			cfg:     stackKitRuntimeConfig,
			ready:   runtimeReady.Load,
			upgraded: func(_ context.Context, installed string) {
				go publishStackKitsRuntimeAfterUpgrade(execCtx, stackKitExecutor, stackKitRuntimeConfig, runtimeConvergence, log, installed)
			},
			started: backups.commandStarts, ended: backups.commandEnds,
		},
		RuntimeConvergence: runtimeConvergence.Snapshot,
		StackKitHome:       home.report,
		Posture: func() *guardbinding.Posture {
			posture := execution.posture()
			// An enrollment that carried no signing key cannot have written a
			// pin. Do not claim a pin from the enrollment alone.
			if posture != nil && posture.BindingPin == "" && len(enrollment.BindingSigningKeys) == 0 {
				posture.BindingPin = guardbinding.BindingPinAbsent
			}
			updateJobs.report(posture)
			return posture
		},
		OnFirstHeartbeat: func() {
			confirmGuardUpdateTrial(execution, log)
			relay.Start()
			startGuardReach(execCtx, cfg, enrollment, identity, manager, execution, log)
			startGuardTelemetry(execCtx, cfg, custodyRoot, enrollment, identity, execution, log)
			startGuardTerminalRelay(execCtx, enrollment, identity, manager, execution, terminalRelayCapable, log)
			if forwarder := newHTTPSNoticeForwarder(enrollment, identity); forwarder != nil {
				startUserNotificationListener(execCtx, cfg, forwarder, log)
			}
			go convergeRuntimePackages(execCtx, stop, stackKitExecutor, homelabRuntimeConfig, stackKitRuntimeConfig, stackKitRuntimeConvergenceInterval, runtimeReady.Store, log, tryMigration, runtimeConvergence.Set)
		},
		Logger:       log,
		HTTPClient:   guardHTTP,
		OnProgress:   cfg.progress,
		TenantRebind: guardTenantRebindCustody{manager: manager, identity: identity.client, tenantID: enrollment.TenantID, runtimeAgentID: enrollment.RuntimeAgentID},
	})
	if err != nil {
		return fmt.Errorf("configure HTTPS guard: %w", err)
	}
	homelabRuntimeConfig.HoldJobs = func(ctx context.Context) (func(), error) {
		return updateJobs.hold(ctx, client.HoldCommands, backups.hold)
	}
	if execution.mode == guardModeSplit {
		// The privileged side reaches the control plane through this daemon only.
		opsHTTP := identity.httpClient(2 * time.Minute)
		go func() {
			if err := serveStackKitOperationsProxy(execCtx, envDefault(stackKitOperationsSocketEnv, guardexec.DefaultOperationsSocket), enrollment, opsHTTP, log); err != nil {
				log.Warn("guard_operations_proxy_stopped", "error", err.Error())
			}
		}()
	}
	enableGuardDurableOperations(custodyRoot, client, stackKitReconciler{executor: currentStackKitCommandExecutor{
		runtime: stackKitExecutor, cfg: stackKitRuntimeConfig, ready: runtimeReady.Load,
	}, household: execution.householdObserver(), backups: backups, observeRun: collector.ObserveServiceRun}, log)
	// Applications an interrupted backup left stopped do not wait for the
	// control plane either: the home may be offline after a power cut.
	go backups.run(execCtx)
	// Posture does not wait for a first heartbeat: a Guard that boots while the
	// control plane is unreachable still observes the host and, without a held
	// grant, records that it only observes (G07).
	startGuardPaperworkMove(execCtx, enrollment, manager, log)
	startGuardPosture(execCtx, custodyRoot, enrollment, identity, manager, execution, log)
	startGuardPower(execCtx, custodyRoot, enrollment, identity, execution, log)
	startGuardAbuse(execCtx, custodyRoot, enrollment, identity, execution, log)
	log.Info("agent_mode_starting", "transport", httpsScheme, "agent_id", enrollment.RuntimeAgentID)
	if err := client.Run(execCtx); err != nil {
		return err
	}
	log.Info("agent_mode_stopped", "transport", httpsScheme)
	return nil
}
