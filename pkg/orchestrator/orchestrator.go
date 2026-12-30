// Package orchestrator provides the central orchestration layer for kombifyHomelab.
package orchestrator

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/originca"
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
	// firstSetup reads a server before its first setup (first_setup.go).
	firstSetup atomic.Pointer[FirstSetupSources]
	now        func() time.Time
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
	// FirstSetupApproval is the household owner's answer to the changes shown
	// for a server that already runs a Home Assistant.
	FirstSetupApproval *FirstSetupAnswer
	// ServerDisposition is what the person was told a destroy does to the
	// servers (ServerDispositionKept or ServerDispositionDeleted); empty when
	// the caller stated nothing.
	ServerDisposition string
	// CopiesWarning carries the server-admitted personal acknowledgement of
	// the advance Home Assistant copies warning for this destroy request
	// (D-2026-12-29-03, ADR-041). Nil when no personal owner proof was supplied.
	CopiesWarning            *CopiesWarningAcknowledgement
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
