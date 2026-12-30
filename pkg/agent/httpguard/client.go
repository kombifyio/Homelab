// Package httpguard implements the outbound HTTPS-only runtime channel used by
// kombify Guard when inbound gRPC/mTLS is not reachable from the control plane.
package httpguard

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	defaultInterval       = guardcompat.HeartbeatInterval
	defaultRequestTimeout = 15 * time.Second
	defaultRetryAttempts  = 3
	maxResponseBody       = 64 << 10
	// A poll returns one typed command. Its candidate (or Inventory on later
	// operations) is base64 JSON, plus bounded envelope/identity metadata.
	maxCommandResponseBody = 4*((stackkitcommand.MaxInitCandidateBytes+2)/3) + maxResponseBody
	emptyCommandPollDelay  = time.Second
	// Unchanged Guard inventories skip the 30 s tick, send a tiny freshness
	// touch every ~60 s (inside the 90 s server FreshHeartbeatWindow /
	// portObservationTTL), and send a full safety-net snapshot every 15 min.
	inventoryUnchangedRefreshInterval = 45 * time.Second
	inventoryFullRefreshInterval      = 15 * time.Minute
	inventoryLegacyRefreshInterval    = 60 * time.Second
)

// Collector returns a fresh, observed inventory snapshot. Implementations must
// not manufacture service state when an observation source is unavailable.
type Collector interface {
	Collect(context.Context) (Snapshot, error)
}

type CommandExecutor interface {
	Execute(context.Context, *agentpb.StackKitCommand) *agentpb.StackKitResult
}

type streamingCommandExecutor interface {
	ExecuteStreaming(context.Context, *agentpb.StackKitCommand, func(*agentpb.LogEntry)) *agentpb.StackKitResult
}

// stagedCollector lets host liveness be published before slower service
// discovery. SystemCollector implements this path; custom collectors can keep
// using the single Collect method.
type stagedCollector interface {
	CollectHostSnapshot(context.Context) (Snapshot, error)
	CollectInventory(context.Context, Snapshot) (Snapshot, error)
}

// Config describes one enrolled outbound runtime channel.
type Config struct {
	HeartbeatURL     string
	InventoryURL     string
	CommandURL       string
	CommandResultURL string
	RuntimeLogURL    string
	AgentToken       string
	RuntimeAgentID   string
	ServerID         string
	TenantID         string
	OwnerID          string
	StackID          string
	LeaseID          string
	AgentVersion     string
	SourceEpoch      string
	Interval         time.Duration
	RequestTimeout   time.Duration
	RetryAttempts    int
	HTTPClient       *http.Client
	Collector        Collector
	CommandExecutor  CommandExecutor
	WorkerExecutor   WorkerExecutor
	WorkerCommandURL string
	WorkerResultURL  string
	// RuntimeConvergence supplies the provider-neutral package convergence
	// state. The callback is read atomically by the caller-owned tracker and is
	// intentionally separate from service inventory collection.
	RuntimeConvergence func() runtimeconvergence.Snapshot
	// HostMaintenanceCapabilities reports the host maintenance capability
	// when this agent can run the StackKits host commands; nil or empty
	// advertises nothing.
	HostMaintenanceCapabilities func() []string
	ApplicationCapabilities     func() []string
	InstalledUpdateSupport      func(context.Context) (*stackkitcommand.InstalledUpdateSupport, error)
	// TerminalRelayCapable reports, at each request, whether this Guard runs
	// the terminal relay (guard.terminal.v2): only while the privileged
	// executor advertises the container terminal. Nil advertises nothing.
	TerminalRelayCapable func() bool
	// Posture reports the Guard's isolation and update state; nil omits it.
	Posture func() *guardbinding.Posture
	// StackKitHome reports the StackKits home installed on this host. Nil, and
	// an observation that failed, send none: the control plane then keeps no
	// home for this server.
	StackKitHome     func(context.Context) *nodehome.Observation
	OnFirstHeartbeat func()
	// OnProgress is called whenever the publish loop advances: each cycle,
	// each request attempt and each wait tick. A service watchdog uses it to
	// tell a hung loop from one that is merely waiting for the control plane.
	OnProgress func()
	Logger     *slog.Logger
	// BindingSigningKeys are the control-plane keys this Guard pins for command
	// bindings. Empty accepts unsigned bindings, as before signing existed.
	BindingSigningKeys []guardbinding.PinnedKey
	// AuthorityRevoked reports whether this Guard has observed that the control
	// plane revoked its identity. Once true, no further effect is admitted,
	// including one already admitted but not yet started. Nil observes none.
	AuthorityRevoked func() bool
	// TenantRebind connects the Guard's same-subject tenant rebind custody
	// (hostidentity.Manager). Nil ignores offers.
	TenantRebind TenantRebindCustody
}

// TenantRebindCustody stores a tenant rebind offer from the heartbeat answer
// and decides, when the control plane refuses the current credential, whether
// a stored offer for exactly this tenant is ready to be applied.
type TenantRebindCustody interface {
	// StageTenantRebind validates and stores an offer; a repeated offer of the
	// stored directive is a no-op.
	StageTenantRebind(offer guardidentity.TenantRebindOffer) error
	// StagedTenantRebindID is the directive id to acknowledge, or "".
	StagedTenantRebindID() string
	// TenantRebindReadyAfterRefusal is called after the control plane refused
	// the current credential: it proves a stored offer's credential against the
	// control plane and reports whether the offer became ready.
	TenantRebindReadyAfterRefusal(ctx context.Context) bool
}

// ErrTenantRebindReady stops the Guard after the control plane refused its
// credential while it holds a tenant rebind offer for its current tenant. The
// service restarts, applies the offer and continues under the canonical tenant.
var ErrTenantRebindReady = guardidentity.ErrTenantRebindReady

// Client continuously publishes authenticated heartbeat and inventory
// observations. It never logs the bearer token or request payload.
type Client struct {
	cfg                   Config
	httpClient            *http.Client
	log                   *slog.Logger
	sourceEpoch           string
	sequence              atomic.Int64
	firstHeartbeat        sync.Once
	inventoryWake         chan struct{}
	inventoryRequestMu    sync.Mutex
	lastInventoryRequest  string
	forceInventoryPublish atomic.Bool
	// finishedCommands are the latest changing commands that ended here, oldest
	// first; guarded by inventoryRequestMu.
	finishedCommands     []string
	lastInventoryDigest  [32]byte
	hasInventoryDigest   bool
	lastInventorySentAt  time.Time
	lastInventoryFreshAt time.Time
	// Owned by the serial reporting loop. The heartbeat is a separate endpoint.
	inventoryResumeAt    time.Time
	inventoryRetryDelay  time.Duration
	unchangedUnsupported bool
	// workerGate is held while a provider command runs (HoldWorker).
	workerGate chan struct{}
	// commandGate is held while a typed command is claimed and run (HoldCommands).
	commandGate chan struct{}
	// durable is set by EnableDurableOperations and selects the journaled typed
	// command path.
	durable *durableOps
	// resultsPausedUntil (Unix nanoseconds) is when result deliveries may ask
	// again after the control plane answered one with Retry-After.
	resultsPausedUntil atomic.Int64
}

// revocationObserved reports an observed revocation of this Guard's identity.
func (c *Client) revocationObserved() bool {
	return c.cfg.AuthorityRevoked != nil && c.cfg.AuthorityRevoked()
}
