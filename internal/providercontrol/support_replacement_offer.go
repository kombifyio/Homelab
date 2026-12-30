package providercontrol

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// The frame of the free memory move (D-2026-12-27-05).
const (
	// SupportReplacementFleetLimit is how many moved or moving servers the
	// company pays for at a time; one more needs the owner's decision.
	SupportReplacementFleetLimit    = 4
	SupportReplacementOfferValidity = 14 * 24 * time.Hour

	SupportReplacementFromMemoryGB = 4
	SupportReplacementToMemoryGB   = 8

	// SupportReplacementConsentVersion names the text below. Change both
	// together: an acceptance records which text the person saw.
	SupportReplacementConsentVersion = "2026-12-28"
	SupportReplacementConsentText    = "kombify moves your server from 4 GB to 8 GB of memory. " +
		"It costs nothing and your plan stays the same. " +
		"kombify stops your apps, copies the home and opens that copy on the new server. " +
		"Your apps are unavailable until this is done, for several hours with many photos. " +
		"Afterwards you sign in again on your devices and let the other people of your home back in."

	SupportReplacementReasonOutOfMemory     = "out_of_memory"
	SupportReplacementReasonMemoryPressure  = "memory_pressure"
	SupportReplacementReasonTooSmallForApps = "too_small_for_apps"

	SupportReplacementClosedDeclined  = "declined"
	SupportReplacementClosedWithdrawn = "withdrawn"
	SupportReplacementClosedExpired   = "expired"

	SupportReplacementRefusalOwnerDecisionRequired = "owner_decision_required"
	SupportReplacementRefusalOwnerDecisionUsed     = "owner_decision_used"
	SupportReplacementRefusalExpired               = "memory_upgrade_expired"
	SupportReplacementRefusalNotOffered            = "memory_upgrade_not_offered"
	SupportReplacementRefusalConsentOutdated       = "memory_upgrade_consent_outdated"

	supportReplacementOwnerDecisionIndex = "managed_runtime_support_replacements_owner_decision_uidx"
)

// SupportReplacementRefusal is a conflict a caller can act on by its code.
type SupportReplacementRefusal struct {
	Code   string
	Detail string
}

func (r *SupportReplacementRefusal) Error() string { return r.Code + ": " + r.Detail }

func (r *SupportReplacementRefusal) Unwrap() error { return ErrNativeAdmissionConflict }

// expireOffer presents an unanswered offer past its validity as closed. The
// row is written when the next offer for the account is made.
func (r *SupportReplacementRecord) expireOffer(now time.Time) {
	if r.Phase == SupportReplacementPhaseAuthorized && now.Sub(r.AuthorizedAt) > SupportReplacementOfferValidity {
		r.Phase, r.ClosedReason = SupportReplacementPhaseCancelled, SupportReplacementClosedExpired
	}
}

func expireSupportReplacementOffersTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE managed_runtime_support_replacements
		SET phase = 'cancelled', closed_reason = 'expired'
		WHERE tenant_id = $1 AND phase = 'authorized'
		  AND authorized_at < now() - make_interval(secs => $2::double precision)
	`, tenantID, SupportReplacementOfferValidity.Seconds()); err != nil {
		return mapSupportReplacementWriteErr("expire support replacement offers", err)
	}
	return nil
}

type supportReplacementFleetRow struct {
	Phase          string
	ReasonCategory string
	AuthorizedAt   time.Time
	AcceptedAt     sql.NullTime
	SettledAt      sql.NullTime
	ServerExists   bool
}

func (r supportReplacementFleetRow) open(now time.Time) bool {
	switch r.Phase {
	case SupportReplacementPhaseCompleted, SupportReplacementPhaseRolledBack, SupportReplacementPhaseCancelled:
		return false
	case SupportReplacementPhaseAuthorized:
		return now.Sub(r.AuthorizedAt) <= SupportReplacementOfferValidity
	default:
		return true
	}
}

// holdsPlace reports whether the move counts against the fleet limit.
func (r supportReplacementFleetRow) holdsPlace(now time.Time) bool {
	return r.open(now) || r.ServerExists
}

func loadSupportReplacementFleetTx(ctx context.Context, tx *sql.Tx) ([]supportReplacementFleetRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT phase, reason_category, authorized_at, customer_accepted_at, settled_at, server_exists
		FROM managed_runtime_support_replacement_fleet()
	`)
	if err != nil {
		return nil, fmt.Errorf("providercontrol: read support replacement fleet: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []supportReplacementFleetRow
	for rows.Next() {
		var row supportReplacementFleetRow
		if err := rows.Scan(&row.Phase, &row.ReasonCategory, &row.AuthorizedAt, &row.AcceptedAt, &row.SettledAt, &row.ServerExists); err != nil {
			return nil, fmt.Errorf("providercontrol: scan support replacement fleet: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// admitSupportReplacementFleetTx holds the fleet-wide lock until the caller
// commits its new offer. It returns the owner decision to store: the given one
// only when the offer is beyond the limit, so an unneeded one is not used up.
func admitSupportReplacementFleetTx(ctx context.Context, tx *sql.Tx, ownerDecisionRef string) (string, error) {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('homelab.support-replacement'), hashtext('fleet-limit'))`); err != nil {
		return "", fmt.Errorf("providercontrol: lock support replacement limit: %w", err)
	}
	fleet, err := loadSupportReplacementFleetTx(ctx, tx)
	if err != nil {
		return "", err
	}
	held, now := 0, time.Now()
	for _, row := range fleet {
		if row.holdsPlace(now) {
			held++
		}
	}
	if held < SupportReplacementFleetLimit {
		return "", nil
	}
	if ownerDecisionRef == "" {
		return "", &SupportReplacementRefusal{
			Code:   SupportReplacementRefusalOwnerDecisionRequired,
			Detail: fmt.Sprintf("%d free memory moves are in use; one more needs the owner's decision", held),
		}
	}
	return ownerDecisionRef, nil
}

// CloseSupportReplacement ends an offer before any destination exists: declined
// by its owner or withdrawn by support. ownerSubjectID is required to decline.
func (a *NativeAdmission) CloseSupportReplacement(
	ctx context.Context,
	tenantID, replacementID, ownerSubjectID, closedReason string,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	tenantID, replacementID = strings.TrimSpace(tenantID), strings.TrimSpace(replacementID)
	ownerSubjectID = strings.TrimSpace(ownerSubjectID)
	declined := closedReason == SupportReplacementClosedDeclined
	if tenantID == "" || replacementID == "" || (declined && ownerSubjectID == "") ||
		(!declined && closedReason != SupportReplacementClosedWithdrawn) {
		return SupportReplacementRecord{}, fmt.Errorf("%w: tenant_id, replacement_id and a closing reason are required", ErrInvalidRequest)
	}
	var out SupportReplacementRecord
	err := withTenantDatabase(ctx, a.db, tenantID, func(tx *sql.Tx) error {
		rec, err := lockSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
		if err != nil {
			return err
		}
		if declined && rec.OwnerSubjectID != ownerSubjectID {
			return fmt.Errorf("%w: support replacement %q not found", ErrOperationNotFound, replacementID)
		}
		out = rec
		switch {
		case rec.Phase == SupportReplacementPhaseCancelled && rec.ClosedReason == closedReason:
			return nil
		case rec.ClosedReason == SupportReplacementClosedExpired:
			return &SupportReplacementRefusal{Code: SupportReplacementRefusalExpired, Detail: "the offer has expired"}
		case rec.Phase != SupportReplacementPhaseAuthorized && rec.Phase != SupportReplacementPhaseAccepted:
			return &SupportReplacementRefusal{Code: SupportReplacementRefusalNotOffered, Detail: "the move can no longer be closed in phase " + rec.Phase}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE managed_runtime_support_replacements
			SET phase = 'cancelled', closed_reason = $3
			WHERE tenant_id = $1 AND replacement_id = $2
		`, tenantID, replacementID, closedReason); err != nil {
			return mapSupportReplacementWriteErr("close support replacement", err)
		}
		out, err = loadSupportReplacementByIDTx(ctx, tx, tenantID, replacementID)
		return err
	})
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	return out, nil
}

// SupportReplacementCounts is the weekly report's view across all accounts. It
// holds numbers only.
type SupportReplacementCounts struct {
	From           time.Time      `json:"from"`
	To             time.Time      `json:"to"`
	Offered        int            `json:"offered"`
	Accepted       int            `json:"accepted"`
	Finished       int            `json:"finished"`
	OpenNow        int            `json:"open_now"`
	ServersCounted int            `json:"servers_counted"`
	Limit          int            `json:"limit"`
	Reasons        map[string]int `json:"reasons"`
}

// CountSupportReplacements counts the moves offered, accepted and finished in
// [from, to) and what holds a place now. Reasons are those of the offers.
func (a *NativeAdmission) CountSupportReplacements(ctx context.Context, from, to time.Time) (SupportReplacementCounts, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementCounts{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	if !from.Before(to) {
		return SupportReplacementCounts{}, fmt.Errorf("%w: from must be before to", ErrInvalidRequest)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return SupportReplacementCounts{}, fmt.Errorf("providercontrol: begin support replacement counts: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	fleet, err := loadSupportReplacementFleetTx(ctx, tx)
	if err != nil {
		return SupportReplacementCounts{}, err
	}
	return countSupportReplacementFleet(fleet, from, to, time.Now()), nil
}

func countSupportReplacementFleet(fleet []supportReplacementFleetRow, from, to, now time.Time) SupportReplacementCounts {
	counts := SupportReplacementCounts{From: from, To: to, Limit: SupportReplacementFleetLimit, Reasons: map[string]int{}}
	within := func(at time.Time) bool { return !at.Before(from) && at.Before(to) }
	for _, row := range fleet {
		if within(row.AuthorizedAt) {
			counts.Offered++
			counts.Reasons[row.ReasonCategory]++
		}
		if row.AcceptedAt.Valid && within(row.AcceptedAt.Time) {
			counts.Accepted++
		}
		if row.Phase == SupportReplacementPhaseCompleted && row.SettledAt.Valid && within(row.SettledAt.Time) {
			counts.Finished++
		}
		if row.open(now) {
			counts.OpenNow++
		}
		if row.holdsPlace(now) {
			counts.ServersCounted++
		}
	}
	return counts
}
