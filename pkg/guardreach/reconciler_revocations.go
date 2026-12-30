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
