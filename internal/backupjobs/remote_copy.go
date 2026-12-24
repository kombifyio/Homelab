package backupjobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// PlanState is what an owner's plan says about the remote copy of a home.
type PlanState string

const (
	// PlanIncluded: the plan comes with the copy.
	PlanIncluded PlanState = "included"
	// PlanPaused: the plan is on hold, for example over an open payment. No new
	// copy is made and nothing is removed.
	PlanPaused PlanState = "paused"
	// PlanNone: no plan, or none that comes with the copy.
	PlanNone PlanState = "none"
)

// Copy states of a home, as stack_backup_schedules keeps them.
const (
	copyUnknown  = "unknown"
	copyNone     = string(PlanNone)
	copyIncluded = string(PlanIncluded)
	copyPaused   = string(PlanPaused)
	copyEnded    = "ended"
)

const (
	// CopyKeptAfterEnd is how long the copies stay readable once the plan
	// ended: the 30 days of terms 17.2 (D-2026-12-03-04, section 6.5).
	CopyKeptAfterEnd = 30 * 24 * time.Hour
	// EarlierStoreKept is how long the Owner can still open a store whose server
	// has lost its key; longer while the home has no other complete copy.
	EarlierStoreKept = 30 * 24 * time.Hour
	// CopyWaitsForRestore keeps new copies away from a home that is not on its
	// new server yet; a finished restore sets the next one itself.
	CopyWaitsForRestore = 365 * 24 * time.Hour
	// termsMaxAge ends copies whose terms nobody could confirm any more.
	termsMaxAge = 7 * 24 * time.Hour

	// Copies start between 00:00 and 01:29 UTC, before the home's own backup
	// at 02:00 UTC.
	copySlotMinutes = 90

	runningCheckMin = 15 * time.Minute
	runningCheckMax = 2 * time.Hour

	// unreachableRetry is short: nothing ran on a server that was off.
	unreachableRetry = 2 * time.Hour

	// denialNotIncluded denies a copy for a home whose plan has none.
	denialNotIncluded = "remote_copy_not_included"

	copyErrorWaitingForRelease = "waiting_for_release"
	copyErrorServerUnreachable = "server_unreachable"
	maximumCopyError           = 1000
)

// Terms are the plan's terms for the remote copy.
type Terms struct {
	State       PlanState
	Cadence     Cadence
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	KeepYearly  int
	Photos      bool
}

func (t Terms) validate() error {
	switch t.State {
	case PlanPaused, PlanNone:
		return nil
	case PlanIncluded:
	default:
		return fmt.Errorf("remote copy plan state %q is unknown", t.State)
	}
	if t.Cadence != CadenceDaily && t.Cadence != CadenceWeekly {
		return fmt.Errorf("remote copy cadence %q is not admissible", t.Cadence)
	}
	if t.KeepDaily < 0 || t.KeepWeekly < 0 || t.KeepMonthly < 0 || t.KeepYearly < 0 || t.KeepDaily+t.KeepWeekly+t.KeepMonthly+t.KeepYearly == 0 {
		return errors.New("remote copy retention keeps no copy")
	}
	return nil
}

// Home is one server's remote copy of a home with a finished setup and a
// server that is still there: a Modern Homelab has one Home per server (its
// two nodes), every other home one.
type Home struct {
	TenantID string
	StackID  string
	// NodeRef is the store's server within the stack ('' for its one server,
	// the kit node name beside it).
	NodeRef string
	OwnerID string
	Name    string
	// OwnHardware: kombify does not operate the server that holds the data, so
	// its copies are encrypted with a key kombify does not have.
	OwnHardware bool
}

// ErrScheduleNotYetAvailable: while the old (tenant, stack) key stands, a
// server of a Modern Homelab has no schedule yet. The reconciler skips it
// silently and tries again on its next pass.
var ErrScheduleNotYetAvailable = errors.New("the backup schedule of this server is not available yet")

// homesWithoutFreshTerms lists the tenant's per-server homes whose terms are
// older than before. A home counts once its first rollout finished, so a
// store never has a part in a setup. The server that holds the data decides
// who operates it: a leased server means kombify operates it, so the copies
// use the provider-held key; only an active leased server counts, and for a
// Modern Homelab only its Cloud server (a rented server replaced by an own
// one must never leave a kombify-held key for the person's own hardware).
// A Modern Homelab expands to its two servers: Home always keeps its own
// key, the Cloud server follows its (active) lease. The page limit
// counts homelabs with a server due, not rows, so a page never ends between
// two servers of one home and a page shorter than the limit is the last one.
// A home between its lost and its new server keeps following its plan, so the
// old copies go when the plan ends; kombify operated the lost one.
func (s *Store) homesWithoutFreshTerms(ctx context.Context, tenantID string, before time.Time, afterStack string, limit int) ([]Home, error) {
	homes := make([]Home, 0, limit)
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH base AS (
				SELECT s.id, s.tenant_id, s.owner_subject_id, s.name,
					COALESCE(s.config_json #>> ARRAY[$2, 'stackkit'], '') AS kit,
					EXISTS (
						SELECT 1 FROM servers v
						WHERE v.tenant_id = s.tenant_id AND v.stack_id = s.id AND COALESCE(v.lease_id, '') <> ''
							AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
							AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')) OR restoring.open AS leased,
					EXISTS (
						SELECT 1 FROM servers v
						JOIN workers w ON w.id = v.worker_id AND w.tenant_id = v.tenant_id
						WHERE v.tenant_id = s.tenant_id AND v.stack_id = s.id
							AND COALESCE(NULLIF(btrim(v.metadata_json->>'spec_node_id'), ''), w.hostname) = 'cloud-edge'
							AND COALESCE(v.lease_id, '') <> ''
							AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
							AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')) AS cloud_leased
				FROM stacks s
				CROSS JOIN LATERAL (SELECT EXISTS (
					SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = s.tenant_id AND r.stack_id = s.id AND r.state = 'open') AS open) restoring
				WHERE s.tenant_id = $1 AND s.deleted_at IS NULL AND s.owner_subject_id <> '' AND s.id > $4
					AND COALESCE(s.config_json #>> ARRAY[$2, 'spec_path'], '') <> ''
					AND (restoring.open OR EXISTS (
						SELECT 1 FROM servers v WHERE v.tenant_id = s.tenant_id AND v.stack_id = s.id
							AND v.decommissioned_at IS NULL AND v.desired_state <> 'absent'
							AND v.lifecycle_state NOT IN ('decommissioning', 'decommissioned')))
			), due AS (
			SELECT b.id, b.owner_subject_id, b.name, n.node_ref, n.own_hardware
			FROM base b
			JOIN LATERAL (
				SELECT v.node_ref, v.own_hardware FROM (
					SELECT 'home-main' AS node_ref, true AS own_hardware WHERE b.kit = 'modern-homelab'
					UNION ALL
					SELECT 'cloud-edge', NOT b.cloud_leased WHERE b.kit = 'modern-homelab'
					UNION ALL
					SELECT '', NOT b.leased WHERE b.kit <> 'modern-homelab'
				) v
			) n ON true
			LEFT JOIN stack_backup_schedules sc
				ON sc.tenant_id = b.tenant_id AND sc.stack_id = b.id AND sc.node_ref = n.node_ref
			WHERE (sc.terms_checked_at IS NULL OR sc.terms_checked_at < $3 OR sc.owner_id <> b.owner_subject_id)
			)
			SELECT id, owner_subject_id, name, node_ref, own_hardware FROM due
			WHERE id IN (SELECT DISTINCT id FROM due ORDER BY id LIMIT $5)
			ORDER BY id, node_ref
		`, tenantID, jobs.StackKitRolloutBindingResultField, before.UTC(), afterStack, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			home := Home{TenantID: tenantID}
			if err := rows.Scan(&home.StackID, &home.OwnerID, &home.Name, &home.NodeRef, &home.OwnHardware); err != nil {
				return err
			}
			homes = append(homes, home)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list homes for the remote copy: %w", err)
	}
	return homes, nil
}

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
			if !c.enabled || firstTry.Before(c.nextDue) {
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
	err = tx.QueryRowContext(ctx, `
		SELECT copy_state, cadence, keep_daily, keep_weekly, keep_monthly, keep_yearly, include_photos, enabled, next_due_at, ended_at, kept_until
		FROM stack_backup_schedules WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 FOR UPDATE
	`, home.TenantID, home.StackID, home.NodeRef).Scan(&row.state, &row.terms.Cadence, &row.terms.KeepDaily, &row.terms.KeepWeekly, &row.terms.KeepMonthly,
		&row.terms.KeepYearly, &row.terms.Photos, &row.enabled, &row.nextDue, &row.endedAt, &row.keptTo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return homeCopy{}, false, false, err
	}
	// Copies may also lie in a former store: that of the lost server, the one
	// under the former key, or one whose server has lost its key.
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM stack_backup_stores
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND wiped_at IS NULL AND (wipe_after IS NULL OR wipe_after > $4))
		OR EXISTS (SELECT 1 FROM stack_home_restores
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND store_wiped_at IS NULL AND NOT store_given_up),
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
// because nobody answered.
func (s *Store) applyTerms(ctx context.Context, home Home, terms Terms, now time.Time, immediately bool) error {
	if err := terms.validate(); err != nil {
		return err
	}
	now = now.UTC()
	hour, minute := copySlot(home.StackID, home.NodeRef)
	firstTry := now
	if !immediately {
		firstTry = nightly(hour, minute).NextDue(now)
	}
	err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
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
		expired := row.follow(terms, now, firstTry, hasStore)
		if restoring {
			// The home is not on its new server yet. The end of the restore makes
			// the next copy due.
			row.nextDue = now.Add(CopyWaitsForRestore)
		}
		// The weekday of a weekly rhythm is the one of its first copy.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO stack_backup_schedules (
				tenant_id, stack_id, node_ref, owner_id, stack_name, cadence, hour_utc, minute_utc, weekday_utc, include_content, enabled, next_due_at,
				copy_state, keep_daily, keep_weekly, keep_monthly, keep_yearly, include_photos, server_key, terms_checked_at, ended_at, kept_until
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,true,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
			ON CONFLICT (tenant_id, stack_id, node_ref) DO UPDATE SET
				owner_id = EXCLUDED.owner_id, stack_name = EXCLUDED.stack_name, cadence = EXCLUDED.cadence,
				hour_utc = EXCLUDED.hour_utc, minute_utc = EXCLUDED.minute_utc,
				weekday_utc = CASE WHEN stack_backup_schedules.enabled AND stack_backup_schedules.cadence = EXCLUDED.cadence
					THEN stack_backup_schedules.weekday_utc ELSE EXCLUDED.weekday_utc END,
				include_content = true, enabled = EXCLUDED.enabled, next_due_at = EXCLUDED.next_due_at,
				copy_state = EXCLUDED.copy_state, keep_daily = EXCLUDED.keep_daily, keep_weekly = EXCLUDED.keep_weekly,
				keep_monthly = EXCLUDED.keep_monthly, keep_yearly = EXCLUDED.keep_yearly, include_photos = EXCLUDED.include_photos,
				server_key = EXCLUDED.server_key, terms_checked_at = EXCLUDED.terms_checked_at,
				ended_at = EXCLUDED.ended_at, kept_until = EXCLUDED.kept_until
		`, home.TenantID, home.StackID, home.NodeRef, home.OwnerID, home.Name, string(row.terms.Cadence), hour, minute,
			strings.ToLower(row.nextDue.UTC().Weekday().String()), row.enabled, row.nextDue,
			row.state, row.terms.KeepDaily, row.terms.KeepWeekly, row.terms.KeepMonthly, row.terms.KeepYearly, row.terms.Photos, home.OwnHardware, now,
			row.endedAt, row.keptTo)
		if err != nil || !expired {
			return err
		}
		return giveUpCopies(ctx, tx, home)
	})
	if err != nil {
		return fmt.Errorf("apply the plan's remote copy to stack %s: %w", home.StackID, err)
	}
	return nil
}

// giveUpCopies has a home's store emptied by the next sweep of
// backupstore.Retirer and clears what is known about its copies. From then on
// nothing reopens that store: a plan taken again starts with a new one. The time
// is the database's, which FinishKeyChange compares with.
func giveUpCopies(ctx context.Context, tx *sql.Tx, home Home) error {
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET wipe_after = LEAST(wipe_after, now()), `+backupstore.OwnerAccessEnded+`
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND wiped_at IS NULL`, home.TenantID, home.StackID, home.NodeRef); err != nil {
		return err
	}
	// The former stores go too: of servers the home was restored from, and with
	// them a restore that still runs, under a former key, and without a server
	// that opens them.
	if _, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_wipe_after = LEAST(store_wipe_after, now()), store_given_up = true,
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
		UPDATE stack_backup_schedules SET copy_state = $4, ended_at = NULL, kept_until = NULL, copy_job_id = '', copy_running_since = NULL,
			first_copy_at = NULL, last_copy_at = NULL, last_copy_bytes = NULL, copy_failed_at = NULL, copy_error = '',
			copy_photos = '[]'::jsonb, recovery_key = '', home_record_at = NULL
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
	`, home.TenantID, home.StackID, home.NodeRef, copyNone)
	return err
}

// AdmitRemoteCopy admits a due copy by the terms last read from the plan. The
// scanner runs without the owner's session, so it cannot ask for them itself.
func (s *Store) AdmitRemoteCopy(now func() time.Time) jobs.BackupAdmission {
	return func(ctx context.Context, req jobs.BackupAdmissionRequest) (jobs.BackupAdmissionDecision, error) {
		denied := func(reason string) jobs.BackupAdmissionDecision {
			return jobs.BackupAdmissionDecision{Denied: true, Details: map[string]any{"reason_code": reason}}
		}
		var state, owner string
		var checked sql.NullTime
		err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT b.copy_state, b.owner_id, b.terms_checked_at FROM stack_backup_schedules b
				JOIN stacks s ON s.tenant_id = b.tenant_id AND s.id = b.stack_id AND s.deleted_at IS NULL
				WHERE b.tenant_id = $1 AND b.stack_id = $2 AND b.node_ref = $3`, req.TenantID, req.StackID, req.NodeRef).Scan(&state, &owner, &checked)
		})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return denied(denialNotIncluded), nil
		case err != nil:
			return denied("remote_copy_terms_unavailable"), err
		case state != copyIncluded || owner != req.UserID:
			return denied(denialNotIncluded), nil
		case !checked.Valid || now().Sub(checked.Time) > termsMaxAge:
			return denied("remote_copy_terms_stale"), nil
		}
		return jobs.BackupAdmissionDecision{IncludeContent: true}, nil
	}
}

// BeginRemoteCopy implements jobs.RemoteCopyLedger.
func (s *Store) BeginRemoteCopy(ctx context.Context, tenantID, stackID, nodeRef, jobID string) (jobs.RemoteCopyRun, error) {
	var run jobs.RemoteCopyRun
	var state string
	var since sql.NullTime
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			UPDATE stack_backup_schedules SET copy_job_id = $4 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
			RETURNING copy_state, keep_daily, keep_weekly, keep_monthly, keep_yearly, include_photos, server_key, copy_running_since,
				NOT server_key AND owner_keeps_key <> EXISTS (SELECT 1 FROM stack_home_restores r
					WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = $3 AND r.old_server_id = '' AND r.restored_at IS NULL)
		`, tenantID, stackID, nodeRef, jobID).Scan(&state, &run.Policy.KeepDaily, &run.Policy.KeepWeekly, &run.Policy.KeepMonthly, &run.Policy.KeepYearly,
			&run.Policy.Photos, &run.Policy.ServerKey, &since, &run.Policy.OwnerKey)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.RemoteCopyRun{}, nil
	}
	if err != nil {
		return jobs.RemoteCopyRun{}, err
	}
	run.Included, run.RunningSince = state == copyIncluded, since.Time
	return run, nil
}

// RecordRemoteCopy implements jobs.RemoteCopyLedger. It also sets when to look
// again: soon while a copy is being written, and in the next night after a
// failure, whatever the rhythm of the plan is.
func (s *Store) RecordRemoteCopy(ctx context.Context, tenantID, stackID, nodeRef string, result jobs.RemoteCopyResult) error {
	at := result.At.UTC()
	hour, minute := copySlot(stackID, nodeRef)
	nextNight := nightly(hour, minute).NextDue(at)
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		if result.Copy == nil {
			if nodeRef == "" && (result.OtherKey || result.OtherServer) {
				if replaced, err := newStoreForServer(ctx, tx, tenantID, stackID, result, at, nextNight); err != nil || replaced {
					return err
				}
			}
			reason, failed, next := result.Failure, true, nextNight
			switch {
			case result.WaitingForRelease:
				reason, failed = copyErrorWaitingForRelease, false
			case result.NothingToCopy:
				reason, failed = "", false
			case result.ServerUnreachable:
				reason, next = copyErrorServerUnreachable, at.Add(unreachableRetry)
			}
			if len(reason) > maximumCopyError {
				reason = strings.ToValidUTF8(reason[:maximumCopyError], "")
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE stack_backup_schedules SET
					copy_running_since = CASE WHEN $7 THEN copy_running_since END,
					copy_failed_at = CASE WHEN $7 AND copy_running_since IS NOT NULL THEN copy_failed_at WHEN $4 THEN $8::timestamptz END,
					copy_error = $5, next_due_at = LEAST(next_due_at, $6)
				WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $9 AND copy_job_id = $3
			`, tenantID, stackID, result.JobID, failed, reason, next, result.ServerUnreachable, at, nodeRef)
			return err
		}

		if nodeRef == "" {
			if settled, err := settleKeyChange(ctx, tx, tenantID, stackID, result.JobID, result.Copy, at, nextNight); err != nil || settled {
				return err
			}
		}
		photos, err := json.Marshal(result.Copy.Photos)
		if err != nil {
			return err
		}
		if result.Copy.Photos == nil {
			photos = []byte("[]")
		}
		copied := sql.NullTime{Time: result.Copy.Time.UTC(), Valid: result.Copy.State == stackkitcommand.RemoteCopySucceeded}
		stillWriting := result.Copy.StillWriting()
		var since sql.NullTime
		if err = tx.QueryRowContext(ctx, `
			UPDATE stack_backup_schedules SET
				copy_running_since = CASE WHEN $4 THEN COALESCE(copy_running_since, $5::timestamptz) END,
				first_copy_at = COALESCE(first_copy_at, $6::timestamptz),
				last_copy_bytes = CASE WHEN $6::timestamptz >= COALESCE(last_copy_at, '-infinity') THEN $7 ELSE last_copy_bytes END,
				last_copy_at = GREATEST(last_copy_at, $6::timestamptz),
				copy_failed_at = CASE WHEN $6::timestamptz IS NULL THEN copy_failed_at END,
				copy_error = '',
				copy_photos = CASE WHEN $8::jsonb = '[]'::jsonb AND $4 THEN copy_photos ELSE $8::jsonb END,
				recovery_key = COALESCE(NULLIF($9, ''), recovery_key),
				home_record_at = GREATEST(home_record_at, $11::timestamptz)
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $10 AND copy_job_id = $3
			RETURNING copy_running_since
		`, tenantID, stackID, result.JobID, stillWriting, at, copied, result.Copy.Bytes, string(photos), result.Copy.RecoveryKey, nodeRef,
			sql.NullTime{Time: result.Copy.HomeRecordAt.UTC(), Valid: !result.Copy.HomeRecordAt.IsZero()}).Scan(&since); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil // a later job took over
			}
			return err
		}
		if !since.Valid {
			return nil
		}
		return lookAgain(ctx, tx, tenantID, stackID, nodeRef, at, since.Time)
	})
}

// lookAgain sets when to ask for a copy that is still being written.
func lookAgain(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef string, at, since time.Time) error {
	wait := min(max(at.Sub(since)/4, runningCheckMin), runningCheckMax)
	_, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET next_due_at = $4 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND enabled`,
		tenantID, stackID, nodeRef, at.Add(wait))
	return err
}

// newStoreForServer has the next night's copies go into a new, empty store when
// the server can never write into the present one again. A job another one took
// over from decides nothing.
func newStoreForServer(ctx context.Context, tx *sql.Tx, tenantID, stackID string, result jobs.RemoteCopyResult, at, nextNight time.Time) (bool, error) {
	var currentJob string
	if err := tx.QueryRowContext(ctx, `SELECT copy_job_id FROM stack_backup_schedules WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`,
		tenantID, stackID).Scan(&currentJob); err != nil {
		return false, err
	}
	if currentJob != result.JobID {
		return false, nil
	}
	return backupstore.NewStoreForServer(ctx, tx, tenantID, stackID, uuid.NewString(), result.OtherServer, at.Add(EarlierStoreKept), nextNight)
}

// settleKeyChange judges the first copies under a new key. Until one of them is
// complete, the row keeps telling of the copies under the former key, because
// the home comes back from those; settled is true then. With the first complete
// one the new key counts, and the caller records that copy. Only the home of one
// server changes its key (backupstore.KeyChange), so its row has no node.
func settleKeyChange(ctx context.Context, tx *sql.Tx, tenantID, stackID, jobID string, copied *stackkitcommand.RemoteCopy, at, nextNight time.Time) (settled bool, err error) {
	var currentJob string
	var ownerKeepsKey bool
	var running sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT copy_job_id, owner_keeps_key, copy_running_since FROM stack_backup_schedules
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`, tenantID, stackID).Scan(&currentJob, &ownerKeepsKey, &running); err != nil {
		return false, err
	}
	change, err := backupstore.PendingKeyChange(ctx, tx, tenantID, stackID, "")
	if err != nil || change == nil {
		return false, err
	}
	if currentJob != jobID {
		return true, nil // it copied into the store of before
	}
	missing, err := missingUnderNewKey(ctx, tx, tenantID, stackID, copied, !ownerKeepsKey)
	if err != nil {
		return true, err
	}
	switch {
	case copied.StillWriting():
		since := at
		if running.Valid {
			since = running.Time
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET copy_running_since = $3, copy_failed_at = NULL, copy_error = ''
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID, since.UTC()); err != nil {
			return true, err
		}
		return true, lookAgain(ctx, tx, tenantID, stackID, "", at, since)
	case missing != "":
		_, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET copy_running_since = NULL, copy_failed_at = $3, copy_error = $4,
			next_due_at = LEAST(next_due_at, $5) WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
			tenantID, stackID, at, "the copy under the new key is not complete: "+missing, nextNight)
		return true, err
	}
	proof := &backupstore.StoreProof{Bucket: copied.Bucket, CopyAt: copied.Time, HomeRecordAt: copied.HomeRecordAt}
	if err := backupstore.FinishKeyChange(ctx, tx, tenantID, stackID, proof); err != nil {
		return true, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET first_copy_at = NULL, last_copy_at = NULL, last_copy_bytes = NULL,
		copy_photos = '[]'::jsonb, recovery_key = '', home_record_at = NULL WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID)
	return false, err
}

// missingUnderNewKey names what a finished copy still needs before it can stand
// in for the ones under the former key. The server names the store it opened and
// reports the recovery key only after it has read the sealed key back from there.
func missingUnderNewKey(ctx context.Context, tx *sql.Tx, tenantID, stackID string, copied *stackkitcommand.RemoteCopy, ownersKey bool) (string, error) {
	var bucket string
	if err := tx.QueryRowContext(ctx, `SELECT bucket FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' AND wiped_at IS NULL AND wipe_after IS NULL`,
		tenantID, stackID).Scan(&bucket); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	missing := ""
	switch {
	case copied.State != stackkitcommand.RemoteCopySucceeded || copied.Time.IsZero():
		missing = "no copy"
	case bucket == "" || copied.Bucket != bucket:
		missing = "a copy in the new store"
	case copied.HomeRecordAt.IsZero():
		missing = "the settings and keys of the server"
	case ownersKey && copied.RecoveryKey != stackkitcommand.RecoveryKeyConfigured:
		missing = "the way in for the owner's recovery key"
	case !ownersKey && copied.RecoveryKey != "":
		missing = "the key of kombify"
	}
	for _, photos := range copied.Photos {
		if missing == "" && (photos.State != stackkitcommand.RemoteCopySucceeded || photos.Time.IsZero()) {
			missing = "the photos of " + photos.App
		}
	}
	return missing, nil
}

// tenantsWithHomes pages through the tenants that hold a stack.
func (s *Store) tenantsWithHomes(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := tenantcontext.Database(ctx, s.db).QueryContext(ctx,
		`SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list tenants for the remote copy: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tenants []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return nil, err
		}
		tenants = append(tenants, tenant)
	}
	return tenants, rows.Err()
}

var _ jobs.RemoteCopyLedger = (*Store)(nil)
