package guardreach

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardidentity"
)

// enrollment names one owner-approved pairing without an emergency reset in it.
// Only a routine key renewal inside the same enrollment keeps the pairing.
func enrollment(pairing, reset int64) string { return fmt.Sprintf("%d.%d", pairing, reset) }

// unconfirmedPrefix marks an enrollment whose registration was sent to Connect
// and not answered yet.
const unconfirmedPrefix = "~"

// unconfirmedMark names one send of a registration, so that a definite refusal of
// it takes back this send alone and never another one or a confirmation.
func unconfirmedMark(enrolled, send string) string { return unconfirmedPrefix + enrolled + "#" + send }

func unconfirmed(stored, enrolled string) bool {
	return strings.HasPrefix(stored, unconfirmedMark(enrolled, ""))
}

// storedNothing are the refusals in which Connect says that this registration did
// not enter its directory. After any other answer it may have.
var storedNothing = map[string]bool{
	"not_enabled": true, "tenant_mismatch": true, "owner_conflict": true, "key_conflict": true,
	"stale_generation": true, "binding_revoked": true, "generation_binding_conflict": true,
}

func refusedUnstored(err error) bool {
	var denial *GatewayError
	return errors.As(err, &denial) && !denial.Retryable && storedNothing[denial.ReasonCode]
}

func (r Row) enrollment() string { return enrollment(r.CredentialEpoch, r.KeyReset) }

// pairedGeneration is PairedGeneration, and for a row from before it was
// recorded the current generation: such a row takes no older revocation.
func (r Row) pairedGeneration() int64 {
	if r.PairedGeneration > 0 {
		return r.PairedGeneration
	}
	return r.Generation
}

// enrollmentWanted reports a registered server whose enrollment Connect has not
// confirmed yet: the registration is repeated once, so that the next key
// renewal can keep the pairing.
func (r Row) enrollmentWanted(now time.Time) bool {
	return r.Desired == DesiredActive && r.Generation >= 1 && r.ConnectTenantID != "" && r.Connect.registeredAt(r.Generation) &&
		r.ConnectEnrollment != r.enrollment() && (r.Connect.RetryAt == nil || !now.Before(*r.Connect.RetryAt))
}

// KeyContinuity says what the Guard of a worker needs for a routine key renewal
// in the enrollment its identity holds now.
func (s *Service) KeyContinuity(ctx context.Context, tenantID, workerID string, pairing, reset int64) (guardidentity.KeyContinuity, error) {
	if s == nil {
		return guardidentity.KeyContinuity{State: guardidentity.ContinuityNone}, nil
	}
	row, err := s.cfg.Store.Get(ctx, tenantID, workerID)
	return keyContinuity(row, err, pairing, reset)
}

// KeyContinuityTx is KeyContinuity inside the transaction that rotates the key.
// It locks the row first, so a registration is either recorded before and seen
// here, or finds the key replaced and is not sent.
func (s *Service) KeyContinuityTx(ctx context.Context, tx *sql.Tx, tenantID, workerID string, pairing, reset int64) (guardidentity.KeyContinuity, error) {
	if s == nil {
		return guardidentity.KeyContinuity{State: guardidentity.ContinuityNone}, nil
	}
	row, err := getForUpdate(ctx, tx, tenantID, workerID)
	return keyContinuity(row, err, pairing, reset)
}

func keyContinuity(row *Row, err error, pairing, reset int64) (guardidentity.KeyContinuity, error) {
	none := guardidentity.KeyContinuity{State: guardidentity.ContinuityNone}
	switch {
	case errors.Is(err, ErrNotFound):
		return none, nil
	case err != nil:
		return none, err
	case row.ConnectTenantID == "" || row.Desired == DesiredRevoked:
		return none, nil
	case row.ConnectEnrollment == enrollment(pairing, reset):
		return guardidentity.KeyContinuity{State: guardidentity.ContinuityRequired, SuccessionScope: guardidentity.SuccessionScope{
			TenantID: row.ConnectTenantID, ServerID: row.ServerID, WorkerID: row.WorkerID,
			Pairing: pairing, Reset: reset, Generation: row.Generation,
		}}, nil
	case row.Connect.registeredAt(row.Generation), unconfirmed(row.ConnectEnrollment, enrollment(pairing, reset)),
		row.Generation > 0 && !row.PairingSeen:
		// Connect holds this pairing or may hold it: an answer was lost, or a row
		// from before says nothing about it. The key stays until that is known.
		return guardidentity.KeyContinuity{State: guardidentity.ContinuityWait}, nil
	}
	return none, nil
}

// reportBreak tells Connect that the identity left the enrollment the row was
// registered under, by a new pairing or an emergency replacement. The row keeps
// the obligation until Connect confirms it, here or by registering the new
// enrollment, and no step of it needs the server. Unlike a revocation it leaves
// the server listed. It reports whether the break is still owed.
func (s *Service) reportBreak(ctx context.Context, snapshot Row, subject Subject) (bool, error) {
	now := enrollment(subject.CredentialEpoch, subject.KeyReset)
	begun := snapshot.Generation > 0 && snapshot.ConnectTenantID != "" && snapshot.Desired == DesiredActive &&
		subject.CredentialEpoch > 0 && now != snapshot.enrollment()
	if !begun && snapshot.ConnectBreak == "" {
		return false, nil
	}
	row, err := s.cfg.Store.Update(ctx, snapshot.TenantID, snapshot.WorkerID, func(r *Row) bool {
		if !begun || !r.current(snapshot) || r.ConnectBreak == now || r.enrollment() == now {
			return false
		}
		r.ConnectBreak = now
		return true
	})
	if err != nil || row.ConnectBreak == "" || row.Desired == DesiredRevoked {
		return false, err
	}
	owed := row.ConnectBreak
	if err := s.cfg.Connect.EndEarlierEnrollments(ctx, row.OwnerSubjectID, row.ConnectTenantID, row.ServerID, row.WorkerID, owed); err != nil {
		s.log.Warn("guard_reach_break_unconfirmed", "server_id", row.ServerID, "error", err.Error())
		return true, nil
	}
	_, err = s.cfg.Store.Update(ctx, row.TenantID, row.WorkerID, func(r *Row) bool {
		if r.ConnectBreak != owed {
			return false
		}
		r.ConnectBreak = ""
		return true
	})
	return false, err
}
