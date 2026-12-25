package routes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/kombifyio/homelab/internal/executionchannel"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"golang.org/x/crypto/ssh"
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

func (h *serverTerminalHandlers) access(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.access")
	if err != nil || server == nil {
		return err
	}
	access := h.resolveAccess(e.Request.Context(), *server, ownerID)
	return httpx.Success(e, http.StatusOK, access)
}

func (h *serverTerminalHandlers) createSession(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.terminal")
	if err != nil || server == nil {
		return err
	}
	if serverTerminalDemoRestricted(e.Request.Context(), server.TenantID, ownerID) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This action is disabled on the kombify demo account", demoRestrictedDetails("runtime_ssh"))
	}
	var request createTerminalSessionRequest
	if e.Request.Body != nil && e.Request.ContentLength != 0 {
		if bindErr := e.BindBody(&request); bindErr != nil {
			return httpx.BadRequest(e, "Invalid terminal session request", nil)
		}
	}
	container := strings.TrimSpace(request.Container)
	timestamp := firstNonEmptyWallet(request.ReauthTimestamp, e.Request.Header.Get("X-Kombify-Reauth-Timestamp"), e.Request.Header.Get("X-Homelab-Reauth-Timestamp"))
	signature := firstNonEmptyWallet(request.ReauthSignature, e.Request.Header.Get("X-Kombify-Reauth-Signature"), e.Request.Header.Get("X-Homelab-Reauth-Signature"))
	// A request that arrived through the Gateway is decided by its signed
	// sign-in time alone. An HMAC or session proof never stands in for it, or
	// an agent, a delegated user, a v2 envelope or an old sign-in could open
	// a terminal with an assertion the hop carried along.
	reauthenticated := false
	if middleware.IsEdgeAuthenticated(e.Request.Context()) {
		reauthenticated = h.edgeSignInFresh(e, *server, ownerID)
	} else {
		reauthenticated = h.validReauth(e.Request.Context(), ownerID, server.ID, timestamp, signature)
	}
	if !reauthenticated {
		h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", terminalAuditDetails(auditContainer(container), map[string]any{"error_class": "reauth_required"}))
		return stepUpRequired(e, "Fresh server-terminal re-authentication required", serverAccessStepUpReason)
	}
	// The host shell opens by its fact, a container shell by the application
	// terminal fact (design 9.2). A server without a lease opens a container
	// shell only through its Guard, and only with the guard_terminal_relay
	// flag on; it never opens a host shell (row A29).
	leased := strings.TrimSpace(server.LeaseID) != ""
	access := h.resolveAccess(e.Request.Context(), *server, ownerID)
	fact := access.HostTerminal
	if container != "" {
		fact = access.ApplicationTerminal
	}
	if !fact.Available {
		if fact.Reason == terminalReasonTurnedOff || (!leased && h.relayEnabled(e.Request.Context(), ownerID)) {
			transport := terminalTransportSSH
			if !leased {
				transport = terminalTransportGuardRelay
			}
			details := map[string]any{"error_class": fact.Reason, "transport": transport}
			if containerNamePattern.MatchString(container) {
				details = terminalAuditDetails(container, details)
			}
			h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", details)
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Browser terminal is unavailable", map[string]any{terminalDetailReason: fact.Reason})
	}
	if container != "" && !h.managedContainer(e.Request.Context(), *server, ownerID, container) {
		// A name outside Docker's grammar is never echoed into the audit.
		if containerNamePattern.MatchString(container) {
			h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", terminalAuditDetails(container, map[string]any{"error_class": "container_not_managed"}))
		} else {
			h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", map[string]any{"error_class": "container_invalid"})
		}
		return httpx.NotFound(e, "Managed service container not found on this server")
	}
	var (
		transport       = terminalTransportSSH
		target          *jobs.ManagedRuntimeTarget
		relayGeneration int64
	)
	if leased {
		resolvedTarget, resolveErr := h.resolveTarget(e.Request.Context(), *server, ownerID)
		if resolveErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed server access is unavailable", nil)
		}
		target = resolvedTarget
	} else {
		// Only a container shell gets here: the host fact of a server
		// without a lease is never available.
		transport = terminalTransportGuardRelay
		generation, admitted := h.relayWorkerGeneration(e.Request.Context(), *server)
		if !admitted {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Browser terminal is unavailable", map[string]any{terminalDetailReason: terminalReasonRepairRequired})
		}
		relayGeneration = generation
	}
	now := h.now().UTC()
	key := terminalSessionKey(ownerID, server.ID, container)
	h.mu.Lock()
	if existingID := h.active[key]; existingID != "" {
		if existing := h.sessions[existingID]; existing != nil && existing.live(now) {
			h.mu.Unlock()
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A terminal session is already active for this server", nil)
		}
		delete(h.sessions, existingID)
	}
	session := &serverTerminalSession{
		id: uuid.NewString(), tenantID: server.TenantID, ownerID: ownerID, serverID: server.ID, stackID: server.StackID,
		workerID: server.WorkerID, transport: transport,
		container: container, target: target, hostKeyFingerprint: access.HostKeyFingerprint, createdAt: now, expiresAt: now.Add(terminalHardLimit),
	}
	if transport == terminalTransportGuardRelay {
		session.attachBy = now.Add(terminalRelayAttachWindow)
		session.workerGeneration = relayGeneration
	} else {
		session.stop = make(chan string, 1)
	}
	h.sessions[session.id], h.active[key] = session, session.id
	h.mu.Unlock()
	// Registered where the owner switch ends sessions: a switch turned off
	// since the facts were read either ended this session or is seen now.
	if h.storedOff(e.Request.Context(), server.TenantID, server.ID) {
		h.mu.Lock()
		delete(h.sessions, session.id)
		delete(h.active, key)
		h.mu.Unlock()
		h.audit(e.Request.Context(), *server, ownerID, "server_terminal_denied", "warning", terminalAuditDetails(auditContainer(container), map[string]any{"error_class": terminalReasonTurnedOff, "transport": transport}))
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Browser terminal is unavailable", map[string]any{terminalDetailReason: terminalReasonTurnedOff})
	}
	time.AfterFunc(firstPositiveDuration(session.attachBy.Sub(now), terminalHardLimit), func() { h.expireUnattached(session.id) })
	auditRef := h.audit(e.Request.Context(), *server, ownerID, "server_terminal_started", "info", terminalAuditDetails(container, map[string]any{"transport": transport}))
	if transport == terminalTransportGuardRelay {
		// The signed open names the started event; without one no open is
		// minted.
		h.mu.Lock()
		session.auditRef = auditRef
		h.mu.Unlock()
		if auditRef == "" {
			h.finish(session, "audit_unavailable")
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Browser terminal is unavailable", nil)
		}
	}
	return httpx.Success(e, http.StatusCreated, createTerminalSessionResponse{
		SessionID: session.id, StreamURL: h.streamURL(e.Request, session.id),
		ExpiresAt: session.expiresAt, IdleLimitSeconds: int64(terminalIdleLimit.Seconds()),
	})
}

func (h *serverTerminalHandlers) authorizeUserKey(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.access.authorize-key")
	if err != nil || server == nil {
		return err
	}
	if serverTerminalDemoRestricted(e.Request.Context(), server.TenantID, ownerID) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"This action is disabled on the kombify demo account", demoRestrictedDetails("runtime_ssh"))
	}
	if h.wallet == nil && h.kombify == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wallet custody is unavailable", nil)
	}
	if !executionchannel.OwnerSSHAccessFromMetadata(server.Metadata).Enabled() {
		return ownerSSHAccessDisabled(e)
	}
	var request authorizeServerKeyRequest
	if bindErr := e.BindBody(&request); bindErr != nil || !request.Confirm || strings.TrimSpace(request.WalletItemID) == "" {
		return httpx.BadRequest(e, "A confirmed Wallet SSH key is required", nil)
	}
	timestamp := firstNonEmptyWallet(request.ReauthTimestamp, e.Request.Header.Get("X-Kombify-Reauth-Timestamp"), e.Request.Header.Get("X-Homelab-Reauth-Timestamp"))
	signature := firstNonEmptyWallet(request.ReauthSignature, e.Request.Header.Get("X-Kombify-Reauth-Signature"), e.Request.Header.Get("X-Homelab-Reauth-Signature"))
	// The same rule as opening a terminal: through the Gateway the signed
	// sign-in time alone decides, and no HMAC or session proof stands in.
	reauthenticated := false
	if middleware.IsEdgeAuthenticated(e.Request.Context()) {
		reauthenticated = h.edgeSignInFresh(e, *server, ownerID)
	} else {
		reauthenticated = h.validReauth(e.Request.Context(), ownerID, server.ID, timestamp, signature)
	}
	if !reauthenticated {
		h.audit(e.Request.Context(), *server, ownerID, "server_ssh_key_denied", "warning", map[string]any{"error_class": "reauth_required"})
		return stepUpRequired(e, "Fresh server-access re-authentication required", serverAccessStepUpReason)
	}
	publicKey, userFingerprint, ok := h.userPublicKey(e, *server, ownerID, strings.TrimSpace(request.WalletItemID))
	if !ok {
		return nil
	}
	target, targetErr := h.resolveTarget(e.Request.Context(), *server, ownerID)
	if targetErr != nil || !executionchannel.HasCredential(target) {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Managed server access is unavailable", nil)
	}
	hostFingerprint, _, _, hostErr := executionchannel.PinnedHostKey(target.SSHHostKey)
	if hostErr != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Confirmed server host key is required", nil)
	}
	installCtx, cancel := context.WithTimeout(e.Request.Context(), 30*time.Second)
	defer cancel()
	installer := h.installKey
	if installer == nil {
		installer = installAuthorizedKey
	}
	if installErr := installer(installCtx, target, hostFingerprint, publicKey); installErr != nil {
		h.audit(e.Request.Context(), *server, ownerID, "server_ssh_key_denied", "warning", map[string]any{"error_class": "installation_failed"})
		return httpx.Error(e, http.StatusBadGateway, ksapi.ErrCodeUnavailable, "SSH public key installation failed", nil)
	}
	if persistErr := h.persistUserKeyFingerprint(e.Request.Context(), *server, userFingerprint); persistErr != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "SSH key was installed but access evidence could not be persisted; refresh and retry", nil)
	}
	if h.channel != nil {
		if grantErr := h.channel.RecordAuthorizedOwnerKey(e.Request.Context(), *server, executionchannel.OwnerSSHKey{
			Fingerprint: userFingerprint, PublicKey: publicKey,
		}, ownerID); grantErr != nil {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "SSH key was installed but the owner SSH grant could not be persisted; refresh and retry", nil)
		}
	}
	metadata := make(map[string]any, len(server.Metadata)+1)
	for key, value := range server.Metadata {
		metadata[key] = value
	}
	metadata["user_ssh_key_fingerprint"] = userFingerprint
	server.Metadata = metadata
	h.audit(e.Request.Context(), *server, ownerID, "server_ssh_key_authorized", "info", map[string]any{"user_key_fingerprint": userFingerprint})
	return httpx.Success(e, http.StatusOK, h.resolveAccess(e.Request.Context(), *server, ownerID))
}

// userPublicKey reads the SSH public key to authorize. A kombify Wallet item
// id is read through the kombify Wallet (the node access item's public key, or
// the one derived from its private key); any other id is a legacy wallet row.
// When it cannot produce a key it has already answered the request and ok is
// false.
func (h *serverTerminalHandlers) userPublicKey(e *httpx.Event, server controlplane.ServerRuntime, ownerID, itemID string) (publicKey, fingerprint string, ok bool) {
	if h.kombify != nil && kombifywallet.IsItemID(itemID) {
		access, err := h.kombify.NodeAccess(e.Request.Context(), ownerID, itemID)
		if err != nil {
			h.audit(e.Request.Context(), server, ownerID, "server_ssh_key_denied", "warning", map[string]any{"error_class": "wallet_item_unavailable"})
			_ = kombifywallet.Denied(err).Write(e)
			return "", "", false
		}
		defer access.Wipe()
		publicKey, fingerprint, err = access.PublicKeyLine()
		if err != nil {
			_ = kombifywallet.Denied(err).Write(e)
			return "", "", false
		}
		return publicKey, fingerprint, true
	}
	if h.kombify != nil {
		// kombify Wallet mode never reads a legacy wallet_items row.
		_ = kombifywallet.ItemInvalid().Write(e)
		return "", "", false
	}
	if h.wallet == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wallet custody is unavailable", nil)
		return "", "", false
	}
	item, itemErr := h.wallet.GetWalletItem(e.Request.Context(), server.TenantID, itemID)
	if itemErr != nil || item == nil || !walletItemOwnedBy(item.Metadata, ownerID) {
		_ = httpx.NotFound(e, "Wallet SSH key not found")
		return "", "", false
	}
	publicKey, fingerprint, keyErr := walletSSHPublicKey(item)
	if keyErr != nil {
		_ = httpx.BadRequest(e, "Wallet item does not contain a valid SSH public key", nil)
		return "", "", false
	}
	return publicKey, fingerprint, true
}

func serverTerminalDemoRestricted(ctx context.Context, tenantID, ownerID string) bool {
	if demoguard.IsDemoSubject(tenantID, ownerID) {
		return true
	}
	// Only the verified v7 context binds principal type; client headers are not authority.
	claims, verified := middleware.VerifiedStepUpFromContext(ctx)
	return verified && strings.TrimSpace(claims.PrincipalType) == "demo"
}

// ownerSSHAccessDisabled explains why key authorization is refused and how to
// restore it, without dispatching any node change.
func ownerSSHAccessDisabled(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Owner SSH access is disabled for this server", map[string]any{
		"error_code":  "managed_ssh_access_disabled",
		"reason_code": "owner_ssh_access_disabled",
		"retryable":   false,
		"user_guidance": map[string]any{
			"title": "SSH access is turned off",
			"body":  "Direct SSH for this managed server was disabled. No key was installed.",
			"next_steps": []string{
				"Turn SSH access on for this server, then authorize your Wallet SSH key again.",
			},
		},
	})
}

func (h *serverTerminalHandlers) validReauth(ctx context.Context, ownerID, resourceID, timestamp, signature string) bool {
	if verifySessionReauth(ctx, h.now(), ownerID, terminalReauthPurpose, resourceID) == nil {
		return true
	}
	secret := walletReauthSecret()
	if secret == "" {
		return false
	}
	return verifyWalletSignature(ownerID, resourceID, timestamp, signature, secret, terminalReauthPurpose, h.now()) == nil ||
		verifyWalletSignature(ownerID, resourceID, timestamp, signature, secret, walletPlatformReauthAssertionPurpose, h.now()) == nil
}

// edgeSignInFresh is the re-authentication of a terminal opened through the
// Gateway (blocker (a)): the person's own sign-in time (Auth0 auth_time) that
// the edge signed into a v7 or v9 envelope, no older than the same window as
// the session's own re-authentication, from the server's owner as a person
// in the server's tenant. Agents, delegated users, demo and machine
// principals, a v2 envelope and any unsigned header never qualify.
func (h *serverTerminalHandlers) edgeSignInFresh(e *httpx.Event, server controlplane.ServerRuntime, ownerID string) bool {
	caller := terminalSwitchCallerOf(e, server, ownerID)
	if !caller.edge || !caller.ownerBrowserSession(server.TenantID) || caller.stepUp.AuthTime.IsZero() {
		return false
	}
	// A device sign-in family renews with no person present, and its renewed
	// token can carry the exchange as auth_time: that is no sign-in here.
	if slices.Contains(caller.stepUp.AMR, "custom_authentication") {
		return false
	}
	age := h.now().UTC().Sub(caller.stepUp.AuthTime.UTC())
	return age >= -sessionReauthSkew && age <= walletReauthWindow
}

// terminalStreamCallerAllowed admits the stream's caller (blocker (d)).
// Through the Gateway only the edge-signed person may attach: the session's
// tenant, a user principal without an agent (ownerBrowserSession); the
// session's owner is checked by the caller. On the Homelab itself a browser
// cannot send a bearer token, so a bearer or MCP caller is refused, and a
// caller that names a tenant must name the session's.
func terminalStreamCallerAllowed(e *httpx.Event, session *serverTerminalSession) bool {
	caller := terminalSwitchCallerOf(e, controlplane.ServerRuntime{TenantID: session.tenantID}, session.ownerID)
	if caller.edge {
		return caller.ownerBrowserSession(session.tenantID)
	}
	return !caller.bearer && !caller.mcpOrigin && (caller.tenant == "" || caller.tenant == session.tenantID)
}

// terminalGatewayStreamBase keeps a configured Gateway stream base only as a
// wss:// URL without query or fragment.
func terminalGatewayStreamBase(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "wss" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return ""
	}
	return strings.TrimRight(parsed.String(), "/")
}

// streamURL answers where the browser attaches (blocker (b)): a session
// created through the Gateway attaches through it, so the upgrade carries
// the signed identity and decision; any other request keeps its own origin.
func (h *serverTerminalHandlers) streamURL(request *http.Request, sessionID string) string {
	if h.gatewayStreamBase != "" && middleware.IsEdgeAuthenticated(request.Context()) {
		return h.gatewayStreamBase + "/terminal-sessions/" + url.PathEscape(sessionID) + "/stream"
	}
	return terminalStreamURL(request, sessionID)
}

func terminalStreamURL(request *http.Request, sessionID string) string {
	host := firstNonEmptyString(strings.TrimSpace(request.Header.Get("X-Forwarded-Host")), request.Host)
	defaultProto := "http"
	if request.TLS != nil {
		defaultProto = "https"
	}
	proto := strings.ToLower(firstNonEmptyString(strings.TrimSpace(request.Header.Get("X-Forwarded-Proto")), defaultProto))
	// The page that opens the stream is the authority on its own scheme. A
	// proxy chain that drops X-Forwarded-Proto would otherwise hand an https
	// page (for instance Homelab framed in the kombify Cloud dashboard) a
	// ws:// URL, which the browser blocks as mixed content.
	if origin, err := url.Parse(strings.TrimSpace(request.Header.Get("Origin"))); err == nil &&
		strings.EqualFold(origin.Host, host) && (origin.Scheme == "https" || origin.Scheme == "http") {
		proto = origin.Scheme
	}
	scheme := "wss"
	if proto == "http" {
		scheme = "ws"
	}
	return scheme + "://" + host + "/api/v1/terminal-sessions/" + url.PathEscape(sessionID) + "/stream"
}

func (h *serverTerminalHandlers) stream(e *httpx.Event) error {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	sessionID := strings.TrimSpace(e.Request.PathValue("sessionId"))
	h.mu.Lock()
	session := h.sessions[sessionID]
	if session == nil || session.ownerID != ownerID || session.attached || !session.live(h.now()) {
		h.mu.Unlock()
		return httpx.NotFound(e, "Terminal session not found")
	}
	// Refused before the session is taken: the owner's own browser can still
	// attach it within its window.
	if !terminalStreamCallerAllowed(e, session) {
		h.mu.Unlock()
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The terminal opens only in the owner's browser", map[string]any{terminalDetailReason: terminalReasonOwnerSessionRequired})
	}
	session.attached = true
	h.mu.Unlock()
	upgrader := websocket.Upgrader{CheckOrigin: h.originAllowed, Subprotocols: []string{terminalSubprotocol}, EnableCompression: false}
	e.MarkResponseStreamed()
	conn, err := upgrader.Upgrade(e.Response, e.Request, nil)
	if err != nil {
		h.finish(session, "upgrade_failed")
		return nil
	}
	defer conn.Close()
	reason := h.runTerminal(e.Request.Context(), conn, session)
	h.finish(session, reason)
	return nil
}

func (h *serverTerminalHandlers) runTerminal(ctx context.Context, conn *websocket.Conn, terminal *serverTerminalSession) string {
	if terminal.transport == terminalTransportGuardRelay {
		return h.runGuardRelayedTerminal(ctx, conn, terminal)
	}
	// say sends the browser the message that ends the stream, bounded so a
	// browser that accepts nothing never holds the end.
	say := func(message terminalWireMessage) string {
		_ = conn.SetWriteDeadline(time.Now().Add(terminalBrowserControlTimeout))
		_ = conn.WriteJSON(message)
		return message.Reason
	}
	// Turned off before the stream attached: no SSH connection is made. The
	// row is read again, and a row that cannot be read opens nothing.
	select {
	case reason := <-terminal.stop:
		return say(terminalWireMessage{Type: terminalMessageError, Reason: reason})
	default:
	}
	if h.storedOff(ctx, terminal.tenantID, terminal.serverID) {
		return say(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonTurnedOff})
	}
	client, sshSession, stdin, stdout, err := openPinnedSSH(ctx, terminal.target, terminal.hostKeyFingerprint)
	if err != nil {
		return say(terminalWireMessage{Type: terminalMessageError, Reason: "ssh_connection_failed"})
	}
	defer client.Close()
	defer sshSession.Close()
	// end closes the SSH session first, then tells the browser: a stalled
	// browser never keeps the remote shell alive.
	end := func(message terminalWireMessage) string {
		_ = sshSession.Close()
		_ = client.Close()
		return say(message)
	}
	if err := sshSession.RequestPty("xterm-256color", 40, 120, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
		return end(terminalWireMessage{Type: terminalMessageError, Reason: "pty_unavailable"})
	}
	if terminal.container != "" {
		// The container name matched a managed service of this server and
		// Docker's name grammar before the session existed.
		if err := sshSession.Start(containerShellCommand(terminal.container)); err != nil {
			return end(terminalWireMessage{Type: terminalMessageError, Reason: "container_shell_unavailable"})
		}
	} else if err := sshSession.Shell(); err != nil {
		return end(terminalWireMessage{Type: terminalMessageError, Reason: "shell_unavailable"})
	}
	// Dialing and starting the shell take up to the dial timeout; an off
	// stored meanwhile, here or through another replica, ends the session
	// before it is reported connected.
	select {
	case reason := <-terminal.stop:
		return end(terminalWireMessage{Type: terminalMessageError, Reason: reason})
	default:
	}
	if h.storedOff(ctx, terminal.tenantID, terminal.serverID) {
		return end(terminalWireMessage{Type: terminalMessageError, Reason: terminalReasonTurnedOff})
	}
	_ = conn.WriteJSON(terminalWireMessage{Type: "status", Data: "connected"})
	incoming := make(chan terminalWireMessage, 8)
	readErr := make(chan error, 1)
	go func() {
		for {
			var message terminalWireMessage
			if err := conn.ReadJSON(&message); err != nil {
				readErr <- err
				return
			}
			incoming <- message
		}
	}()
	output := make(chan []byte, 16)
	outputErr := make(chan error, 2)
	go func() {
		buffer := make([]byte, 32*1024)
		for {
			count, err := stdout.Read(buffer)
			if count > 0 {
				output <- append([]byte(nil), buffer[:count]...)
			}
			if err != nil {
				outputErr <- err
				return
			}
		}
	}()
	go func() { outputErr <- sshSession.Wait() }()
	idle := time.NewTimer(terminalIdleLimit)
	defer idle.Stop()
	hard := time.NewTimer(time.Until(terminal.expiresAt))
	defer hard.Stop()
	resetIdle := func() {
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(terminalIdleLimit)
	}
	// The stored switch is reread as the hub rechecks relayed sessions: an
	// off stored through another replica ends this session at the next tick
	// (turned_off), a server that is gone at once (identity_revoked), and the
	// third consecutive read that fails as an outage (control_plane_gone).
	// Each read is bounded, so a hanging store holds this loop for one
	// timeout at most.
	recheck := time.NewTicker(firstPositiveDuration(h.recheckEvery, terminalrelay.BindingCheckInterval))
	defer recheck.Stop()
	readFailures := 0
	for {
		select {
		case <-recheck.C:
			off, err := h.readStoredSwitch(ctx, terminal.tenantID, terminal.serverID)
			switch {
			case errors.Is(err, controlplane.ErrNotFound):
				// The server is gone or bound to another tenant, as the hub
				// reads an unbound relayed session.
				return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalrelay.EndIdentityRevoked})
			case err != nil:
				readFailures++
				if readFailures < terminalrelay.BindingCheckFailures {
					continue
				}
				// The switch could not be confirmed: an outage, not the
				// owner's off.
				return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalrelay.EndControlPlaneGone})
			case off:
				return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: terminalReasonTurnedOff})
			}
			readFailures = 0
		case <-ctx.Done():
			return "request_cancelled"
		case <-hard.C:
			return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: "hard_limit"})
		case <-idle.C:
			return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: "idle_limit"})
		case message := <-incoming:
			resetIdle()
			switch message.Type {
			case "input":
				count, writeErr := io.WriteString(stdin, message.Data)
				terminal.bytesIn.Add(int64(count))
				if writeErr != nil {
					return "ssh_write_failed"
				}
			case "resize":
				if message.Cols >= 20 && message.Cols <= 1000 && message.Rows >= 5 && message.Rows <= 500 {
					_ = sshSession.WindowChange(message.Rows, message.Cols)
				}
			case "close":
				return "client_closed"
			}
		case bytes := <-output:
			resetIdle()
			terminal.bytesOut.Add(int64(len(bytes)))
			if err := conn.WriteJSON(terminalWireMessage{Type: "output", Data: string(bytes)}); err != nil {
				return "websocket_write_failed"
			}
		case <-readErr:
			return "websocket_closed"
		case <-outputErr:
			return "ssh_closed"
		case reason := <-terminal.stop:
			return end(terminalWireMessage{Type: terminalMessageStatus, Data: terminalStatusClosed, Reason: reason})
		}
	}
}

// resolveAccess answers the managed SSH identity of a server and its two
// terminal facts (design 9.2).
func (h *serverTerminalHandlers) resolveAccess(ctx context.Context, server controlplane.ServerRuntime, ownerID string) serverAccessResponse {
	result := serverAccessResponse{ServerID: server.ID, AgentLogins: agentLogins(server)}
	sshReason := h.resolveManagedSSH(ctx, server, ownerID, &result)
	if !h.relayEnabled(ctx, ownerID) {
		// Flag off: one fact, exactly as before the Guard terminal existed.
		// A stored off (written only with the flag on) still holds: every
		// open honors it whatever the flag reads.
		result.HostTerminal = baseTerminalFact(sshReason)
		if storedTurnedOff(server) {
			result.HostTerminal = refusedTerminal(terminalReasonTurnedOff)
		}
		result.ApplicationTerminal = result.HostTerminal
		return result
	}
	result.HostTerminal = hostTerminalFact(server, storedTurnedOff(server), sshReason)
	result.ApplicationTerminal = h.applicationTerminalFact(ctx, server, func() string { return sshReason })
	return result
}

// resolveManagedSSH fills the managed SSH identity of a leased server and
// returns why its SSH terminal cannot open, empty when it can.
func (h *serverTerminalHandlers) resolveManagedSSH(ctx context.Context, server controlplane.ServerRuntime, ownerID string, result *serverAccessResponse) string {
	connection := strings.ToLower(strings.TrimSpace(server.ConnectionState))
	if !terminalServerConnected(server) {
		return "server_" + firstNonEmptyString(connection, "unavailable")
	}
	if strings.TrimSpace(server.LeaseID) == "" {
		result.OwnerSSHAccess = executionchannel.OwnerSSHAccessDisabled
		if strings.TrimSpace(server.WorkerID) != "" {
			return terminalReasonGuardUnavailable
		}
		return "managed_access_unavailable"
	}
	target, err := h.resolveTarget(ctx, server, ownerID)
	if err != nil {
		return "managed_access_unavailable"
	}
	result.Host, result.User, result.Port = safeShellIdentity(target.Host), safeShellIdentity(target.SSHUser), target.SSHPort
	if result.Host == "" || result.User == "" {
		return "invalid_access_identity"
	}
	commandHost := result.Host
	if strings.Contains(commandHost, ":") && !strings.HasPrefix(commandHost, "[") {
		commandHost = "[" + commandHost + "]"
	}
	result.SSHCommand = fmt.Sprintf("ssh -o StrictHostKeyChecking=ask -p %d %s@%s", result.Port, result.User, commandHost)
	result.ManualCommandAvailable = true
	result.UserKeyFingerprint = strings.TrimSpace(stringFromAnyMap(server.Metadata, "user_ssh_key_fingerprint"))
	result.ConnectReady = result.UserKeyFingerprint != ""
	result.OwnerSSHAccess = executionchannel.OwnerSSHAccessEnabled
	if !executionchannel.OwnerSSHAccessFromMetadata(server.Metadata).Enabled() {
		result.OwnerSSHAccess = executionchannel.OwnerSSHAccessDisabled
		result.ManualCommandAvailable = false
		result.ConnectReady = false
	}
	fingerprint, _, _, keyErr := executionchannel.PinnedHostKey(target.SSHHostKey)
	if keyErr != nil {
		return "confirmed_host_key_required"
	}
	result.HostKeyFingerprint = fingerprint
	if !executionchannel.HasCredential(target) {
		return "managed_ssh_custody_unavailable"
	}
	return ""
}

func (h *serverTerminalHandlers) resolveTarget(ctx context.Context, server controlplane.ServerRuntime, ownerID string) (*jobs.ManagedRuntimeTarget, error) {
	if strings.TrimSpace(server.LeaseID) == "" || h.targets == nil {
		return nil, errors.New("managed lease access unavailable")
	}
	target, err := h.targets.ResolveManagedRuntimeTarget(ctx, jobs.ManagedRuntimeTargetRequest{
		StackID: server.StackID, StackName: server.Name, TenantID: server.TenantID,
		OwnerID: ownerID, LeaseID: server.LeaseID, Provider: server.ProviderRef,
	})
	if err != nil || target == nil {
		return target, err
	}
	copy := *target
	if strings.TrimSpace(copy.SSHHostKey) == "" {
		copy.SSHHostKey = executionchannel.GuardInventoryHostKey(server.Metadata)
	}
	return &copy, nil
}

func (h *serverTerminalHandlers) ownedServer(e *httpx.Event, capability string) (*controlplane.ServerRuntime, string, error) {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return nil, "", httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, err := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if err != nil {
		return nil, "", err
	}
	serverID := strings.TrimSpace(e.Request.PathValue("serverId"))
	server, err := h.servers.GetServerRuntime(e.Request.Context(), tenantID, serverID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (server == nil || !serverRuntimeOwnedBy(*server, ownerID))) {
		return nil, "", httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return nil, "", httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	return server, ownerID, nil
}

func (h *serverTerminalHandlers) finish(session *serverTerminalSession, reason string) {
	h.mu.Lock()
	delete(h.sessions, session.id)
	delete(h.active, terminalSessionKey(session.ownerID, session.serverID, session.container))
	h.mu.Unlock()
	h.audit(context.Background(), controlplane.ServerRuntime{ID: session.serverID, TenantID: session.tenantID, StackID: session.stackID}, session.ownerID, "server_terminal_ended", "info", terminalAuditDetails(session.container, withHostCleanup(map[string]any{
		"transport":        firstNonEmptyString(session.transport, terminalTransportSSH),
		"duration_seconds": int64(h.now().Sub(session.createdAt).Seconds()),
		"bytes_in":         session.bytesIn.Load(), "bytes_out": session.bytesOut.Load(), "error_class": reason,
	}, session.hostCleanup)))
}

// withHostCleanup adds the host's cleanup verdict of a relayed session.
func withHostCleanup(details map[string]any, cleanup string) map[string]any {
	if cleanup != "" {
		details["host_cleanup"] = cleanup
	}
	return details
}

// terminalSessionKey admits one live session per owner and target: the host
// shell of a server, or one container on it.
func terminalSessionKey(ownerID, serverID, container string) string {
	return ownerID + "\x00" + serverID + "\x00" + container
}

// terminalAuditDetails adds the container of a container terminal to an
// audit event's details.
func terminalAuditDetails(container string, details map[string]any) map[string]any {
	if container == "" {
		return details
	}
	if details == nil {
		details = map[string]any{}
	}
	details["container"] = container
	return details
}

// auditContainer is the requested container as an audit event may record
// it: only a name in Docker's grammar.
func auditContainer(container string) string {
	if !containerNamePattern.MatchString(container) {
		return ""
	}
	return container
}

// managedContainer reports whether container names a service the Homelab
// manages on this server for its owner (serviceTerminalTarget). The request
// never names anything else that reaches the server.
func (h *serverTerminalHandlers) managedContainer(ctx context.Context, server controlplane.ServerRuntime, ownerID, container string) bool {
	if h.services == nil || !containerNamePattern.MatchString(container) {
		return false
	}
	services, err := h.services.ListServiceRuntimes(ctx, server.TenantID, "", server.ID)
	if err != nil {
		return false
	}
	for _, service := range services {
		if name, ok := serviceTerminalTarget(service, &server, ownerID); ok && name == container {
			return true
		}
	}
	return false
}

// containerShellCommand is the remote command of a container terminal: an
// interactive bash in the container when it has one, else sh.
func containerShellCommand(container string) string {
	return "docker exec -it '" + container + "' sh -c 'command -v bash >/dev/null && exec bash || exec sh'"
}

func (h *serverTerminalHandlers) expireUnattached(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	session := h.sessions[sessionID]
	if session == nil || session.attached || session.live(h.now()) {
		return
	}
	delete(h.sessions, sessionID)
	delete(h.active, terminalSessionKey(session.ownerID, session.serverID, session.container))
}

// audit appends one content-free activity event and returns its ID, empty
// when it was not recorded.
func (h *serverTerminalHandlers) audit(ctx context.Context, server controlplane.ServerRuntime, ownerID, action, severity string, details map[string]any) string {
	if h.activity == nil {
		return ""
	}
	id := uuid.NewString()
	if _, err := h.activity.AppendActivity(ctx, controlplane.ActivityEvent{
		ID: id, TenantID: server.TenantID, StackID: server.StackID, ServerScopeKey: server.ID,
		ActorSubjectID: ownerID, Action: action, Category: "server_access", Severity: severity,
		Message: strings.ReplaceAll(action, "_", " "), Details: details, CreatedAt: h.now().UTC(),
	}); err != nil {
		return ""
	}
	return id
}

// originAllowed is the stream's Origin check (blocker (e)). An upgrade that
// arrived through the Gateway (a verified edge hop) is cross-origin by
// design: only the configured hosted app origin is admitted there, never
// a raw Origin and X-Forwarded-Host pair. Any other upgrade must come from
// the page on its own host.
func (h *serverTerminalHandlers) originAllowed(request *http.Request) bool {
	origin := strings.TrimSpace(request.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return false
	}
	if middleware.IsEdgeAuthenticated(request.Context()) {
		// Only the canonical origin itself: no path, query, fragment or user.
		canonical := config.SanitizeOrigin(origin)
		return h.appOrigin != "" && canonical != "" && strings.EqualFold(origin, canonical) &&
			strings.EqualFold(canonical, h.appOrigin)
	}
	host := firstNonEmptyString(strings.TrimSpace(request.Header.Get("X-Forwarded-Host")), request.Host)
	return strings.EqualFold(parsed.Host, host)
}

func openPinnedSSH(ctx context.Context, target *jobs.ManagedRuntimeTarget, fingerprint string) (*ssh.Client, *ssh.Session, io.WriteCloser, io.Reader, error) {
	client, err := executionchannel.Dial(ctx, target, fingerprint)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	session, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, nil, nil, nil, err
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		client.Close()
		return nil, nil, nil, nil, err
	}
	stdout, outputWriter := io.Pipe()
	session.Stdout, session.Stderr = outputWriter, outputWriter
	return client, session, stdin, stdout, nil
}

func installAuthorizedKey(ctx context.Context, target *jobs.ManagedRuntimeTarget, hostFingerprint, publicKey string) error {
	client, err := executionchannel.Dial(ctx, target, hostFingerprint)
	if err != nil {
		return err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	session.Stdin = strings.NewReader(publicKey + "\n")
	done := make(chan error, 1)
	go func() {
		_, runErr := session.CombinedOutput(`set -eu; umask 077; mkdir -p "$HOME/.ssh"; touch "$HOME/.ssh/authorized_keys"; IFS= read -r key; grep -qxF -e "$key" "$HOME/.ssh/authorized_keys" || printf '%s\n' "$key" >> "$HOME/.ssh/authorized_keys"; chmod 700 "$HOME/.ssh"; chmod 600 "$HOME/.ssh/authorized_keys"`)
		done <- runErr
	}()
	select {
	case <-ctx.Done():
		_ = session.Close()
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func walletSSHPublicKey(item *controlplane.WalletItem) (string, string, error) {
	if item == nil {
		return "", "", errors.New("wallet item missing")
	}
	candidates := []string{walletString(item.Metadata["public_key"])}
	for _, line := range strings.Split(walletString(item.Metadata["notes"]), "\n") {
		candidates = append(candidates, strings.TrimSpace(line))
	}
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || len(candidate) > 16*1024 {
			continue
		}
		key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(candidate))
		if err == nil && len(strings.TrimSpace(string(rest))) == 0 {
			return candidate, ssh.FingerprintSHA256(key), nil
		}
	}
	return "", "", errors.New("wallet SSH public key missing")
}

func (h *serverTerminalHandlers) persistUserKeyFingerprint(ctx context.Context, server controlplane.ServerRuntime, fingerprint string) error {
	events, ok := h.servers.(controlplane.ServerEventStore)
	if !ok {
		return errors.New("canonical server event store unavailable")
	}
	for attempt := 0; attempt < 2; attempt++ {
		current, err := h.servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || current == nil {
			return firstNonNilError(err, controlplane.ErrNotFound)
		}
		_, err = events.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision,
			Generation: current.Generation, Authority: controlplane.ServerEventAuthorityControlPlane,
			Source: "server-access", SourceID: "server-access", ObservedAt: h.now().UTC(),
			Runtime: controlplane.ServerRuntime{Metadata: map[string]any{"user_ssh_key_fingerprint": fingerprint}},
		})
		if !errors.Is(err, controlplane.ErrConflict) {
			return err
		}
	}
	return controlplane.ErrConflict
}

func firstNonNilError(err, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

func safeShellIdentity(value string) string {
	value = strings.TrimSpace(value)
	if !shellIdentityPattern.MatchString(value) {
		return ""
	}
	return value
}
