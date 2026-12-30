package routes

import (
	"context"
	"net/netip"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/internal/executionchannel"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

const (
	terminalIdleLimit           = 10 * time.Minute
	terminalHardLimit           = 60 * time.Minute
	terminalReauthPurpose       = "kombify.cloud.server-terminal.v1"
	terminalTransportSSH        = "ssh"
	terminalTransportGuardRelay = "guard_relay"
	// terminalSubprotocol is the stream's WebSocket subprotocol. The browser
	// offers it, through the Gateway beside its `bearer.<jwt>`, which the
	// Gateway lifts and strips; the upgrader echoes only this one.
	terminalSubprotocol = "kombify.terminal.v1"
)

var shellIdentityPattern = regexp.MustCompile(`^[A-Za-z0-9._:@\[\]-]+$`)

type ServerTerminalRouteConfig struct {
	Posture *guardposture.Service
	Jobs    controlplane.JobStore
	Servers controlplane.ServerRuntimeStore
	// Services lists the services the Homelab manages on a server. A
	// container terminal opens only for one of them; nil refuses every
	// container terminal and keeps the host terminal.
	Services controlplane.ServiceRuntimeStore
	Targets  jobs.ManagedRuntimeTargetResolver
	Wallet   controlplane.WalletStore
	Activity controlplane.ActivityStore
	Now      func() time.Time
	// KombifyWallet is the central kombify Wallet client. When set, a
	// wallet_item_id that is a kombify Wallet item id is read from the Wallet;
	// any other id keeps resolving against the legacy Wallet store.
	KombifyWallet *kombifywallet.Client
	// ResolveHost resolves a managed target's SSH host to the addresses it
	// answers with. Nil uses the process resolver. The Gateway access tuple
	// route refuses a host whose answer is not publicly routable.
	ResolveHost func(ctx context.Context, host string) ([]netip.Addr, error)
	// Relay holds live outbound Guard terminal relay WebSockets for local, BYO,
	// and NAT servers that have no managed SSH lease.
	Relay *terminalrelay.Hub
	// Features decides the owner's guard_terminal_relay flag; nil keeps the
	// Guard relay off.
	Features terminalFeatures
	// Workers and Identities are read when a relayed stream attaches: the
	// worker must still be active and key-bound at the generation the session
	// was created under.
	Workers    controlplane.WorkerStore
	Identities ServerTerminalIdentityReader
	// BindingSigner signs the open with the worker's own binding key, as for
	// every other binding. Nil derives it from the encryption key base.
	BindingSigner WorkerBindingSignerFactory
	// Facts, when set, is bound to these routes so the runtime summary reads
	// the same application terminal fact.
	Facts *ServerTerminalFacts
	// GatewayStreamBase is the public Gateway base of the Homelab API as a
	// wss:// URL (SaaS: wss://api.kombify.io/v1/homelab). A session created
	// through the Gateway answers its stream there, so the upgrade carries the
	// same signed identity and flag decision. Empty, or a self-hosted
	// edition, answers the request's own origin.
	GatewayStreamBase string
	// AppOrigin is the hosted app's browser origin (SaaS:
	// https://homelab.kombify.io). Its upgrade through the Gateway is
	// cross-origin and admitted only on a verified edge hop; empty admits no
	// cross-origin upgrade.
	AppOrigin string
}

// ServerTerminalIdentityReader reads a worker's host-key identity.
type ServerTerminalIdentityReader interface {
	GetWorkerIdentity(ctx context.Context, tenantID, workerID string) (*controlplane.WorkerIdentity, error)
}

type serverTerminalHandlers struct {
	posture     *guardposture.Service
	jobs        controlplane.JobStore
	servers     controlplane.ServerRuntimeStore
	services    controlplane.ServiceRuntimeStore
	targets     jobs.ManagedRuntimeTargetResolver
	relay       *terminalrelay.Hub
	features    terminalFeatures
	workers     controlplane.WorkerStore
	identities  ServerTerminalIdentityReader
	signer      WorkerBindingSignerFactory
	wallet      controlplane.WalletStore
	kombify     *kombifywallet.Client
	activity    controlplane.ActivityStore
	now         func() time.Time
	resolveHost func(context.Context, string) ([]netip.Addr, error)
	installKey  func(context.Context, *jobs.ManagedRuntimeTarget, string, string) error
	channel     *executionchannel.Channel
	mu          sync.Mutex
	sessions    map[string]*serverTerminalSession
	active      map[string]string
	// recheckEvery is how often a live managed SSH session rereads the
	// stored switch, as the hub rechecks relayed sessions.
	recheckEvery time.Duration
	// storeReadTimeout bounds each read of the stored switch; zero means
	// terminalrelay.BindingCheckTimeout.
	storeReadTimeout time.Duration
	// gatewayStreamBase and appOrigin: ServerTerminalRouteConfig.
	gatewayStreamBase, appOrigin string
}

// serverTerminalSession is one browser terminal. container names the managed
// service container the session execs into; empty is the host shell.
type serverTerminalSession struct {
	id, tenantID, ownerID, serverID, stackID string
	workerID                                 string
	transport                                string
	container                                string
	target                                   *jobs.ManagedRuntimeTarget
	hostKeyFingerprint                       string
	createdAt, expiresAt                     time.Time
	// attachBy is when an unattached relayed session expires (2 minutes after
	// its step-up); zero keeps the managed SSH session's hard limit.
	attachBy time.Time
	// auditRef is the started event's ID, carried in the signed open; and
	// workerGeneration the credential generation the session was created at.
	auditRef          string
	workerGeneration  int64
	hostCleanup       string
	attached          bool
	bytesIn, bytesOut atomic.Int64
	// stop ends a managed SSH session from outside its stream with a reason
	// (the owner turned terminal access off); relayed sessions end through
	// the hub.
	stop chan string
}

// live reports whether the session still holds its owner + target slot: an
// unattached relayed session only until its attach window ends.
func (s *serverTerminalSession) live(now time.Time) bool {
	if !s.attached && !s.attachBy.IsZero() {
		return now.Before(s.attachBy)
	}
	return now.Before(s.expiresAt)
}

type serverAccessResponse struct {
	ServerID               string `json:"server_id"`
	Host                   string `json:"host,omitempty"`
	User                   string `json:"user,omitempty"`
	Port                   int    `json:"port,omitempty"`
	HostKeyFingerprint     string `json:"host_key_fingerprint,omitempty"`
	UserKeyFingerprint     string `json:"user_key_fingerprint,omitempty"`
	SSHCommand             string `json:"ssh_command,omitempty"`
	ManualCommandAvailable bool   `json:"manual_command_available"`
	ConnectReady           bool   `json:"connect_ready"`
	// OwnerSSHAccess is the generation-bound owner SSH grant: "enabled" or
	// "disabled". Disabled revokes direct owner SSH; the Kombify-mediated
	// browser terminal is governed separately by fresh re-authentication.
	OwnerSSHAccess string `json:"owner_ssh_access"`
	// AgentLogins are the principals the owner's SSH CA trust gives the agent
	// logins of this server (StackKits ADR-0057, ADR-0058).
	AgentLogins map[string][]string `json:"agent_logins,omitempty"`
	// HostTerminal is the server shell, offered only over managed SSH;
	// ApplicationTerminal is a shell inside one of the server's managed
	// application containers (design 9.2).
	HostTerminal        terminalFact `json:"host_terminal"`
	ApplicationTerminal terminalFact `json:"application_terminal"`
}

// terminalFact is one availability fact of a server's browser terminals:
// whether it opens now, and the closed reason when it does not.
type terminalFact struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

func availableTerminal() terminalFact { return terminalFact{Available: true} }

func refusedTerminal(reason string) terminalFact { return terminalFact{Reason: reason} }

type createTerminalSessionRequest struct {
	ReauthTimestamp string `json:"reauth_timestamp"`
	ReauthSignature string `json:"reauth_signature"`
	// Container opens the terminal inside the named container of a service
	// the Homelab manages on this server instead of the host shell.
	Container string `json:"container"`
}

type authorizeServerKeyRequest struct {
	WalletItemID    string `json:"wallet_item_id"`
	Confirm         bool   `json:"confirm"`
	ReauthTimestamp string `json:"reauth_timestamp"`
	ReauthSignature string `json:"reauth_signature"`
}

type createTerminalSessionResponse struct {
	SessionID        string    `json:"session_id"`
	StreamURL        string    `json:"stream_url"`
	ExpiresAt        time.Time `json:"expires_at"`
	IdleLimitSeconds int64     `json:"idle_limit_seconds"`
}

type terminalWireMessage struct {
	Type   string `json:"type"`
	Data   string `json:"data,omitempty"`
	Cols   int    `json:"cols,omitempty"`
	Rows   int    `json:"rows,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func RegisterServerTerminalRoutes(r *httpx.Router, cfg ServerTerminalRouteConfig) {
	if cfg.Servers == nil || (cfg.Targets == nil && cfg.Relay == nil) {
		return
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	h := &serverTerminalHandlers{
		posture: cfg.Posture, jobs: cfg.Jobs, servers: cfg.Servers, services: cfg.Services, targets: cfg.Targets, relay: cfg.Relay, wallet: cfg.Wallet, kombify: cfg.KombifyWallet, activity: cfg.Activity, now: cfg.Now,
		features: cfg.Features, workers: cfg.Workers, identities: cfg.Identities, signer: terminalBindingSigner(cfg.BindingSigner),
		gatewayStreamBase: terminalGatewayStreamBase(cfg.GatewayStreamBase), appOrigin: config.SanitizeOrigin(cfg.AppOrigin),
		resolveHost: cfg.ResolveHost,
		installKey:  installAuthorizedKey,
		channel:     &executionchannel.Channel{Servers: cfg.Servers, Targets: cfg.Targets, Now: cfg.Now},
		sessions:    map[string]*serverTerminalSession{}, active: map[string]string{},
		recheckEvery: terminalrelay.BindingCheckInterval,
	}
	if cfg.Facts != nil {
		cfg.Facts.handlers.Store(h)
	}
	r.GET("/api/v1/servers/{serverId}/access", h.access)
	r.PUT("/api/v1/servers/{serverId}/terminal-access", h.setTerminalAccess)
	r.POST("/api/v1/servers/{serverId}/access/authorized-key", h.authorizeUserKey)
	r.POST("/api/v1/servers/{serverId}/terminal-sessions", h.createSession)
	r.GET("/api/v1/terminal-sessions/{sessionId}/stream", h.stream)
	h.registerGatewayAccessRoute(r)
}
