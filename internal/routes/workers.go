// Package routes provides custom HTTP routes for kombifyHomelab API.
//
//nolint:goconst
package routes

import (
	"context"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"github.com/kombifyio/homelab/pkg/usernotice"
	"github.com/kombifyio/homelab/pkg/workerauth"
	"os"
)

// WorkerMetricWriter accepts worker-originated runtime samples.
type WorkerMetricWriter interface {
	Write([]monitoring.MetricSample) error
}

type WorkerRuntimeLogWriter interface {
	AppendRuntimeLog(grpcserver.AgentLogEntry) grpcserver.AgentLogEntry
}

type ConnectorReconciler interface {
	ReconcileApplicationConnectors(context.Context, string, string, string, string)
}

// ProxmoxHomeGraphProjector schedules best-effort Home Graph projection of a
// Proxmox hypervisor host and its managed/observed VMs (platform-184qg0.6).
type ProxmoxHomeGraphProjector interface {
	Trigger(tenantID, ownerSubjectID, substrateServerID string)
}

type WorkerRouteConfig struct {
	// BindingSigner uses the existing per-worker Guard keys in native custody.
	// Local/self-hosted composition retains the established local derivation.
	BindingSigner        WorkerBindingSignerFactory
	ConnectorReconciler  ConnectorReconciler
	MetricWriter         WorkerMetricWriter
	ManagedRuntimeLeases managedRuntimeLeaseLister
	Store                controlplane.WorkerStore
	Servers              controlplane.ServerRuntimeStore
	Services             controlplane.ServiceRuntimeStore
	Registry             controlplane.RegistryStore
	RIL                  controlplane.RILStore
	AgentIdentityIssuer  WorkerAgentIdentityIssuer
	TypedControl         WorkerTypedControl
	StackKitOperations   WorkerStackKitOperations
	RuntimeLogs          WorkerRuntimeLogWriter
	PortObservations     portinventory.ObservationWriter
	// Reach is the kombify Guard reach service (kombify.me relay binding and
	// Connect resource). Nil in editions without a Cloud connection.
	Reach WorkerReach
	// Posture is the kombify Guard posture service: host security, recovery and
	// update observations. Nil in editions without posture.
	Posture WorkerPosture
	// Telemetry stores the host and container telemetry a Guard sends over the
	// managed transport. Nil in editions that store none.
	Telemetry WorkerTelemetry
	// Entitlements gates the step-up of operator actions; nil is the
	// fail-closed hosted gate.
	Entitlements EntitlementGate
	// NetworkRebinder queues the automatic rebind after a detected home network
	// move. Nil leaves the move recorded and the rebind to the owner.
	NetworkRebinder NetworkRebinder
	// UserNotices admits the opt-in user_notification class: user-authored
	// smart-home notices a node reports. Nil refuses them as unavailable.
	UserNotices usernotice.Sink
	// StackKitsUpdates is Homelab's StackKits update management of a node.
	// Nil leaves updates unmanaged: no proposal and no automatic start.
	StackKitsUpdates WorkerStackKitsUpdates
	// ApplicationNotices records the application.vulnerability notice of a
	// known high advisory affecting a version a Guard reports. Nil sends none.
	ApplicationNotices notifications.ProductEventEnqueuer
	// TerminalRelay holds live outbound Guard terminal relay WebSockets for
	// local/BYO/NAT interactive container and host terminal sessions.
	TerminalRelay *terminalrelay.Hub
	// SystemContext marks Guard and agent ingress as system work once its
	// credential passed the ingress check (platform-3r69a): a Guard carries no
	// Edge-signed database context, so its transactions run on the hosted
	// system login. Owner routes on the same prefix keep the application login.
	// Nil keeps the single serving login (native Local and Guard).
	SystemContext func(context.Context) context.Context
	// ContainerPackages reads a stacked application's package inventory
	// through the Guard for the owner who chose security observability. Nil
	// assesses nothing.
	ContainerPackages ContainerPackageReader
	// MonitoringReconciler queues monitoring.reconcile for a server whose
	// opted-in applications or monitoring changed. Nil registers nothing.
	MonitoringReconciler MonitoringReconciler
	// Stacks resolves the node own applications run on. Nil resolves none.
	Stacks controlplane.StackStore
	// OwnApplicationJobs is the job history a created application's first
	// status and profile are read from. Nil carries none over.
	OwnApplicationJobs controlplane.JobStore
	// ProxmoxHomeGraph projects Proxmox hypervisor hosts and VMs into Cloud
	// Home Graph via Gateway on substrate Guard heartbeats. Nil disables it.
	ProxmoxHomeGraph ProxmoxHomeGraphProjector
	// RollbackGaps lists and resolves blocked governed rollback runs whose
	// command record was already removed. Nil lists only Guard outcomes.
	RollbackGaps RollbackGapOutcomeControl
}

// WorkerAgentIdentityIssuer is the fail-closed bridge from one claimed
// pairing identity to the mTLS authority used by the agent command channel.
type WorkerAgentIdentityIssuer interface {
	IssueAgentIdentity(context.Context, grpcserver.IssueRequest) (*grpcserver.IssuedIdentity, error)
}

func RegisterWorkerRoutesWithStore(r *httpx.Router, cfg WorkerRouteConfig) {
	if cfg.Store == nil {
		panic("RegisterWorkerRoutesWithStore: worker store required — PocketBase fallback removed (PB retirement)")
	}
	if cfg.Servers == nil {
		panic("RegisterWorkerRoutesWithStore: canonical server store required")
	}
	if _, ok := cfg.Servers.(controlplane.GuardInventoryProjectionStore); !ok {
		panic("RegisterWorkerRoutesWithStore: server store must support atomic Guard inventory projection")
	}
	if _, ok := cfg.Servers.(controlplane.ServerEnrollmentStore); !ok {
		panic("RegisterWorkerRoutesWithStore: server store must support atomic control-plane enrollment")
	}
	if _, ok := cfg.Servers.(controlplane.GuardInventorySatelliteStore); !ok {
		panic("RegisterWorkerRoutesWithStore: server store must support fenced Guard inventory satellites")
	}
	credentialStore, ok := cfg.Store.(controlplane.WorkerCredentialStore)
	if !ok {
		panic("RegisterWorkerRoutesWithStore: worker store must support atomic credential generations")
	}
	enrollmentStore, ok := cfg.Store.(controlplane.WorkerEnrollmentStore)
	if !ok {
		panic("RegisterWorkerRoutesWithStore: worker store must support atomic enrollment claims")
	}
	identityStore, ok := cfg.Store.(controlplane.WorkerIdentityStore)
	if !ok {
		panic("RegisterWorkerRoutesWithStore: worker store must support host-key identity bindings")
	}
	if len(workerauth.SecretFromEnv()) == 0 {
		panic("RegisterWorkerRoutesWithStore: " + workerauth.ErrMissingSecret.Error())
	}
	// The encryption key is the base secret each worker's binding key is
	// derived from; GetEncryptor admits only a well-formed one. A configured
	// key with a wrong length fails closed instead of looking unconfigured.
	var bindingKeyBase []byte
	if cfg.BindingSigner != nil {
		// The native factory admits an exact worker and returns only public pins
		// and signing operations; the HTTP process receives no base secret.
	} else if err := auth.ValidateEncryptionKeyEnv(); err != nil {
		panic("RegisterWorkerRoutesWithStore: " + err.Error())
	} else if auth.GetEncryptor() != nil {
		bindingKeyBase = []byte(os.Getenv(auth.EncryptionKeyEnvVar))
	} else if err := requireBindingKey(workerauth.Strict(), false); err != nil {
		panic("RegisterWorkerRoutesWithStore: " + err.Error())
	} else {
		logger.Default().Warn("guard_binding_signing_disabled",
			"guidance", "set "+auth.EncryptionKeyEnvVar+" so each paired Guard gets its own command-binding signing key")
	}
	h := workerRouteHandlers{
		managedRuntimeLeases: cfg.ManagedRuntimeLeases,
		metricWriter:         cfg.MetricWriter,
		wst:                  cfg.Store,
		serverStore:          cfg.Servers,
		serviceStore:         cfg.Services,
		monitoringReconciler: cfg.MonitoringReconciler,
		stackStore:           cfg.Stacks,
		proxmoxHomeGraph:     cfg.ProxmoxHomeGraph,
		registryStore:        cfg.Registry,
		rilStore:             cfg.RIL,
		agentIdentityIssuer:  cfg.AgentIdentityIssuer,
		typedControl:         cfg.TypedControl,
		rollbackGaps:         cfg.RollbackGaps,
		stackKitOperations:   cfg.StackKitOperations,
		runtimeLogs:          cfg.RuntimeLogs,
		portObservations:     cfg.PortObservations,
		reach:                cfg.Reach,
		posture:              cfg.Posture,
		telemetry:            cfg.Telemetry,
		userNotices:          cfg.UserNotices,
		stackKitsUpdates:     cfg.StackKitsUpdates,
		applicationNotices:   cfg.ApplicationNotices,
		terminalRelay:        cfg.TerminalRelay,
		systemContext:        cfg.SystemContext,
		updateEvaluator:      newStackKitsUpdateEvaluator(cfg.StackKitsUpdates),
		entitlements:         cfg.Entitlements,
		networkRebinder:      cfg.NetworkRebinder,
		connectorReconciler:  cfg.ConnectorReconciler,
		credentialStore:      credentialStore,
		enrollmentStore:      enrollmentStore,
		identityStore:        identityStore,
		credentialSecret:     workerauth.SecretFromEnv(),
		bindingKeyBase:       bindingKeyBase,
		bindingSigner:        cfg.BindingSigner,
		inventoryGate:        newInventoryProjectionGate(inventoryProjectionBudget),
		updateRefusals:       newGuardUpdateRefusals(),
	}
	if cfg.ContainerPackages != nil {
		if store, ok := cfg.Services.(serviceProjectionStore); ok {
			h.packageQueue = newPackageAssessmentQueue(cfg.ContainerPackages, store, cfg.ApplicationNotices)
		}
	}
	h.applicationCreations = newOwnApplicationCreations(cfg.OwnApplicationJobs, cfg.Services)
	r.GET("/api/v1/workers", h.list)
	registerLimiter := newWorkerRegisterLimiter()
	r.POST("/api/v1/workers/register", h.register).BindFunc(h.agentSystemWork).BindFunc(registerLimiter.middleware()).BindFunc(workerBodyBound(workerRegistrationMaxBodyBytes))
	r.POST("/v1/ril/servers/connect", h.connectServer).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.POST("/v1/ril/servers/{id}/credential/rotate", h.rotateServerCredential).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.POST("/api/v1/workers/{id}/approve", h.approve).BindFunc(workerBodyBound(workerSmallBodyLimit))
	// Agent routes: the credential is required and the body is bounded before
	// either is processed (Guard finding F-04).
	r.POST("/api/v1/workers/{id}/heartbeat", h.heartbeat).BindFunc(h.workerAgentIngress(workerHeartbeatBodyLimit))
	r.POST("/api/v1/workers/{id}/inventory", h.inventory).BindFunc(h.workerAgentIngress(workerInventoryBodyLimit))
	r.POST("/api/v1/workers/{id}/inventory/unchanged", h.inventoryUnchanged).BindFunc(h.workerAgentIngress(workerHeartbeatBodyLimit))
	r.POST("/api/v1/workers/{id}/commands/next", h.nextTypedCommand).BindFunc(h.workerAgentIngress(workerPollBodyLimit))
	r.POST("/api/v1/workers/{id}/commands/result", h.submitTypedCommandResult).BindFunc(h.workerAgentIngress(maxTypedResultBytes))
	r.GET("/api/v1/workers/{id}/outcomes", h.listUnresolvedOutcomes)
	r.POST("/api/v1/workers/{id}/outcomes/{command_id}/resolve", h.resolveOutcome).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.POST("/api/v1/workers/{id}/outcomes/{command_id}/verify-rollback", h.verifyRollback).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.POST("/api/v1/workers/{id}/provider/next", h.nextProviderCommand).BindFunc(h.workerAgentIngress(workerPollBodyLimit))
	r.POST("/api/v1/workers/{id}/provider/result", h.submitProviderCommandResult).BindFunc(h.workerAgentIngress(workerProviderBodyLimit))
	r.POST("/api/v1/workers/{id}/provider/bootstrap", h.providerBootstrap).BindFunc(h.workerAgentIngress(workerBootstrapBodyLimit))
	r.POST("/api/v1/workers/{id}/stackkit/operations", h.executeStackKitOperations).BindFunc(h.workerAgentIngress(maxStackKitOperationsPayload))
	r.POST("/api/v1/workers/{id}/runtime/logs", h.ingestRuntimeLog).BindFunc(h.workerAgentIngress(maxWorkerRuntimeLogPayload))
	r.POST("/api/v1/workers/{id}/identity/token", h.workerIdentityToken).BindFunc(h.workerAgentIngress(workerIdentityMaxBody))
	r.POST("/api/v1/workers/{id}/identity/bind", h.workerIdentityBind).BindFunc(h.workerAgentIngress(workerIdentityMaxBody))
	r.POST("/api/v1/workers/{id}/identity/rotate", h.workerIdentityRotate).BindFunc(h.workerAgentIngress(workerIdentityMaxBody))
	r.GET("/api/v1/workers/identity-upgrades", h.identityUpgradeList)
	r.GET("/api/v1/workers/{id}/identity/upgrade", h.identityUpgradeStatus)
	r.POST("/api/v1/workers/{id}/identity/upgrade/approve", h.identityUpgradeApprove).BindFunc(workerBodyBound(4 << 10))
	r.POST("/api/v1/workers/{id}/identity/upgrade/reject", h.identityUpgradeReject).BindFunc(workerBodyBound(4 << 10))
	r.GET("/api/v1/workers/{id}/stackkits-update", h.stackKitsUpdate)
	// The handler bounds its body itself, so the setting stays a leaf route the
	// generated MCP tool set_server_update_setting can invoke.
	r.PUT("/api/v1/workers/{id}/stackkits-update/behavior", h.setStackKitsUpdateBehavior)
	// The customer's security-update authorization (platform-d298i3). Leaf
	// routes that bound their bodies themselves, like the update setting.
	r.GET("/api/v1/security-update-policy", h.getTenantSecurityUpdatePolicy)
	r.PUT("/api/v1/security-update-policy", h.setTenantSecurityUpdatePolicy)
	r.GET("/api/v1/workers/{id}/security-update-policy", h.getServerSecurityUpdatePolicy)
	r.PUT("/api/v1/workers/{id}/security-update-policy", h.setServerSecurityUpdatePolicy)
	r.POST("/api/v1/workers/{id}/tenant-handoff", h.confirmTenantHandoff).BindFunc(workerBodyBound(1 << 10))
	r.POST("/api/v1/workers/tenant-handoffs/verify", h.verifyTenantHandoff).BindFunc(h.agentSystemWork).BindFunc(workerBodyBound(4 << 10))
	r.POST("/api/v1/workers/{id}/reach", h.workerReach).BindFunc(h.workerAgentIngress(workerReachMaxBody))
	r.POST("/api/v1/workers/{id}/posture", h.workerPosture).BindFunc(h.workerAgentIngress(workerPostureBodyLimit))
	r.POST("/api/v1/workers/{id}/telemetry", h.workerTelemetry).BindFunc(h.workerAgentIngress(workerTelemetryBodyLimit))
	r.POST("/api/v1/workers/{id}/user-notification", h.workerUserNotification).BindFunc(h.workerAgentIngress(workerUserNotificationBodyLimit))
	r.GET("/api/v1/workers/{id}/terminal/relay", h.workerTerminalRelay).BindFunc(h.workerAgentIngress(workerSmallBodyLimit))
	r.POST("/api/v1/workers/bootstrap/logs", h.ingestBootstrapLog).BindFunc(h.agentSystemWork).BindFunc(workerBodyBound(maxBootstrapLogPayload))
	h.binaryDownloadGuard = newAgentBinaryDownloadGuard()
	r.GET("/api/v1/workers/install-pins", h.agentInstallPins).BindFunc(h.agentSystemWork)
	r.POST("/api/v1/agent/binary/{os}/{arch}", h.agentBinary).BindFunc(h.agentSystemWork).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.POST("/api/v1/agent/release-evidence/{os}/{arch}", h.agentReleaseEvidence).BindFunc(h.agentSystemWork).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.POST("/api/v1/agent/stackkit-release/{os}/{arch}", h.agentStackKitRelease).BindFunc(h.agentSystemWork).BindFunc(workerBodyBound(workerSmallBodyLimit))
	r.GET("/install.sh", h.installScript)
	r.GET("/install.ps1", h.installScriptPS)
}

type workerRouteHandlers struct {
	systemContext        func(context.Context) context.Context
	managedRuntimeLeases managedRuntimeLeaseLister
	metricWriter         WorkerMetricWriter
	wst                  controlplane.WorkerStore
	serverStore          controlplane.ServerRuntimeStore
	serviceStore         controlplane.ServiceRuntimeStore
	monitoringReconciler MonitoringReconciler
	stackStore           controlplane.StackStore
	proxmoxHomeGraph     ProxmoxHomeGraphProjector
	packageQueue         *packageAssessmentQueue
	applicationCreations *ownApplicationCreations
	registryStore        controlplane.RegistryStore
	rilStore             controlplane.RILStore
	agentIdentityIssuer  WorkerAgentIdentityIssuer
	typedControl         WorkerTypedControl
	rollbackGaps         RollbackGapOutcomeControl
	stackKitOperations   WorkerStackKitOperations
	runtimeLogs          WorkerRuntimeLogWriter
	portObservations     portinventory.ObservationWriter
	reach                WorkerReach
	posture              WorkerPosture
	telemetry            WorkerTelemetry
	userNotices          usernotice.Sink
	stackKitsUpdates     WorkerStackKitsUpdates
	terminalRelay        *terminalrelay.Hub
	updateEvaluator      *stackKitsUpdateEvaluator
	entitlements         EntitlementGate
	credentialStore      controlplane.WorkerCredentialStore
	enrollmentStore      controlplane.WorkerEnrollmentStore
	identityStore        controlplane.WorkerIdentityStore
	credentialSecret     []byte
	binaryArtifact       func() (agentBinaryArtifact, error)

	binaryDownloadGuard *agentBinaryDownloadGuard
	// updateRefusals holds the Guard binary from a Guard that refused it; the
	// heartbeat fills it, so it exists before any route is bound.
	updateRefusals      *guardUpdateRefusals
	inventoryGate       *inventoryProjectionGate
	networkRebinder     NetworkRebinder
	connectorReconciler ConnectorReconciler
	applicationNotices  notifications.ProductEventEnqueuer

	// bindingKeyBase is the secret each worker's command-binding key is derived
	// from. Empty leaves new Guards unpinned and bindings unsigned.
	bindingKeyBase []byte
	bindingSigner  WorkerBindingSignerFactory
}
