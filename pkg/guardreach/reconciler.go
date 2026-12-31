package guardreach

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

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
	// RevokeNode returns nil only when the named pairing is not registered any more.
	RevokeNode(ctx context.Context, in NodeRevoke) error
	// EndEarlierEnrollments ends what is bound under every enrollment before the
	// named one and leaves the server listed.
	EndEarlierEnrollments(ctx context.Context, owner, connectTenant, serverID, workerID, enrollment string) error
	Revocations(ctx context.Context, after int64, limit int) (*RevocationPage, error)
}

// Registry is the kombify.me surface the control plane drives.
type Registry interface {
	EnsureRoute(ctx context.Context, address kombifyme.ManagedAddress, service, localAddr, description string, place RoutePlacement, until time.Time) (Route, error)
	RegisterServer(ctx context.Context, in MeRegistration) error
	RevokeServer(ctx context.Context, tenantID, serverID string, generation int64, reason string) error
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
	KeyReset        int64
}

// Identities resolves the live worker and host-key binding.
type Identities interface {
	Resolve(ctx context.Context, tenantID, workerID, serverID string) (Subject, error)
}

// AccessRevoker ends a Guard's access in the control plane (credential, worker
// and host-key binding), the same effect as an owner detaching the key binding,
// unless the worker was paired anew after the named pairing.
type AccessRevoker interface {
	RevokeGuardPairing(ctx context.Context, tenantID, workerID string, pairing int64, now time.Time) error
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
	// ServerKeyPairing lets servers ask kombify to be paired without a pairing
	// text. Off by default.
	ServerKeyPairing bool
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
		if r.Public.sameRoute(normalized) {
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

// ListByTenant serves the reach section of the server read model.
func (s *Service) ListByTenant(ctx context.Context, tenantID string) ([]Row, error) {
	rows, err := s.cfg.Store.ListByTenant(ctx, tenantID)
	for index := range rows {
		rows[index].PaperworkSignInAvailable = s.paperworkAvailable()
	}
	return rows, err
}
