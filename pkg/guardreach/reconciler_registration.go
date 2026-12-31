package guardreach

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

// register brings a bound server to both registries. It reports false when the
// row moved on since it was leased: the run then ends without an effect, and the
// row is due again for what changed.
func (s *Service) register(ctx context.Context, snapshot Row, subject Subject) (bool, error) {
	now, current := s.now(), false
	row, err := s.cfg.Store.Update(ctx, snapshot.TenantID, snapshot.WorkerID, func(r *Row) bool {
		older := subject.CredentialEpoch < r.CredentialEpoch || (subject.CredentialEpoch == r.CredentialEpoch && subject.KeyReset < r.KeyReset)
		if current = r.current(snapshot) && r.Desired == snapshot.Desired && !older; !current {
			return false
		}
		r.Desired, r.RevokeReason = DesiredActive, ""
		newPairing := r.Generation == 0 || r.CredentialEpoch != subject.CredentialEpoch
		if !newPairing && r.PairedGeneration == 0 {
			r.PairedGeneration = r.Generation
		}
		if newPairing || r.KeyThumbprint != subject.Thumbprint || r.KeyReset != subject.KeyReset {
			// A new key or pairing is a new binding at a higher generation; the
			// registries replace the old binding. kombify.me closes its sessions;
			// Connect keeps what is bound to the server only over a routine
			// renewal its Guard stated (KeyContinuity).
			r.Generation++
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
			if newPairing {
				r.PairedGeneration, r.PairingSeen = r.Generation, true
			}
			if newPairing || r.KeyReset != subject.KeyReset || !r.PaperworkSignIn.names(subject.Thumbprint) {
				// The binding the owner approved linked Paperwork sign-in for ended,
				// unless the key before stated this one in a routine renewal.
				if r.PaperworkSignIn.active() {
					r.PaperworkSignIn.State = "revoking"
				}
				r.PaperworkSignIn.Succession = ""
			}
			r.KeyReset = subject.KeyReset
			r.KeyThumbprint, r.CredentialEpoch = subject.Thumbprint, subject.CredentialEpoch
		}
		return true
	})
	if err != nil || !current {
		return false, err
	}
	registering := *row
	var failure string
	switch {
	case !registering.Public.Enabled:
		failure = s.withdrawPublic(ctx, &registering)
	case !registering.Me.registeredAt(registering.Generation):
		failure = s.registerMe(ctx, &registering)
	case s.routeRenewalDue(registering):
		// A failed renewal keeps the route registered only while kombify.me
		// still publishes it, and the row retries before then. Past the lease
		// kombify.me answers 410, so the failure stands and the view and the
		// Exchange stop reporting the route as ready.
		registered := registering.Me
		if failure = s.registerMe(ctx, &registering); failure != "" {
			if kept, live := leasedRoute(registered, now); live {
				registering.Me = kept
			}
		}
	}
	if registering.ConnectTenantID == "" && registering.Connect.State != TargetFailed {
		registering.Connect = Target{State: TargetFailed, ReasonCode: ReasonTenantUnmappable, UpdatedAt: &now}
	}
	return true, s.settle(ctx, registering, func(r *Row) {
		// An address the owner changed meanwhile was not what this run registered.
		if r.Public.sameRoute(registering.Public) {
			r.Me = registering.Me
			if r.Me.registeredAt(r.Generation) {
				r.PaperworkSignIn.servedAt(r.Generation, r.KeyThumbprint)
			}
		}
		if r.ConnectTenantID == "" && r.Connect.State != TargetFailed {
			r.Connect = registering.Connect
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
	place.Passthrough = s.paperworkPassthrough(*row)
	route, err := s.cfg.Me.EnsureRoute(ctx, address, routeServiceName(row.TenantID, row.ServerID, row.Public.Service),
		row.Public.TargetAddr(), "kombify Guard reach", place, now.Add(routeLease))
	if err != nil {
		return fail(meReason(err))
	}
	registration := MeRegistration{
		TenantID: row.TenantID, ServerID: row.ServerID, WorkerID: row.WorkerID, Address: address,
		KeyThumbprint: row.KeyThumbprint, Generation: row.Generation, Routes: []string{route.Name},
		KeySuccession: row.PaperworkSignIn.statements(),
	}
	err = s.cfg.Me.RegisterServer(ctx, registration)
	if len(registration.KeySuccession) > 0 && saysMe(err, http.StatusBadRequest, "request_invalid") {
		// A kombify.me that does not know the member refuses the whole request.
		// Without it the address serves the new key, and the sign-in ends there.
		registration.KeySuccession = nil
		err = s.cfg.Me.RegisterServer(ctx, registration)
	}
	if err != nil {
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
		if err != nil && !saysMe(err, http.StatusConflict, "binding_revoked") {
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
