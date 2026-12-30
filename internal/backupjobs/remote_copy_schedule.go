package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
)

// copySlot is one server's fixed time of day for its remote copies.
func copySlot(stackID, nodeRef string) (hour, minute int) {
	digest := fnv.New32a()
	_, _ = digest.Write([]byte(stackID))
	_, _ = digest.Write([]byte(nodeRef))
	slot := int(digest.Sum32() % copySlotMinutes)
	return slot / 60, slot % 60
}

// NextCopyNight is the first time from now on at which a home's copies start.
func NextCopyNight(stackID string, now time.Time) time.Time {
	return nightly(copySlot(stackID, "")).NextDue(now.UTC())
}

func nightly(hour, minute int) Schedule {
	return Schedule{Cadence: CadenceDaily, HourUTC: hour, MinuteUTC: minute}
}

// homeCopy is what a home's row says about its remote copy.
type homeCopy struct {
	state   string
	terms   Terms
	enabled bool
	nextDue time.Time
	// claimed: a job works on the due copy, or was lost with it (claimedDue).
	claimed bool
	endedAt sql.NullTime
	keptTo  sql.NullTime
}

// follow brings the row to the terms the plan has now. firstTry is when a new
// or changed copy starts, hasStore whether copies may exist. expired reports
// that the plan ended long enough ago for the copies to go.
func (c *homeCopy) follow(terms Terms, now, firstTry time.Time, hasStore bool) (expired bool) {
	c.state = string(terms.State)
	if terms.State != PlanNone {
		c.endedAt, c.keptTo = sql.NullTime{}, sql.NullTime{}
	}
	if terms.State == PlanIncluded {
		c.terms.State = terms.State
		if !c.enabled || c.terms != terms {
			// The first copy, and what a changed plan adds, comes in the next
			// night whatever the rhythm is.
			if !c.enabled || c.claimed || firstTry.Before(c.nextDue) {
				c.nextDue = firstTry
			}
		}
		c.terms, c.enabled = terms, true
		return false
	}
	c.enabled = false
	if terms.State != PlanNone || !hasStore {
		return false
	}
	c.state = copyEnded
	if !c.endedAt.Valid {
		c.endedAt = sql.NullTime{Time: now, Valid: true}
		c.keptTo = sql.NullTime{Time: now.Add(CopyKeptAfterEnd), Valid: true}
	}
	return !now.Before(c.keptTo.Time)
}

// readHomeCopy reads and locks a home's row and whether copies may exist. A
// home without a row yet has an unknown state.
func readHomeCopy(ctx context.Context, tx *sql.Tx, home Home, now time.Time) (row homeCopy, hasStore, restoring bool, err error) {
	row = homeCopy{state: copyUnknown, nextDue: now, terms: Terms{Cadence: CadenceDaily}}
	var lastRun sql.NullTime
	var maxBytes sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT copy_state, cadence, keep_daily, keep_weekly, keep_monthly, keep_yearly, include_photos, remote_copy_max_bytes, enabled, next_due_at, ended_at, kept_until, last_run_at
		FROM stack_backup_schedules WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 FOR UPDATE
	`, home.TenantID, home.StackID, home.NodeRef).Scan(&row.state, &row.terms.Cadence, &row.terms.KeepDaily, &row.terms.KeepWeekly, &row.terms.KeepMonthly,
		&row.terms.KeepYearly, &row.terms.Photos, &maxBytes, &row.enabled, &row.nextDue, &row.endedAt, &row.keptTo, &lastRun)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return homeCopy{}, false, false, err
	}
	if maxBytes.Valid && maxBytes.Int64 > 0 {
		row.terms.MaxBytes = maxBytes.Int64
	}
	row.claimed = claimedDue(row.nextDue, lastRun)
	// Copies may also lie in a former store: that of the lost server, the one
	// under the former key, or one whose server has lost its key.
	// Preparing a home removal can also end ordinary backups first. Keep
	// counting protected copies or a pass without a plan drops its deadline.
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM stack_backup_stores
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND wiped_at IS NULL AND (wipe_after IS NULL OR wipe_after > $4 OR copies_home_binding <> ''))
		OR EXISTS (SELECT 1 FROM stack_home_restores
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND store_wiped_at IS NULL AND (NOT store_given_up OR copies_home_binding <> '')),
		EXISTS (SELECT 1 FROM stack_home_restores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND state = 'open')`,
		home.TenantID, home.StackID, home.NodeRef, now).Scan(&hasStore, &restoring)
	return row, hasStore, restoring, err
}

// legacyStackKeyStands asks the one shared catalog question (backupstore):
// whether a unique index over exactly (tenant_id, stack_id) still stands on
// stack_backup_schedules, read inside this transaction.
func legacyStackKeyStands(ctx context.Context, tx *sql.Tx) (bool, error) {
	return backupstore.LegacyStackKeyStands(ctx, tx, "stack_backup_schedules")
}

// applyTerms brings one home to the terms its owner's plan has now. Once the
// plan ended long enough ago it gives the copies up, in the same transaction
// that forgets them. That happens only on a fresh answer without a plan, never
// because nobody answered. Personal advance warnings run separately after this
// transaction commits so a bad notice can never roll back core backup terms.
func (s *Store) applyTerms(ctx context.Context, home Home, terms Terms, now time.Time, immediately bool) (expired bool, err error) {
	if err := terms.validate(); err != nil {
		return false, err
	}
	now = now.UTC()
	hour, minute := copySlot(home.StackID, home.NodeRef)
	firstTry := now
	if !immediately {
		firstTry = nightly(hour, minute).NextDue(now)
	}
	err = s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		// While the old (tenant, stack) key stands, no row with a node_ref
		// may be written at all (an old program must never see one): a named
		// node's schedule waits for the contract step, reported as not
		// available yet (the reconciler skips it silently). The catalog
		// decides, so the same code goes on after the contract step.
		if home.NodeRef != "" {
			legacy, err := legacyStackKeyStands(ctx, tx)
			if err != nil {
				return err
			}
			if legacy {
				return ErrScheduleNotYetAvailable
			}
		}
		row, hasStore, restoring, err := readHomeCopy(ctx, tx, home, now)
		if err != nil {
			return err
		}
		if row.state == copyEnded && terms.State != PlanNone {
			// A new plan can continue an existing download before its deadline.
			// A late answer must not clear an elapsed limit for a home already
			// being retired. The copy stays protected without resuming backups.
			var closed bool
			err = tx.QueryRowContext(ctx, `SELECT ($4::timestamptz IS NULL OR $4 <= greatest(clock_timestamp(),$5)) AND (
                EXISTS (SELECT 1 FROM stack_backup_stores WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3 AND copies_home_binding <> '' AND wiped_at IS NULL)
                OR EXISTS (SELECT 1 FROM stack_home_restores WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3 AND copies_home_binding <> '' AND store_wiped_at IS NULL))`,
				home.TenantID, home.StackID, home.NodeRef, row.keptTo, now).Scan(&closed)
			if err != nil {
				return err
			}
			if closed {
				_, err = tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET terms_checked_at=$4 WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3`,
					home.TenantID, home.StackID, home.NodeRef, now)
				return err
			}
		}
		expired = row.follow(terms, now, firstTry, hasStore)
		if restoring {
			// The home is not on its new server yet. The end of the restore makes
			// the next copy due.
			row.nextDue = now.Add(CopyWaitsForRestore)
		} else if row.enabled && row.nextDue.After(now.Add(longestRhythm)) {
			// A restore put the copies off and ended without the home coming back
			// (Complete makes them due itself): they go on in the next night.
			row.nextDue = firstTry
		}
		// The weekday of a weekly rhythm is the one of its first copy.
		maxBytes := sql.NullInt64{Int64: row.terms.MaxBytes, Valid: row.terms.MaxBytes > 0}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO stack_backup_schedules (
				tenant_id, stack_id, node_ref, owner_id, stack_name, cadence, hour_utc, minute_utc, weekday_utc, include_content, enabled, next_due_at,
				copy_state, keep_daily, keep_weekly, keep_monthly, keep_yearly, include_photos, remote_copy_max_bytes, server_key, terms_checked_at, ended_at, kept_until
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,true,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
			ON CONFLICT (tenant_id, stack_id, node_ref) DO UPDATE SET
				owner_id = EXCLUDED.owner_id, stack_name = EXCLUDED.stack_name, cadence = EXCLUDED.cadence,
				hour_utc = EXCLUDED.hour_utc, minute_utc = EXCLUDED.minute_utc,
				weekday_utc = CASE WHEN stack_backup_schedules.enabled AND stack_backup_schedules.cadence = EXCLUDED.cadence
					THEN stack_backup_schedules.weekday_utc ELSE EXCLUDED.weekday_utc END,
				include_content = true, enabled = EXCLUDED.enabled, next_due_at = EXCLUDED.next_due_at,
				copy_state = EXCLUDED.copy_state, keep_daily = EXCLUDED.keep_daily, keep_weekly = EXCLUDED.keep_weekly,
				keep_monthly = EXCLUDED.keep_monthly, keep_yearly = EXCLUDED.keep_yearly, include_photos = EXCLUDED.include_photos,
				remote_copy_max_bytes = EXCLUDED.remote_copy_max_bytes,
				server_key = EXCLUDED.server_key, terms_checked_at = EXCLUDED.terms_checked_at,
				ended_at = EXCLUDED.ended_at, kept_until = EXCLUDED.kept_until
		`, home.TenantID, home.StackID, home.NodeRef, home.OwnerID, home.Name, string(row.terms.Cadence), hour, minute,
			strings.ToLower(row.nextDue.UTC().Weekday().String()), row.enabled, row.nextDue,
			row.state, row.terms.KeepDaily, row.terms.KeepWeekly, row.terms.KeepMonthly, row.terms.KeepYearly, row.terms.Photos, maxBytes, home.OwnHardware, now,
			row.endedAt, row.keptTo)
		if err != nil || !expired {
			return err
		}
		return giveUpCopies(ctx, tx, home)
	})
	if err != nil {
		return false, fmt.Errorf("apply the plan's remote copy to stack %s: %w", home.StackID, err)
	}
	return expired, nil
}

// notifyCopiesWarnings evaluates expiring managed-copy personal advance-warning
// eligibility after core backup terms have committed. Each eligible target is
// enqueued in its own tenant-scoped transaction so a bad notice or outbox
// failure never prevents core backup terms reconciliation or suppresses other
// eligible stores.
func (s *Store) notifyCopiesWarnings(ctx context.Context, home Home, now time.Time, notify CopiesWarningNotifier, encryptor *auth.SecretEncryptor) error {
	var targets []backupstore.CopiesWarningDeliveryEligibility
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		var listErr error
		targets, listErr = backupstore.EligibleCopiesWarningTargetsTx(ctx, tx, encryptor, home.TenantID, home.StackID, home.OwnerID, now)
		return listErr
	}); err != nil {
		return fmt.Errorf("evaluate expiring managed copy warnings for stack %s: %w", home.StackID, err)
	}
	var warnErr error
	for _, target := range targets {
		if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
			return notify(ctx, tx, CopiesWarningNotice{Target: target})
		}); err != nil {
			warnErr = errors.Join(warnErr, fmt.Errorf("enqueue expiring managed copy warning for stack %s: %w", home.StackID, err))
		}
	}
	return warnErr
}

// giveUpCopies has a home's store emptied by the next sweep of
// backupstore.Retirer and clears what is known about its copies. From then on
// nothing reopens that store: a plan taken again starts with a new one. The time
// is the database's, which FinishKeyChange compares with.
func giveUpCopies(ctx context.Context, tx *sql.Tx, home Home) error {
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET wipe_after = LEAST(wipe_after, now()), `+backupstore.ClearHomeEnd+`, `+backupstore.OwnerAccessEnded+`
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND wiped_at IS NULL`, home.TenantID, home.StackID, home.NodeRef); err != nil {
		return err
	}
	// The former stores go too: of servers the home was restored from, and with
	// them a restore that still runs, under a former key, and without a server
	// that opens them.
	if _, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_wipe_after = LEAST(store_wipe_after, now()), store_given_up = true, `+backupstore.ClearHomeEnd+`,
			state = CASE WHEN state = 'open' THEN 'ended' ELSE state END
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND store_wiped_at IS NULL`, home.TenantID, home.StackID, home.NodeRef); err != nil {
		return err
	}
	// Without a copy to keep, a change of the key is complete.
	if home.NodeRef == "" {
		change, err := backupstore.PendingKeyChange(ctx, tx, home.TenantID, home.StackID, "")
		if err == nil && change != nil {
			err = backupstore.FinishKeyChange(ctx, tx, home.TenantID, home.StackID, nil)
		}
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE stack_backup_schedules SET copy_state = $4, remote_copy_max_bytes = NULL, ended_at = NULL, kept_until = NULL, copy_job_id = '', copy_running_since = NULL,
			first_copy_at = NULL, last_copy_at = NULL, last_copy_bytes = NULL, copy_failed_at = NULL, copy_error = '',
			copy_photos = '[]'::jsonb, recovery_key = '', home_record_at = NULL
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
	`, home.TenantID, home.StackID, home.NodeRef, copyNone)
	return err
}
