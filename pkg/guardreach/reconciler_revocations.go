package guardreach

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/kombifyme"
)

// revoke ends reach everywhere: kombify.me first (it closes live relay
// sessions), then Connect. For a server without its own stack (empty StackID,
// so its kombify.me binding is scoped by ServerID), terminal retirement also
// deregisters that binding after the Guard relay binding is revoked. All calls
// are idempotent and repeat until confirmed. The pairing that ends is fixed
// under the row lock while the run is still current; a run that is not has no
// effect, and what it learned is kept only for that same pairing.
func (s *Service) revoke(ctx context.Context, snapshot Row, subject Subject) error {
	now, held, pairing := s.now(), false, int64(0)
	row, err := s.cfg.Store.Update(ctx, snapshot.TenantID, snapshot.WorkerID, func(r *Row) bool {
		if held = r.current(snapshot); !held {
			return false
		}
		pairing = endedPairing(*r, subject)
		if r.Desired == DesiredRevoked && r.RevokeReason != "" {
			return false
		}
		r.Desired = DesiredRevoked
		r.RevokeReason = firstNonEmpty(r.RevokeReason, defaultRevokeReason)
		return true
	})
	if err != nil || !held {
		return err
	}
	current := *row
	// The node's agent link goes first, while its Guard may still answer.
	if target, tried := s.removeAgentLink(ctx, current, subject.Found && subject.WorkerActive); tried {
		if err := s.recordAgentLinkRemoval(ctx, current, target); err != nil {
			return err
		}
		current.AgentLink = target
		// The node may have taken long to answer.
		if _, err := s.cfg.Store.Update(ctx, current.TenantID, current.WorkerID, func(r *Row) bool {
			held = r.current(snapshot)
			return false
		}); err != nil || !held {
			return err
		}
	}
	var failure string
	if current.Me.State != TargetRevoked {
		if current.Generation == 0 {
			// Nothing of this server was ever sent to kombify.me.
			current.Me = Target{State: TargetRevoked, UpdatedAt: &now}
		} else if err := s.cfg.Me.RevokeServer(ctx, current.TenantID, current.ServerID, current.Generation, current.RevokeReason); err != nil {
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
		} else if current.Generation == 0 {
			// Nothing of this server was ever sent to Connect.
			current.Connect = Target{State: TargetRevoked, UpdatedAt: &now}
		} else if err := s.cfg.Connect.RevokeNode(ctx, NodeRevoke{
			OwnerSubject: current.OwnerSubjectID, ConnectTenantID: current.ConnectTenantID, ServerID: current.ServerID,
			WorkerID: current.WorkerID, Pairing: pairing, Reason: current.RevokeReason,
		}); err != nil {
			reason, _ := connectReason(err)
			current.Connect.State, current.Connect.ReasonCode = TargetFailed, reason
			failure = ReasonRevokeIncomplete
		} else {
			current.Connect = Target{State: TargetRevoked, Generation: current.Generation, UpdatedAt: &now}
			s.forgetSignInOrigin(current.TenantID, current.WorkerID)
		}
	}
	_, err = s.cfg.Store.Update(ctx, current.TenantID, current.WorkerID, func(r *Row) bool {
		// Paired again while the revoke ran: the new pairing wins. Both registries
		// were told which one was meant and left the new one alone.
		if !r.sameBinding(current) || r.Desired != DesiredRevoked {
			return false
		}
		r.Me, r.Connect = current.Me, current.Connect
		r.AgentKey, r.ConnectBreak = "", ""
		keepWake(r, snapshot.NextAttemptAt, func(r *Row) {
			if failure != "" {
				s.fail(r, failure)
			} else {
				s.succeed(r, settledRecheck)
			}
		})
		return true
	})
	return err
}

// endedPairing is the last pairing a revocation of the row ends. A pairing that
// was issued since and still waits for its Guard is not meant. For a worker that
// is gone it is the last one Homelab ever sent on: a registration of it that is
// still on its way must not open anything.
func endedPairing(row Row, subject Subject) int64 {
	if !subject.Found || subject.CredentialEpoch == 0 {
		return row.CredentialEpoch
	}
	ended := subject.CredentialEpoch
	if subject.WorkerActive && subject.IdentityState != "revoked" {
		ended--
	}
	return max(row.CredentialEpoch, ended)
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
// events of an earlier pairing or for another worker are ignored. An event for
// an earlier key of the same pairing counts: the owner revoked while the key was
// being renewed. Connect names the pairing; events from before it did are told
// by their generation.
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
		pairing := event.Pairing
		if pairing == 0 {
			if event.BindingGeneration < row.pairedGeneration() ||
				(event.BindingGeneration == row.Generation && event.KeyThumbprint != "" && row.KeyThumbprint != "" && event.KeyThumbprint != row.KeyThumbprint) {
				continue
			}
			pairing = row.CredentialEpoch
		}
		if pairing < row.CredentialEpoch || (pairing == row.CredentialEpoch && row.Desired == DesiredRevoked && row.Connect.State == TargetRevoked) {
			continue
		}
		if strings.HasPrefix(event.RevokedBy, ownerProxyPrefix) {
			// The echo of a revoke the control plane issued itself: it already
			// recorded the revocation before calling Gateway.
			continue
		}
		subject, err := s.cfg.Identities.Resolve(ctx, row.TenantID, row.WorkerID, row.ServerID)
		if err != nil {
			return err
		}
		if subject.CredentialEpoch <= pairing {
			// The node's agent link goes while the Guard still answers (the node
			// deletes its pin on homelab-node.revoked); the Gateway already
			// issues no envelope for the revoked node.
			if target, tried := s.removeAgentLink(ctx, *row, true); tried {
				if err := s.recordAgentLinkRemoval(ctx, *row, target); err != nil {
					return err
				}
			}
		}
		// Same effect as the owner detaching the key binding: credential,
		// worker and host-key binding end in one transaction, so the Guard
		// stops authenticating before anything else happens. The transaction
		// compares the pairing: the credentials of a later one stay.
		if err := s.cfg.Access.RevokeGuardPairing(ctx, row.TenantID, row.WorkerID, pairing, s.now()); err != nil {
			return err
		}
		now := s.now()
		if _, err := s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
			if pairing < r.CredentialEpoch {
				return false
			}
			r.Desired, r.AgentKey, r.ConnectBreak = DesiredRevoked, "", ""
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
