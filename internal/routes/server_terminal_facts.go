package routes

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/mcporiginauth"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

// Closed reasons of the two terminal facts (design 9.2). The host terminal
// also carries the managed-SSH reasons of resolveManagedSSH.
const (
	terminalReasonManagedServersOnly  = "managed_servers_only"
	terminalReasonTurnedOff           = terminalrelay.EndTurnedOff
	terminalReasonHostTurnedOff       = "host_turned_off"
	terminalReasonServerOffline       = "server_offline"
	terminalReasonGuardNotConnected   = "guard_not_connected"
	terminalReasonGuardUpdateRequired = "guard_update_required"
	terminalReasonGuardLayoutLegacy   = "guard_layout_legacy"
	terminalReasonIdentityUpgrade     = "guard_identity_upgrade_required"
	terminalReasonRepairRequired      = "repair_required"
	terminalReasonEngineUnsupported   = "engine_unsupported"
	// Per-service reasons beside the server-level ones (design 9.2).
	terminalReasonEvidenceStale = "evidence_stale"
	// Refusals of the owner switch.
	terminalReasonOwnerSessionRequired = "owner_session_required"
	terminalReasonAccessNotSaved       = "terminal_access_not_saved"
)

// terminalAccessMetadataKey holds the owner's per-server terminal switch in
// the server runtime metadata (design 6.9): "off" turns both browser
// terminals off, anything else (absent included) leaves them on.
const (
	terminalAccessMetadataKey = "terminal_access"
	terminalAccessOff         = "off"
	terminalAccessOn          = "on"
)

func terminalServerConnected(server controlplane.ServerRuntime) bool {
	connection := strings.ToLower(strings.TrimSpace(server.ConnectionState))
	return connection == string(serverregistry.ConnectionConnected) || connection == string(serverregistry.ConnectionDegraded)
}

// storedTurnedOff reports the owner's switch as stored with the server
// (design 6.9). The stored state is the only source of truth: no replica
// keeps a copy of its own.
func storedTurnedOff(server controlplane.ServerRuntime) bool {
	return strings.TrimSpace(stringFromAnyMap(server.Metadata, terminalAccessMetadataKey)) == terminalAccessOff
}

// storedOff reads the server row and reports whether its stored switch is
// off; a row that cannot be read counts as off, so it opens nothing. Every
// open and attach calls it after its session is registered where the switch
// ends sessions, and no flag decides whether it runs.
func (h *serverTerminalHandlers) storedOff(ctx context.Context, tenantID, serverID string) bool {
	off, err := h.readStoredSwitch(ctx, tenantID, serverID)
	return off || err != nil
}

// readStoredSwitch reads the server row's stored switch within
// terminalrelay.BindingCheckTimeout (tests shorten it), so a store that hangs
// never holds a session's open or its stream loop.
func (h *serverTerminalHandlers) readStoredSwitch(ctx context.Context, tenantID, serverID string) (bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, firstPositiveDuration(h.storeReadTimeout, terminalrelay.BindingCheckTimeout))
	defer cancel()
	server, err := h.servers.GetServerRuntime(readCtx, tenantID, serverID)
	if err != nil {
		return false, err
	}
	if server == nil {
		return false, controlplane.ErrNotFound
	}
	return storedTurnedOff(*server), nil
}

// baseTerminalFact is the one browser terminal fact as the server answered
// before the Guard terminal existed: managed SSH only, with its reasons. With
// the guard_terminal_relay flag off both facts are this one.
func baseTerminalFact(sshReason string) terminalFact {
	if sshReason != "" {
		return refusedTerminal(sshReason)
	}
	return availableTerminal()
}

// hostTerminalFact is the server shell: managed SSH only, and never while the
// owner turned terminal access off.
func hostTerminalFact(server controlplane.ServerRuntime, off bool, sshReason string) terminalFact {
	switch {
	case strings.TrimSpace(server.LeaseID) == "":
		return refusedTerminal(terminalReasonManagedServersOnly)
	case off:
		return refusedTerminal(terminalReasonTurnedOff)
	}
	return baseTerminalFact(sshReason)
}

// applicationTerminalFact is a shell inside a managed application container
// of the server, with the guard_terminal_relay flag on. The owner's switch is
// reported first, so a client reads the switch from it. A leased server opens
// it over the same managed SSH as the host shell; managedSSH answers why that
// cannot open. Any other server opens it through its Guard.
func (h *serverTerminalHandlers) applicationTerminalFact(ctx context.Context, server controlplane.ServerRuntime, managedSSH func() string) terminalFact {
	switch {
	case storedTurnedOff(server):
		return refusedTerminal(terminalReasonTurnedOff)
	case !terminalServerConnected(server):
		return refusedTerminal(terminalReasonServerOffline)
	case strings.TrimSpace(server.LeaseID) != "":
		return baseTerminalFact(managedSSH())
	}
	return h.guardTerminalFact(ctx, server)
}

// guardTerminalFact decides the application terminal of a server reached
// through its Guard, from the worker, its identity, its posture, the control
// plane's binding signer and the relay (design 8.3 and 9.2).
func (h *serverTerminalHandlers) guardTerminalFact(ctx context.Context, server controlplane.ServerRuntime) terminalFact {
	worker, reason := h.terminalGuardWorker(ctx, server)
	if reason != "" {
		return refusedTerminal(reason)
	}
	if reason := guardPostureTerminalReason(*worker); reason != "" {
		return refusedTerminal(reason)
	}
	if _, admitted := h.relayWorkerGeneration(ctx, server); !admitted {
		return refusedTerminal(terminalReasonRepairRequired)
	}
	if h.signer == nil {
		// No open can be signed here; the design assigns no reason to it, so
		// it reads as the existing generic one the attach answers.
		return refusedTerminal(terminalReasonGuardUnavailable)
	}
	if h.relay == nil || !h.relay.IsConnected(server.TenantID, server.ID, worker.ID) {
		return refusedTerminal(terminalReasonGuardNotConnected)
	}
	return availableTerminal()
}

// terminalGuardWorker reads the server's Guard worker and refuses one that is
// missing, revoked, a Guard-only substrate (no Docker Engine of its own) or
// without a bound host key.
func (h *serverTerminalHandlers) terminalGuardWorker(ctx context.Context, server controlplane.ServerRuntime) (*controlplane.Worker, string) {
	workerID := strings.TrimSpace(server.WorkerID)
	if workerID == "" || h.workers == nil || h.identities == nil {
		return nil, terminalReasonGuardNotConnected
	}
	worker, err := h.workers.GetWorker(ctx, server.TenantID, workerID)
	if err != nil || worker == nil || worker.ID != workerID || worker.TenantID != server.TenantID ||
		strings.EqualFold(worker.Status, workerStatusRevoked) || strings.EqualFold(worker.Status, managedRuntimeStatusRejected) {
		return nil, terminalReasonGuardNotConnected
	}
	if worker.Type == terminalWorkerTypeSubstrate {
		return nil, terminalReasonEngineUnsupported
	}
	identity, err := h.identities.GetWorkerIdentity(ctx, worker.TenantID, worker.ID)
	if err != nil {
		return nil, terminalReasonGuardNotConnected
	}
	if !controlplane.WorkerProvedHostKey(*worker, identity) {
		return nil, terminalReasonIdentityUpgrade
	}
	return worker, ""
}

// guardPostureTerminalReason reads the Guard's reported posture: the layout,
// the pinned binding key, the terminal posture and the v2 relay.
func guardPostureTerminalReason(worker controlplane.Worker) string {
	posture, reported := worker.Capabilities["guard_posture"].(map[string]any)
	if !reported {
		return terminalReasonGuardUpdateRequired
	}
	if mode, _ := posture["mode"].(string); mode != guardbinding.PostureSplit {
		return terminalReasonGuardLayoutLegacy
	}
	switch pin, _ := posture["binding_pin"].(string); pin {
	case guardbinding.BindingPinAbsent, guardbinding.BindingPinUnreadable:
		return terminalReasonRepairRequired
	}
	switch terminal, _ := posture["terminal"].(string); terminal {
	case guardbinding.PostureTerminalAvailable:
	case guardbinding.PostureTerminalHostOff:
		return terminalReasonHostTurnedOff
	case guardbinding.PostureTerminalEngineUnsupported:
		return terminalReasonEngineUnsupported
	default:
		return terminalReasonGuardUpdateRequired
	}
	if !workerAdvertisesTerminalRelay(worker) {
		return terminalReasonGuardUpdateRequired
	}
	return ""
}

// terminalAccessEnabledKey names the switch's state in its request and audit.
const terminalAccessEnabledKey = "enabled"

type setTerminalAccessRequest struct {
	Enabled *bool `json:"enabled"`
}

// terminalSwitchCaller is what a request says about who calls the owner
// switch.
type terminalSwitchCaller struct {
	// edge: the request passed a verified Gateway envelope; stepUp and
	// stepUpVerified are its signed principal (v7 and later).
	edge           bool
	stepUp         middleware.StepUpClaims
	stepUpVerified bool
	// mcpOrigin: the Gateway marked the request as an MCP tool call.
	mcpOrigin bool
	// session: a Homelab browser session cookie; bearer: an Authorization
	// bearer token (CLI or API), never a browser session.
	session, bearer bool
	demo            bool
	// tenant is the signed-in identity's tenant.
	tenant string
}

func terminalSwitchCallerOf(e *httpx.Event, server controlplane.ServerRuntime, ownerID string) terminalSwitchCaller {
	ctx := e.Request.Context()
	caller := terminalSwitchCaller{edge: middleware.IsEdgeAuthenticated(ctx), demo: serverTerminalDemoRestricted(ctx, server.TenantID, ownerID)}
	caller.stepUp, caller.stepUpVerified = middleware.VerifiedStepUpFromContext(ctx)
	_, caller.mcpOrigin = mcporiginauth.FromContext(ctx)
	_, sessionErr := authsession.ClaimsFrom(ctx)
	authorization := strings.Fields(e.Request.Header.Get("Authorization"))
	caller.bearer = len(authorization) == 2 && strings.EqualFold(authorization[0], "Bearer")
	caller.session = sessionErr == nil && !caller.bearer
	if subject := identity.FromContext(ctx); subject != nil && subject.IsAuthenticated() {
		caller.tenant = strings.TrimSpace(subject.OrgID)
	}
	return caller
}

// ownerBrowserSession is the allowlist of the owner switch (design 6.9,
// GUARD-PRIVILEGES.md): the server's owner as a person, in a browser session
// of the server's tenant. Through the Gateway that is a verified user
// principal without an agent; on the Homelab itself its session cookie.
// Everything else is refused: agents and delegated users, demo, machine,
// service and API-key principals, MCP calls, bearer tokens and any
// principal kind not named here.
func (c terminalSwitchCaller) ownerBrowserSession(serverTenant string) bool {
	switch {
	case c.demo, c.mcpOrigin, c.bearer, c.tenant == "", c.tenant != serverTenant:
		return false
	case c.stepUpVerified && (c.stepUp.PrincipalType != middleware.PrincipalTypeUser || c.stepUp.AgentID != ""):
		return false
	case c.edge:
		return c.stepUpVerified
	}
	return c.session
}

// setTerminalAccess is the owner's per-server switch (design 6.9). Turning
// off needs the guard_terminal_relay flag; turning on does not, so a stored
// off never outlives the flag for its owner. Without the flag nothing but
// turning on exists here (404). Turning off is never gated beyond the caller;
// turning on needs no step-up, because every session asks for one.
//
// The switch changes only when the stored state is written. After an off is
// stored, this replica ends its live sessions of the server at once (relayed
// and managed SSH); sessions on another replica end at their next recheck,
// within terminalrelay.BindingCheckInterval. A write that fails answers 503
// and claims nothing: the stored state is whatever it was.
func (h *serverTerminalHandlers) setTerminalAccess(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.terminal")
	if err != nil || server == nil {
		return err
	}
	ctx := e.Request.Context()
	var request setTerminalAccessRequest
	valid := e.BindBody(&request) == nil && request.Enabled != nil
	turningOn := valid && *request.Enabled
	// Turning on never needs the flag: a server left off after the flag was
	// withdrawn (a rollback, a cohort change) gets its terminals back from
	// its owner. Without the flag nothing else exists here.
	if !turningOn && !h.relayEnabled(ctx, ownerID) {
		return httpx.NotFound(e, "Not found")
	}
	if !terminalSwitchCallerOf(e, *server, ownerID).ownerBrowserSession(server.TenantID) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Terminal access is the owner's own switch", map[string]any{terminalDetailReason: terminalReasonOwnerSessionRequired})
	}
	if !valid {
		return httpx.BadRequest(e, "Invalid terminal access request", nil)
	}
	enabled := *request.Enabled
	value := terminalAccessOn
	if !enabled {
		value = terminalAccessOff
	}
	updated, persistErr := h.persistServerMetadata(ctx, *server, map[string]any{terminalAccessMetadataKey: value})
	if persistErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Terminal access could not be saved", map[string]any{terminalDetailReason: terminalReasonAccessNotSaved})
	}
	if !enabled {
		h.endServerSessions(*updated, terminalReasonTurnedOff)
	}
	h.audit(ctx, *updated, ownerID, "server_terminal_access_changed", "info", map[string]any{terminalAccessEnabledKey: enabled})
	return httpx.Success(e, http.StatusOK, h.resolveAccess(ctx, *updated, ownerID))
}

// persistServerMetadata merges metadata into the canonical server row through
// its event store and returns the row after the write.
func (h *serverTerminalHandlers) persistServerMetadata(ctx context.Context, server controlplane.ServerRuntime, metadata map[string]any) (*controlplane.ServerRuntime, error) {
	events, ok := h.servers.(controlplane.ServerEventStore)
	if !ok {
		return nil, errors.New("canonical server event store unavailable")
	}
	for attempt := 0; attempt < 2; attempt++ {
		current, err := h.servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || current == nil {
			return nil, firstNonNilError(err, controlplane.ErrNotFound)
		}
		_, err = events.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision,
			Generation: current.Generation, Authority: controlplane.ServerEventAuthorityControlPlane,
			Source: "server-access", SourceID: "server-access", ObservedAt: h.now().UTC(),
			Runtime: controlplane.ServerRuntime{Metadata: metadata},
		})
		if errors.Is(err, controlplane.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		updated, err := h.servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || updated == nil {
			return nil, firstNonNilError(err, controlplane.ErrNotFound)
		}
		return updated, nil
	}
	return nil, controlplane.ErrConflict
}

// endServerSessions ends this replica's browser terminals of the server:
// relayed sessions through the hub, which tells the Guard (found by server
// and by worker) or, when it cannot, closes the relay so the Guard ends them;
// and managed SSH sessions through their own stop.
func (h *serverTerminalHandlers) endServerSessions(server controlplane.ServerRuntime, reason string) {
	if err := h.relay.CloseServerSessions(server.TenantID, server.ID, strings.TrimSpace(server.WorkerID), reason); err != nil {
		slog.Warn("server_terminal_close_undelivered", "tenant_id", server.TenantID, "server_id", server.ID, "error", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, session := range h.sessions {
		if session.tenantID == server.TenantID && session.serverID == server.ID && session.transport == terminalTransportSSH {
			session.stopWith(reason)
		}
	}
}

// ServerTerminalFacts lends the service reads and the runtime summary the
// server-level application terminal fact; RegisterServerTerminalRoutes binds
// it. Unbound, every application terminal reads as not connected.
type ServerTerminalFacts struct {
	handlers atomic.Pointer[serverTerminalHandlers]
}

// shown reports the owner's guard_terminal_relay flag; without it the reads
// answer as before the Guard terminal existed.
func (f *ServerTerminalFacts) shown(ctx context.Context, ownerID string) bool {
	if f == nil {
		return false
	}
	h := f.handlers.Load()
	return h != nil && h.relayEnabled(ctx, ownerID)
}

// application is the server's application terminal fact for its owner, the
// same fact GET /access answers, managed SSH resolved included.
func (f *ServerTerminalFacts) application(ctx context.Context, server controlplane.ServerRuntime, ownerID string) terminalFact {
	var h *serverTerminalHandlers
	if f != nil {
		h = f.handlers.Load()
	}
	if h == nil {
		return refusedTerminal(terminalReasonGuardNotConnected)
	}
	return h.applicationTerminalFact(ctx, server, func() string {
		var access serverAccessResponse
		return h.resolveManagedSSH(ctx, server, ownerID, &access)
	})
}

// serviceTerminalFact is the application terminal of one service's container
// (design 9.2): the server's fact first, then the service's own reason. A
// managed SSH server opens any running managed container, as before; a Guard
// server only one its Guard measured as eligible in an inventory that is
// still fresh (design 9.5).
func serviceTerminalFact(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, serverFact terminalFact, fresh bool) terminalFact {
	if server == nil {
		return refusedTerminal(terminalReasonServerOffline)
	}
	if !serverFact.Available {
		return serverFact
	}
	if serviceregistry.CanonicalManagementState(service.ManagementState) != serviceregistry.ManagementManaged || serviceContainerName(service) == "" {
		return refusedTerminal(guardbinding.TerminalReasonNotManaged)
	}
	if canonicalServiceObservedState(service.ObservedState) != string(serviceregistry.ObservedRunning) {
		return refusedTerminal(guardbinding.TerminalReasonNotRunning)
	}
	if !fresh {
		return refusedTerminal(terminalReasonEvidenceStale)
	}
	if strings.TrimSpace(server.LeaseID) != "" {
		return availableTerminal()
	}
	evidence, ok := service.Metadata[serviceTerminalEligibilityKey].(map[string]any)
	if !ok {
		return refusedTerminal(terminalReasonEvidenceStale)
	}
	if eligible, _ := evidence["eligible"].(bool); eligible {
		return availableTerminal()
	}
	switch reason, _ := evidence["reason"].(string); reason {
	case guardbinding.TerminalReasonPlatform, guardbinding.TerminalReasonNotManaged, guardbinding.TerminalReasonOneShot,
		guardbinding.TerminalReasonHostEquivalent, guardbinding.TerminalReasonNotRunning:
		return refusedTerminal(reason)
	}
	return refusedTerminal(terminalReasonEvidenceStale)
}

// serverTerminalFactCache resolves each server's application fact once per
// read.
type serverTerminalFactCache struct {
	ctx     context.Context
	facts   *ServerTerminalFacts
	ownerID string
	byID    map[string]terminalFact
}

func (c *serverTerminalFactCache) of(server controlplane.ServerRuntime) terminalFact {
	if fact, ok := c.byID[server.ID]; ok {
		return fact
	}
	if c.byID == nil {
		c.byID = map[string]terminalFact{}
	}
	fact := c.facts.application(c.ctx, server, c.ownerID)
	c.byID[server.ID] = fact
	return fact
}

// stopWith ends a managed SSH session from outside its stream (design 6.9).
func (s *serverTerminalSession) stopWith(reason string) {
	if s.stop == nil {
		return
	}
	select {
	case s.stop <- reason:
	default:
	}
}

// terminalFreshAt reports whether an observation is still fresh evidence.
func terminalFreshAt(now time.Time, observedAt *time.Time) bool {
	return inventoryFreshnessAt(now, observedAt).State == inventoryFresh
}
