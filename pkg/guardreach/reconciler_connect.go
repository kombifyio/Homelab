package guardreach

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardidentity"
)

// registerConnect verifies a Guard-minted host proof and registers the server
// as a Connect resource. It fails closed: it forwards nothing unless the proof
// answers the outstanding request for the row's current generation, is signed
// by the bound key and would pass Gateway's own checks.
func (s *Service) registerConnect(ctx context.Context, tenantID, workerID string, submission ProofSubmission, identity *controlplane.WorkerIdentity) (*signInOriginDecision, error) {
	now, proof := s.now(), submission.Proof
	row, err := s.cfg.Store.Get(ctx, tenantID, workerID)
	if err != nil {
		return nil, err
	}
	if row.PaperworkSignIn.State == "revoking" && row.PaperworkSignIn.Generation == row.Generation && row.Connect.registeredAt(row.Generation) {
		return nil, nil
	}
	// A registered server repeats the registration once a day to read the
	// Gateway's current agent envelope key (a new master key id rotates it),
	// once to have Gateway confirm the enrollment (KeyContinuity),
	// or when a linked Paperwork origin or validated homelab signin_origin
	// needs to be pushed or explicitly cleared at Gateway.
	proofWanted := row.ProofWanted(now)
	refresh := row.enrollmentWanted(now) || s.dailyRefreshWanted(*row, now) || s.paperworkOriginRefresh(*row, now)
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
	enrolledSince, keyChanged := s.enrolledFacts(*row, identity, now)
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var paperworkOrigin *PaperworkOriginProof
	if s.cfg.PaperworkRoutes != nil {
		routeCtx, cancelRoute := context.WithTimeout(callCtx, 5*time.Second)
		observed, routeErr := s.cfg.PaperworkRoutes.VerifyPaperworkRoute(routeCtx, *row, now)
		cancelRoute()
		if routeErr != nil {
			s.log.Warn("guard_reach_paperwork_route_unverified", "server_id", row.ServerID)
			if row.PaperworkSignIn.active() && row.PaperworkSignIn.ready(*row) {
				return wantSignIn, routeErr
			}
		} else if observed != nil {
			observed.ValidUntil = min(observed.ValidUntil, verified.ExpiresAt.Unix())
			if observed.ValidUntil > s.now().Unix() {
				paperworkOrigin = observed
			}
		}
	}
	// Only a new generation asks whether the pairing goes on.
	var succession []string
	if proofWanted {
		succession = submission.KeySuccession
	}
	// Recorded before it is sent: whatever becomes of the answer, the Guard does
	// not renew its key past a registration that may exist. A key replaced since
	// the row was read is not registered any more.
	var before string
	sent := unconfirmedMark(row.enrollment(), uuid.NewString()[:8])
	current := false
	_, err = s.cfg.Store.Update(ctx, tenantID, workerID, func(r *Row) bool {
		before = r.ConnectEnrollment
		current = r.sameBinding(*row) && r.KeyThumbprint == row.KeyThumbprint && r.Desired == DesiredActive
		if !current || before == r.enrollment() {
			return false
		}
		r.ConnectEnrollment = sent
		return true
	})
	if err != nil || !current {
		return wantSignIn, err
	}
	var enrolledAt int64
	if row.PairingSeen {
		enrolledAt = row.PairedGeneration
	}
	node, putErr := s.cfg.Connect.PutNode(callCtx, NodeUpsert{
		EnrolledSince: enrolledSince, KeyChangedAt: keyChanged,
		OwnerSubject: row.OwnerSubjectID, ConnectTenantID: row.ConnectTenantID,
		HostProof: proof, KeyThumbprint: row.KeyThumbprint, KeySuccession: succession,
		Pairing: row.CredentialEpoch, Reset: row.KeyReset, EnrolledGeneration: enrolledAt, DisplayName: connectDisplayName(row),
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
			// This send registered nothing; what was known before it holds, also
			// that an earlier one may have. Everything else stays open until
			// Connect confirms the enrollment.
			if refusedUnstored(putErr) && r.ConnectEnrollment == sent {
				r.ConnectEnrollment = before
			}
			if r.Connect.registeredAt(r.Generation) {
				// A failed refresh, or the late refusal of a send another one
				// overtook, keeps the registration; it is retried.
				r.Connect.RetryAt = &retry
				return true
			}
			r.Connect = Target{State: TargetFailed, Generation: r.Generation, ReasonCode: reason, UpdatedAt: &now, RetryAt: &retry}
			if r.Desired == DesiredRevoked {
				r.NextAttemptAt = now
			}
			return true
		}
		if r.Desired == DesiredRevoked {
			// Detached while the registration was in flight: undo it below, and
			// until that is confirmed the reconciler repeats it.
			revokeNow = true
			r.Connect = Target{State: TargetFailed, Generation: r.Generation, ReasonCode: ReasonRevokeIncomplete, UpdatedAt: &now}
			r.NextAttemptAt = now
			return true
		}
		r.Connect = Target{State: TargetRegistered, Generation: r.Generation, Ref: node.NodeID, UpdatedAt: &now}
		if r.PaperworkSignIn.active() {
			r.PaperworkSignIn.OriginGeneration = 0
			if paperworkOrigin != nil {
				r.PaperworkSignIn.OriginGeneration = r.Generation
			}
		}
		if node.Enrollment == r.enrollment() {
			r.ConnectEnrollment = node.Enrollment
			if r.ConnectBreak == node.Enrollment {
				r.ConnectBreak = ""
			}
		} else {
			// A Gateway that does not confirm it would end the pairing at the next
			// key renewal; the Guard keeps its key and this is asked again.
			retry := now.Add(connectPermanent)
			r.Connect.RetryAt = &retry
		}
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
		return wantSignIn, s.cfg.Connect.RevokeNode(ctx, NodeRevoke{
			OwnerSubject: row.OwnerSubjectID, ConnectTenantID: row.ConnectTenantID, ServerID: row.ServerID,
			WorkerID: row.WorkerID, Pairing: row.CredentialEpoch, Reason: defaultRevokeReason,
		})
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
