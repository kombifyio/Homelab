package guardreach

import (
	"context"
	"errors"
	"time"
)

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
