// Package routes provides custom HTTP routes for kombifyHomelab API.
//
//nolint:goconst
package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/guardbootstrap"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"github.com/kombifyio/homelab/pkg/usernotice"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"github.com/kombifyio/homelab/pkg/workerauth"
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
	// ProxmoxHomeGraph projects Proxmox hypervisor hosts and VMs into Cloud
	// Home Graph via Gateway on substrate Guard heartbeats. Nil disables it.
	ProxmoxHomeGraph ProxmoxHomeGraphProjector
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
	registryStore        controlplane.RegistryStore
	rilStore             controlplane.RILStore
	agentIdentityIssuer  WorkerAgentIdentityIssuer
	typedControl         WorkerTypedControl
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

func (h workerRouteHandlers) list(e *httpx.Event) error {
	ownerID, err := requireWorkerOwner(e)
	if err != nil || ownerID == "" {
		return err
	}
	return h.listFromStore(e, ownerID)
}

func (h workerRouteHandlers) listFromStore(e *httpx.Event, ownerID string) error {
	pagination := ksapi.ParsePagination(e.Request)
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.list")
	if tenantErr != nil {
		return tenantErr
	}
	workers, err := h.wst.ListWorkersByTenant(e.Request.Context(), tenantID)
	if err != nil {
		// The 500 hides why the read failed; record the cause and its class so
		// the report tells an outage, a database restart and a data fault apart.
		httpx.RecordDependencyFailure(e, "workers.list.store", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch workers", nil)
	}
	tenantManagedRuntimeRecords, err := listTenantManagedRuntimeLeasesChecked(e.Request.Context(), h.managedRuntimeLeases, tenantID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "workers.list.managed_runtime", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch managed runtime inventory", nil)
	}
	managedRuntimeRecords := visibleManagedRuntimeLeases(tenantManagedRuntimeRecords, tenantID, ownerID)
	managedRuntimeLeases := managedRuntimeLeasesFromInventory(managedRuntimeRecords)
	tenantAttachmentAuthorities := nativeActiveManagedRuntimeLeases(tenantManagedRuntimeRecords)
	visibleAttachmentAuthorities := nativeActiveManagedRuntimeLeases(managedRuntimeRecords)
	managedRuntimeRecordByID := make(map[string]vmleases.LeaseInventoryRecord, len(managedRuntimeRecords))
	for index, lease := range managedRuntimeLeases {
		managedRuntimeRecordByID[string(lease.ID)] = managedRuntimeRecords[index]
	}
	_, _, duplicateAuthorityLeaseIDs := managedRuntimeLeaseAuthorityIDs(tenantManagedRuntimeRecords)
	if len(duplicateAuthorityLeaseIDs) > 0 {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Managed runtime authority returned duplicate leases", nil)
	}
	activeManagedLeaseIDs, inactiveManagedLeaseIDs, _ := managedRuntimeLeaseAuthorityIDs(managedRuntimeRecords)
	managedRuntimeLeaseGenerationDigests := managedRuntimeLeaseGenerationDigestProofs(tenantID, managedRuntimeLeases)
	attachmentConflictLeaseIDs := managedRuntimeAttachmentConflictLeaseIDs(workers, tenantAttachmentAuthorities, visibleAttachmentAuthorities, ownerID)
	response := make([]map[string]any, 0, len(workers))
	persistedManagedLeases := make(map[string]int)
	persistedManagedWorkers := make(map[string]controlplane.Worker)
	persistedManagedLeaseCounts := make(map[string]int)
	for _, worker := range workers {
		if worker.OwnerSubjectID == ownerID {
			leaseID := managedLeaseIDForWorker(worker)
			row := workerStoreResponse(worker)
			annotateManagedRuntimeWorkerAuthority(row, leaseID, managedRuntimeRecordByID)
			if leaseID != "" {
				persistedManagedLeaseCounts[leaseID]++
			}
			if existingIndex, exists := persistedManagedLeases[leaseID]; leaseID != "" && exists {
				if preferManagedLeaseWorker(worker, persistedManagedWorkers[leaseID]) {
					response[existingIndex] = row
					persistedManagedWorkers[leaseID] = worker
				}
				continue
			}
			if leaseID != "" {
				persistedManagedLeases[leaseID] = len(response)
				persistedManagedWorkers[leaseID] = worker
			}
			response = append(response, row)
		}
	}
	managedRuntimeItems := projectManagedRuntimeLeaseSnapshot(managedRuntimeRecords, "")
	for _, item := range managedRuntimeItems {
		if _, exists := persistedManagedLeases[item.LeaseID]; exists {
			continue
		}
		response = append(response, managedRuntimeWorkerResponse(item))
	}
	// Pagination is consumed as release evidence. Sort by the globally unique
	// worker id before slicing so page boundaries remain deterministic across
	// Postgres, MemoryStore, and appended managed-runtime projections.
	sort.Slice(response, func(i, j int) bool {
		return stringFromAny(response[i]["id"]) < stringFromAny(response[j]["id"])
	})
	duplicateManagedLeaseIDSet := make(map[string]struct{})
	for leaseID, count := range persistedManagedLeaseCounts {
		if count > 1 {
			duplicateManagedLeaseIDSet[leaseID] = struct{}{}
		}
	}
	duplicateManagedLeaseIDs := make([]string, 0, len(duplicateManagedLeaseIDSet))
	for leaseID := range duplicateManagedLeaseIDSet {
		duplicateManagedLeaseIDs = append(duplicateManagedLeaseIDs, leaseID)
	}
	sort.Strings(duplicateManagedLeaseIDs)
	workerInventorySHA256, err := workerInventoryBindingSHA256(
		response,
		activeManagedLeaseIDs,
		inactiveManagedLeaseIDs,
		duplicateManagedLeaseIDs,
		attachmentConflictLeaseIDs,
		managedRuntimeLeaseGenerationDigests,
	)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to attest worker inventory", nil)
	}
	canonicalizeWorkerInventoryResponse(response)
	total := len(response)
	start := pagination.Offset
	if start > len(response) {
		start = len(response)
	}
	end := start + pagination.PerPage
	if end > len(response) {
		end = len(response)
	}
	meta := ksapi.NewPaginatedMeta(total, pagination.Page, pagination.PerPage)
	managedRuntimeInventoryComplete := h.managedRuntimeLeases != nil
	meta.ManagedRuntimeInventoryComplete = &managedRuntimeInventoryComplete
	meta.WorkerInventorySHA256 = workerInventorySHA256
	meta.ManagedRuntimeActiveLeaseIDs = &activeManagedLeaseIDs
	meta.ManagedRuntimeInactiveLeaseIDs = &inactiveManagedLeaseIDs
	meta.ManagedRuntimeLeaseGenerationDigests = &managedRuntimeLeaseGenerationDigests
	meta.ManagedRuntimeDuplicateLeaseIDs = &duplicateManagedLeaseIDs
	meta.ManagedRuntimeAttachmentConflictLeaseIDs = &attachmentConflictLeaseIDs
	return httpx.SuccessWithMeta(e, http.StatusOK, response[start:end], meta)
}

func canonicalizeWorkerInventoryResponse(workers []map[string]any) {
	for _, worker := range workers {
		kitDeploymentID := strings.TrimSpace(stringFromAny(worker["stack_id"]))
		delete(worker, "stack_id")
		if kitDeploymentID != "" {
			worker["kit_deployment_id"] = kitDeploymentID
		}
	}
}

func managedRuntimeLeaseAuthorityIDs(records []vmleases.LeaseInventoryRecord) (active, inactive, duplicate []string) {
	active = make([]string, 0)
	inactive = make([]string, 0)
	duplicate = make([]string, 0)
	counts := make(map[string]int, len(records))
	activeByID := make(map[string]bool, len(records))
	for _, record := range records {
		lease := record.Lease
		leaseID := string(lease.ID)
		counts[leaseID]++
		if record.NativeActive() {
			activeByID[leaseID] = true
		} else if _, exists := activeByID[leaseID]; !exists {
			activeByID[leaseID] = false
		}
	}
	for leaseID, count := range counts {
		if activeByID[leaseID] {
			active = append(active, leaseID)
		} else {
			inactive = append(inactive, leaseID)
		}
		if count > 1 {
			duplicate = append(duplicate, leaseID)
		}
	}
	sort.Strings(active)
	sort.Strings(inactive)
	sort.Strings(duplicate)
	return active, inactive, duplicate
}

func managedRuntimeLeasesFromInventory(records []vmleases.LeaseInventoryRecord) []vmlease.Lease {
	leases := make([]vmlease.Lease, 0, len(records))
	for _, record := range records {
		leases = append(leases, record.Lease)
	}
	return leases
}

func nativeActiveManagedRuntimeLeases(records []vmleases.LeaseInventoryRecord) []vmlease.Lease {
	leases := make([]vmlease.Lease, 0, len(records))
	for _, record := range records {
		if record.NativeActive() {
			leases = append(leases, record.Lease)
		}
	}
	return leases
}

func managedRuntimeLeaseGenerationDigestProofs(tenantID string, leases []vmlease.Lease) []ksapi.ManagedRuntimeLeaseGenerationDigest {
	proofs := make([]ksapi.ManagedRuntimeLeaseGenerationDigest, 0, len(leases))
	for _, lease := range leases {
		digest, err := vmleases.ResourceGenerationDigest(tenantID, lease)
		if err != nil {
			// Keep the ordinary inventory readable for legacy or not-yet-enrolled
			// leases. Destructive proof consumers require exact 1:1 coverage and
			// therefore fail closed when any visible lease is omitted here.
			continue
		}
		proofs = append(proofs, ksapi.ManagedRuntimeLeaseGenerationDigest{
			LeaseID:                  strings.TrimSpace(string(lease.ID)),
			ResourceGenerationDigest: digest,
		})
	}
	sort.Slice(proofs, func(i, j int) bool {
		return proofs[i].LeaseID < proofs[j].LeaseID
	})
	return proofs
}

func annotateManagedRuntimeWorkerAuthority(row map[string]any, leaseID string, records map[string]vmleases.LeaseInventoryRecord) {
	if leaseID == "" {
		return
	}
	row["runtime_lane"] = serverruntime.RuntimeLaneMonthly
	record, ok := records[leaseID]
	if !ok {
		row["managed_runtime_lease_authority_state"] = "missing"
		row["approved"] = false
		row["approved_at"] = nil
		row["assignable"] = false
		return
	}
	lease := record.Lease
	row["desired_state"] = string(lease.DesiredState)
	row["execution_authority"] = string(record.ExecutionAuthority)
	row["managed_runtime_lease_authority_state"] = string(record.AuthorityState)
	if !record.NativeActive() {
		row["approved"] = false
		row["approved_at"] = nil
		row["assignable"] = false
		row["status"] = managedRuntimeAuthorityStatus(record)
	}
}

// managedRuntimeAttachmentConflictLeaseIDs attests tenant-wide attachments
// against caller-visible lease identities. Hidden leases and workers may mark
// a visible lease as conflicted when they share its stack, but their own ids or
// details never cross the response boundary.
func managedRuntimeAttachmentConflictLeaseIDs(workers []controlplane.Worker, tenantLeases, visibleLeases []vmlease.Lease, ownerID string) []string {
	visibility := newManagedRuntimeAttachmentVisibility(visibleLeases)
	visibility.markHiddenTenantLeaseConflicts(tenantLeases)
	for _, worker := range workers {
		visibility.markWorkerConflict(worker, ownerID)
	}
	return visibility.sortedConflictLeaseIDs()
}

type managedRuntimeAttachmentVisibility struct {
	visibleLeaseByID         map[string]vmlease.Lease
	visibleLeaseIDByServerID map[string]string
	visibleLeaseIDsByStackID map[string][]string
	conflicts                map[string]struct{}
}

func newManagedRuntimeAttachmentVisibility(visibleLeases []vmlease.Lease) *managedRuntimeAttachmentVisibility {
	visibility := &managedRuntimeAttachmentVisibility{
		visibleLeaseByID:         make(map[string]vmlease.Lease, len(visibleLeases)),
		visibleLeaseIDByServerID: make(map[string]string, len(visibleLeases)),
		visibleLeaseIDsByStackID: make(map[string][]string),
		conflicts:                make(map[string]struct{}),
	}
	for _, lease := range visibleLeases {
		leaseID := strings.TrimSpace(string(lease.ID))
		if leaseID == "" {
			continue
		}
		visibility.visibleLeaseByID[leaseID] = lease
		visibility.visibleLeaseIDByServerID[runtimeidentity.LeaseServerID(leaseID)] = leaseID
		if stackID := strings.TrimSpace(lease.Metadata["stack_id"]); stackID != "" {
			visibility.visibleLeaseIDsByStackID[stackID] = append(visibility.visibleLeaseIDsByStackID[stackID], leaseID)
		}
	}

	for stackID := range visibility.visibleLeaseIDsByStackID {
		sort.Strings(visibility.visibleLeaseIDsByStackID[stackID])
	}
	return visibility
}

func (v *managedRuntimeAttachmentVisibility) markConflict(leaseID string) {
	if _, visible := v.visibleLeaseByID[leaseID]; visible {
		v.conflicts[leaseID] = struct{}{}
	}
}

func (v *managedRuntimeAttachmentVisibility) markStackConflicts(stackID string) {
	for _, leaseID := range v.visibleLeaseIDsByStackID[strings.TrimSpace(stackID)] {
		v.markConflict(leaseID)
	}
}

func (v *managedRuntimeAttachmentVisibility) markHiddenTenantLeaseConflicts(tenantLeases []vmlease.Lease) {
	// A caller must not be allowed to prove a visible stack unattached while a
	// private active lease in the same tenant still protects it. Bind that
	// hidden fact only to caller-visible ids for the shared stack.
	for _, lease := range tenantLeases {
		leaseID := strings.TrimSpace(string(lease.ID))
		if _, visible := v.visibleLeaseByID[leaseID]; visible || !managedRuntimeLeaseActive(lease) {
			continue
		}
		v.markStackConflicts(lease.Metadata["stack_id"])
	}
}

func (v *managedRuntimeAttachmentVisibility) markWorkerConflict(worker controlplane.Worker, ownerID string) {
	ownerID = strings.TrimSpace(ownerID)
	rawLeaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(worker.Capabilities))
	rawServerID := stringFromAny(worker.Capabilities["server_id"])
	rawStackID := strings.TrimSpace(worker.StackID)
	foreignOrUnowned := strings.TrimSpace(worker.OwnerSubjectID) != ownerID

	lease, rawLeaseVisible := v.visibleLeaseByID[rawLeaseID]
	serverLeaseID, serverMatchesVisibleLease := v.visibleLeaseIDByServerID[rawServerID]

	if rawLeaseVisible {
		expectedServerID := runtimeidentity.LeaseServerID(rawLeaseID)
		authorityStackID := strings.TrimSpace(lease.Metadata["stack_id"])
		if foreignOrUnowned ||
			(rawServerID != "" && rawServerID != expectedServerID) ||
			(authorityStackID != "" && rawStackID != "" && rawStackID != authorityStackID) {
			v.markConflict(rawLeaseID)
		}
	}

	if serverMatchesVisibleLease && (foreignOrUnowned || !rawLeaseVisible || rawLeaseID != serverLeaseID) {
		v.markConflict(serverLeaseID)
	}
	// Stack-only evidence cannot select one lease when several visible leases
	// share the stack. Mark every candidate instead of silently accepting an
	// ambiguous destructive proof.
	if !rawLeaseVisible && !serverMatchesVisibleLease {
		v.markStackConflicts(rawStackID)
	}
}

func (v *managedRuntimeAttachmentVisibility) sortedConflictLeaseIDs() []string {
	leaseIDs := make([]string, 0, len(v.conflicts))
	for leaseID := range v.conflicts {
		leaseIDs = append(leaseIDs, leaseID)
	}
	sort.Strings(leaseIDs)
	return leaseIDs
}

func workerInventoryBindingSHA256(workers []map[string]any, activeLeaseIDs, inactiveLeaseIDs, duplicateLeaseIDs, attachmentConflictLeaseIDs []string, generationDigests []ksapi.ManagedRuntimeLeaseGenerationDigest) (string, error) {
	bindings := make([]map[string]any, 0, len(workers))
	for _, worker := range workers {
		bindings = append(bindings, map[string]any{
			"id":                                    worker["id"],
			"stack_id":                              worker["stack_id"],
			"lease_id":                              worker["lease_id"],
			"source":                                worker["source"],
			"runtime_lane":                          worker["runtime_lane"],
			"desired_state":                         worker["desired_state"],
			"managed_runtime_lease_authority_state": worker["managed_runtime_lease_authority_state"],
			"status":                                worker["status"],
			"created":                               worker["created"],
			"last_seen":                             worker["last_seen"],
			"decommissioned_at":                     worker["decommissioned_at"],
			"deleted_at":                            worker["deleted_at"],
		})
	}
	snapshot := struct {
		Workers                    []map[string]any                            `json:"workers"`
		ActiveLeaseIDs             []string                                    `json:"active_lease_ids"`
		InactiveLeaseIDs           []string                                    `json:"inactive_lease_ids"`
		DuplicateIDs               []string                                    `json:"duplicate_lease_ids"`
		AttachmentConflictLeaseIDs []string                                    `json:"attachment_conflict_lease_ids"`
		LeaseGenerationDigests     []ksapi.ManagedRuntimeLeaseGenerationDigest `json:"lease_generation_digests"`
	}{
		Workers:                    bindings,
		ActiveLeaseIDs:             activeLeaseIDs,
		InactiveLeaseIDs:           inactiveLeaseIDs,
		DuplicateIDs:               duplicateLeaseIDs,
		AttachmentConflictLeaseIDs: attachmentConflictLeaseIDs,
		LeaseGenerationDigests:     generationDigests,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func workerStoreResponse(worker controlplane.Worker) map[string]any {
	tags := ""
	if raw, ok := worker.Tags["raw"].(string); ok {
		tags = raw
	}
	leaseID := managedLeaseIDForWorker(worker)
	return map[string]any{
		"id":               worker.ID,
		"server_id":        workerServerID(worker, leaseID),
		"lease_id":         leaseID,
		"hostname":         worker.Hostname,
		"ip":               worker.IP,
		"os":               worker.OS,
		"arch":             worker.Arch,
		"stack_id":         worker.StackID,
		"approved":         worker.Approved,
		"approved_at":      worker.ApprovedAt,
		"last_seen":        worker.LastSeenAt,
		"created":          worker.CreatedAt,
		"cpu_cores":        worker.CPUCores,
		"ram_mb":           worker.RAMMB,
		"disk_gb":          worker.DiskGB,
		"gpu":              worker.GPU,
		"has_nvme":         worker.HasNVME,
		"has_hw_transcode": worker.HasHWTranscode,
		"docker_version":   worker.DockerVersion,
		"type":             worker.Type,
		"provider":         worker.Provider,
		"tags":             tags,
		"tenant_id":        worker.TenantID,
		"connected_at":     worker.CreatedAt,
		"status":           worker.Status,
		"source":           workerRegistryInventorySource,
		"assignable":       true,
	}
}

func managedLeaseIDForWorker(worker controlplane.Worker) string {
	leaseID := runtimeLeaseIDFromMetadata(worker.Capabilities)
	if leaseID == "" {
		return ""
	}
	if reportedServerID := stringFromAny(worker.Capabilities["server_id"]); reportedServerID != "" && reportedServerID != runtimeidentity.LeaseServerID(leaseID) {
		return ""
	}
	return leaseID
}

func workerServerID(worker controlplane.Worker, leaseID string) string {
	return firstNonEmpty(
		runtimeidentity.LeaseServerID(leaseID),
		stringFromAny(worker.Capabilities["server_id"]),
		runtimeServerIDForWorker(worker.ID),
	)
}

func preferManagedLeaseWorker(candidate, current controlplane.Worker) bool {
	candidateObservedAt := workerObservedAt(candidate)
	currentObservedAt := workerObservedAt(current)
	if !candidateObservedAt.Equal(currentObservedAt) {
		return candidateObservedAt.After(currentObservedAt)
	}
	return candidate.ID < current.ID
}

func workerObservedAt(worker controlplane.Worker) time.Time {
	if worker.LastSeenAt != nil {
		return worker.LastSeenAt.UTC()
	}
	if !worker.UpdatedAt.IsZero() {
		return worker.UpdatedAt.UTC()
	}
	return worker.CreatedAt.UTC()
}

type workerRegistrationRequest struct {
	Token          string  `json:"token"`
	Hostname       string  `json:"hostname"`
	OS             string  `json:"os"`
	Arch           string  `json:"arch"`
	CPU            float64 `json:"cpu_cores"`
	RAMMB          float64 `json:"ram_mb"`
	DiskGB         float64 `json:"disk_gb"`
	DockerVersion  string  `json:"docker_version"`
	Type           string  `json:"type"`
	Provider       string  `json:"provider"`
	Tags           string  `json:"tags"`
	HasNVME        bool    `json:"has_nvme"`
	HasHWTranscode bool    `json:"has_hw_transcode"`
	GPU            string  `json:"gpu"`
	// GuardPublicKey and AttemptID bind the registering Guard's host key. Both
	// are optional for legacy installers and required together otherwise.
	GuardPublicKey json.RawMessage `json:"guard_public_key,omitempty"`
	AttemptID      string          `json:"attempt_id,omitempty"`
	// PriorCustody is what the Guard still holds of earlier bindings and the
	// handoffs it completed (Guard G04). Absent for a Guard that predates it.
	PriorCustody *guardbinding.PriorCustody `json:"prior_custody,omitempty"`
}

const workerRegistrationMaxBodyBytes int64 = 64 << 10

type workerHeartbeatRequest struct {
	InstalledUpdateSupport *stackkitcommand.InstalledUpdateSupport `json:"installed_update_support,omitempty"`
	SourceEpoch            string                                  `json:"source_epoch"`
	SourceSequence         int64                                   `json:"source_sequence"`
	ObservedAt             time.Time                               `json:"observed_at"`
	CPUPercent             float64                                 `json:"cpu_percent"`
	MemoryUsedBytes        int64                                   `json:"memory_used_bytes"`
	MemoryTotalBytes       int64                                   `json:"memory_total_bytes"`
	DiskUsedBytes          int64                                   `json:"disk_used_bytes"`
	DiskTotalBytes         int64                                   `json:"disk_total_bytes"`
	UptimeSeconds          float64                                 `json:"uptime_seconds"`
	RuntimeConvergence     *runtimeconvergence.Snapshot            `json:"runtime_convergence,omitempty"`
	StackKitCapabilities   []string                                `json:"stackkit_capabilities,omitempty"`
	// GuardJournal is the additive durable-operations health of a Guard that
	// journals command intent and outcome; its absence marks a legacy Guard.
	GuardJournal *guardbinding.JournalHealth `json:"guard_journal,omitempty"`
	// GuardPosture is how the Guard is isolated and how its latest update went.
	GuardPosture *guardbinding.Posture `json:"guard_posture,omitempty"`
	// GuardTenantRebindStaged acknowledges the id of the tenant rebind offer
	// the Guard stored (guardidentity.TenantRebindOffer).
	GuardTenantRebindStaged string `json:"guard_tenant_rebind_staged,omitempty"`
	// StackKitHome is the StackKits home the Guard found on its server. It is
	// kept as an observation of that server and binds nothing.
	StackKitHome *nodehome.Observation `json:"stackkit_home,omitempty"`
	hostMaintenanceFacts
}

func (h workerRouteHandlers) register(e *httpx.Event) error {
	req, validationErr, ok := readWorkerRegistrationRequest(e)
	if !ok {
		return httpx.BadRequest(e, validationErr, nil)
	}

	return h.registerWithStore(e, req)
}

func (h workerRouteHandlers) registerWithStore(e *httpx.Event, req workerRegistrationRequest) error {
	now := time.Now().UTC()
	guard, guardProblem, guardOK := parseGuardRegistration(req)
	if !guardOK {
		return httpx.BadRequest(e, guardProblem, nil)
	}
	if guard != nil {
		if h.identityStore == nil {
			denyGuard(e, guardidentity.CodeIdentityUnavailable, "")
			return nil
		}
		// The key is bound only after its holder proves possession of it for
		// exactly this capability: a stolen capability cannot enrol a key the
		// thief does not hold the private half of (threat model F3).
		if !verifyGuardRegistrationProof(e, req.Token, guard, now) {
			return nil
		}
		// The same capability, attempt and key repeat a redemption whose
		// response was lost: replace the unconfirmed credential atomically.
		if handled, err := h.repeatGuardRegistration(e, req, *guard, now); handled {
			return err
		}
	}
	// Check the declared machine class before consuming the owner's capability.
	resolved, _, resolveErr := h.resolveStorePairingToken(e, req.Token)
	if resolveErr != nil || resolved == nil {
		return resolveErr
	}
	// A hypervisor pairing token admits only a Proxmox host. An ordinary
	// install-command token pasted into a Proxmox shell admits that host as a
	// substrate too: the owner minted the capability for this machine, and the
	// substrate class narrows what it may run (no StackKit commands) while
	// provider execution still waits for the owner's substrate binding.
	tokenSubstrate := nodehandoff.StringFromMap(resolved.Metadata, nodehandoff.KeyServerNodeRole) == "substrate"
	isSubstrate := req.Type == "substrate"
	if (tokenSubstrate && !isSubstrate) || (isSubstrate && (req.Provider != "proxmox" || req.OS != "linux" || runtimeLeaseIDFromMetadata(resolved.Metadata) != "")) {
		return httpx.BadRequest(e, "The machine class does not match the approved Node connection", nil)
	}
	// A server that still holds another tenant's command evidence, or presents
	// a handoff receipt, is checked before the owner's capability is consumed.
	keyThumbprint := ""
	if guard != nil {
		keyThumbprint = guard.thumbprint
	}
	handoffReceipts, admitted := h.admitPriorCustody(e, req.PriorCustody, resolved.TenantID, keyThumbprint)
	if !admitted {
		return nil
	}
	token, tokenHash, tokErr := h.claimStorePairingToken(e, req.Token, now)
	if tokErr != nil || token == nil {
		return tokErr
	}
	if isSubstrate && !tokenSubstrate {
		hostDeclared := hostDeclaredSubstratePairing(*token)
		token = &hostDeclared
	}

	// The pairing capability is single-use, but a failure that never issued an
	// enrollment credential must not burn it: a transient persistence or CA
	// failure releases the claim so the owner can retry the same token.
	enrollmentIssued := false
	defer func() {
		if enrollmentIssued || token == nil {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if releaseErr := h.wst.ReleasePairingTokenClaim(releaseCtx, token.TenantID, tokenHash); releaseErr != nil {
			logger.Default().Warn("worker_pairing_token_release_failed",
				"error", releaseErr,
				"tenant_id", token.TenantID,
				"stack_id", token.StackID,
			)
		}
	}()

	leaseID := runtimeLeaseIDFromMetadata(token.Metadata)
	workerID := workerStoreID(token.TenantID, tokenHash, req.Hostname)
	if leaseID != "" {
		workerID = workerStoreIDForLease(token.TenantID, leaseID)
	}
	if ownerErr := h.ensureStoreWorkerOwnership(e, *token, workerID); ownerErr != nil {
		return ownerErr
	}
	serverID := firstNonEmpty(runtimeidentity.LeaseServerID(leaseID), runtimeServerIDForWorker(workerID))
	if leaseID == "" && !isSubstrate {
		serverID = firstNonEmpty(
			plannedServerIDFromPairingToken(*token),
			h.plannedServerIDForStack(e.Request.Context(), token.TenantID, token.OwnerSubjectID, token.StackID, true),
			serverID,
		)
		workerID = h.existingPairingWorkerID(e.Request.Context(), *token, serverID, workerID)
		if guard != nil && plannedServerIDFromPairingToken(*token) == "" {
			if interrupted := h.interruptedGuardWorker(e.Request.Context(), *token, guard.thumbprint); interrupted != nil {
				workerID = interrupted.ID
				serverID = firstNonEmpty(stringFromAny(interrupted.Capabilities[workerFieldServerID]), serverID)
			}
		}
	}
	agentToken, agentTokenErr := h.issueRuntimeAgentToken()
	if agentTokenErr != nil || strings.TrimSpace(agentToken) == "" {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create runtime agent credential", nil)
	}

	handoffDigests, consumed := h.consumeHandoffReceipts(e, handoffReceipts, token.TenantID, workerID, keyThumbprint, now)
	if !consumed {
		return nil
	}
	registering := buildStoreWorker(*token, req, storeWorkerContext{
		workerID:  workerID,
		serverID:  serverID,
		tokenHash: tokenHash,
		agentHash: workerauth.SHA256Hex(agentToken),
		clientIP:  getClientIP(e),
		now:       now,
	})
	if len(handoffDigests) > 0 {
		if registering.Capabilities == nil {
			registering.Capabilities = map[string]any{}
		}
		registering.Capabilities[workerFieldTenantHandoffReceipts] = handoffDigests
	}
	worker, err := h.enrollRegisteringWorker(e.Request.Context(), registering, serverID, leaseID, now)
	if err != nil {
		httpx.RecordDependencyFailure(e, "workers.register.persist", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist worker enrollment", nil)
	}
	var guardIdentity *guardEnrollmentIdentity
	if guard != nil {
		// The key is bound together with the credential that was just stored:
		// the worker row may predate this redemption and keep an older hash.
		issued, issueErr := h.identityStore.IssueWorkerIdentity(e.Request.Context(), controlplane.WorkerIdentityIssue{
			TenantID: worker.TenantID, WorkerID: worker.ID, AttemptID: guard.attemptID,
			PairingTokenHash: tokenHash, Thumbprint: guard.thumbprint, PublicKeyJWK: guard.publicKeyJWK,
			CredentialSHA256: workerauth.SHA256Hex(agentToken), IssuedAt: now,
		})
		if issueErr != nil {
			httpx.RecordDependencyFailure(e, "workers.register.guard_identity", issueErr)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to bind the Guard identity key", nil)
		}
		guardIdentity = &guardEnrollmentIdentity{State: issued.State, AttemptID: issued.AttemptID, Thumbprint: issued.Thumbprint}
	}
	var issuedIdentity *grpcserver.IssuedIdentity
	if h.agentIdentityIssuer != nil {
		commandClasses := []string{"health_check", "get_logs", "stackkit"}
		if isSubstrate {
			commandClasses = []string{"health_check", "get_logs"}
		}
		issuedIdentity, err = h.agentIdentityIssuer.IssueAgentIdentity(e.Request.Context(), grpcserver.IssueRequest{
			TenantID:              worker.TenantID,
			AgentID:               worker.ID,
			AllowedCommandClasses: commandClasses,
			EnrolledBy:            "pairing-redemption",
		})
		if err != nil {
			httpx.RecordDependencyFailure(e, "workers.register.agent_identity", err)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to issue runtime agent identity", nil)
		}
	}
	accepted := worker.Approved && worker.Status == "approved"
	// The worker row and its agent identity are persisted: the redemption is
	// complete and the single-use claim must never be released from here on.
	enrollmentIssued = true
	if !isSubstrate {
		captureServerConnected(worker.OwnerSubjectID, leaseID)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return h.writeWorkerEnrollmentResponse(e, workerEnrollmentContext{
		WorkerID:       worker.ID,
		GuardRole:      worker.Type,
		ServerID:       serverID,
		RuntimeAgentID: worker.ID,
		TenantID:       worker.TenantID,
		OwnerID:        worker.OwnerSubjectID,
		StackID:        worker.StackID,
		LeaseID:        leaseID,
		Accepted:       accepted,
		AgentToken:     agentToken,
		GRPCIdentity:   issuedIdentity,
		GuardIdentity:  guardIdentity,
	})
}

// repeatGuardRegistration answers a repeated redemption of a pairing capability
// whose key binding is still unconfirmed. It reports handled=false when the
// capability has no binding yet, so the ordinary first redemption proceeds.
func (h workerRouteHandlers) repeatGuardRegistration(e *httpx.Event, req workerRegistrationRequest, guard guardRegistration, now time.Time) (bool, error) {
	parsed, parseErr := pairingtoken.Parse(req.Token)
	if parseErr != nil || parsed.Legacy || parsed.TenantID == "" {
		return false, nil
	}
	ctx := e.Request.Context()
	identity, err := h.identityStore.GetWorkerIdentityByPairing(ctx, parsed.TenantID, parsed.TokenHash)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "workers.register.pairing_identity", err)
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to validate pairing token", nil)
	}
	if identity.State != controlplane.WorkerIdentityIssuedUnconfirmed ||
		identity.AttemptID != guard.attemptID || identity.Thumbprint != guard.thumbprint {
		return true, httpx.Unauthorized(e, "Token already used")
	}
	deadline := identity.IssuedAt.Add(controlplane.WorkerIdentityRedemptionWindow)
	if token, tokenErr := h.wst.GetPairingTokenByHash(ctx, parsed.TenantID, parsed.TokenHash); tokenErr == nil && token != nil &&
		token.ExpiresAt != nil && token.ExpiresAt.Before(deadline) {
		deadline = *token.ExpiresAt
	}
	worker, workerErr := h.wst.GetWorker(ctx, parsed.TenantID, identity.WorkerID)
	if workerErr != nil || worker == nil {
		httpx.RecordDependencyFailure(e, "workers.register.reissue_worker", workerErr)
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist worker enrollment", nil)
	}
	agentToken, tokenErr := h.issueRuntimeAgentToken()
	if tokenErr != nil || strings.TrimSpace(agentToken) == "" {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create runtime agent credential", nil)
	}
	reissued, reissueErr := h.identityStore.ReissueUnconfirmedWorkerIdentity(ctx, controlplane.WorkerIdentityReissue{
		TenantID: parsed.TenantID, WorkerID: identity.WorkerID, AttemptID: guard.attemptID,
		PairingTokenHash: parsed.TokenHash, Thumbprint: guard.thumbprint,
		NewCredentialSHA256: workerauth.SHA256Hex(agentToken), Now: now, Deadline: deadline,
	})
	switch {
	case errors.Is(reissueErr, controlplane.ErrWorkerIdentityWindowClosed):
		return true, httpx.Unauthorized(e, "Token expired")
	case errors.Is(reissueErr, controlplane.ErrConflict), errors.Is(reissueErr, controlplane.ErrNotFound):
		return true, httpx.Unauthorized(e, "Token already used")
	case reissueErr != nil:
		httpx.RecordDependencyFailure(e, "workers.register.reissue_identity", reissueErr)
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist worker enrollment", nil)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return true, h.writeWorkerEnrollmentResponse(e, workerEnrollmentContext{
		WorkerID: worker.ID, GuardRole: worker.Type, ServerID: stringFromAny(worker.Capabilities[workerFieldServerID]),
		RuntimeAgentID: worker.ID, TenantID: worker.TenantID, OwnerID: worker.OwnerSubjectID, StackID: worker.StackID,
		LeaseID: runtimeLeaseIDFromMetadata(worker.Capabilities), Accepted: worker.Approved,
		AgentToken: agentToken,
		GuardIdentity: &guardEnrollmentIdentity{
			State: reissued.State, AttemptID: reissued.AttemptID, Thumbprint: reissued.Thumbprint,
		},
	})
}

// existingPairingWorkerID keeps a repeated owner-approved pairing bound to the
// worker identity already attached to the planned server. Pairing-token hashes
// are intentionally one-use and therefore cannot be the identity authority for
// re-enrollment; tenant, owner, stack and server bindings remain fail-closed.
func (h workerRouteHandlers) existingPairingWorkerID(ctx context.Context, token controlplane.PairingToken, serverID, fallback string) string {
	if h.serverStore == nil || strings.TrimSpace(serverID) == "" {
		return fallback
	}
	server, err := h.serverStore.GetServerRuntime(ctx, token.TenantID, serverID)
	if err != nil || server == nil || strings.TrimSpace(server.WorkerID) == "" ||
		server.TenantID != token.TenantID || server.OwnerSubjectID != token.OwnerSubjectID || server.StackID != token.StackID {
		return fallback
	}
	return strings.TrimSpace(server.WorkerID)
}

// resolveStorePairingToken resolves the pairing capability within the tenant
// encoded by current tokens. Retired opaque tokens retain a bounded global
// fallback for legacy stores; FORCE RLS intentionally makes that fallback miss
// in the canonical Postgres runtime, so the UI must issue a fresh current token.
func (h workerRouteHandlers) resolveStorePairingToken(e *httpx.Event, rawToken string) (*controlplane.PairingToken, string, error) {
	parsed, parseErr := pairingtoken.Parse(rawToken)
	if parseErr != nil {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	token, err := h.wst.GetPairingTokenByHash(e.Request.Context(), parsed.TenantID, parsed.TokenHash)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	if err != nil || token == nil {
		httpx.RecordDependencyFailure(e, "workers.register.pairing_lookup", err)
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to validate pairing token", nil)
	}
	if parsed.TenantID != "" && token.TenantID != parsed.TenantID {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	if token.Status != "active" || token.UsedAt != nil {
		return nil, "", httpx.Unauthorized(e, "Token already used")
	}
	if token.ExpiresAt != nil && !token.ExpiresAt.After(time.Now().UTC()) {
		return nil, "", httpx.Unauthorized(e, "Token expired")
	}
	if token.OwnerSubjectID == "" {
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Token missing user", nil)
	}
	return token, parsed.TokenHash, nil
}

// claimStorePairingToken is the authorization boundary for enrollment. Current
// tokens carry the tenant scope needed for the store's atomic compare-and-swap;
// retired opaque tokens must be replaced through the UI before registration.
func (h workerRouteHandlers) claimStorePairingToken(e *httpx.Event, rawToken string, claimedAt time.Time) (*controlplane.PairingToken, string, error) {
	parsed, parseErr := pairingtoken.Parse(rawToken)
	if parseErr != nil || parsed.Legacy {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	token, err := h.wst.ClaimPairingToken(e.Request.Context(), parsed.TenantID, parsed.TokenHash, claimedAt)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	if err != nil || token == nil {
		httpx.RecordDependencyFailure(e, "workers.register.pairing_claim", err)
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to claim pairing token", nil)
	}
	if token.TenantID != parsed.TenantID || token.TokenHash != parsed.TokenHash || token.Status != "used" || token.UsedAt == nil {
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to claim pairing token", nil)
	}
	if token.OwnerSubjectID == "" {
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Token missing user", nil)
	}
	return token, parsed.TokenHash, nil
}

// ensureStoreWorkerOwnership rejects re-registration of an existing worker that
// is already claimed by a different owner. A missing worker is not an error.
func (h workerRouteHandlers) ensureStoreWorkerOwnership(e *httpx.Event, token controlplane.PairingToken, workerID string) error {
	existing, err := h.wst.GetWorker(e.Request.Context(), token.TenantID, workerID)
	if err != nil {
		return nil
	}
	if existing.OwnerSubjectID != "" && existing.OwnerSubjectID != token.OwnerSubjectID {
		return httpx.Forbidden(e, "Not allowed")
	}
	return nil
}

var tokenOnlyRegistrationKeys = []string{
	runtimeLeaseIDKey, "runtime_lease_id", "planned_server_id", "spec_node_id",
	"provider_operation_id", guardbootstrap.MetadataOperationID, guardbootstrap.MetadataCloudInitSHA256,
}

var substrateOmittedRegistrationKeys = []string{
	nodehandoff.KeyRequestedServices, "stackkit_foundation",
	nodehandoff.KeyServerRemoteHost, nodehandoff.KeyServerRemoteUser, nodehandoff.KeyServerRemotePort,
	nodehandoff.KeyServerRemoteAuthMethod, nodehandoff.KeyServerRemoteCredential,
	nodehandoff.KeyServerRemoteSSHKey, nodehandoff.KeyServerRemoteUseSudo,
}

// registrationTags drops the free-form registration tags a host may not
// supply. Lease, planned-server, managed-bootstrap and hosting facts are
// written only when the owner's capability is minted; a hypervisor runs no
// StackKit and is never provisioned over SSH, so its tags cannot reintroduce
// the services or SSH facts its pairing omits.
func registrationTags(raw string, tokenMetadata map[string]any) string {
	refused := map[string]bool{nodehandoff.KeyRuntimeEnvironmentClass: true}
	for _, key := range tokenOnlyRegistrationKeys {
		refused[key] = true
	}
	if nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyServerNodeRole) == "substrate" {
		for _, key := range substrateOmittedRegistrationKeys {
			refused[key] = true
		}
	}
	kept := []string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, _, _ := strings.Cut(part, "=")
		if refused[strings.TrimSpace(key)] {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, ",")
}

// hostDeclaredSubstratePairing turns an ordinary pairing token redeemed by a
// Proxmox host into the same enrollment a hypervisor pairing token produces:
// no StackKit, no requested services, no planned stack server and no stack
// scope, so the host can never be selected as a StackKit target and stays
// pending like every hypervisor until the owner binds it.
func hostDeclaredSubstratePairing(token controlplane.PairingToken) controlplane.PairingToken {
	metadata := make(map[string]any, len(token.Metadata)+1)
	for key, value := range token.Metadata {
		metadata[key] = value
	}
	for _, key := range append([]string{"spec_node_id", "planned_server_id"}, substrateOmittedRegistrationKeys...) {
		delete(metadata, key)
	}
	metadata[nodehandoff.KeyServerNodeRole] = "substrate"
	metadata[nodehandoff.KeyRequestedServices] = []string{}
	token.Metadata = metadata
	token.StackID = ""
	return token
}

// storeWorkerContext carries the derived (non-payload) values needed to build a
// control-plane Worker, keeping buildStoreWorker within the argument budget.
type storeWorkerContext struct {
	workerID  string
	serverID  string
	tokenHash string
	agentHash string
	clientIP  string
	now       time.Time
}

// buildStoreWorker maps a validated pairing token plus registration payload into
// the control-plane Worker upserted on registration.
func buildStoreWorker(token controlplane.PairingToken, req workerRegistrationRequest, ctx storeWorkerContext) controlplane.Worker {
	rawTags := registrationTags(req.Tags, token.Metadata)
	metadata := workerRegistrationMetadata(token.Metadata, rawTags)
	workerType := strings.TrimSpace(req.Type)
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		workerType = nodehandoff.WorkerTypeForNodeRole(role)
	}
	// The stored tags are parsed again by stack operations and deploy payloads,
	// so they hold only what registration may supply plus the token's facts.
	tags := nodehandoff.MergeTags(rawTags, metadata)
	resources := workerRegistrationResources(metadata)
	if ctx.agentHash != "" {
		if resources == nil {
			resources = map[string]any{}
		}
		resources["agent_token_sha256"] = ctx.agentHash
	}
	capabilities := workerRegistrationCapabilities(metadata)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	capabilities["server_id"] = firstNonEmpty(ctx.serverID, runtimeServerIDForWorker(ctx.workerID))
	capabilities["runtime_agent_id"] = ctx.workerID
	if leaseID := runtimeLeaseIDFromMetadata(metadata); leaseID != "" {
		capabilities[runtimeLeaseIDKey] = leaseID
		capabilities["server_id"] = runtimeidentity.LeaseServerID(leaseID)
	}
	// A stack-scoped pairing token is created by the stack owner
	// (createPairingTokenFromStore requires owning the stack) and is validated
	// active/unexpired/owner-bound before we reach here, so it IS the operator's
	// approval of a worker for that stack. Stamping the worker approved on the
	// spot puts the BYOS lane on par with the managed lane (which deploys off the
	// lease) — no redundant manual /approve click, no ErrNoAssignedWorkers. A
	// token without a stack scope stays pending: it cannot satisfy the
	// stack-assigned deploy filter anyway and must not be blanket-approved.
	status, approved, approvedAt := "pending", false, (*time.Time)(nil)
	if strings.TrimSpace(token.StackID) != "" {
		status, approved, approvedAt = "approved", true, &ctx.now
	}
	return controlplane.Worker{
		ID:             ctx.workerID,
		TenantID:       token.TenantID,
		InstanceID:     token.InstanceID,
		StackID:        token.StackID,
		Hostname:       req.Hostname,
		IP:             ctx.clientIP,
		OS:             req.OS,
		Arch:           req.Arch,
		TokenHash:      ctx.tokenHash,
		Status:         status,
		Approved:       approved,
		ApprovedAt:     approvedAt,
		LastSeenAt:     &ctx.now,
		CPUCores:       int(req.CPU),
		RAMMB:          int(req.RAMMB),
		DiskGB:         int(req.DiskGB),
		GPU:            req.GPU,
		HasNVME:        req.HasNVME,
		HasHWTranscode: req.HasHWTranscode,
		DockerVersion:  req.DockerVersion,
		Type:           workerType,
		Provider:       req.Provider,
		Tags:           map[string]any{"raw": tags},
		OwnerSubjectID: token.OwnerSubjectID,
		Capabilities:   capabilities,
		Resources:      resources,
	}
}

func workerRegistrationMetadata(tokenMetadata map[string]any, rawTags string) map[string]any {
	metadata := nodehandoff.MergeMetadata(tokenMetadata, nodehandoff.MetadataFromTags(registrationTags(rawTags, tokenMetadata)))
	// A hypervisor role is an owner-approved enrollment class, never a free-form tag.
	if nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole) == "substrate" && nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyServerNodeRole) != "substrate" {
		metadata[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyServerNodeRole))
	}
	// Hosting classification is owner-declared when the pairing token is minted;
	// an unauthenticated worker registration must never manufacture that evidence
	// through its free-form tags.
	if environmentClass := nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyRuntimeEnvironmentClass); environmentClass != "" {
		metadata[nodehandoff.KeyRuntimeEnvironmentClass] = environmentClass
	} else {
		delete(metadata, nodehandoff.KeyRuntimeEnvironmentClass)
	}
	if len(metadata) == 0 {
		return nil
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		metadata[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(role)
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		metadata[nodehandoff.KeyRequestedServices] = services
	}
	return metadata
}

func workerRegistrationCapabilities(metadata map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range managedBootstrapBinding(metadata) {
		out[key] = value
	}
	if environmentClass := strings.ToLower(nodehandoff.StringFromMap(metadata, nodehandoff.KeyRuntimeEnvironmentClass)); environmentClass != "" {
		out[nodehandoff.KeyRuntimeEnvironmentClass] = environmentClass
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		out[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(role)
		out["node_role"] = nodehandoff.NormalizeNodeRole(role)
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		out[nodehandoff.KeyRequestedServices] = services
		out["services"] = services
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func workerRegistrationResources(metadata map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{
		nodehandoff.KeyServerRemoteHost,
		nodehandoff.KeyServerRemoteUser,
		nodehandoff.KeyServerRemoteAuthMethod,
		nodehandoff.KeyServerRemoteCredential,
		nodehandoff.KeyServerRemoteSSHKey,
	} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			out[key] = value
		}
	}
	if port := nodehandoff.IntFromMap(metadata, nodehandoff.KeyServerRemotePort); port > 0 {
		out[nodehandoff.KeyServerRemotePort] = port
	}
	if nodehandoff.BoolFromMap(metadata, nodehandoff.KeyServerRemoteUseSudo) {
		out[nodehandoff.KeyServerRemoteUseSudo] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func workerStoreID(tenantID, tokenHash, hostname string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(tenantID),
		strings.TrimSpace(tokenHash),
		strings.ToLower(strings.TrimSpace(hostname)),
	}, "\x00")))
	return "worker_" + hex.EncodeToString(sum[:])[:24]
}

func workerStoreIDForLease(tenantID, leaseID string) string {
	return runtimeidentity.LeaseRuntimeAgentID(tenantID, leaseID)
}

func readWorkerRegistrationRequest(e *httpx.Event) (workerRegistrationRequest, string, bool) {
	var req workerRegistrationRequest
	body, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, workerRegistrationMaxBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return req, "Request body too large", false
		}
		return req, "Invalid request body", false
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return req, "Invalid request body", false
	}
	req.Token = strings.TrimSpace(req.Token)
	req.Hostname = strings.TrimSpace(req.Hostname)
	req.OS = strings.TrimSpace(req.OS)
	req.Arch = strings.TrimSpace(req.Arch)
	req.DockerVersion = strings.TrimSpace(req.DockerVersion)
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	req.Provider = strings.TrimSpace(req.Provider)
	req.Tags = strings.TrimSpace(req.Tags)
	req.GPU = strings.TrimSpace(req.GPU)
	if req.Token == "" {
		return req, "token is required", false
	}
	if req.Hostname == "" {
		return req, "hostname is required", false
	}
	return req, "", true
}

// approve approves a worker through the control-plane store.
func (h workerRouteHandlers) approve(e *httpx.Event) error {
	ownerID, authErr := requireWorkerOwner(e)
	if authErr != nil || ownerID == "" {
		return authErr
	}
	id := e.Request.PathValue("id")
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.approve")
	if tenantErr != nil {
		return tenantErr
	}
	_, err := h.wst.ApproveWorker(e.Request.Context(), tenantID, id, ownerID, time.Now().UTC())
	if err != nil {
		if err == controlplane.ErrNotFound {
			return httpx.NotFound(e, "Worker not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to approve worker", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{routeMessageField: "Worker approved"})
}

func requireWorkerOwner(e *httpx.Event) (string, error) {
	ownerID, err := requireAuth(e)
	if err != nil || ownerID == "" {
		return "", err
	}
	return ownerID, nil
}

// requireBindingKey is the strict-mode boot gate for Guard command-binding
// signing (threat model F1).
func requireBindingKey(strict, haveKey bool) error {
	if strict && !haveKey {
		return errors.New(workerauth.StrictSecretEnv + " requires " + auth.EncryptionKeyEnvVar + " so Guard command bindings are signed")
	}
	return nil
}
