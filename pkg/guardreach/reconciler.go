package guardreach

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/kombifyme"
)

const (
	revocationCursorName = "gateway-homelab-node-revocations"
	revocationPageSize   = 100

	defaultPassInterval   = 15 * time.Second
	defaultRevocationPoll = 30 * time.Second
	defaultLease          = 2 * time.Minute
	settledRecheck        = 10 * time.Minute
	waitingRecheck        = 30 * time.Second
	retryBase             = 15 * time.Second
	retryCap              = 15 * time.Minute
	connectRetryable      = 2 * time.Minute
	connectPermanent      = 15 * time.Minute
	maxRowsPerPass        = 500
	passBatch             = 50

	defaultRevokeReason = "detached"
	ownerRevokeReason   = "owner_request"
	ownerProxyPrefix    = "service:homelab:"

	// routeLease is how long kombify.me publishes a server's route past its
	// last registration; routeRenewAfter is when the reconciler renews it. A
	// route whose control plane stops renewing it lapses instead of staying
	// published without an owner decision behind it.
	routeLease      = 14 * 24 * time.Hour
	routeRenewAfter = 24 * time.Hour
	// legacyRouteGrace bounds how long a route registered before leases
	// existed (no registration time) stays registered after a failed renewal.
	legacyRouteGrace = 72 * time.Hour
)

// Connect is the Gateway registration surface the control plane drives.
type Connect interface {
	PutNode(ctx context.Context, in NodeUpsert) (*Node, error)
	RevokeNode(ctx context.Context, owner, connectTenant, serverID, reason string) (*Node, error)
	Revocations(ctx context.Context, after int64, limit int) (*RevocationPage, error)
}

// Registry is the kombify.me surface the control plane drives.
type Registry interface {
	EnsureRoute(ctx context.Context, address kombifyme.ManagedAddress, service, localAddr, description string, place RoutePlacement, until time.Time) (Route, error)
	RegisterServer(ctx context.Context, in MeRegistration) error
	RevokeServer(ctx context.Context, tenantID, serverID, reason string) error
	DeregisterBinding(ctx context.Context, address kombifyme.ManagedAddress) error
}

// Subject is what the control plane knows right now about one Guard worker.
type Subject struct {
	Found bool
	// WorkerActive is false for a revoked or rejected worker and for a server
	// that is being or has been decommissioned (retired).
	WorkerActive bool
	// ServerRetired is true only when the server's runtime record satisfies the
	// terminal retirement predicate (decommissioning, decommissioned or desired
	// absent). A worker or identity fault alone never sets it.
	ServerRetired   bool
	IdentityState   string
	Thumbprint      string
	CredentialEpoch int64
}

// Identities resolves the live worker and host-key binding.
type Identities interface {
	Resolve(ctx context.Context, tenantID, workerID, serverID string) (Subject, error)
}

// AccessRevoker ends a Guard's access in the control plane (credential, worker
// and host-key binding), the same effect as an owner detaching the key binding.
type AccessRevoker interface {
	RevokeGuardAccess(ctx context.Context, tenantID, workerID string, now time.Time) error
}

// Config wires the Service.
type Config struct {
	Store      Store
	Me         Registry
	Connect    Connect
	Identities Identities
	Access     AccessRevoker
	// AgentLinks delivers the Gateway agent envelope key and the D10
	// references to each registered node (optional; nil keeps the agent link
	// off and the node's /mcp reachable by its native token only).
	AgentLinks AgentLinkDelivery
	// AnnounceMCPHost registers the server's kombify.me route as its product MCP host with the Connect node, so a kombify
	// agent with a server-bound lease can reach it (Gateway ADR 0042). Off by default.
	AnnounceMCPHost bool
	PaperworkRoutes PaperworkRouteVerifier
	PaperworkSignIn bool
	// InstallZones places a server's route of a stack without routes yet in
	// the stack's install zone, <service>.<base>.kombify.me (D-72), instead of
	// the flat <base>-<service>.kombify.me. A stack keeps the layout kombify.me
	// already holds for it either way.
	InstallZones bool
	// StackDomains reads a stack's committed spec domain. A stack whose spec
	// domain is a kombify.me install zone always gets zone routes in that zone,
	// whatever InstallZones says and whichever service is published first
	// (optional; nil leaves every stack to the layout rules above).
	StackDomains StackDomains
	// SignInOrigins resolves the validated public https://<host> sign-in origin
	// for Connect node registration (D-2026-12-16-08; optional, nil omits
	// signin_origin).
	SignInOrigins SignInOrigins
	// RelayURL is the kombify.me relay WebSocket URL handed to Guards.
	RelayURL string

	PassInterval   time.Duration
	RevocationPoll time.Duration
	Lease          time.Duration
	Now            func() time.Time
	Logger         *slog.Logger
}

// Service reconciles Guard reach.
type Service struct {
	cfg Config
	log *slog.Logger

	signInMu        sync.Mutex
	signInConfirmed map[Key]confirmedSignIn
}

// New validates the configuration.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Me == nil || cfg.Connect == nil || cfg.Identities == nil || cfg.Access == nil {
		return nil, errors.New("guardreach: store, kombify.me, Connect, identity and access revocation are all required")
	}
	if strings.TrimSpace(cfg.RelayURL) == "" {
		cfg.RelayURL = kombifyme.DefaultRelayURL
	}
	if cfg.PassInterval <= 0 {
		cfg.PassInterval = defaultPassInterval
	}
	if cfg.RevocationPoll <= 0 {
		cfg.RevocationPoll = defaultRevocationPoll
	}
	if cfg.Lease <= 0 {
		cfg.Lease = defaultLease
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{cfg: cfg, log: logger.With("component", "guard-reach")}, nil
}

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// Run drives both loops until the context ends.
func (s *Service) Run(ctx context.Context) {
	if s == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.loop(ctx, s.cfg.RevocationPoll, func(ctx context.Context) error { return s.ConsumeRevocations(ctx) }, "guard_reach_revocations_failed")
	}()
	s.loop(ctx, s.cfg.PassInterval, s.ReconcileOnce, "guard_reach_pass_failed")
	<-done
}

func (s *Service) loop(ctx context.Context, interval time.Duration, pass func(context.Context) error, failure string) {
	// A dependency that stays down is logged when the error changes and once a
	// minute after that, not on every tick.
	var lastError string
	var lastLogged time.Time
	run := func() {
		err := pass(ctx)
		switch {
		case err == nil:
			lastError = ""
		case errors.Is(err, context.Canceled):
		case err.Error() != lastError || time.Since(lastLogged) >= time.Minute:
			lastError, lastLogged = err.Error(), time.Now()
			s.log.Warn(failure, "error", err.Error())
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// SetPublic records the owner's decision to publish, or stop publishing, one
// server at a public kombify.me address. Enabling needs an explicit service and
// port (there is no default); any change wakes the reconciler, which creates or
// withdraws the route. The server must belong to the owner the row names.
func (s *Service) SetPublic(ctx context.Context, tenantID, workerID, ownerSubject string, want PublicReach) (*Row, error) {
	normalized, err := want.Normalize()
	if err != nil {
		return nil, err
	}
	now := s.now()
	row, err := s.cfg.Store.Update(ctx, tenantID, workerID, func(r *Row) bool {
		if r.OwnerSubjectID != ownerSubject || r.Desired == DesiredRevoked {
			return false
		}
		if normalized.Enabled {
			normalized.EnabledBy, normalized.EnabledAt = ownerSubject, &now
		}
		if r.Public.Enabled == normalized.Enabled && r.Public.Service == normalized.Service &&
			r.Public.Scheme == normalized.Scheme && r.Public.Port == normalized.Port {
			return false
		}
		r.Public = normalized
		if r.PaperworkSignIn.active() {
			r.PaperworkSignIn.State = "revoking"
		}
		// The route changes: re-register (enable, change) or withdraw (disable).
		r.Me = Target{State: TargetPending, Generation: r.Me.Generation, Ref: r.Me.Ref}
		r.Attempts, r.NextAttemptAt = 0, now
		return true
	})
	if err != nil {
		return nil, err
	}
	if row.OwnerSubjectID != ownerSubject || row.Desired == DesiredRevoked {
		return nil, ErrNotFound
	}
	row.PaperworkSignInAvailable = s.paperworkAvailable()
	return row, nil
}

// Enroll records a Guard server for reach (desired active). It is idempotent
// and never blocks or fails enrollment of the Guard itself.
func (s *Service) Enroll(ctx context.Context, e Enrollment) error {
	if s == nil {
		return nil
	}
	return s.cfg.Store.Enroll(ctx, e)
}

// ReconcileOnce runs one bounded, keyset-paginated pass over due rows.
func (s *Service) ReconcileOnce(ctx context.Context) error {
	var after Key
	processed := 0
	for processed < maxRowsPerPass {
		keys, err := s.cfg.Store.ListDue(ctx, s.now(), after.TenantID, after.WorkerID, passBatch)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			after = key
			processed++
			if err := s.ReconcileKey(ctx, key); err != nil && !errors.Is(err, context.Canceled) {
				s.log.Warn("guard_reach_reconcile_failed", "tenant_id", key.TenantID, "worker_id", key.WorkerID, "error", err.Error())
			}
		}
		if len(keys) < passBatch {
			return nil
		}
	}
	return nil
}

// ReconcileKey leases one due row and reconciles it.
func (s *Service) ReconcileKey(ctx context.Context, key Key) error {
	row, claimed, err := s.cfg.Store.Claim(ctx, key.TenantID, key.WorkerID, s.now(), s.cfg.Lease)
	if err != nil || !claimed {
		return err
	}
	return s.reconcile(ctx, *row)
}

type action int

const (
	actionWait action = iota
	actionRegister
	actionRevoke
)

// decide is the pure reconciliation decision. A server is registered only
// while its host key is bound; everything that ended the Guard's identity
// (revoked, retired, missing) revokes; a revoked row returns only with a newly
// bound key or pairing.
func decide(row Row, subject Subject) action {
	active := subject.Found && subject.WorkerActive && !subject.ServerRetired && subject.IdentityState != "revoked"
	bound := active && subject.IdentityState == "bound"
	if row.Desired == DesiredRevoked {
		if bound && (subject.Thumbprint != row.KeyThumbprint || subject.CredentialEpoch != row.CredentialEpoch) {
			return actionRegister
		}
		return actionRevoke
	}
	switch {
	case !active:
		return actionRevoke
	case !bound:
		return actionWait
	}
	return actionRegister
}

func backoff(attempts int) time.Duration {
	delay := retryBase
	for i := 1; i < attempts && delay < retryCap; i++ {
		delay *= 2
	}
	if delay > retryCap {
		delay = retryCap
	}
	return delay
}

func (s *Service) reconcile(ctx context.Context, snapshot Row) error {
	subject, err := s.cfg.Identities.Resolve(ctx, snapshot.TenantID, snapshot.WorkerID, snapshot.ServerID)
	if err != nil {
		return s.settle(ctx, snapshot, func(r *Row) { s.fail(r, ReasonIdentityUnresolved) })
	}
	switch decide(snapshot, subject) {
	case actionRevoke:
		return s.revoke(ctx, snapshot, subject)
	case actionWait:
		return s.settle(ctx, snapshot, func(r *Row) {
			r.NextAttemptAt = s.now().Add(waitingRecheck)
			r.LastError = ReasonKeyNotBound
		})
	}
	if err := s.register(ctx, snapshot, subject); err != nil {
		return err
	}
	// The registered node gets the current agent link: the key of its
	// Connect registration and the members linked now (a D10 change reaches
	// it within one settled recheck).
	return s.deliverAgentLink(ctx, snapshot.TenantID, snapshot.WorkerID)
}

// settle applies a guarded outcome: it is discarded when the row moved to
// another generation or desired state while the reconciler worked on it.
func (s *Service) settle(ctx context.Context, snapshot Row, apply func(*Row)) error {
	_, err := s.cfg.Store.Update(ctx, snapshot.TenantID, snapshot.WorkerID, func(r *Row) bool {
		if r.Generation != snapshot.Generation || r.Desired != snapshot.Desired {
			return false
		}
		apply(r)
		return true
	})
	return err
}

func (s *Service) fail(r *Row, reason string) {
	r.Attempts++
	r.LastError = reason
	r.NextAttemptAt = s.now().Add(backoff(r.Attempts))
}

func (s *Service) succeed(r *Row, next time.Duration) {
	r.Attempts = 0
	r.LastError = ""
	r.NextAttemptAt = s.now().Add(next)
}

func (s *Service) register(ctx context.Context, snapshot Row, subject Subject) error {
	now := s.now()
	row, err := s.cfg.Store.Update(ctx, snapshot.TenantID, snapshot.WorkerID, func(r *Row) bool {
		r.Desired, r.RevokeReason = DesiredActive, ""
		if r.Generation == 0 || r.KeyThumbprint != subject.Thumbprint || r.CredentialEpoch != subject.CredentialEpoch {
			// A new key or pairing is a new binding at a higher generation; the
			// registries replace the old binding and close its sessions.
			r.Generation++
			r.KeyThumbprint, r.CredentialEpoch = subject.Thumbprint, subject.CredentialEpoch
			// The previous route address is kept so a server that is not published
			// still has the old binding's route withdrawn.
			r.Me, r.Connect = Target{State: TargetPending, Ref: r.Me.Ref}, Target{State: TargetPending}
			r.Relay = RelayReport{}
			// The Gateway derives another key for the new generation; the old
			// one is never delivered for it. The node's pin is replaced when
			// the new registration's key is delivered.
			r.AgentKey = ""
			r.AgentLink = Target{State: r.AgentLink.State, Generation: r.AgentLink.Generation, Ref: r.AgentLink.Ref}
			r.Attempts = 0
		}
		return true
	})
	if err != nil {
		return err
	}
	current := *row
	var failure string
	switch {
	case !current.Public.Enabled:
		failure = s.withdrawPublic(ctx, &current)
	case !current.Me.registeredAt(current.Generation):
		failure = s.registerMe(ctx, &current)
	case s.routeRenewalDue(current):
		// A failed renewal keeps the route registered only while kombify.me
		// still publishes it, and the row retries before then. Past the lease
		// kombify.me answers 410, so the failure stands and the view and the
		// Exchange stop reporting the route as ready.
		registered := current.Me
		if failure = s.registerMe(ctx, &current); failure != "" {
			if kept, live := leasedRoute(registered, now); live {
				current.Me = kept
			}
		}
	}
	if current.ConnectTenantID == "" && current.Connect.State != TargetFailed {
		current.Connect = Target{State: TargetFailed, ReasonCode: ReasonTenantUnmappable, UpdatedAt: &now}
	}
	return s.settle(ctx, current, func(r *Row) {
		r.Me = current.Me
		if r.ConnectTenantID == "" && r.Connect.State != TargetFailed {
			r.Connect = current.Connect
		}
		switch {
		case failure != "":
			s.fail(r, failure)
		case !r.Connect.registeredAt(r.Generation) && r.ConnectTenantID != "":
			// Connect registers when the Guard hands over its host proof.
			s.succeed(r, waitingRecheck*2)
			r.LastError = ReasonProofPending
		default:
			s.succeed(r, settledRecheck)
		}
	})
}

// registerMe creates the server's tunnel route and binds the server, key and
// route at kombify.me. It returns a reason code on failure and updates the
// row copy in place on success.
func (s *Service) registerMe(ctx context.Context, row *Row) string {
	now := s.now()
	fail := func(reason string) string {
		row.Me = Target{State: TargetFailed, Generation: row.Generation, ReasonCode: reason, UpdatedAt: &now}
		return reason
	}
	address, err := kombifyme.NewManagedAddress(row.TenantID, row.OwnerSubjectID, firstNonEmpty(row.StackID, row.ServerID))
	if err != nil {
		return fail(ReasonMeDenied)
	}
	// Paperwork deliberately avoids opening an install zone by default; when
	// the stack already uses an install zone, `place` below joins that zone
	// with zone-layout linked Paperwork sign-in.
	place := RoutePlacement{ZoneDefault: s.cfg.InstallZones && row.Public.Service != paperworkService}
	// A stack whose spec domain is an install zone is the exception: its
	// domain is its immutable identity origin, so every route, a Paperwork
	// route included, is a zone route of that zone and stays ready under the
	// zone-layout Paperwork callback contract (platform-5g6g5d).
	zone, err := s.installZoneOf(ctx, row)
	if err != nil {
		return fail(ReasonStackDomainUnresolved)
	}
	if zone != "" {
		place = RoutePlacement{Zone: zone}
	}
	route, err := s.cfg.Me.EnsureRoute(ctx, address, routeServiceName(row.TenantID, row.ServerID, row.Public.Service),
		row.Public.TargetAddr(), "kombify Guard reach", place, now.Add(routeLease))
	if err != nil {
		return fail(meReason(err))
	}
	if err := s.cfg.Me.RegisterServer(ctx, MeRegistration{
		TenantID: row.TenantID, ServerID: row.ServerID, WorkerID: row.WorkerID, Address: address,
		KeyThumbprint: row.KeyThumbprint, Generation: row.Generation, Routes: []string{route.Name},
	}); err != nil {
		return fail(meReason(err))
	}
	row.Me = Target{State: TargetRegistered, Generation: row.Generation, Ref: route.FQDN, UpdatedAt: &now}
	return ""
}

// leasedRoute returns the registered route a failed renewal leaves in place and
// whether its kombify.me lease still runs at now. A route registered before
// leases existed carries no registration time; it gets legacyRouteGrace from
// its first failed renewal, anchored so the renewal stays due.
func leasedRoute(registered Target, now time.Time) (Target, bool) {
	if registered.UpdatedAt == nil {
		anchor := now.Add(legacyRouteGrace - routeLease)
		registered.UpdatedAt = &anchor
		return registered, true
	}
	return registered, now.Before(registered.UpdatedAt.Add(routeLease))
}

// routeRenewalDue reports whether the registered route's kombify.me
// publication is old enough to renew.
func (s *Service) routeRenewalDue(row Row) bool {
	return row.Me.registeredAt(row.Generation) && (row.Me.UpdatedAt == nil || !s.now().Before(row.Me.UpdatedAt.Add(routeRenewAfter)))
}

// withdrawPublic keeps the server unpublished: it creates no route and, when a
// public route was assigned to the server's binding before (an earlier default
// route, or an owner who turned the address off), registers the binding with no
// route so nothing is served at a public address. A server that never had one
// needs no call. It returns a failure reason when the withdrawal did not land;
// the row then retries.
func (s *Service) withdrawPublic(ctx context.Context, row *Row) string {
	now := s.now()
	if row.Me.State == TargetNotEnabled && row.Me.Generation == row.Generation {
		return ""
	}
	if row.Me.State != TargetPending || row.Me.Ref != "" {
		address, err := kombifyme.NewManagedAddress(row.TenantID, row.OwnerSubjectID, firstNonEmpty(row.StackID, row.ServerID))
		if err == nil {
			err = s.cfg.Me.RegisterServer(ctx, MeRegistration{
				TenantID: row.TenantID, ServerID: row.ServerID, WorkerID: row.WorkerID, Address: address,
				KeyThumbprint: row.KeyThumbprint, Generation: row.Generation, Routes: []string{},
			})
		}
		var denial *MeError
		if err != nil && !(errors.As(err, &denial) && denial.ReasonCode == "binding_revoked") {
			reason := meReason(err)
			row.Me = Target{State: TargetFailed, Generation: row.Generation, ReasonCode: reason, UpdatedAt: &now}
			return reason
		}
	}
	row.Me = Target{State: TargetNotEnabled, Generation: row.Generation, ReasonCode: ReasonNotEnabled, UpdatedAt: &now}
	return ""
}

func meReason(err error) string {
	var denial *MeError
	if errors.As(err, &denial) {
		if denial.ReasonCode != "" {
			return "kombify_me_" + denial.ReasonCode
		}
		if denial.Retryable {
			return ReasonMeUnavailable
		}
		return ReasonMeDenied
	}
	return ReasonMeUnavailable
}

func connectReason(err error) (reason string, retryable bool) {
	var denial *GatewayError
	if errors.As(err, &denial) {
		if denial.ReasonCode != "" {
			return "connect_" + denial.ReasonCode, denial.Retryable
		}
		return ReasonGatewayDenied, denial.Retryable
	}
	return ReasonGatewayUnavailable, true
}

// revoke ends reach everywhere: kombify.me first (it closes live relay
// sessions), then Connect. For a server without its own stack (empty StackID,
// so its kombify.me binding is scoped by ServerID), terminal retirement also
// deregisters that binding after the Guard relay binding is revoked. All calls
// are idempotent and repeat until confirmed.
func (s *Service) revoke(ctx context.Context, snapshot Row, subject Subject) error {
	now := s.now()
	row, err := s.cfg.Store.Update(ctx, snapshot.TenantID, snapshot.WorkerID, func(r *Row) bool {
		if r.Desired == DesiredRevoked && r.RevokeReason != "" {
			return false
		}
		r.Desired = DesiredRevoked
		r.RevokeReason = firstNonEmpty(r.RevokeReason, defaultRevokeReason)
		return true
	})
	if err != nil {
		return err
	}
	current := *row
	// The node's agent link goes first, while its Guard may still answer.
	if target, tried := s.removeAgentLink(ctx, current); tried {
		if err := s.recordAgentLinkRemoval(ctx, current, target); err != nil {
			return err
		}
		current.AgentLink = target
	}
	var failure string
	if current.Me.State != TargetRevoked {
		if err := s.cfg.Me.RevokeServer(ctx, current.TenantID, current.ServerID, current.RevokeReason); err != nil {
			current.Me.State, current.Me.ReasonCode = TargetFailed, meReason(err)
			failure = ReasonRevokeIncomplete
		} else {
			current.Me = Target{State: TargetRevoked, Generation: current.Generation, UpdatedAt: &now}
		}
	}
	if current.Me.State == TargetRevoked && subject.ServerRetired && strings.TrimSpace(current.StackID) == "" && !current.Me.deregistered() {
		if reason := s.deregisterStacklessMe(ctx, current); reason != "" {
			current.Me = Target{State: TargetFailed, Generation: current.Generation, ReasonCode: reason, UpdatedAt: &now}
			failure = ReasonRevokeIncomplete
		} else {
			current.Me = Target{State: TargetRevoked, Generation: current.Generation, ReasonCode: ReasonBindingDeregistered, UpdatedAt: &now}
		}
	}
	if current.Connect.State != TargetRevoked {
		if current.ConnectTenantID == "" {
			current.Connect = Target{State: TargetRevoked, Generation: current.Generation, UpdatedAt: &now}
		} else if _, err := s.cfg.Connect.RevokeNode(ctx, current.OwnerSubjectID, current.ConnectTenantID, current.ServerID, current.RevokeReason); err != nil {
			reason, _ := connectReason(err)
			current.Connect.State, current.Connect.ReasonCode = TargetFailed, reason
			failure = ReasonRevokeIncomplete
		} else {
			current.Connect = Target{State: TargetRevoked, Generation: current.Generation, UpdatedAt: &now}
			s.forgetSignInOrigin(current.TenantID, current.WorkerID)
		}
	}
	_, err = s.cfg.Store.Update(ctx, current.TenantID, current.WorkerID, func(r *Row) bool {
		if r.Desired != DesiredRevoked {
			// Paired again while the revoke ran: the new binding wins.
			return false
		}
		r.Me, r.Connect = current.Me, current.Connect
		r.AgentKey = ""
		if failure != "" {
			s.fail(r, failure)
		} else {
			s.succeed(r, settledRecheck)
		}
		return true
	})
	return err
}

// deregisterStacklessMe removes the ServerID-scoped kombify.me binding of a
// terminally retired server that has no stack of its own.
func (s *Service) deregisterStacklessMe(ctx context.Context, row Row) string {
	address, err := kombifyme.NewManagedAddress(row.TenantID, row.OwnerSubjectID, row.ServerID)
	if err != nil {
		return ReasonMeDenied
	}
	if err := s.cfg.Me.DeregisterBinding(ctx, address); err != nil {
		return meReason(err)
	}
	return ""
}

// ConsumeRevocations reads the Gateway revocation cursor. An owner-initiated
// revoke ends the Guard's access in the control plane and revokes kombify.me;
// events below the current binding generation, for another worker or for a
// key this row never had are ignored.
func (s *Service) ConsumeRevocations(ctx context.Context) error {
	position, err := s.cfg.Store.Cursor(ctx, revocationCursorName)
	if err != nil {
		return err
	}
	for {
		page, err := s.cfg.Connect.Revocations(ctx, position, revocationPageSize)
		if err != nil {
			return err
		}
		for _, event := range page.Events {
			if err := s.applyRevocation(ctx, event); err != nil {
				// Never advance past an event that could not be applied.
				return fmt.Errorf("apply revocation %d: %w", event.Seq, err)
			}
		}
		next := page.NextCursor
		if next > position {
			if err := s.cfg.Store.AdvanceCursor(ctx, revocationCursorName, next); err != nil {
				return err
			}
			position = next
		}
		if !page.HasMore || len(page.Events) == 0 {
			return nil
		}
	}
}

func (s *Service) applyRevocation(ctx context.Context, event Revocation) error {
	keys, err := s.cfg.Store.FindByConnect(ctx, event.TenantID, event.ServerID)
	if err != nil {
		return err
	}
	for _, key := range keys {
		row, err := s.cfg.Store.Get(ctx, key.TenantID, key.WorkerID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if event.WorkerID != "" && event.WorkerID != row.WorkerID {
			continue
		}
		if event.BindingGeneration < row.Generation {
			continue
		}
		if event.BindingGeneration == row.Generation && event.KeyThumbprint != "" && event.KeyThumbprint != row.KeyThumbprint {
			continue
		}
		if row.Desired == DesiredRevoked && row.Connect.State == TargetRevoked {
			continue
		}
		if strings.HasPrefix(event.RevokedBy, ownerProxyPrefix) {
			// The echo of a revoke the control plane issued itself: it already
			// recorded the revocation before calling Gateway.
			continue
		}
		// The node's agent link goes while the Guard still answers (the node
		// deletes its pin on homelab-node.revoked); the Gateway already
		// issues no envelope for the revoked node.
		if target, tried := s.removeAgentLink(ctx, *row); tried {
			if err := s.recordAgentLinkRemoval(ctx, *row, target); err != nil {
				return err
			}
		}
		// Same effect as the owner detaching the key binding: credential,
		// worker and host-key binding end in one transaction, so the Guard
		// stops authenticating before anything else happens.
		if err := s.cfg.Access.RevokeGuardAccess(ctx, row.TenantID, row.WorkerID, s.now()); err != nil {
			return err
		}
		now := s.now()
		if _, err := s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
			if event.BindingGeneration < r.Generation {
				return false
			}
			r.Desired, r.AgentKey = DesiredRevoked, ""
			r.RevokeReason = firstNonEmpty(r.RevokeReason, revokeReasonFor(event))
			r.Connect = Target{State: TargetRevoked, Generation: r.Generation, UpdatedAt: &now}
			r.NextAttemptAt = now
			return true
		}); err != nil {
			return err
		}
		s.forgetSignInOrigin(row.TenantID, row.WorkerID)
	}
	return nil
}

func revokeReasonFor(event Revocation) string {
	switch event.Reason {
	case "owner_request", "detached", "stack_deleted", "guard_compromised", "other":
		return event.Reason
	}
	return ownerRevokeReason
}

// registerConnect verifies a Guard-minted host proof and registers the server
// as a Connect resource. It fails closed: it forwards nothing unless the proof
// answers the outstanding request for the row's current generation, is signed
// by the bound key and would pass Gateway's own checks.
func (s *Service) registerConnect(ctx context.Context, tenantID, workerID, proof string) (*signInOriginDecision, error) {
	now := s.now()
	row, err := s.cfg.Store.Get(ctx, tenantID, workerID)
	if err != nil {
		return nil, err
	}
	if row.PaperworkSignIn.State == "revoking" && row.PaperworkSignIn.Generation == row.Generation && row.Connect.registeredAt(row.Generation) {
		return nil, nil
	}
	// A registered server repeats the registration once a day to read the
	// Gateway's current agent envelope key (a new master key id rotates it),
	// or when a linked Paperwork origin or validated homelab signin_origin
	// needs to be pushed or explicitly cleared at Gateway.
	proofWanted := row.ProofWanted(now)
	refresh := (s.cfg.AgentLinks != nil && row.agentKeyRefreshWanted(now)) || s.paperworkOriginRefresh(*row)
	var wantSignIn *signInOriginDecision
	if !proofWanted && !refresh {
		if !s.signInOriginEligible(*row, now) {
			return nil, nil
		}
		decision := s.signInOriginOf(ctx, *row)
		wantSignIn = &decision
		if !s.signInOriginRefresh(*row, decision, now) {
			return wantSignIn, nil
		}
		refresh = true
	}
	verified, verifyErr := guardidentity.VerifyHostProof(proof, guardidentity.HostProofExpectation{
		Issuer: row.WorkerID, Subject: row.ServerID, TenantID: row.ConnectTenantID,
		Audience: guardidentity.AudienceConnect, Generation: row.Generation, Now: now,
	})
	if verifyErr == nil && verified.Thumbprint != row.KeyThumbprint {
		verifyErr = guardidentity.Denied(guardidentity.CodeProofInvalid, guardidentity.ReasonKeyMismatch)
	}
	if verifyErr != nil {
		s.log.Warn("guard_reach_host_proof_rejected", "worker_id", row.WorkerID, "error", verifyErr.Error())
		_, err := s.cfg.Store.Update(ctx, tenantID, workerID, func(r *Row) bool {
			if r.Generation != row.Generation {
				return false
			}
			if r.Connect.registeredAt(r.Generation) {
				if !refresh {
					return false
				}
				// A refused refresh proof keeps the registration and waits.
				retry := now.Add(connectPermanent)
				r.Connect.RetryAt = &retry
				return true
			}
			r.Connect.ReasonCode, r.Connect.UpdatedAt = ReasonProofRejected, &now
			return true
		})
		return wantSignIn, err
	}
	if wantSignIn == nil {
		decision := s.signInOriginOf(ctx, *row)
		wantSignIn = &decision
	}
	clearSignInOrigin := wantSignIn.resolved && wantSignIn.origin == "" &&
		row.Connect.registeredAt(row.Generation) &&
		s.confirmedSignInOrigin(row.TenantID, row.WorkerID, row.Generation) != ""
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var paperworkOrigin *PaperworkOriginProof
	if s.cfg.PaperworkRoutes != nil {
		routeCtx, cancelRoute := context.WithTimeout(callCtx, 5*time.Second)
		observed, routeErr := s.cfg.PaperworkRoutes.VerifyPaperworkRoute(routeCtx, *row, now)
		cancelRoute()
		if routeErr != nil {
			s.log.Warn("guard_reach_paperwork_route_unverified", "server_id", row.ServerID)
			if row.PaperworkSignIn.matches(*row) && row.PaperworkSignIn.active() {
				return wantSignIn, routeErr
			}
		} else if observed != nil {
			observed.ValidUntil = min(observed.ValidUntil, verified.ExpiresAt.Unix())
			if observed.ValidUntil > s.now().Unix() {
				paperworkOrigin = observed
			}
		}
	}
	node, putErr := s.cfg.Connect.PutNode(callCtx, NodeUpsert{
		OwnerSubject: row.OwnerSubjectID, ConnectTenantID: row.ConnectTenantID,
		HostProof: proof, KeyThumbprint: row.KeyThumbprint, DisplayName: connectDisplayName(row),
		StackID: gatewayStackID(row.StackID, row.ServerID), Placement: normalizePlacement(row.Placement),
		MCPHost: s.mcpHostOf(row), PaperworkOrigin: paperworkOrigin,
		SignInOrigin: wantSignIn.origin, ClearSignInOrigin: clearSignInOrigin,
	})
	revokeNow := false
	recordedConnect := false
	_, err = s.cfg.Store.Update(ctx, tenantID, workerID, func(r *Row) bool {
		if r.Generation != row.Generation {
			return false
		}
		if putErr != nil {
			reason, retryable := connectReason(putErr)
			retry := now.Add(connectPermanent)
			if retryable {
				retry = now.Add(connectRetryable)
			}
			if refresh && r.Connect.registeredAt(r.Generation) {
				// A failed key refresh keeps the registration; it is retried.
				r.Connect.RetryAt = &retry
				return true
			}
			r.Connect = Target{State: TargetFailed, Generation: r.Generation, ReasonCode: reason, UpdatedAt: &now, RetryAt: &retry}
			return true
		}
		if r.Desired == DesiredRevoked {
			// Detached while the registration was in flight: undo it below.
			revokeNow = true
			return false
		}
		r.Connect = Target{State: TargetRegistered, Generation: r.Generation, Ref: node.NodeID, UpdatedAt: &now}
		if storeAgentKey(r, node, now) {
			// Deliver the new key now rather than at the next settled recheck.
			r.NextAttemptAt = now
		}
		recordedConnect = true
		return true
	})
	if err != nil {
		return wantSignIn, err
	}
	if revokeNow {
		s.forgetSignInOrigin(tenantID, workerID)
		_, revokeErr := s.cfg.Connect.RevokeNode(ctx, row.OwnerSubjectID, row.ConnectTenantID, row.ServerID, defaultRevokeReason)
		return wantSignIn, revokeErr
	}
	if recordedConnect {
		// Cache the sent/applied value when Homelab explicitly set or cleared
		// signin_origin so a response mismatch can never cause a reconcile loop.
		// When signin_origin was omitted (e.g. cold-cache agent-key refresh),
		// learn Gateway's stored value so a stale origin triggers a single
		// explicit null clear on the next exchange.
		switch {
		case clearSignInOrigin:
			s.rememberSignInOrigin(tenantID, workerID, row.Generation, "")
		case wantSignIn.origin != "":
			s.rememberSignInOrigin(tenantID, workerID, row.Generation, wantSignIn.origin)
		case node != nil && node.SignInOrigin != "":
			s.rememberSignInOrigin(tenantID, workerID, row.Generation, node.SignInOrigin)
		default:
			s.rememberSignInOrigin(tenantID, workerID, row.Generation, "")
		}
	}
	return wantSignIn, nil
}

func connectDisplayName(row *Row) string {
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(row.DisplayName))
	if name == "" {
		name = "Server " + row.ServerID
	}
	if runes := []rune(name); len(runes) > 120 {
		name = strings.TrimSpace(string(runes[:120]))
	}
	return name
}

// ListByTenant serves the reach section of the server read model.
func (s *Service) ListByTenant(ctx context.Context, tenantID string) ([]Row, error) {
	rows, err := s.cfg.Store.ListByTenant(ctx, tenantID)
	for index := range rows {
		rows[index].PaperworkSignInAvailable = s.paperworkAvailable()
	}
	return rows, err
}

// mcpHostOf is the https://<fqdn>/mcp host of a server whose kombify.me route is registered, or empty (also when the
// announcement is off or the route is not registered at this generation).
func (s *Service) mcpHostOf(row *Row) string {
	if !s.cfg.AnnounceMCPHost || row.Me.State != TargetRegistered || row.Me.Generation != row.Generation || row.Me.Ref == "" {
		return ""
	}
	return "https://" + row.Me.Ref + "/mcp"
}
