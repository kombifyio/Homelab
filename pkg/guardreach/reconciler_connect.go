package guardreach

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/kombifyio/homelab/pkg/guardidentity"
)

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

// mcpHostOf is the https://<fqdn>/mcp host of a server whose kombify.me route is registered, or empty (also when the
// announcement is off or the route is not registered at this generation).
func (s *Service) mcpHostOf(row *Row) string {
	if !s.cfg.AnnounceMCPHost || row.Me.State != TargetRegistered || row.Me.Generation != row.Generation || row.Me.Ref == "" {
		return ""
	}
	return "https://" + row.Me.Ref + "/mcp"
}
