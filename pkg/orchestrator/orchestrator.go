// Package orchestrator provides the central orchestration layer for kombifyHomelab.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// ErrNoAssignedWorkers is retained as the public compatibility sentinel for a
// deploy without any current canonical Guard runtime target. Approval or a
// managed lease alone never satisfies this rollout gate.
var ErrNoAssignedWorkers = errors.New("no connected Guard runtime assigned to stack")

// ErrDeployRuntimeEvidenceUnavailable distinguishes a missing or failing
// canonical runtime store from a healthy store that proves no connected target.
var ErrDeployRuntimeEvidenceUnavailable = errors.New("canonical deploy runtime evidence unavailable")

// ErrManagedLeaseReconciliationDurabilityUnavailable keeps forced
// decommission fail-closed until reconcile_lease jobs have restart-safe,
// HA-fenced durable custody. Persisting an in-process queue projection is not
// enough because the current jobs table cannot safely reclaim a running
// provider side effect after process loss.
var ErrManagedLeaseReconciliationDurabilityUnavailable = errors.New("managed lease reconciliation durable custody unavailable")

// ErrManagedRuntimeLeaseNotNativeActive keeps rollout fail-closed when a
// stack still references historical, unbound, expired, or otherwise inactive
// lease inventory. Only an explicitly bound Homelab provider-control lease
// may become a rollout target.
var ErrManagedRuntimeLeaseNotNativeActive = errors.New("managed runtime lease is not native-active")

const (
	persistentJobTypeProvision  = "provision"
	persistentJobTypeDeploy     = "deploy"
	persistentJobTypeDestroy    = "destroy"
	persistentStatePending      = "pending"
	persistentStateRunning      = "running"
	persistentStateProvisioning = "provisioning"
	persistentStateError        = "error"
	stackOwnerIDField           = "owner_id"
	stackTenantIDField          = "tenant_id"
	runtimeFieldLane            = "runtime_lane"
	runtimeFieldConnectionMode  = "server_connection_mode"
	runtimeFieldInstallCommand  = "server_install_command_required"
	runtimeFieldIONOSDatacenter = "ionos_datacenter"
	runtimeFieldLeaseID         = "lease_id"
	runtimeFieldLeaseProvider   = "lease_provider"
	runtimeFieldOfferingID      = "runtime_offering_id"
	runtimeFieldProviderRegion  = "provider_region"
	runtimeFieldProvisionMode   = "server_provisioning_mode"
	runtimeFieldSimProviderID   = "simulate_provider_id"
	runtimeFieldNodeLifecycle   = "simulate_node_lifecycle"
	runtimeFieldBillingCadence  = "billing_cadence"
	runtimeFieldDesiredState    = "desired_state"
	runtimeFieldVerification    = "verification_status"
	runtimeFieldPrivateIP       = "runtime_private_ip"
	runtimeFieldSSHHost         = "runtime_ssh_host"
	runtimeFieldSSHUser         = "runtime_ssh_user"
	runtimeFieldSSHPort         = "runtime_ssh_port"
	runtimeFieldStackKitRef     = "stackkit_catalog_ref"
	runtimeLaneMonthly          = "monthly-runtime"
	runtimeConnectionManaged    = "managed-subscription"
	runtimeProvisionKombify     = "kombify-cloud"
	runtimeRoleFoundation       = "foundation"
	runtimeRoleMain             = "main"
	stackModeEasy               = "easy"
	targetTypeStack             = "stack"
)

// Orchestrator coordinates job execution with canonical control-plane state.
type Orchestrator struct {
	queue                    *jobs.Queue
	log                      *logger.Logger
	cfg                      Config
	stackStore               controlplane.StackStore
	jobStore                 controlplane.JobStore
	workerStore              controlplane.WorkerStore
	walletStore              controlplane.WalletStore
	kombifyWallet            *kombifywallet.Client
	driftStore               controlplane.DriftResultStore
	activityStore            controlplane.ActivityStore
	registry                 controlplane.RegistryStore
	leaseLister              ManagedRuntimeLeaseLister
	routingStore             stackrouting.Store
	stackKitCommander        jobs.StackKitCommandSender
	stackKitLifecycleConfig  jobs.StackKitLifecycleConfig
	offlineServers           OfflineServerAuthority
	offlineDisconnect        func(agentID string) error
	applicationAuthorize     func(context.Context, string, string, string) error
	useCaseInspectAuthorize  func(context.Context, string, string, string) error
	connectorReadAuthorize   func(context.Context, string, string, string) error
	managedStackKitInventory jobs.ManagedStackKitInventoryBuilder
	terminalJobObservers     []TerminalJobObserver
	// applicationMoveNotices records the owner's move notices (section 11
	// of APPLICATION-MOVE-UNWIND.md); nil produces none.
	applicationMoveNotices notifications.ProductEventEnqueuer
	// lateHomeReturns tells how an update ended after its job had ended
	// (late_home_return.go).
	lateHomeReturns func(context.Context, jobs.JobSnapshot) error
	// homeChangeNotReturned tells that a repair or a change set did not arrive
	// back (ConfigureLateHomeReturns).
	homeChangeNotReturned func(context.Context, jobs.JobSnapshot) error
	// homeRestore lets a deploy bring a lost home back from its copy.
	homeRestore jobs.HomeRestoreAuthority
	// addressEnrollment is nil on an installation that gives no kombify.me
	// addresses to homes on a person's own server.
	addressEnrollment *meenrollment.Service
	// homeRestoreSweep brings the open restores on.
	homeRestoreSweep func(context.Context)
	now              func() time.Time
	// mu guards configuration mutation. Lifecycle dispatch takes the read
	// side for its duration so unrelated stacks dispatch concurrently while a
	// late Configure* call still waits for every in-flight dispatch.
	mu         sync.RWMutex
	stackLocks stackLockTable
	// jobPersistGuards orders this process's durable writes per job
	// (jobPersistGuard).
	jobPersistGuards sync.Map
	// pendingRefusals remembers which waiting jobs the recovery pass has
	// already reported as not runnable.
	pendingRefusals sync.Map
	durableResumeMu sync.Mutex
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup // Track active goroutines for graceful shutdown
}

// stackLockTable serializes lifecycle dispatch per stack without serializing
// unrelated stacks. The durable per-stack execution claim in the job store
// remains the cross-replica barrier; this table only keeps same-process
// dispatches from racing into that claim.
type stackLockTable struct {
	mu    sync.Mutex
	locks map[string]*stackLockEntry
}

type stackLockEntry struct {
	mu   sync.Mutex
	refs int
}

// lock acquires the per-stack lock and returns its release function. An empty
// key falls back to a shared lock so a malformed request cannot bypass
// serialization.
func (t *stackLockTable) lock(key string) func() {
	key = strings.TrimSpace(key)
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*stackLockEntry{}
	}
	entry, ok := t.locks[key]
	if !ok {
		entry = &stackLockEntry{}
		t.locks[key] = entry
	}
	entry.refs++
	t.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		t.mu.Lock()
		entry.refs--
		if entry.refs <= 0 {
			delete(t.locks, key)
		}
		t.mu.Unlock()
	}
}

// Config holds orchestrator configuration.
type Config struct {
	// BaseContext carries process-wide values into the orchestrator's own
	// lifetime and every queued job, such as the hosted system database route
	// (tenantcontext.WithSystemDatabase). Cancelling it does not stop the
	// orchestrator; Stop does. Nil is context.Background().
	BaseContext    context.Context
	Workers        int
	WorkDir        string
	RuntimeActions jobs.RuntimeActions
	// JobTypeFilter partitions existing durable jobs between process profiles.
	// Nil keeps the ordinary native combined runtime. SQL principals still own
	// authorization; this filter never grants a database capability.
	JobTypeFilter func(jobs.JobType) bool
	// RemoteCopies records the copy a paid plan adds to a home's backup.
	// Without it no backup job runs.
	RemoteCopies jobs.RemoteCopyLedger
	// RestoreChecks admits a scheduled restore test right before it writes its
	// copy. Nil lets none run.
	RestoreChecks jobs.RestoreCheckGate
	// BackupDecommissioner revokes the off-site backup token of a destroyed
	// stack and starts its retention clock.
	BackupDecommissioner jobs.BackupDecommissioner
	// OriginCertificates issues, re-issues and revokes the managed kombify.me
	// origin certificate (ADR-0047). Nil fails managed kombify.me rollouts closed.
	OriginCertificates *originca.Service
	// AdvancedIssuer is the installation's Advanced capability issuer. Managed
	// rollouts import its trust bundle on every host; nil fails them closed.
	AdvancedIssuer jobs.AdvancedIssuer
	// AutomaticUpdates supplies the authority for explicit automatic update
	// reservations and recovery. Wiring it does not schedule any updates.
	AutomaticUpdates *appupdateauthority.PostgresStore
	StackStore       controlplane.StackStore
	JobStore         controlplane.JobStore
	WorkerStore      controlplane.WorkerStore
	WalletStore      controlplane.WalletStore
	DriftStore       controlplane.DriftResultStore
	ActivityStore    controlplane.ActivityStore
	RegistryStore    controlplane.RegistryStore
	LeaseLister      ManagedRuntimeLeaseLister
	RoutingStore     stackrouting.Store
	// SpecFiles keeps the stacks' managed spec files in the control-plane
	// database; nil keeps them on the local disk only.
	SpecFiles                jobs.SpecFileStore
	StackKitCommander        jobs.StackKitCommandSender
	CustomerRegistryIssuer   jobs.CustomerRegistryIssuer
	ManagedStackKitInventory jobs.ManagedStackKitInventoryBuilder
	// FederationBindingIssuer issues the inter-site link binding of a managed
	// Modern deployment; nil refuses every Modern rollout before its first
	// command (link_issuer_unavailable).
	FederationBindingIssuer jobs.FederationBindingIssuer
	PortInventory           portinventory.LifecycleAuthority
	// OfflineServers reads the canonical server projection and ends the custody of a
	// server the owner confirmed gone when a destroy removes its stack. Nil keeps
	// the destroy of every stack on the node-side removal.
	OfflineServers OfflineServerAuthority
	// RemoteEnrollment drives the durable connect-remote enrollment job. It is
	// late-bound by ConfigureRemoteEnrollment once route custody is wired.
	RemoteEnrollment jobs.RemoteEnrollmentExecutor
	// SupportReplacement wires the closed Memory Cube S support-replacement
	// store and step operators.
	SupportReplacement *jobs.SupportReplacementConfig
	// Now is an optional clock used only by durable recovery admission. Queue
	// execution retains wall-clock timestamps; injecting this clock lets the
	// stale-heartbeat fence be deterministically verified without sleeping.
	Now func() time.Time
	// RolloutRetrySpecValidator serves repair and direct lifecycle candidates
	// through the same pinned CLI acceptance boundary.
	// Nil resolves production custody from the configured release pin.
	RolloutRetrySpecValidator specv2.SpecValidator
	// KombifyWallet is the central kombify Wallet client. When set, StackKit
	// outputs are saved there and the legacy WalletStore is never written; nil
	// keeps the legacy sync.
	KombifyWallet *kombifywallet.Client
	// WalletHostAuthority is the Wallet's public delivering key. With
	// KombifyWallet it lets ai_provider seal a Wallet item to a node; without
	// it that operation fails closed.
	WalletHostAuthority *kombifywallet.HostAuthority
	// TransferRelay mints single-use HTTPS ciphertext relay slots for native
	// application relocations when either node sits behind NAT.
	TransferRelay jobs.TransferRelay
}

type ManagedRuntimeLeaseLister interface {
	GetInventory(ctx context.Context, tenantID string, id vmlease.LeaseID) (*vmleases.LeaseInventoryRecord, error)
	ListInventoryByTenant(ctx context.Context, tenantID string) ([]vmleases.LeaseInventoryRecord, error)
}

type ProvisionStackOptions struct {
	AutoDeploy           bool
	OwnerSpecBootstrap   *jobs.OwnerSpecBootstrap
	IdempotencyKey       string
	RequestContext       context.Context
	TenantID             string
	OwnerID              string
	StackName            string
	PreparedManagedLease *jobs.ManagedLeaseRequest
	CustomerGuest        *jobs.CustomerGuestBinding
	RequiredLeaseID      string
	RequiredServerID     string
	// ExistingServerID fences a first install to the enrolled server selected
	// by the wizard; managed-runtime lease requirements remain independent.
	ExistingServerID      string
	RoutingRevision       int64
	RoutingIdempotencyKey string
	OfflineRemoval        *OfflineRemovalRequest
	// ServerDisposition is what the person was told a destroy does to the
	// servers (ServerDispositionKept or ServerDispositionDeleted); empty when
	// the caller stated nothing.
	ServerDisposition        string
	enrollmentResumeJobID    string
	enrollmentResumeAt       string
	enrollmentResumeKind     string
	enrollmentResumeKey      string
	enrollmentResumeNewID    string
	rolloutRetryJobID        string
	rolloutRetryKey          string
	rolloutRetryNewID        string
	rolloutRetryCandidateSHA string
	rolloutRetryCandidate    map[string]any
	rolloutRetryIntent       map[string]any
	// modernChange is the accepted wizard change a Modern rollout carries out
	// (jobs.ModernChangeField).
	modernChange *jobs.ModernChange
	// rolloutRetryModern is the Modern rollout record of the validated failed
	// source job (jobs.ModernRolloutField); the retry resumes from it.
	rolloutRetryModern      map[string]any
	rolloutRetryCurrentHash string
	// rolloutRetrySettlement marks the owner's settlement of a legacy
	// privileged route (rollout_retry_candidate.go).
	rolloutRetrySettlement bool
	// rolloutRetryNodeBound marks a Modern retry that has no lease of its own.
	// The command channel is the recorded Home agent, and the retry is bound
	// to the recorded agent and server of both nodes.
	rolloutRetryNodeBound   bool
	rolloutRetryHomeServer  string
	rolloutRetryHomeAgent   string
	rolloutRetryCloudServer string
	rolloutRetryCloudAgent  string
}

type orchestratorStack struct {
	id                 string
	stackKitInstanceID string
	name               string
	status             string
	driftStatus        string
	ownerID            string
	tenantID           string
	config             map[string]any
	runtimeSummary     map[string]any
}

func (o *Orchestrator) effectiveStackStore() controlplane.StackStore {
	if o.stackStore != nil {
		return o.stackStore
	}
	if store, ok := o.jobStore.(controlplane.StackStore); ok {
		return store
	}
	return nil
}

// DefaultConfig returns a sensible default configuration.
func DefaultConfig() *Config {
	return &Config{
		Workers: workerCountFromEnvironment(),
		WorkDir: "data/provision",
	}
}

// workerCountFromEnvironment keeps the historical four workers as the default
// and lets a deployment size its in-process job pool without a code change.
// The bound stays finite: an unbounded pool would multiply provider and
// control-plane pressure per replica.
func workerCountFromEnvironment() int {
	const (
		defaultWorkers = 4
		maxWorkers     = 64
	)
	raw := strings.TrimSpace(os.Getenv("HOMELAB_JOB_WORKERS"))
	if raw == "" {
		return defaultWorkers
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 || parsed > maxWorkers {
		return defaultWorkers
	}
	return parsed
}

// New creates an Orchestrator backed by the canonical stores in Config.
func New(cfg *Config, log *logger.Logger) *Orchestrator {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	if log == nil {
		log = logger.Default()
	}

	base := context.Background()
	if cfg.BaseContext != nil {
		base = context.WithoutCancel(cfg.BaseContext)
	}
	ctx, cancel := context.WithCancel(base)

	o := &Orchestrator{
		queue:                    jobs.NewQueueContext(base, cfg.Workers, log),
		log:                      log.WithComponent("orchestrator"),
		cfg:                      *cfg,
		stackStore:               cfg.StackStore,
		jobStore:                 cfg.JobStore,
		workerStore:              cfg.WorkerStore,
		walletStore:              cfg.WalletStore,
		kombifyWallet:            cfg.KombifyWallet,
		driftStore:               cfg.DriftStore,
		activityStore:            cfg.ActivityStore,
		registry:                 cfg.RegistryStore,
		leaseLister:              cfg.LeaseLister,
		routingStore:             cfg.RoutingStore,
		stackKitCommander:        cfg.StackKitCommander,
		offlineServers:           cfg.OfflineServers,
		managedStackKitInventory: cfg.ManagedStackKitInventory,
		now:                      cfg.Now,
		ctx:                      ctx,
		cancel:                   cancel,
	}
	if o.now == nil {
		o.now = func() time.Time { return time.Now().UTC() }
	}
	if o.jobStore != nil {
		o.queue.SetExecutionClaimer(o.claimDurableJobExecution)
		o.queue.SetExecutionSnapshotSyncer(o.syncDurableJobExecutionSnapshot)
		o.queue.SetExecutionAdmission(o.admitJobBesideSettlement)
	}

	// Register default handlers.
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(cfg.RuntimeActions))

	return o
}

// provisionConfig keeps every handler registration on the same control-plane
// reconciliation boundary. In particular, an explicit destroy that finds no
// local workspace must not leave its independently stored stack card behind.
func (o *Orchestrator) provisionConfig(actions jobs.RuntimeActions) *jobs.ProvisionConfig {
	if o == nil {
		return &jobs.ProvisionConfig{RuntimeActions: actions}
	}
	return &jobs.ProvisionConfig{
		WorkDir:                      o.cfg.WorkDir,
		RuntimeActions:               actions,
		RecordManagedProvider:        o.recordManagedProvider,
		StackKitCommander:            o.stackKitCommander,
		StackKitLifecycle:            o.stackKitLifecycleConfig,
		ManagedStackKitInventory:     o.managedStackKitInventory,
		StackKitNodeAgents:           o.resolveStackKitNodeAgent,
		StackKitServerPublicIPv4:     o.stackKitServerPublicIPv4,
		FederationBindingIssuer:      o.cfg.FederationBindingIssuer,
		PortInventory:                o.cfg.PortInventory,
		RequestHostInventory:         o.requestHostInventory,
		RoutingStore:                 o.routingStore,
		SpecFiles:                    o.cfg.SpecFiles,
		AutoDeployAdmission:          o.admitProvisionAutoDeploy,
		RemoteCopies:                 o.cfg.RemoteCopies,
		AdvancedIssuer:               o.cfg.AdvancedIssuer,
		BackupNodeResolver:           o.resolveBackupNode,
		BackupDecommissioner:         o.cfg.BackupDecommissioner,
		OwnHomeAddress:               o.ownHomeAddress,
		PendingHomeAddress:           o,
		AddressRelease:               o.ReleaseAddress,
		AddressKeep:                  o.keepAddress,
		OriginCertificates:           o.cfg.OriginCertificates,
		NoWorkspaceDestroyReconciler: o.reconcileNoWorkspaceDestroy,
		OfflineServerRetirer:         o.retireOfflineServer,
		DestroyReadmission:           o.readmitDestroy,
		FederationLinks:              o.federationLinkReader(),
		RemoteEnrollment:             o.cfg.RemoteEnrollment,
		SupportReplacement:           o.cfg.SupportReplacement,
	}
}

func (o *Orchestrator) claimDurableJobExecution(ctx context.Context, claim jobs.ExecutionClaim) error {
	if !o.ownsJobType(claim.JobType) {
		return jobs.ErrExecutionClaimFenced
	}
	if o.jobStore == nil || strings.TrimSpace(claim.TenantID) == "" {
		return nil
	}
	if _, err := o.jobStore.StartJob(ctx, claim.TenantID, claim.JobID, claim.StartedAt); err != nil {
		if errors.Is(err, controlplane.ErrNodeUnderMaintenance) {
			return fmt.Errorf("%w: %s", jobs.ErrExecutionNodeMaintenance, claim.TargetID)
		}
		if errors.Is(err, controlplane.ErrStackExecutionBusy) {
			return fmt.Errorf("%w: %s", jobs.ErrExecutionTargetBusy, claim.TargetID)
		}
		if errors.Is(err, controlplane.ErrConflict) || errors.Is(err, controlplane.ErrNotFound) {
			return fmt.Errorf("%w: %s", jobs.ErrExecutionClaimFenced, claim.JobID)
		}
		return fmt.Errorf("claim durable job execution: %w", err)
	}
	return nil
}

// ConfigureRuntimeActions rewires job handlers with runtime integrations that
// become available after route/bootstrap setup, such as the VM Lease Authority.
func (o *Orchestrator) ConfigureRuntimeActions(actions jobs.RuntimeActions) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.cfg.RuntimeActions = actions
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(actions))
}

// ConfigureRemoteEnrollment late-binds the connect-remote enrollment executor
// once route custody (wallet, pairing store, origin) is wired, and re-registers
// the default handlers so the durable remote_enrollment type becomes runnable.
func (o *Orchestrator) ConfigureRemoteEnrollment(executor jobs.RemoteEnrollmentExecutor) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.cfg.RemoteEnrollment = executor
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(o.cfg.RuntimeActions))
}

// EnqueuePreparedJob admits an already-persisted pending job into this
// process's queue. Exact running/completed enrollment replays retain the durable
// outcome; the queue's execution claim stays the single authority for running it.
func (o *Orchestrator) EnqueuePreparedJob(job *jobs.Job, tenantID string) error {
	if o == nil || o.queue == nil || job == nil {
		return fmt.Errorf("orchestrator is not configured for prepared jobs")
	}
	unlockStack := o.stackLocks.lock(job.TargetID)
	defer unlockStack()
	if job.Type == jobs.JobTypeRemoteEnrollment {
		if dispatched, err := o.preparedEnrollmentAlreadyDispatched(job, tenantID); err != nil || dispatched {
			return err
		}
		if current, exists := o.queue.Get(job.ID); exists && !current.Snapshot().PersistenceSuppressed {
			snapshot := current.Snapshot()
			if snapshot.Payload["tenant_id"] != strings.TrimSpace(tenantID) || snapshot.Payload["owner_id"] != job.Payload["owner_id"] || snapshot.Payload["planned_server_id"] != job.Payload["planned_server_id"] || snapshot.TargetID != job.TargetID || snapshot.Type != job.Type {
				return fmt.Errorf("prepared enrollment identity conflict")
			}
			return nil
		}
		if err := o.enqueueWithSync(job, tenantID); err != nil {
			// Another process may claim/complete the pending row between the
			// read and admission. Only the same durable operation is a replay.
			if dispatched, readErr := o.preparedEnrollmentAlreadyDispatched(job, tenantID); readErr == nil && dispatched {
				return nil
			}
			return err
		}
		return nil
	}
	return o.enqueueWithSync(job, tenantID)
}

func (o *Orchestrator) preparedEnrollmentAlreadyDispatched(job *jobs.Job, tenantID string) (bool, error) {
	reader, ok := o.jobStore.(interface {
		GetJobForRecovery(context.Context, string, string) (*controlplane.Job, error)
	})
	if !ok {
		return false, fmt.Errorf("durable prepared enrollment recovery is unavailable")
	}
	tenantID = strings.TrimSpace(tenantID)
	snapshot := job.Snapshot()
	owner, ownerOK := snapshot.Payload["owner_id"].(string)
	server, serverOK := snapshot.Payload["planned_server_id"].(string)
	if tenantID == "" || !ownerOK || strings.TrimSpace(owner) == "" || !serverOK || strings.TrimSpace(server) == "" || snapshot.Payload["tenant_id"] != tenantID {
		return false, fmt.Errorf("%w: prepared enrollment identity required", controlplane.ErrConflict)
	}
	durable, err := reader.GetJobForRecovery(o.ctx, tenantID, snapshot.ID)
	if err != nil {
		return false, err
	}
	if durable == nil || durable.ID != snapshot.ID || durable.TenantID != tenantID || durable.StackID != snapshot.TargetID || durable.Type != string(snapshot.Type) || durable.Payload["tenant_id"] != tenantID || durable.Payload["owner_id"] != owner || durable.Payload["planned_server_id"] != server {
		return false, fmt.Errorf("%w: prepared enrollment identity conflict", controlplane.ErrConflict)
	}
	switch canonicalEnrollmentJobState(durable.State) {
	case persistentStateRunning, string(jobs.JobStateCompleted):
		return true, nil
	case persistentStatePending:
		return false, nil
	default:
		return false, fmt.Errorf("%w: prepared enrollment is no longer pending", controlplane.ErrConflict)
	}
}

// admitProvisionAutoDeploy is the read-only control-plane fence for the one
// remaining provision-to-deploy handoff. It reuses the same native lease and
// canonical Guard predicates as explicit and recovery deploys.
func (o *Orchestrator) admitProvisionAutoDeploy(ctx context.Context, req jobs.AutoDeployAdmissionRequest) error {
	if strings.TrimSpace(req.ExistingServerID) != "" {
		stack, err := o.findControlPlaneStackForJob(ctx, req.StackID, ProvisionStackOptions{TenantID: req.TenantID, OwnerID: req.OwnerID})
		if err != nil {
			return err
		}
		_, err = o.deployJobPayload(ctx, req.StackID, stack, ProvisionStackOptions{ExistingServerID: req.ExistingServerID})
		return err
	}
	stackID := strings.TrimSpace(req.StackID)
	tenantID := strings.TrimSpace(req.TenantID)
	ownerID := strings.TrimSpace(req.OwnerID)
	leaseID := strings.TrimSpace(req.LeaseID)
	if stackID == "" || tenantID == "" || ownerID == "" || leaseID == "" {
		return fmt.Errorf("%w: phase=identity reason=exact_binding_missing", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	if o.canonicalServerRuntimeStore() == nil || o.effectiveStackStore() == nil || o.leaseLister == nil {
		return fmt.Errorf("%w: phase=authority reason=canonical_store_unavailable", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	stack, err := o.findControlPlaneStackForJob(ctx, stackID, ProvisionStackOptions{
		TenantID:         tenantID,
		OwnerID:          ownerID,
		RequiredLeaseID:  leaseID,
		RequiredServerID: runtimeidentity.LeaseServerID(leaseID),
	})
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return fmt.Errorf("%w: phase=identity reason=stack_not_found", jobs.ErrAutoDeployAdmissionPrerequisite)
		}
		return fmt.Errorf("%w: %v", ErrDeployRuntimeEvidenceUnavailable, err)
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID {
		return fmt.Errorf("%w: phase=identity reason=owner_tenant_mismatch", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, leaseID)
	if err != nil {
		if errors.Is(err, stackrouting.ErrInvalid) || errors.Is(err, controlplane.ErrNotFound) {
			return fmt.Errorf("%w: phase=provider reason=lease_not_native_active", jobs.ErrAutoDeployAdmissionPrerequisite)
		}
		return fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
	}
	if lease == nil {
		return fmt.Errorf("%w: phase=provider reason=lease_not_native_active", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	serverID := runtimeidentity.LeaseServerID(leaseID)
	if serverID == "" {
		return fmt.Errorf("%w: canonical lease server id is unavailable", ErrDeployRuntimeEvidenceUnavailable)
	}
	runtimes, observedAt, err := o.canonicalDeployRuntimeEvidence(ctx, stack.id, stack)
	if err != nil {
		return err
	}
	if exactManagedRuntimeHasDeployEligibleRuntime(stack, leaseID, serverID, runtimes, observedAt) {
		return nil
	}
	for _, runtime := range runtimes {
		if runtime.ID != serverID || runtime.LeaseID != leaseID {
			continue
		}
		if runtime.TenantID != tenantID || runtime.OwnerSubjectID != ownerID || runtime.StackID != stackID {
			return fmt.Errorf("%w: phase=identity reason=server_binding_mismatch", jobs.ErrAutoDeployAdmissionPrerequisite)
		}
		if failure, ok := runtime.Metadata["guard_bootstrap_failure"].(map[string]any); ok && req.OperationID != "" {
			operationID, _ := failure["operation_id"].(string)
			reason, _ := failure["reason"].(string)
			observed, _ := failure["observed_at"].(string)
			failedAt, parseErr := time.Parse(time.RFC3339Nano, observed)
			deadline, bounded := ctx.Deadline()
			if operationID == req.OperationID && reason != "" && parseErr == nil && !failedAt.IsZero() &&
				!failedAt.After(observedAt) && bounded && observedAt.Before(deadline) && ctx.Err() == nil {
				return fmt.Errorf("%w: phase=bootstrap reason=%s", jobs.ErrAutoDeployAdmissionPrerequisite, reason)
			}
		}
		switch runtime.LifecycleState {
		case "failed", "decommissioning", "decommissioned", "archived":
			return fmt.Errorf("%w: phase=bootstrap reason=%s", jobs.ErrAutoDeployAdmissionPrerequisite, firstNonEmptyString(runtime.LifecycleReasonCode, runtime.LifecycleState))
		}
	}
	return ErrNoAssignedWorkers
}

func (o *Orchestrator) ConfigureManagedRuntimeLeases(lister ManagedRuntimeLeaseLister) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.cfg.LeaseLister = lister
	o.leaseLister = lister
}

// Start begins job processing.
func (o *Orchestrator) Start() {
	o.log.Info("starting_orchestrator")
	o.queue.Start(o.ctx)
}

// Stop gracefully stops job processing.
func (o *Orchestrator) Stop() {
	o.log.Info("stopping_orchestrator")
	o.queue.Stop()

	syncDone := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(syncDone)
	}()
	select {
	case <-syncDone:
	case <-time.After(5 * time.Second):
		o.log.Warn("job_sync_shutdown_deadline_reached")
	}
	o.cancel()
	<-syncDone
}

// Queue returns the underlying job queue for direct access.
func (o *Orchestrator) Queue() *jobs.Queue {
	return o.queue
}

func (o *Orchestrator) findStackForJob(ctx context.Context, stackID string, opts ProvisionStackOptions) (*orchestratorStack, error) {
	stack, err := o.findControlPlaneStackForJob(ctx, stackID, opts)
	if err != nil {
		return nil, err
	}
	if stack.tenantID != strings.TrimSpace(opts.TenantID) || stack.ownerID != strings.TrimSpace(opts.OwnerID) {
		return nil, controlplane.ErrNotFound
	}
	return stack, nil
}

func (o *Orchestrator) findControlPlaneStackForJob(ctx context.Context, stackID string, opts ProvisionStackOptions) (*orchestratorStack, error) {
	tenantID := strings.TrimSpace(opts.TenantID)
	stackStore := o.effectiveStackStore()
	if tenantID == "" || stackStore == nil {
		return nil, fmt.Errorf("stack not found")
	}
	stack, err := stackStore.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return nil, fmt.Errorf("stack not found: %w", err)
	}
	return controlPlaneOrchestratorStack(stack, opts), nil
}

func (o *Orchestrator) findArchivedControlPlaneStackForRecovery(ctx context.Context, stackID string, opts ProvisionStackOptions) (*orchestratorStack, error) {
	tenantID := strings.TrimSpace(opts.TenantID)
	reader, ok := o.effectiveStackStore().(controlplane.ArchivedStackReceiptReader)
	if tenantID == "" || !ok {
		return nil, fmt.Errorf("stack recovery receipt not found")
	}
	stack, err := reader.GetStackIncludingDeleted(ctx, tenantID, stackID)
	if err != nil {
		return nil, fmt.Errorf("stack recovery receipt not found: %w", err)
	}
	return controlPlaneOrchestratorStack(stack, opts), nil
}

func controlPlaneOrchestratorStack(stack *controlplane.Stack, opts ProvisionStackOptions) *orchestratorStack {
	return &orchestratorStack{
		id:                 stack.ID,
		stackKitInstanceID: stack.StackKitInstanceID,
		name:               firstNonEmptyString(opts.StackName, stack.Name),
		status:             stack.Status,
		driftStatus:        stack.DriftStatus,
		ownerID:            stack.OwnerSubjectID,
		tenantID:           stack.TenantID,
		config:             stack.Config,
		runtimeSummary:     stack.RuntimeSummary,
	}
}

func (o *Orchestrator) createJobRecordForStack(
	ctx context.Context,
	stack *orchestratorStack,
	jobID, jobType, currentStep string,
	payload, result map[string]any,
) (string, error) {
	if o.jobStore == nil || stack == nil || strings.TrimSpace(stack.tenantID) == "" {
		return "", fmt.Errorf("durable job store is required")
	}
	if strings.TrimSpace(jobID) == "" {
		jobID = jobs.NewID()
	}
	if _, err := o.jobStore.CreateJob(ctx, controlplane.UpsertJobRequest{
		ID:           jobID,
		TenantID:     stack.tenantID,
		StackID:      stack.id,
		Type:         jobType,
		State:        persistentStatePending,
		Progress:     0,
		Step:         currentStep,
		Message:      currentStep,
		Result:       result,
		Payload:      redactedJobPayloadForRecovery(payload),
		ScheduledFor: time.Now().UTC(),
	}); err != nil {
		return "", fmt.Errorf("failed to create control-plane job record: %w", err)
	}
	return jobID, nil
}

// persistDeployDispatchReceipt makes an exact-target dispatch durable before
// the process-local queue can execute it.
func (o *Orchestrator) persistDeployDispatchReceipt(ctx context.Context, stack *orchestratorStack, jobID string, payload, result map[string]any, opts ProvisionStackOptions) error {
	if len(result) == 0 {
		return nil
	}
	dispatchName, unavailable := deployDispatchAuthority(opts)
	if !deployDispatchReceiptReady(o, stack, jobID) {
		return fmt.Errorf("%w: durable job store is required for %s dispatch receipts", unavailable, dispatchName)
	}
	request := controlplane.UpsertJobRequest{
		ID:           jobID,
		TenantID:     stack.tenantID,
		StackID:      stack.id,
		Type:         persistentJobTypeDeploy,
		State:        persistentStatePending,
		Progress:     0,
		Step:         "Queued for deployment",
		Message:      "Queued for deployment",
		Result:       result,
		Payload:      redactedJobPayloadForRecovery(payload),
		ScheduledFor: time.Now().UTC(),
	}
	if isDeterministicExactRecovery(opts) {
		return o.persistDeterministicDispatchReceipt(ctx, stack, request, result, opts, unavailable, dispatchName)
	}
	if _, err := o.jobStore.UpsertJob(ctx, request); err != nil {
		return fmt.Errorf("%w: persist %s dispatch receipt: %v", unavailable, dispatchName, err)
	}
	return nil
}

func deployDispatchAuthority(opts ProvisionStackOptions) (string, error) {
	if isEnrollmentResume(opts) {
		return "enrollment resume", ErrEnrollmentResumeUnavailable
	}
	if isRolloutRetry(opts) {
		return "exact rollout retry", ErrRolloutRetryUnavailable
	}
	return "routing", stackrouting.ErrUnavailable
}

func deployDispatchReceiptReady(o *Orchestrator, stack *orchestratorStack, jobID string) bool {
	return o != nil && o.jobStore != nil && stack != nil && strings.TrimSpace(stack.tenantID) != "" && strings.TrimSpace(jobID) != ""
}

func (o *Orchestrator) persistDeterministicDispatchReceipt(
	ctx context.Context,
	stack *orchestratorStack,
	request controlplane.UpsertJobRequest,
	result map[string]any,
	opts ProvisionStackOptions,
	unavailable error,
	dispatchName string,
) error {
	if _, createErr := o.jobStore.CreateJob(ctx, request); createErr == nil {
		return nil
	} else if !errors.Is(createErr, controlplane.ErrConflict) {
		return fmt.Errorf("%w: persist %s dispatch receipt: %v", unavailable, dispatchName, createErr)
	}
	existing, getErr := o.jobStore.GetJob(ctx, stack.tenantID, request.ID)
	if getErr != nil {
		return fmt.Errorf("%w: load existing %s dispatch: %v", unavailable, dispatchName, getErr)
	}
	exact, exactErr := exactRecoveryDispatchReceipt(existing.Result, result, opts)
	if exactErr != nil || !exact || existing.StackID != stack.id ||
		strings.ToLower(strings.TrimSpace(existing.Type)) != string(jobs.JobTypeDeploy) {
		return fmt.Errorf("%w: deterministic %s job ID belongs to another dispatch", stackrouting.ErrIdempotencyConflict, dispatchName)
	}
	if canonicalEnrollmentJobState(existing.State) != persistentStatePending {
		return fmt.Errorf("%w: deterministic %s job is already %s", unavailable, dispatchName, existing.State)
	}
	return nil
}

func (o *Orchestrator) updateStackStatusForJob(ctx context.Context, stack *orchestratorStack, status string) {
	if err := o.persistStackStatusForJob(ctx, stack, status); err != nil {
		o.log.Error("failed_to_update_stack_status", "stack_id", stack.id, "error", err)
	}
}

func (o *Orchestrator) persistStackStatusForJob(ctx context.Context, stack *orchestratorStack, status string) error {
	if stack == nil || status == "" {
		return nil
	}
	store := o.effectiveStackStore()
	if store == nil || strings.TrimSpace(stack.tenantID) == "" {
		return fmt.Errorf("canonical stack store is required")
	}
	if _, err := store.UpdateStackRuntime(ctx, stack.tenantID, stack.id, controlplane.RuntimeUpdate{
		Status: status,
	}); err != nil {
		return fmt.Errorf("persist control-plane stack status: %w", err)
	}
	stack.status = status
	return nil
}

// ProvisionStackWithOptions creates and enqueues a provisioning job with flow
// controls for wizard-owned paths such as managed runtime auto-rollout.
func (o *Orchestrator) ProvisionStackWithOptions(stackID string, spec map[string]interface{}, opts ProvisionStackOptions) (string, error) {
	if err := requireStackLifecycleIdentity(opts); err != nil {
		return "", err
	}
	ctx := opts.RequestContext
	if ctx == nil {
		ctx = o.ctx
	}
	// The synchronous create boundary may already have admitted the managed
	// provider operation. Keep that sealed request outside the mutable StackKit
	// spec so spec canonicalization/persistence cannot reinterpret or discard it.
	preparedManagedLeaseRequest := spec[jobs.PreparedManagedLeaseRequestPayloadKey]
	if opts.PreparedManagedLease != nil {
		preparedManagedLeaseRequest = jobs.ManagedLeaseRequestPayload(*opts.PreparedManagedLease)
	}
	if preparedManagedLeaseRequest != nil {
		spec = cloneProvisionSpec(spec)
		delete(spec, jobs.PreparedManagedLeaseRequestPayloadKey)
	}

	unlockStack := o.stackLocks.lock(stackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()

	stack, stackErr := o.findStackForJob(ctx, stackID, opts)
	if stackErr != nil {
		return "", fmt.Errorf("stack not found: %w", stackErr)
	}
	if err := refuseInstallOverOwnHome(stack); err != nil {
		return "", err
	}

	canonicalSpec, providerErr := canonicalizeProvisionProviderIdentity(spec, stack.config)
	if providerErr != nil {
		return "", fmt.Errorf("invalid provider selection: %w", providerErr)
	}
	spec = canonicalSpec
	if _, supplied := spec["stack_spec_v2"]; !supplied && stack.config["stack_spec_v2"] != nil {
		spec = cloneProvisionSpec(spec)
		spec["stack_spec_v2"] = stack.config["stack_spec_v2"]
	}
	settled, settleErr := o.settleBeforeRollout(ctx, stack)
	if settled {
		spec = cloneProvisionSpec(spec)
		spec["stack_spec_v2"] = stack.config["stack_spec_v2"]
	}
	idempotency, idempotencyErr := newProvisionIdempotency(stack, spec, opts.IdempotencyKey)
	if opts.CustomerGuest != nil {
		if err := o.requireCustomerGuestLease(ctx, stack, *opts.CustomerGuest); err != nil {
			return "", err
		}
		idempotency, idempotencyErr = newStackLifecycleIdempotency(stack, map[string]any{"spec": spec, jobs.CustomerGuestResultKey: *opts.CustomerGuest}, opts.IdempotencyKey, provisionIdempotencySchema, "provision", persistentJobTypeProvision, jobs.ProvisionIdempotencyReceiptResultField, "Queued for provisioning", ErrProvisionIdempotencyConflict)
		if idempotency != nil {
			idempotency.initialResult = map[string]any{jobs.CustomerGuestResultKey: *opts.CustomerGuest, "operation_id": opts.CustomerGuest.OperationID, "lease_id": opts.CustomerGuest.LeaseID, "auto_deploy": true}
		}
	}
	if idempotencyErr != nil {
		return "", idempotencyErr
	}
	if replayID, replay, replayErr := o.findStackLifecycleIdempotencyReplay(ctx, stack, idempotency); replayErr != nil || replay {
		return replayID, replayErr
	}
	if settleErr != nil {
		return "", settleErr
	}
	wikiInstallAdmission, err := o.prepareManagedWikiRollout(ctx, stack, spec["stack_spec_v2"])
	if err != nil {
		return "", err
	}

	// Validate stack status
	status := stack.status
	if (status == persistentStateRunning || status == persistentStateProvisioning) && opts.CustomerGuest == nil {
		return "", fmt.Errorf("stack is already %s", status)
	}
	var existingServerPayload map[string]any
	if opts.ExistingServerID != "" {
		if !opts.AutoDeploy || opts.PreparedManagedLease != nil || opts.CustomerGuest != nil {
			return "", fmt.Errorf("existing server installation requires preparation and guarded rollout without provider admission")
		}
		var err error
		existingServerPayload, err = o.deployJobPayload(ctx, stackID, stack, opts)
		if err != nil {
			return "", err
		}
	}
	if opts.CustomerGuest != nil {
		if idempotency == nil {
			return "", fmt.Errorf("customer guest rollout requires durable idempotency")
		}
		if err := o.requireNoActiveCustomerGuestRollout(ctx, stack); err != nil {
			return "", err
		}
	}

	jobID := jobs.NewID()
	receipt := map[string]any(nil)
	if idempotency != nil {
		jobID = idempotency.jobID
		receipt = map[string]any{jobs.ProvisionIdempotencyReceiptResultField: idempotency.receipt}
	}

	// Build the in-memory job before creating the durable row so ID, result,
	// and redacted recovery payload are written in a single insert.
	job := &jobs.Job{
		ID:         jobID,
		Type:       jobs.JobTypeProvision,
		TargetType: targetTypeStack,
		TargetID:   stackID,
		TargetName: stack.name,
		Payload: map[string]interface{}{
			"spec":                 spec,
			stackOwnerIDField:      stack.ownerID,
			stackTenantIDField:     stack.tenantID,
			"auto_deploy":          opts.AutoDeploy,
			"owner_spec_bootstrap": opts.OwnerSpecBootstrap,
		},
		Result:      receipt,
		MaxAttempts: 3,
	}
	if preparedManagedLeaseRequest != nil {
		job.Payload[jobs.PreparedManagedLeaseRequestPayloadKey] = preparedManagedLeaseRequest
	}
	if wikiInstallAdmission != "" {
		job.Payload[jobs.ManagedWikiInstallAdmissionKey] = wikiInstallAdmission
	}
	for key, value := range existingServerPayload {
		job.Payload[key] = value
	}
	if opts.ExistingServerID != "" {
		job.Payload["existing_server_id"] = opts.ExistingServerID
	}
	if opts.CustomerGuest != nil {
		job.Payload[jobs.CustomerGuestResultKey] = opts.CustomerGuest
		if job.Result == nil {
			job.Result = map[string]interface{}{}
		}
		job.Result[jobs.CustomerGuestResultKey] = opts.CustomerGuest
		job.Result["operation_id"] = opts.CustomerGuest.OperationID
		job.Result["lease_id"] = opts.CustomerGuest.LeaseID
		job.Result["auto_deploy"] = opts.AutoDeploy
	}
	if id := identity.FromContext(ctx); id != nil {
		job.Payload["actor"] = jobs.ActorPayloadFromIdentity(id)
	}
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)

	// If we have a stored raw user config (imported YAML), pass it through so
	// the provision job can persist it byte-exact as kombination.yaml.
	if raw := strings.TrimSpace(stringFromAny(stack.config["user_config_raw"])); raw != "" {
		job.Payload["intent_raw"] = raw
	}

	var createErr error
	if idempotency != nil {
		var replay bool
		jobID, replay, createErr = o.createStackLifecycleIdempotencyJob(ctx, stack, idempotency, job.Payload, job.Result)
		if createErr == nil && replay {
			return jobID, nil
		}
	} else {
		jobID, createErr = o.createJobRecordForStack(ctx, stack, jobID, persistentJobTypeProvision, "Queued for provisioning", job.Payload, job.Result)
	}
	if createErr != nil {
		return "", createErr
	}
	job.ID = jobID

	o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)

	// Enqueue with progress sync
	if enqueueErr := o.enqueueWithSync(job, stack.tenantID); enqueueErr != nil {
		return "", enqueueErr
	}

	o.log.Info("provision_job_enqueued", "job_id", job.ID, "stack_id", stackID)

	return job.ID, nil
}

// DeployStackWithOptions creates and enqueues a deploy job with explicit
// request identity context for Postgres-backed control-plane stacks.
func (o *Orchestrator) DeployStackWithOptions(stackID string, opts ProvisionStackOptions) (string, error) {
	if err := requireStackLifecycleIdentity(opts); err != nil {
		return "", err
	}
	ctx := o.deployRequestContext(opts)

	unlockStack := o.stackLocks.lock(stackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.deployStackWithOptionsLocked(ctx, stackID, opts)
}

func (o *Orchestrator) deployStackWithOptionsLocked(ctx context.Context, stackID string, opts ProvisionStackOptions) (string, error) {
	stack, stackErr := o.findStackForJob(ctx, stackID, opts)
	if stackErr != nil {
		return "", fmt.Errorf("stack not found: %w", stackErr)
	}
	if err := refuseInstallOverOwnHome(stack); err != nil {
		return "", err
	}
	if err := o.keyRestoreSetUp(ctx, stack, &opts); err != nil {
		return "", err
	}
	idempotency, idempotencyErr := newDeployIdempotency(stack, opts.IdempotencyKey)
	if idempotencyErr != nil {
		return "", idempotencyErr
	}
	if replayID, replay, replayErr := o.findStackLifecycleIdempotencyReplay(ctx, stack, idempotency); replayErr != nil || replay {
		return replayID, replayErr
	}
	if replayID, found, replayErr := o.findRoutingDispatchReplay(ctx, stack, opts); replayErr != nil {
		return "", replayErr
	} else if found {
		return replayID, nil
	}
	if !opts.rolloutRetrySettlement {
		if _, err := o.settleBeforeRollout(ctx, stack); err != nil {
			return "", err
		}
	}

	if refusal := o.refuseOtherDeployDuringModernChange(ctx, stack, opts); refusal != nil {
		return "", refusal
	}
	if statusErr := validateDeployStackStatus(stack.status, opts); statusErr != nil {
		return "", statusErr
	}

	payload, payloadErr := o.deployJobPayload(ctx, stackID, stack, opts)
	if payloadErr != nil {
		return "", payloadErr
	}
	wikiInstallAdmission, err := o.prepareManagedWikiRollout(ctx, stack, payload["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	if wikiInstallAdmission != "" {
		payload[jobs.ManagedWikiInstallAdmissionKey] = wikiInstallAdmission
	}
	if opts.modernChange != nil {
		payload[jobs.ModernChangeField] = opts.modernChange.PayloadValue()
	}
	jobs.CaptureStackOwnerEmail(ctx, payload, stack.ownerID)
	jobs.ChooseStackOwnerEmail(payload, stack.config)

	dispatchResult := deployDispatchResult(opts)
	if idempotency != nil {
		if dispatchResult == nil {
			dispatchResult = map[string]any{}
		}
		dispatchResult[idempotency.resultField] = idempotency.receipt
	}
	if opts.modernChange != nil {
		// The change's first job names the group, also on a retry.
		group, groupErr := newDeployIdempotency(stack, modernChangeIdempotencyKey(opts.modernChange.RunID))
		if groupErr != nil {
			return "", groupErr
		}
		if dispatchResult == nil {
			dispatchResult = map[string]any{}
		}
		dispatchResult[jobs.WizardExtendReceiptKey] = jobs.ModernChangeReceipt(*opts.modernChange, stack.tenantID, stack.ownerID, stack.id, group.jobID)
	}
	if isDeterministicExactRecovery(opts) {
		jobID := deterministicRecoveryJobID(opts)
		job := buildDeployQueueJob(stackID, stack, payload, dispatchResult, jobID)
		jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)
		if receiptErr := o.persistDeployDispatchReceipt(ctx, stack, jobID, job.Payload, dispatchResult, opts); receiptErr != nil {
			return "", receiptErr
		}
		o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)
		if enqueueErr := o.enqueueWithSync(job, stack.tenantID); enqueueErr != nil {
			return "", enqueueErr
		}
		o.log.Info("deploy_job_enqueued", "job_id", job.ID, "stack_id", stackID)
		return job.ID, nil
	}

	jobID := jobs.NewID()
	if idempotency != nil {
		jobID = idempotency.jobID
	}
	if len(dispatchResult) > 0 && !deployDispatchReceiptReady(o, stack, jobID) {
		dispatchName, unavailable := deployDispatchAuthority(opts)
		return "", fmt.Errorf("%w: durable job store is required for %s dispatch receipts", unavailable, dispatchName)
	}
	job := buildDeployQueueJob(stackID, stack, payload, dispatchResult, jobID)
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)

	var createErr error
	if idempotency != nil {
		var replay bool
		jobID, replay, createErr = o.createStackLifecycleIdempotencyJob(ctx, stack, idempotency, job.Payload, dispatchResult)
		if createErr == nil && replay {
			return jobID, nil
		}
	} else {
		jobID, createErr = o.createJobRecordForStack(ctx, stack, jobID, persistentJobTypeDeploy, "Queued for deployment", job.Payload, dispatchResult)
	}
	if createErr != nil {
		return "", createErr
	}
	job.ID = jobID
	o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)

	if enqueueErr := o.enqueueWithSync(job, stack.tenantID); enqueueErr != nil {
		return "", enqueueErr
	}

	o.log.Info("deploy_job_enqueued", "job_id", job.ID, "stack_id", stackID)
	return job.ID, nil
}

func buildDeployQueueJob(stackID string, stack *orchestratorStack, payload, result map[string]any, jobID string) *jobs.Job {
	return &jobs.Job{
		ID: jobID, Type: jobs.JobTypeDeploy, TargetType: targetTypeStack,
		TargetID: stackID, TargetName: stack.name, Payload: payload, Result: result, MaxAttempts: 1,
	}
}

func (o *Orchestrator) deployRequestContext(opts ProvisionStackOptions) context.Context {
	if opts.RequestContext != nil {
		return opts.RequestContext
	}
	return o.ctx
}

func validateDeployStackStatus(status string, opts ProvisionStackOptions) error {
	if (status == persistentStateProvisioning && !isEnrollmentResume(opts) && !isRolloutRetry(opts)) ||
		(status == persistentStateRunning && !isExactRoutingReconciliation(opts) && !opts.rolloutRetrySettlement && opts.modernChange == nil) {
		return fmt.Errorf("stack is already %s", status)
	}
	return nil
}

func isExactRoutingReconciliation(opts ProvisionStackOptions) bool {
	return strings.TrimSpace(opts.RoutingIdempotencyKey) != "" && opts.RoutingRevision > 0 &&
		strings.TrimSpace(opts.RequiredServerID) != "" && strings.TrimSpace(opts.RequiredLeaseID) != ""
}

func (o *Orchestrator) deployJobPayload(
	ctx context.Context,
	stackID string,
	stack *orchestratorStack,
	opts ProvisionStackOptions,
) (map[string]any, error) {
	if bound := stringFromAny(stack.config[rolloutRetryCandidateField]); isRolloutRetry(opts) && bound != "" && bound != opts.rolloutRetryCandidateSHA && !opts.rolloutRetrySettlement {
		return nil, fmt.Errorf("%w: repaired canonical dispatch candidate is required", ErrRolloutRetryInvalid)
	}
	if opts.rolloutRetryCandidateSHA != "" {
		projection, _ := providerIdentityMap(stack.config["stack_spec_v2"])
		if opts.rolloutRetrySettlement {
			// The owner's choice waits beside the stored StackSpec, bound to
			// this one rollout.
			pending, err := controlplane.PendingSettlementOf(stack.config)
			if err != nil {
				return nil, err
			}
			if pending == nil || pending.JobID != opts.rolloutRetryNewID {
				return nil, fmt.Errorf("%w: another choice replaced this one", ErrRolloutRetryInvalid)
			}
			projection = pending.Candidate
		}
		digest, err := rolloutCandidateDigest(projection)
		if err != nil || digest != opts.rolloutRetryCandidateSHA {
			return nil, fmt.Errorf("%w: repaired canonical dispatch revision changed", ErrRolloutRetryInvalid)
		}
	}
	managedPayload, err := o.managedRuntimePayloadForStackWithRequirements(ctx, stack, opts)
	if err != nil {
		return nil, err
	}
	runtimes, observedAt, err := o.canonicalDeployRuntimeEvidence(ctx, stackID, stack)
	if err != nil {
		return nil, err
	}
	approvedWorkers, err := o.approvedDeployWorkers(ctx, stackID, stack, runtimes, observedAt)
	if err != nil {
		return nil, err
	}
	if opts.ExistingServerID != "" {
		selected := approvedWorkers[:0]
		for _, worker := range approvedWorkers {
			if stringFromAny(worker["server_id"]) == opts.ExistingServerID {
				selected = append(selected, worker)
			}
		}
		approvedWorkers = selected
		if len(approvedWorkers) != 1 {
			return nil, ErrNoAssignedWorkers
		}
	}
	managedRuntime, managedRuntimeOK := managedRuntimeDeployEligibleRuntime(stack, managedPayload, opts, runtimes, observedAt)
	approvedWorkers, managedPayload, skipLeaseNarrowing, pinErr := o.pinModernHomeCommandChannel(ctx, stack, approvedWorkers, managedPayload, managedRuntimeOK)
	if pinErr != nil {
		return nil, pinErr
	}
	if !skipLeaseNarrowing && payloadHasManagedRuntimeLease(managedPayload) && !managedRuntimeOK {
		return nil, ErrNoAssignedWorkers
	}
	if len(approvedWorkers) == 0 && !managedRuntimeOK {
		return nil, ErrNoAssignedWorkers
	}
	if !skipLeaseNarrowing && managedRuntimeOK {
		allowedServerBindings, err := o.activeManagedRuntimeDeployServerBindings(ctx, stack, managedPayload, opts)
		if err != nil {
			return nil, err
		}
		if leaseID, ok := allowedServerBindings[managedRuntime.ID]; !ok || leaseID != managedRuntime.LeaseID {
			return nil, ErrManagedRuntimeLeaseNotNativeActive
		}
		approvedWorkers = deployWorkersForLeaseServerBindings(approvedWorkers, runtimes, allowedServerBindings)
		// Bind the command channel to the same canonical lease/server aggregate
		// that admitted the rollout. Falling back to approvedWorkers[0] here can
		// dispatch typed StackKits commands to a different node than the managed
		// SSH target when a stack has multiple healthy Guards.
		managedPayload["server_id"] = managedRuntime.ID
		managedPayload["runtime_agent_id"] = managedRuntime.WorkerID
	}
	return buildDeployJobPayload(stack, approvedWorkers, managedPayload, opts), nil
}

// activeManagedRuntimeDeployServerBindings returns the canonical server/lease
// set owned by the current native-active lease inventory. A normal rollout
// admits the selected foundation plus active supplemental nodes; exact
// reconciliation admits only its required pair. Duplicate foundations, stale
// leases, and foreign stack or owner projections are excluded.
func (o *Orchestrator) activeManagedRuntimeDeployServerBindings(
	ctx context.Context,
	stack *orchestratorStack,
	managedPayload map[string]interface{},
	opts ProvisionStackOptions,
) (map[string]string, error) {
	if !managedRuntimeLeaseLookupReady(o, stack) {
		return nil, ErrManagedRuntimeLeaseNotNativeActive
	}
	selectedLeaseID := strings.TrimSpace(stringFromAny(managedPayload[runtimeFieldLeaseID]))
	allowed := map[string]string{}
	if serverID := strings.TrimSpace(opts.RequiredServerID); serverID != "" {
		lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, selectedLeaseID)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
		}
		if lease != nil && managedRuntimeLeaseMatchesStack(*lease, stack) && runtimeidentity.LeaseServerID(selectedLeaseID) == serverID {
			allowed[serverID] = selectedLeaseID
		}
		return allowed, nil
	}
	records, err := o.leaseLister.ListInventoryByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
	}
	for _, record := range records {
		lease := record.Lease
		leaseID := strings.TrimSpace(string(lease.ID))
		if !record.NativeActive() || !managedRuntimeLeaseMatchesStack(lease, stack) {
			continue
		}
		serverID := runtimeidentity.LeaseServerID(leaseID)
		if serverID == "" {
			continue
		}
		if isFoundationRoleLease(lease) && leaseID != selectedLeaseID {
			continue
		}
		allowed[serverID] = leaseID
	}
	return allowed, nil
}

func deployWorkersForLeaseServerBindings(
	workers []map[string]any,
	runtimes []controlplane.ServerRuntime,
	allowed map[string]string,
) []map[string]any {
	selected := make([]map[string]any, 0, len(workers))
	for _, worker := range workers {
		serverID := strings.TrimSpace(stringFromAny(worker["server_id"]))
		leaseID, ok := allowed[serverID]
		if !ok {
			continue
		}
		workerID := strings.TrimSpace(stringFromAny(worker["id"]))
		for _, runtime := range runtimes {
			if runtime.ID == serverID && runtime.WorkerID == workerID && runtime.LeaseID == leaseID {
				selected = append(selected, worker)
				break
			}
		}
	}
	return selected
}

// approvedDeployWorkers loads explicitly assigned workers from the mandatory
// control-plane projection and keeps the deployment selection owner-scoped.
func (o *Orchestrator) approvedDeployWorkers(
	ctx context.Context,
	stackID string,
	stack *orchestratorStack,
	runtimes []controlplane.ServerRuntime,
	observedAt time.Time,
) ([]map[string]any, error) {
	approved := []map[string]any{}
	if o.workerStore == nil || stack.tenantID == "" || stack.ownerID == "" {
		return approved, nil
	}
	workers, err := o.workerStore.ListWorkersByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to load assigned workers: %w", err)
	}
	candidates := make([]controlplane.Worker, 0, len(workers))
	for _, worker := range workers {
		if worker.OwnerSubjectID != stack.ownerID || worker.StackID != stackID || !workerIsDeployCandidate(worker) {
			continue
		}
		candidates = append(candidates, worker)
	}
	if len(candidates) == 0 {
		return approved, nil
	}
	for _, worker := range candidates {
		runtime, ok := workerDeployEligibleRuntime(worker, runtimes, observedAt)
		if !ok {
			continue
		}
		approved = append(approved, deployWorkerPayloadFromControlPlane(worker, runtime))
	}
	return approved, nil
}

func (o *Orchestrator) canonicalDeployRuntimeEvidence(
	ctx context.Context,
	stackID string,
	stack *orchestratorStack,
) ([]controlplane.ServerRuntime, time.Time, error) {
	serverStore := o.canonicalServerRuntimeStore()
	if serverStore == nil {
		return nil, time.Time{}, fmt.Errorf("%w: canonical ServerRuntime store is not configured", ErrDeployRuntimeEvidenceUnavailable)
	}
	runtimes, err := serverStore.ListServerRuntimesByTenant(ctx, stack.tenantID, stackID)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: load canonical ServerRuntime evidence: %v", ErrDeployRuntimeEvidenceUnavailable, err)
	}
	return runtimes, time.Now().UTC(), nil
}

// canonicalServerRuntimeStore keeps deploy admission on the same aggregate
// adapter that owns Guard heartbeat, connection, and health evidence. Current
// Postgres and memory control-plane stores implement both interfaces. A split
// adapter that does not expose the canonical runtime projection fails closed.
func (o *Orchestrator) canonicalServerRuntimeStore() controlplane.ServerRuntimeStore {
	for _, candidate := range []any{o.workerStore, o.stackStore, o.jobStore} {
		if store, ok := candidate.(controlplane.ServerRuntimeStore); ok && store != nil {
			return store
		}
	}
	return nil
}

func (o *Orchestrator) DispatchRoutingRollout(ctx context.Context, req stackrouting.RolloutRequest) (*stackrouting.RolloutResult, error) {
	jobID, err := o.DeployStackWithOptions(req.StackID, ProvisionStackOptions{
		RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerSubjectID,
		RequiredLeaseID: req.LeaseID, RequiredServerID: req.ServerID,
		RoutingRevision: req.RoutingRevision, RoutingIdempotencyKey: req.IdempotencyKey,
	})
	if errors.Is(err, ErrModernChangeUnfinished) {
		// The routing stays saved and undispatched; the same request starts
		// its rollout once the change is finished.
		return nil, fmt.Errorf("%w: %w", stackrouting.ErrChangeUnfinished, err)
	}
	if err != nil {
		return nil, err
	}
	return &stackrouting.RolloutResult{JobID: jobID}, nil
}

const (
	routingDispatchKindField     = "routing_dispatch_kind"
	routingDispatchKindExact     = "exact-stack-routing"
	routingDispatchKeyField      = "routing_idempotency_key"
	routingDispatchRevisionField = "routing_revision"
	routingDispatchServerField   = "routing_server_id"
	routingDispatchLeaseField    = "routing_lease_id"
)

func routingDispatchResult(opts ProvisionStackOptions) map[string]any {
	if strings.TrimSpace(opts.RoutingIdempotencyKey) == "" {
		return nil
	}
	return map[string]any{
		routingDispatchKindField:     routingDispatchKindExact,
		routingDispatchKeyField:      strings.TrimSpace(opts.RoutingIdempotencyKey),
		routingDispatchRevisionField: opts.RoutingRevision,
		routingDispatchServerField:   strings.TrimSpace(opts.RequiredServerID),
		routingDispatchLeaseField:    strings.TrimSpace(opts.RequiredLeaseID),
	}
}

func (o *Orchestrator) findRoutingDispatchReplay(ctx context.Context, stack *orchestratorStack, opts ProvisionStackOptions) (string, bool, error) {
	key := strings.TrimSpace(opts.RoutingIdempotencyKey)
	if key == "" {
		return "", false, nil
	}
	if o.jobStore == nil || stack == nil || strings.TrimSpace(stack.tenantID) == "" {
		return "", false, fmt.Errorf("%w: durable job store is required for routing dispatch idempotency", stackrouting.ErrUnavailable)
	}
	jobsForStack, err := o.jobStore.ListJobsByStack(ctx, stack.tenantID, stack.id, 100)
	if err != nil {
		return "", false, fmt.Errorf("%w: load routing dispatch receipt: %v", stackrouting.ErrUnavailable, err)
	}
	for _, job := range jobsForStack {
		if strings.TrimSpace(stringFromAny(job.Result[routingDispatchKindField])) != routingDispatchKindExact {
			continue
		}
		if strings.TrimSpace(stringFromAny(job.Result[routingDispatchKeyField])) != key {
			continue
		}
		if strings.TrimSpace(stringFromAny(job.Result[routingDispatchServerField])) != strings.TrimSpace(opts.RequiredServerID) ||
			strings.TrimSpace(stringFromAny(job.Result[routingDispatchLeaseField])) != strings.TrimSpace(opts.RequiredLeaseID) ||
			int64(intFromAny(job.Result[routingDispatchRevisionField])) != opts.RoutingRevision {
			return "", false, fmt.Errorf("%w: routing dispatch key belongs to a different exact target", stackrouting.ErrIdempotencyConflict)
		}
		return job.ID, true, nil
	}
	return "", false, nil
}

// buildDeployJobPayload assembles the deploy job payload from the assigned
// workers, the managed-runtime projection, and the request options.
//
//nolint:goconst // Payload keys intentionally mirror the job wire schema.
func buildDeployJobPayload(stack *orchestratorStack, approvedWorkers []map[string]any, managedPayload map[string]interface{}, opts ProvisionStackOptions) map[string]interface{} {
	payload := map[string]interface{}{
		"workers":          approvedWorkers,
		"apply":            true,
		stackOwnerIDField:  stack.ownerID,
		stackTenantIDField: stack.tenantID,
	}
	if stackKitID := firstNonEmptyString(stackStringValue(stack, runtimeFieldStackKitRef), stackStringValue(stack, "stackkit")); stackKitID != "" {
		payload["stackkit_id"] = stackKitID
	}
	for _, worker := range approvedWorkers {
		if nodeID := firstNonEmptyString(stringFromAny(worker["node_id"]), stringFromAny(worker["server_id"])); nodeID != "" {
			payload["node_id"] = nodeID
			break
		}
	}
	if opts.OwnerSpecBootstrap != nil {
		// The deploy handler enforces the StackKit identity handoff whenever a
		// bootstrap token rides in the payload, so this is what arms the
		// self-hosted owner handoff contract.
		payload["owner_spec_bootstrap"] = opts.OwnerSpecBootstrap
	}
	for key, value := range managedPayload {
		payload[key] = value
	}
	if stringFromAny(payload["stackkit_id"]) == "" {
		if stackKitID := stringFromAny(managedPayload[runtimeFieldStackKitRef]); stackKitID != "" {
			payload["stackkit_id"] = stackKitID
		}
	}
	if stringFromAny(payload["node_id"]) == "" {
		if nodeID := firstNonEmptyString(stringFromAny(managedPayload["node_id"]), stringFromAny(managedPayload["server_id"])); nodeID != "" {
			payload["node_id"] = nodeID
		}
	}
	for key, value := range deployDispatchResult(opts) {
		payload[key] = value
	}
	// config_json is the durable authority for a native-v2 Wizard projection.
	// Snapshot the exact value already loaded with the stack so a resumed bare
	// deploy can re-materialize its ephemeral disk sibling without another
	// repository or an unfenced second read.
	if projection, ok := stack.config["stack_spec_v2"]; ok {
		payload["stack_spec_v2"] = projection
	}
	if opts.rolloutRetryCandidateSHA != "" {
		payload["stack_spec_v2"] = opts.rolloutRetryCandidate
	}
	return payload
}

func (o *Orchestrator) managedRuntimePayloadForStackWithRequirements(ctx context.Context, stack *orchestratorStack, opts ProvisionStackOptions) (map[string]interface{}, error) {
	requiredLeaseID := strings.TrimSpace(opts.RequiredLeaseID)
	requiredServerID := strings.TrimSpace(opts.RequiredServerID)
	if requiredLeaseID == "" && requiredServerID == "" {
		return o.managedRuntimePayloadForStack(ctx, stack)
	}
	if requiredLeaseID == "" || requiredServerID == "" {
		return nil, fmt.Errorf("%w: exact managed rollout requires both lease and server IDs", stackrouting.ErrInvalid)
	}
	lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, requiredLeaseID)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve exact routing lease: %v", stackrouting.ErrUnavailable, err)
	}
	if lease == nil {
		return nil, fmt.Errorf("%w: exact active foundation lease was not found", stackrouting.ErrInvalid)
	}
	if canonical := runtimeidentity.LeaseServerID(requiredLeaseID); canonical == "" || canonical != requiredServerID {
		return nil, fmt.Errorf("%w: canonical server does not match required routing lease", stackrouting.ErrInvalid)
	}
	payload := stackManagedRuntimePayload(stack)
	for key, value := range managedRuntimePayloadFromLease(*lease) {
		payload[key] = value
	}
	return payload, nil
}

func (o *Orchestrator) exactManagedRuntimeLeaseForStack(ctx context.Context, stack *orchestratorStack, leaseID string) (*vmlease.Lease, error) {
	if o == nil || o.leaseLister == nil || stack == nil || strings.TrimSpace(stack.tenantID) == "" || strings.TrimSpace(stack.ownerID) == "" || strings.TrimSpace(stack.id) == "" {
		return nil, fmt.Errorf("managed runtime lease authority is not configured")
	}
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return nil, nil
	}
	record, err := o.leaseLister.GetInventory(ctx, stack.tenantID, vmlease.LeaseID(leaseID))
	if errors.Is(err, vmleases.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record == nil || strings.TrimSpace(string(record.Lease.ID)) != leaseID {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	lease := record.Lease
	if !record.NativeActive() ||
		(!monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) && !customerUbuntuLease(lease)) ||
		!managedRuntimeLeaseVisibleToStackOwner(lease, stack) ||
		strings.TrimSpace(lease.Metadata["stack_id"]) != strings.TrimSpace(stack.id) ||
		(!isFoundationRoleLease(lease) && !customerUbuntuLease(lease)) {
		return nil, fmt.Errorf("%w: requested lease is not a native-active foundation target for this stack", stackrouting.ErrInvalid)
	}
	return &lease, nil
}

func (o *Orchestrator) managedRuntimePayloadForStack(ctx context.Context, stack *orchestratorStack) (map[string]interface{}, error) {
	stackPayload := stackManagedRuntimePayload(stack)
	// Prefer an active foundation lease resolved from the lease store over the
	// stack record's lease_id. The stack record can carry a stale or cancelled
	// subscription lease — e.g. after a failed rollout followed by an add-server
	// that minted a fresh foundation lease — and the deploy must resolve the
	// StackKit-rollout SSH target from the active foundation lease, never the
	// cancelled primary. managedRuntimeLeasePayload already filters to active,
	// owner-visible, stack-scoped leases and prefers the foundation role, so its
	// result supersedes the (possibly stale) stack-record fields when present.
	// Native-only provider control deliberately has no stack-record fallback:
	// a historical lease_id or provider alias is inventory, not execution
	// authority. Managed stacks without a native-active lease therefore stop
	// before a deploy job can be enqueued.
	leasePayload, err := o.managedRuntimeLeasePayload(ctx, stack)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
	}
	if payloadHasManagedRuntimeLease(leasePayload) {
		return leasePayload, nil
	}
	if payloadHasManagedRuntimeLease(stackPayload) {
		return nil, ErrManagedRuntimeLeaseNotNativeActive
	}
	return stackPayload, nil
}

func payloadHasManagedRuntimeLease(payload map[string]interface{}) bool {
	leaseID := stringFromAny(payload[runtimeFieldLeaseID])
	if strings.TrimSpace(leaseID) == "" {
		return false
	}
	return strings.TrimSpace(stringFromAny(payload[runtimeFieldLane])) == runtimeLaneMonthly ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldConnectionMode])) == runtimeConnectionManaged ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldProvisionMode])) == runtimeProvisionKombify ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldLeaseProvider])) != "" ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldOfferingID])) != ""
}

func (o *Orchestrator) managedRuntimeLeasePayload(ctx context.Context, stack *orchestratorStack) (map[string]interface{}, error) {
	selected, err := o.managedRuntimeLeaseForStack(ctx, stack)
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return nil, nil
	}
	return managedRuntimePayloadFromLease(*selected), nil
}

func (o *Orchestrator) managedRuntimeLeaseForStack(ctx context.Context, stack *orchestratorStack) (*vmlease.Lease, error) {
	if !managedRuntimeLeaseLookupReady(o, stack) {
		return nil, fmt.Errorf("managed runtime lease authority is not configured")
	}
	records, err := o.leaseLister.ListInventoryByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, err
	}
	selected := selectManagedRuntimeLease(records, stack)
	if selected == nil {
		return nil, nil
	}
	copy := *selected
	return &copy, nil
}

func managedRuntimeLeaseLookupReady(o *Orchestrator, stack *orchestratorStack) bool {
	if o == nil || o.leaseLister == nil || stack == nil {
		return false
	}
	return strings.TrimSpace(stack.tenantID) != "" && strings.TrimSpace(stack.ownerID) != "" && strings.TrimSpace(stack.id) != ""
}

func selectManagedRuntimeLease(records []vmleases.LeaseInventoryRecord, stack *orchestratorStack) *vmlease.Lease {
	// Prefer the FOUNDATION lease. The deploy resolves the StackKit-rollout SSH
	// target from this lease, and that target must be the stack's control-plane
	// node — never a worker, and never a stale/cancelled subscription lease. A
	// stack with a foundation plus a worker exposes two active leases sharing the
	// same stack_id; without the role preference the most-recently-renewed one
	// wins, which can be the worker and sends the rollout to the wrong host.
	var selected, foundation *vmlease.Lease
	for i := range records {
		record := &records[i]
		if !record.NativeActive() {
			continue
		}
		lease := &record.Lease
		if !managedRuntimeLeaseMatchesStack(*lease, stack) {
			continue
		}
		if isFoundationRoleLease(*lease) {
			if foundation == nil || lease.RenewedAt.After(foundation.RenewedAt) {
				foundation = lease
			}
			continue
		}
		if selected == nil || lease.RenewedAt.After(selected.RenewedAt) {
			selected = lease
		}
	}
	if foundation != nil {
		return foundation
	}
	return selected
}

func managedRuntimeLeaseMatchesStack(lease vmlease.Lease, stack *orchestratorStack) bool {
	if !monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) || !managedRuntimeLeaseVisibleToStackOwner(lease, stack) {
		return false
	}
	return strings.TrimSpace(lease.Metadata["stack_id"]) == strings.TrimSpace(stack.id)
}

// isFoundationRoleLease reports whether a managed-runtime lease belongs to the
// stack's foundation / control-plane node (the valid StackKit-rollout SSH
// target) rather than a worker. An unset role is treated as foundation for
// backward compatibility with single-server stacks whose primary lease carries
// no explicit role.
func isFoundationRoleLease(lease vmlease.Lease) bool {
	switch strings.ToLower(strings.TrimSpace(lease.Metadata["role"])) {
	case "", runtimeRoleFoundation, "control-plane", "primary", runtimeRoleMain:
		return true
	default:
		return false
	}
}

func managedRuntimeLeaseVisibleToStackOwner(lease vmlease.Lease, stack *orchestratorStack) bool {
	if stack == nil {
		return false
	}
	if strings.TrimSpace(lease.Subject.OrgID) != strings.TrimSpace(stack.tenantID) {
		return false
	}
	if strings.TrimSpace(lease.Subject.ID) == strings.TrimSpace(stack.ownerID) {
		return true
	}
	return lease.Subject.Kind == vmlease.SubjectOrg
}

func managedRuntimePayloadFromLease(lease vmlease.Lease) map[string]interface{} {
	metadata := lease.Metadata
	payload := map[string]interface{}{
		runtimeFieldLeaseID: string(lease.ID),
	}
	put := func(key, value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			payload[key] = value
		}
	}
	put(runtimeFieldLane, firstNonEmptyString(metadata[runtimeFieldLane], runtimeLaneMonthly))
	put(runtimeFieldOfferingID, metadata[runtimeFieldOfferingID])
	put(runtimeFieldLeaseProvider, firstNonEmptyString(lease.Resource.ProviderID, metadata[runtimeFieldLeaseProvider], metadata[runtimeFieldSimProviderID]))
	put(runtimeFieldProviderRegion, firstNonEmptyString(lease.Resource.Region, metadata[runtimeFieldProviderRegion], metadata["region"]))
	put(runtimeFieldSimProviderID, firstNonEmptyString(metadata[runtimeFieldSimProviderID], lease.Resource.ProviderID))
	put(runtimeFieldConnectionMode, firstNonEmptyString(metadata[runtimeFieldConnectionMode], runtimeConnectionManaged))
	put(runtimeFieldProvisionMode, firstNonEmptyString(metadata[runtimeFieldProvisionMode], runtimeProvisionKombify))
	put(runtimeFieldStackKitRef, metadata[runtimeFieldStackKitRef])
	put(runtimeFieldNodeLifecycle, metadata[runtimeFieldNodeLifecycle])
	put("billing_mode", string(lease.BillingMode))
	put(runtimeFieldBillingCadence, metadata[runtimeFieldBillingCadence])
	put(runtimeFieldDesiredState, string(lease.DesiredState))
	put(runtimeFieldVerification, metadata[runtimeFieldVerification])
	put(stackKitRuntimePublicIP, firstNonEmptyString(metadata[stackKitRuntimePublicIP], metadata["node_public_ip"], metadata["public_ip"]))
	put(runtimeFieldPrivateIP, firstNonEmptyString(metadata[runtimeFieldPrivateIP], metadata["node_private_ip"], metadata["private_ip"]))
	put(runtimeFieldSSHHost, firstNonEmptyString(metadata[runtimeFieldSSHHost], metadata["runtime_host"]))
	put(runtimeFieldSSHUser, metadata[runtimeFieldSSHUser])
	put(runtimeFieldSSHPort, metadata[runtimeFieldSSHPort])
	return payload
}

func stackManagedRuntimePayload(stack *orchestratorStack) map[string]interface{} {
	payload := map[string]interface{}{}
	for _, key := range []string{
		runtimeFieldLeaseID,
		runtimeFieldLane,
		runtimeFieldOfferingID,
		runtimeFieldLeaseProvider,
		runtimeFieldProviderRegion,
		runtimeFieldIONOSDatacenter,
		runtimeFieldSimProviderID,
		runtimeFieldConnectionMode,
		runtimeFieldProvisionMode,
		runtimeFieldInstallCommand,
		runtimeFieldStackKitRef,
		runtimeFieldNodeLifecycle,
		"billing_mode",
		runtimeFieldBillingCadence,
		runtimeFieldDesiredState,
		runtimeFieldVerification,
		stackKitRuntimePublicIP,
		runtimeFieldPrivateIP,
		runtimeFieldSSHHost,
		runtimeFieldSSHUser,
		runtimeFieldSSHPort,
	} {
		value := strings.TrimSpace(stackStringValue(stack, key))
		if value != "" {
			payload[key] = value
		}
	}
	return payload
}

func stackStringValue(stack *orchestratorStack, key string) string {
	if stack == nil || strings.TrimSpace(key) == "" {
		return ""
	}
	return stringFromAny(stack.config[key])
}

// workerIsDeployCandidate applies only the owner-approved assignment gate. It
// deliberately does not infer connection from Worker.Status; canonical Guard
// runtime evidence is checked separately by workerDeployEligibleRuntime.
func workerIsDeployCandidate(worker controlplane.Worker) bool {
	if !worker.Approved {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(worker.Status)) {
	case "approved", "connected":
		return true
	default:
		return false
	}
}

func workerDeployEligibleRuntime(worker controlplane.Worker, runtimes []controlplane.ServerRuntime, now time.Time) (controlplane.ServerRuntime, bool) {
	for _, runtime := range runtimes {
		if serverRuntimeAllowsWorkerDeploy(worker, runtime, now) {
			return runtime, true
		}
	}
	return controlplane.ServerRuntime{}, false
}

func managedRuntimeDeployEligibleRuntime(
	stack *orchestratorStack,
	payload map[string]interface{},
	opts ProvisionStackOptions,
	runtimes []controlplane.ServerRuntime,
	now time.Time,
) (controlplane.ServerRuntime, bool) {
	leaseID := strings.TrimSpace(stringFromAny(payload[runtimeFieldLeaseID]))
	if leaseID == "" || !payloadHasManagedRuntimeLease(payload) {
		return controlplane.ServerRuntime{}, false
	}
	serverID := runtimeidentity.LeaseServerID(leaseID)
	if serverID == "" ||
		(strings.TrimSpace(opts.RequiredLeaseID) != "" && strings.TrimSpace(opts.RequiredLeaseID) != leaseID) ||
		(strings.TrimSpace(opts.RequiredServerID) != "" && strings.TrimSpace(opts.RequiredServerID) != serverID) {
		return controlplane.ServerRuntime{}, false
	}
	return exactManagedRuntimeDeployEligibleRuntime(stack, leaseID, serverID, runtimes, now)
}

func exactManagedRuntimeHasDeployEligibleRuntime(
	stack *orchestratorStack,
	leaseID, serverID string,
	runtimes []controlplane.ServerRuntime,
	now time.Time,
) bool {
	_, ok := exactManagedRuntimeDeployEligibleRuntime(stack, leaseID, serverID, runtimes, now)
	return ok
}

func exactManagedRuntimeDeployEligibleRuntime(
	stack *orchestratorStack,
	leaseID, serverID string,
	runtimes []controlplane.ServerRuntime,
	now time.Time,
) (controlplane.ServerRuntime, bool) {
	leaseID = strings.TrimSpace(leaseID)
	serverID = strings.TrimSpace(serverID)
	if leaseID == "" || serverID == "" || runtimeidentity.LeaseServerID(leaseID) != serverID {
		return controlplane.ServerRuntime{}, false
	}
	for _, runtime := range runtimes {
		if runtime.ID == serverID && runtime.LeaseID == leaseID && serverRuntimeAllowsStackDeploy(stack, runtime, now) {
			return runtime, true
		}
	}
	return controlplane.ServerRuntime{}, false
}

func (o *Orchestrator) requireExactManagedRuntimeDeploy(
	ctx context.Context,
	stack *orchestratorStack,
	leaseID, serverID string,
) error {
	runtimes, observedAt, err := o.canonicalDeployRuntimeEvidence(ctx, stack.id, stack)
	if err != nil {
		return err
	}
	if !exactManagedRuntimeHasDeployEligibleRuntime(stack, leaseID, serverID, runtimes, observedAt) {
		return ErrNoAssignedWorkers
	}
	return nil
}

// serverRuntimeAllowsWorkerDeploy is the single deploy-admission predicate for
// Guard state. Approval and legacy Worker.LastSeenAt are not health evidence.
func serverRuntimeAllowsWorkerDeploy(worker controlplane.Worker, runtime controlplane.ServerRuntime, now time.Time) bool {
	if strings.TrimSpace(worker.ID) == "" ||
		runtime.WorkerID != worker.ID ||
		runtime.TenantID != worker.TenantID ||
		runtime.StackID != worker.StackID ||
		runtime.OwnerSubjectID != worker.OwnerSubjectID {
		return false
	}
	stack := &orchestratorStack{id: worker.StackID, tenantID: worker.TenantID, ownerID: worker.OwnerSubjectID}
	return serverRuntimeAllowsStackDeploy(stack, runtime, now)
}

func serverRuntimeAllowsStackDeploy(stack *orchestratorStack, runtime controlplane.ServerRuntime, now time.Time) bool {
	if stack == nil ||
		strings.TrimSpace(stack.id) == "" ||
		runtime.TenantID != stack.tenantID ||
		runtime.StackID != stack.id ||
		runtime.OwnerSubjectID != stack.ownerID {
		return false
	}
	return GuardRuntimeDeployEligible(runtime, now)
}

// GuardRuntimeDeployEligible is the shared current Guard observation gate for
// both unassigned first-install targets and assigned deployment admission.
func GuardRuntimeDeployEligible(runtime controlplane.ServerRuntime, now time.Time) bool {
	if serverregistry.LifecycleState(strings.ToLower(strings.TrimSpace(runtime.LifecycleState))) != serverregistry.LifecycleActive ||
		runtime.LastHeartbeatAt == nil || runtime.LastHeartbeatAt.IsZero() {
		return false
	}
	age := now.UTC().Sub(runtime.LastHeartbeatAt.UTC())
	if age < -30*time.Second || age > runtimehealth.FreshHeartbeatWindow {
		return false
	}
	connection := serverregistry.ConnectionState(strings.ToLower(strings.TrimSpace(runtime.ConnectionState)))
	if connection != serverregistry.ConnectionConnected && connection != serverregistry.ConnectionDegraded {
		return false
	}
	health := serverregistry.HealthState(strings.ToLower(strings.TrimSpace(runtime.HealthState)))
	return health == serverregistry.HealthHealthy || health == serverregistry.HealthDegraded
}

func deployWorkerPayloadFromControlPlane(worker controlplane.Worker, runtime controlplane.ServerRuntime) map[string]any {
	tags := ""
	if raw, ok := worker.Tags["raw"].(string); ok {
		tags = raw
	}
	metadata := nodehandoff.MergeMetadata(nodehandoff.MergeMetadata(worker.Resources, worker.Capabilities), nodehandoff.MetadataFromTags(tags))
	payload := map[string]any{
		"id":                  worker.ID,
		"server_id":           runtime.ID,
		"node_id":             firstNonEmptyString(runtime.NodeID, runtime.ID),
		stackKitNodeNameField: worker.Hostname,
		"type":                worker.Type,
		"provider":            worker.Provider,
		"ip":                  worker.IP,
		// core.Worker.Status is the legacy placement eligibility vocabulary:
		// the placement engine only accepts "online". Reaching this builder
		// already proves connected/degraded Guard admission; preserve that exact
		// observation separately instead of mislabeling it as placement status.
		"status":           "online",
		"connection_state": strings.ToLower(strings.TrimSpace(runtime.ConnectionState)),
		"capabilities": map[string]any{
			"cpu":            worker.CPUCores,
			"ram":            worker.RAMMB,
			"disk":           worker.DiskGB,
			"arch":           worker.Arch,
			"os":             worker.OS,
			"dockerVersion":  worker.DockerVersion,
			"hasNVMe":        worker.HasNVME,
			"hasHWTranscode": worker.HasHWTranscode,
		},
	}
	return applyDeployWorkerHandoff(payload, metadata)
}

func applyDeployWorkerHandoff(payload map[string]any, metadata map[string]any) map[string]any {
	capabilities, _ := payload["capabilities"].(map[string]any)
	if capabilities == nil {
		capabilities = map[string]any{}
		payload["capabilities"] = capabilities
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		role = nodehandoff.NormalizeNodeRole(role)
		payload[nodehandoff.KeyServerNodeRole] = role
		payload["node_role"] = role
		payload["type"] = nodehandoff.WorkerTypeForNodeRole(role)
		capabilities[nodehandoff.KeyServerNodeRole] = role
		capabilities["node_role"] = role
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		payload[nodehandoff.KeyRequestedServices] = services
		payload["services"] = services
		capabilities[nodehandoff.KeyRequestedServices] = services
		capabilities["services"] = services
	}
	for _, key := range []string{
		nodehandoff.KeyServerRemoteHost,
		nodehandoff.KeyServerRemoteUser,
		nodehandoff.KeyServerRemoteAuthMethod,
		nodehandoff.KeyServerRemoteCredential,
		nodehandoff.KeyServerRemoteSSHKey,
	} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			payload[key] = value
			capabilities[key] = value
		}
	}
	if port := nodehandoff.IntFromMap(metadata, nodehandoff.KeyServerRemotePort); port > 0 {
		payload[nodehandoff.KeyServerRemotePort] = port
		capabilities[nodehandoff.KeyServerRemotePort] = port
	}
	if nodehandoff.BoolFromMap(metadata, nodehandoff.KeyServerRemoteUseSudo) {
		payload[nodehandoff.KeyServerRemoteUseSudo] = true
		capabilities[nodehandoff.KeyServerRemoteUseSudo] = true
	}
	return payload
}

// DestroyStackWithOptions creates and enqueues a destroy job with explicit
// request identity context for Postgres-backed control-plane stacks.
func (o *Orchestrator) DestroyStackWithOptions(stackID string, opts ProvisionStackOptions) (string, error) {
	if err := requireStackLifecycleIdentity(opts); err != nil {
		return "", err
	}
	ctx := opts.RequestContext
	if ctx == nil {
		ctx = o.ctx
	}

	unlockStack := o.stackLocks.lock(stackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()

	stack, err := o.findStackForJob(ctx, stackID, opts)
	if err != nil {
		return "", fmt.Errorf("stack not found: %w", err)
	}
	if o.cfg.SupportReplacement != nil {
		if checker, ok := o.cfg.SupportReplacement.Store.(jobs.SupportReplacementStackFenceChecker); ok && checker != nil {
			if fenceErr := checker.EnsureNoActiveSupportReplacementForStack(ctx, stack.tenantID, stack.id); fenceErr != nil {
				return "", fenceErr
			}
		}
		if checker, ok := o.cfg.SupportReplacement.Ops.(jobs.SupportReplacementStackFenceChecker); ok && checker != nil {
			if fenceErr := checker.EnsureNoActiveSupportReplacementForStack(ctx, stack.tenantID, stack.id); fenceErr != nil {
				return "", fenceErr
			}
		}
	}
	managedRuntimeDecommissionRequired, err := o.managedRuntimeDecommissionRequired(ctx, stack)
	if err != nil {
		return "", fmt.Errorf("classify managed runtime before destroy: %w", err)
	}

	// A refusal about the stack's servers is answered before anything is cancelled:
	// refusing is the normal first step of an offline removal and changes nothing.
	// The person must have been told what happens to the servers.
	if err := checkServerDisposition(opts.ServerDisposition, managedRuntimeDecommissionRequired); err != nil {
		return "", err
	}
	// A running operation of a local stack (a deploy or retry) may still
	// change what the deletion has to remove: the job then waits for it and
	// admits the deletion when it holds the stack, and only the servers' state
	// is checked now. A managed stack is admitted now, busy or not: its job
	// deletes the provider server before it releases the port claims, so the
	// claims it releases are the ones recorded here (no readmission).
	deferAdmission := false
	if !managedRuntimeDecommissionRequired {
		busy, err := o.stackExecutionRunning(ctx, stack)
		if err != nil {
			return "", err
		}
		deferAdmission = busy
	}
	if err := o.precheckOfflineRemoval(ctx, stack, managedRuntimeDecommissionRequired, opts.OfflineRemoval, deferAdmission); err != nil {
		return "", err
	}

	destroyResult := map[string]any{}
	if managedRuntimeDecommissionRequired {
		destroyResult[managedDecommissionRecoveryMarkerKey] = managedProviderDecommissionRecoveryMarker(stack.tenantID, stack.id)
	}
	if address := jobs.OwnHomeAddress(stack.config); address != "" {
		// What the removal has to close is known from the homelab itself, not
		// from the servers it still finds.
		destroyResult[jobs.OwnHomeAddressResultField] = address
	}
	if _, takenOver := nodehome.StackTakeover(stack.config); takenOver {
		destroyResult[jobs.TakenOverHomeResultField] = true
	}
	// Cancel process-local work first, then retire every durable pending offer
	// for this exact tenant/stack. Running work deliberately keeps its execution
	// lease: that claim remains the cross-replica barrier until its handler exits
	// or the orphan reclaimer terminalizes it.
	for _, canceledJobID := range o.queue.CancelStackOffers(stackID) {
		o.log.Info("stack_offer_canceled_for_destroy", "job_id", canceledJobID, "stack_id", stackID)
	}
	if o.jobStore != nil {
		cancelled, cancelErr := o.jobStore.CancelPendingStackOperations(ctx, stack.tenantID, stack.id, time.Now().UTC())
		if cancelErr != nil {
			return "", fmt.Errorf("cancel pending stack operations before destroy: %w", cancelErr)
		}
		for _, cancelledJobID := range cancelled {
			o.log.Info("durable_stack_offer_canceled_for_destroy", "job_id", cancelledJobID, "stack_id", stackID)
		}
	}
	if o.cfg.PortInventory != nil && !deferAdmission {
		admission, err := o.destroyNodeAdmission(ctx, stack, managedRuntimeDecommissionRequired, opts.OfflineRemoval, nil)
		if err != nil {
			return "", err
		}
		for key, value := range admission {
			destroyResult[key] = value
		}
	}
	// No renewal of the homelab's link starts from here on, and a running
	// one stops before its next lease (S7, decision 4). A refused deletion
	// above leaves the link renewing.
	if err := o.removeModernLink(ctx, stack.tenantID, stack.id); err != nil {
		return "", fmt.Errorf("stop the link renewal before destroy: %w", err)
	}
	jobID := jobs.NewID()
	job := &jobs.Job{
		ID:         jobID,
		Type:       jobs.JobTypeDestroy,
		TargetType: targetTypeStack,
		TargetID:   stackID,
		TargetName: stack.name,
		Payload: map[string]interface{}{
			stackOwnerIDField:  stack.ownerID,
			stackTenantIDField: stack.tenantID,
			jobs.ManagedRuntimeDecommissionRequiredField: managedRuntimeDecommissionRequired,
		},
		MaxAttempts: 3,
	}
	if opts.OfflineRemoval != nil {
		job.Payload[jobs.OfflineRemovalConfirmPayloadField] = append([]string(nil), opts.OfflineRemoval.ConfirmServerIDs...)
		if opts.OfflineRemoval.ReleaseAddress {
			job.Payload[jobs.ReleaseAddressPayloadField] = true
		}
	}
	if len(destroyResult) > 0 {
		job.Result = destroyResult
	}
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)

	jobID, createErr := o.createJobRecordForStack(ctx, stack, jobID, "destroy", "Queued for destruction", job.Payload, job.Result)
	if createErr != nil {
		return "", createErr
	}
	job.ID = jobID
	if err := o.persistStackStatusForJob(ctx, stack, "stopping"); err != nil {
		return "", fmt.Errorf("fence stack before destroy queue admission: %w", err)
	}

	if err := o.enqueueWithSync(job, stack.tenantID); err != nil {
		return "", err
	}

	o.log.Info("destroy_job_enqueued", "job_id", job.ID, "stack_id", stackID)

	return job.ID, nil
}

func requireStackLifecycleIdentity(opts ProvisionStackOptions) error {
	if strings.TrimSpace(opts.TenantID) == "" {
		return fmt.Errorf("stack lifecycle tenant id is required")
	}
	if strings.TrimSpace(opts.OwnerID) == "" {
		return fmt.Errorf("stack lifecycle owner id is required")
	}
	return nil
}

func (o *Orchestrator) managedRuntimeDecommissionRequired(ctx context.Context, stack *orchestratorStack) (bool, error) {
	if stack == nil {
		return false, errors.New("stack is missing")
	}
	if payloadHasManagedRuntimeLease(stackManagedRuntimePayload(stack)) {
		return true, nil
	}
	if o == nil || o.leaseLister == nil {
		// Local/BYO stacks can retire their own control-plane projection without
		// a managed lease authority. Explicit managed intent still waits
		// fail-closed; when a lister exists we always query it so legacy or
		// quarantined leases remain discoverable even on older stack configs.
		if !managedProviderIntent(stack.config) {
			return false, nil
		}
		return false, errors.New("authority-aware lease inventory is not configured")
	}
	tenantID := strings.TrimSpace(stack.tenantID)
	if tenantID == "" {
		return false, errors.New("stack tenant is missing")
	}
	records, err := o.leaseLister.ListInventoryByTenant(ctx, tenantID)
	if err != nil {
		return false, err
	}
	for _, record := range records {
		lease := record.Lease
		if strings.TrimSpace(lease.Metadata["stack_id"]) != strings.TrimSpace(stack.id) ||
			!managedRuntimeLeaseVisibleToStackOwner(lease, stack) {
			continue
		}
		_, managedProvider := serverruntime.MonthlyRuntimeProfileForProvider(strings.ToLower(strings.TrimSpace(lease.Resource.ProviderID)))
		customerSubstrate := vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) &&
			lease.CustodyClass == vmlease.CustodyCustomerSubstrate
		if monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) || managedProvider || customerSubstrate {
			// Cancellation, archived desired state, and a missing local workspace do
			// not prove that the provider resource is gone. Historical/quarantined
			// rows therefore still require native terminal decommission read-back.
			return true, nil
		}
	}
	return false, nil
}

// DurableReconciliationReady reports whether exact reconcile_lease work has
// restart-safe and HA-fenced custody. The generic in-process queue currently
// does not: its Postgres job schema does not admit reconcile_lease and it has no
// safe stale-running provider-side-effect reclaim. Force must therefore stay
// disabled instead of pretending that an enqueue survived a restart.
func (o *Orchestrator) DurableReconciliationReady() bool {
	return false
}

// EnqueueManagedLeaseReconciliation remains the future adapter seam, but is
// deliberately fail-closed until DurableReconciliationReady can truthfully
// return true. In particular this method must not create an unpersistable
// reconcile_lease row or admit process-local work.
func (o *Orchestrator) EnqueueManagedLeaseReconciliation(ctx context.Context, stackID, tenantID, ownerID, leaseID, resourceGenerationDigest string) (string, error) {
	return "", ErrManagedLeaseReconciliationDurabilityUnavailable
}

// GetJobStatus returns the current status of a job.
func (o *Orchestrator) GetJobStatus(jobID string) (*jobs.Job, error) {
	job, ok := o.queue.Get(jobID)
	if !ok {
		return nil, fmt.Errorf("job not found: %s", jobID)
	}
	return job.DetachedCopy(), nil
}

// GetQueueStats returns queue statistics.
func (o *Orchestrator) GetQueueStats() map[string]int {
	return o.queue.Stats()
}

// destroyNodeAdmission decides what a destroy of a stack on the owner's own
// servers removes: the port-claim snapshot, the servers confirmed gone, a
// Modern Homelab's teardown authority and the local removal authority (or the
// proof that nothing was applied). It reads the current state and changes
// nothing. The destroy request runs it once at admission; the destroy job
// runs it again each time it starts holding the stack (readmitDestroy), so a
// rollout that ran in between is torn down as it is then, never as it was.
// carried is the evidence of an earlier admission of the same deletion: a
// server it confirmed gone whose custody has ended since stays confirmed.
func (o *Orchestrator) destroyNodeAdmission(ctx context.Context, stack *orchestratorStack, managedRuntimeDecommissionRequired bool, request *OfflineRemovalRequest, carried *jobs.OfflineRemovalEvidence) (map[string]any, error) {
	destroyResult := map[string]any{}
	snapshot, snapshotErr := o.cfg.PortInventory.SnapshotForTeardown(ctx, portinventory.TeardownSnapshotRequest{
		TenantID: stack.tenantID, OwnerSubjectID: stack.ownerID, KitDeploymentID: stack.id,
	})
	if snapshotErr == nil {
		snapshotErr = portinventory.ValidateTeardownSnapshot(snapshot)
	}
	if snapshotErr != nil {
		return nil, fmt.Errorf("snapshot port claims before destroy: %w", snapshotErr)
	}
	destroyResult[jobs.PortTeardownSnapshotResultField] = snapshot
	var modern *modernTeardown
	var err error
	if !managedRuntimeDecommissionRequired {
		// A Modern Homelab also ends the cloud server's access and removes
		// the link and the cloud's apps (S6b); nil for every other kit.
		if modern, err = o.modernTeardownAdmission(ctx, stack, snapshot); err != nil {
			return nil, err
		}
	}
	if !managedRuntimeDecommissionRequired && (len(snapshot.Generations) > 0 || modern != nil) {
		// A server whose Guard is silent for good is proven gone by the owner's
		// confirmation, never by a dispatch that cannot arrive: its node-side
		// removal is replaced by evidence, while every reachable server keeps
		// the typed removal on its node.
		offline, offlineErr := o.offlineRemovalEvidence(ctx, stack, snapshot, request, carried, modern)
		if offlineErr != nil {
			return nil, offlineErr
		}
		if offline != nil {
			destroyResult[jobs.OfflineRemovalEvidenceResultField] = *offline
		}
		if modern != nil {
			if err := o.refuseOutdatedGuards(ctx, stack, modern, offlineGone(offline)); err != nil {
				return nil, err
			}
			if err := refuseUnremovableCloudApps(modern, offlineGone(offline)); err != nil {
				return nil, err
			}
			destroyResult[jobs.ModernTeardownAuthorityResultField] = modern.authority
		}
		if len(snapshot.Generations) > 0 && (offline == nil || !offline.CoversEveryGeneration(snapshot)) {
			if o.cfg.StackKitCommander == nil {
				return nil, fmt.Errorf("snapshot port claims before local destroy: typed StackKits dispatcher is not configured")
			}
			applied, appliedErr := o.teardownRuntimeSummary(ctx, stack)
			if appliedErr != nil {
				return nil, fmt.Errorf("read applied workloads before local destroy: %w", appliedErr)
			}
			bindings, bindingErr := o.localStackKitTeardownNodeBindings(ctx, stack, stringFromAny(applied[runtimeFieldStackKitRef]))
			if bindingErr != nil {
				return nil, fmt.Errorf("bind local StackKits teardown nodes: %w", bindingErr)
			}
			authority, authorityErr := jobs.BuildLocalStackKitTeardownAuthority(
				stack.id, stack.stackKitInstanceID, stack.tenantID, stack.ownerID, applied, snapshot, bindings,
			)
			switch {
			case authorityErr == nil:
				home := stackKitRolloutBinding(stack)
				authority.SpecPath, authority.WorkingDirectory = home.SpecPath, home.WorkingDirectory
				destroyResult[jobs.LocalStackKitTeardownAuthorityResultField] = authority
			case errors.Is(authorityErr, jobs.ErrLocalTeardownNoAppliedWorkloads):
				// Nothing was applied, so there is no workload to remove on a node;
				// the job history must prove that no Apply ran before the stack is
				// removed without node teardown.
				noApply, proofErr := o.noApplyRemovalEvidence(ctx, stack, snapshot)
				if proofErr != nil {
					return nil, fmt.Errorf("bind local StackKits teardown authority: %w (removal without node teardown refused: %v)", authorityErr, proofErr)
				}
				destroyResult[jobs.NoApplyRemovalEvidenceResultField] = noApply
			default:
				return nil, fmt.Errorf("bind local StackKits teardown authority: %w", authorityErr)
			}
		}
	}
	return destroyResult, nil
}

// stackExecutionRunning reports a stack with a running operation other than a
// deletion: it holds the stack's execution fence, so a deletion queued now
// waits for it.
func (o *Orchestrator) stackExecutionRunning(ctx context.Context, stack *orchestratorStack) (bool, error) {
	if o.jobStore == nil {
		return false, nil
	}
	history, err := o.jobStore.ListJobsByStack(ctx, stack.tenantID, stack.id, jobs.NoApplyJobScanLimit)
	if err != nil {
		return false, fmt.Errorf("read the operations of stack %s: %w", stack.id, err)
	}
	for index := range history {
		job := &history[index]
		if job.Type != string(jobs.JobTypeDestroy) && strings.EqualFold(strings.TrimSpace(job.State), string(jobs.JobStateRunning)) {
			return true, nil
		}
	}
	return false, nil
}

// readmitDestroy admits a destroy job again at the start of an attempt, with
// the confirmation the person gave at the request and the evidence earlier
// attempts recorded (a server they retired stays confirmed). See
// jobs.DestroyReadmission.
func (o *Orchestrator) readmitDestroy(ctx context.Context, job jobs.JobSnapshot) (map[string]interface{}, bool, error) {
	if o == nil || o.cfg.PortInventory == nil {
		return nil, false, nil
	}
	tenantID, _ := job.Payload[stackTenantIDField].(string)
	ownerID, _ := job.Payload[stackOwnerIDField].(string)
	stack, err := o.findStackForJob(ctx, job.TargetID, ProvisionStackOptions{TenantID: tenantID, OwnerID: ownerID})
	if errors.Is(err, controlplane.ErrNotFound) {
		// The stack's projection is already retired: the deletion keeps its
		// recorded admission and finishes.
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the stack before its deletion: %w", err)
	}
	var carried *jobs.OfflineRemovalEvidence
	if raw, ok := job.Result[jobs.OfflineRemovalEvidenceResultField]; ok {
		evidence, decodeErr := jobs.DecodeOfflineRemovalEvidence(raw)
		if decodeErr != nil {
			return nil, false, fmt.Errorf("read the deletion's earlier offline evidence: %w", decodeErr)
		}
		carried = &evidence
	}
	var request *OfflineRemovalRequest
	if confirmed := payloadStrings(job.Payload[jobs.OfflineRemovalConfirmPayloadField]); len(confirmed) > 0 {
		// A confirmed server an earlier attempt retired needs no confirmation
		// any more (a retired Cloud server is no longer one of the stack's
		// servers at all); the others stay confirmed.
		remaining := make([]string, 0, len(confirmed))
		for _, serverID := range confirmed {
			retired, retiredErr := o.modernServerRetired(ctx, stack, strings.TrimSpace(serverID))
			if retiredErr != nil {
				return nil, false, retiredErr
			}
			if !retired {
				remaining = append(remaining, serverID)
			}
		}
		if len(remaining) > 0 {
			request = &OfflineRemovalRequest{ConfirmServerIDs: remaining}
		}
	}
	fields, err := o.destroyNodeAdmission(ctx, stack, false, request, carried)
	if err != nil {
		var modernRefusal *ModernTeardownRefusal
		if errors.As(err, &modernRefusal) {
			servers := make([]string, 0, len(modernRefusal.Servers))
			for _, server := range modernRefusal.Servers {
				servers = append(servers, firstNonEmptyString(server.Name, server.ID))
			}
			return nil, false, &jobs.DestroyAdmissionRefusal{Code: modernRefusal.Code, Message: modernRefusal.Message, Servers: servers}
		}
		var offlineRefusal *OfflineRemovalError
		if errors.As(err, &offlineRefusal) && offlineRefusal.Code != ReasonOfflineRemovalUnavailable {
			return nil, false, &jobs.DestroyAdmissionRefusal{Code: offlineRefusal.Code, Message: offlineRefusal.Message}
		}
		return nil, false, err
	}
	return fields, true, nil
}

// payloadStrings reads a string list from a job payload, nil when absent.
func payloadStrings(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}
