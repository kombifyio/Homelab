package guardreach

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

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
