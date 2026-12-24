// Package backupjobs gives every home the remote copy its owner's plan
// promises: it reads the terms of the plan, keeps one schedule per home and
// drives due copies through the job queue.
//
// The local backup is not part of this. It belongs to every home, and its
// schedule stays with StackKits on the server.
package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// Cadence is the closed schedule vocabulary, mirroring #BackupScheduleV1.
type Cadence string

const (
	CadenceHourly Cadence = "hourly"
	CadenceDaily  Cadence = "daily"
	CadenceWeekly Cadence = "weekly"
)

var weekdayIndex = map[string]time.Weekday{
	"sunday": time.Sunday, "monday": time.Monday, "tuesday": time.Tuesday,
	"wednesday": time.Wednesday, "thursday": time.Thursday,
	"friday": time.Friday, "saturday": time.Saturday,
}

// Schedule is one home's rhythm of remote copies.
type Schedule struct {
	TenantID string
	StackID  string
	// NodeRef is the store's server within the stack: '' for its one server,
	// the kit node name (home-main, cloud-edge) beside it.
	NodeRef        string
	OwnerID        string
	StackName      string
	Cadence        Cadence
	HourUTC        int
	MinuteUTC      int
	WeekdayUTC     string
	IncludeContent bool
	Enabled        bool
}

func (s Schedule) normalize() (Schedule, error) {
	s.TenantID = strings.TrimSpace(s.TenantID)
	s.StackID = strings.TrimSpace(s.StackID)
	s.OwnerID = strings.TrimSpace(s.OwnerID)
	s.StackName = strings.TrimSpace(s.StackName)
	if s.TenantID == "" || s.StackID == "" {
		return Schedule{}, fmt.Errorf("backup schedule requires exact tenant and stack identity")
	}
	switch s.Cadence {
	case CadenceHourly, CadenceDaily, CadenceWeekly:
	default:
		return Schedule{}, fmt.Errorf("backup schedule cadence %q is not admissible", s.Cadence)
	}
	if s.HourUTC < 0 || s.HourUTC > 23 || s.MinuteUTC < 0 || s.MinuteUTC > 59 {
		return Schedule{}, fmt.Errorf("backup schedule time must be a valid UTC hour and minute")
	}
	if s.WeekdayUTC == "" {
		s.WeekdayUTC = "sunday"
	}
	s.WeekdayUTC = strings.ToLower(s.WeekdayUTC)
	if _, ok := weekdayIndex[s.WeekdayUTC]; !ok {
		return Schedule{}, fmt.Errorf("backup schedule weekday %q is not admissible", s.WeekdayUTC)
	}
	return s, nil
}

// NextDue returns the first firing strictly after after. Jitter is not applied
// here: the schedule is deterministic so a missed pass cannot silently shift a
// stack's slot, and spreading load is the scanner's batch size to solve.
func (s Schedule) NextDue(after time.Time) time.Time {
	after = after.UTC()
	switch s.Cadence {
	case CadenceHourly:
		candidate := time.Date(after.Year(), after.Month(), after.Day(), after.Hour(), s.MinuteUTC, 0, 0, time.UTC)
		for !candidate.After(after) {
			candidate = candidate.Add(time.Hour)
		}
		return candidate
	case CadenceWeekly:
		candidate := time.Date(after.Year(), after.Month(), after.Day(), s.HourUTC, s.MinuteUTC, 0, 0, time.UTC)
		target := weekdayIndex[s.WeekdayUTC]
		for candidate.Weekday() != target || !candidate.After(after) {
			candidate = candidate.AddDate(0, 0, 1)
			candidate = time.Date(candidate.Year(), candidate.Month(), candidate.Day(), s.HourUTC, s.MinuteUTC, 0, 0, time.UTC)
		}
		return candidate
	default:
		candidate := time.Date(after.Year(), after.Month(), after.Day(), s.HourUTC, s.MinuteUTC, 0, 0, time.UTC)
		for !candidate.After(after) {
			candidate = candidate.AddDate(0, 0, 1)
		}
		return candidate
	}
}

// Due names one stack the scanner should back up now.
type Due struct {
	TenantID string
	StackID  string
	NodeRef  string
	// TargetID is the enumeration target this due row was paged by, unsplit
	// (stack_id, or stack_id/node_ref beside it): the scanner's cursor.
	TargetID       string
	OwnerID        string
	StackName      string
	IncludeContent bool
}

// ErrSlotClaimed reports a schedule slot that is no longer this worker's to
// run: another worker advanced it, holds its row, it was disabled, or the home
// is being worked on and the slot stays due.
var ErrSlotClaimed = errors.New("backupjobs: schedule slot is not free")

// Store persists and reads the projection.
type Store struct{ db *sql.DB }

const dispatchAdmissionTimeout = time.Minute

// DispatchDue performs external admission between two short tenant scopes.
// The first read takes no lock. Only a worker that can still claim the same
// slot for the same owner and content policy may act on its decision.
// Unlike MarkRan it moves the slot to the next regular time, so a copy whose job
// is lost with its process is followed only then.
func (s *Store) DispatchDue(ctx context.Context, due Due, now time.Time, admission jobs.BackupAdmission,
	reserve func(context.Context, *sql.Tx, jobs.BackupPayload, time.Time) error,
	onDenied func(Due, jobs.BackupAdmissionDecision)) error {
	if reserve == nil || admission == nil {
		return fmt.Errorf("atomic backup dispatch requires admission and durable job reservation")
	}
	var slot time.Time
	var canonical bool
	err := s.withTenant(ctx, due.TenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT s.owner_id, s.include_content, s.next_due_at,
			EXISTS (SELECT 1 FROM stacks WHERE tenant_id=s.tenant_id AND id=s.stack_id
			        AND deleted_at IS NULL AND owner_subject_id=s.owner_id)
			FROM stack_backup_schedules s
			WHERE s.tenant_id=$1 AND s.stack_id=$2 AND s.node_ref=$3 AND s.enabled AND s.next_due_at <= $4`,
			due.TenantID, due.StackID, due.NodeRef, now.UTC()).Scan(&due.OwnerID, &due.IncludeContent, &slot, &canonical)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !canonical || due.OwnerID == "" {
		return fmt.Errorf("backup schedule has no current canonical stack owner")
	}

	admissionCtx, cancel := context.WithTimeout(ctx, dispatchAdmissionTimeout)
	decision, err := jobs.AdmitBackup(admissionCtx, admission, jobs.BackupAdmissionRequest{
		TenantID: due.TenantID, StackID: due.StackID, NodeRef: due.NodeRef, UserID: due.OwnerID, IncludeContent: due.IncludeContent,
	})
	if err == nil {
		err = admissionCtx.Err()
	}
	cancel()
	if err != nil {
		return err
	}

	tx, err := tenantcontext.Begin(ctx, s.db, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, due.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current Schedule
	err = tx.QueryRowContext(ctx, `SELECT stack_name, cadence, hour_utc, minute_utc, weekday_utc
		FROM stack_backup_schedules WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3 AND enabled
		AND next_due_at <= $4 AND next_due_at=$5 AND owner_id=$6 AND include_content=$7
		FOR UPDATE SKIP LOCKED`, due.TenantID, due.StackID, due.NodeRef, now.UTC(), slot, due.OwnerID, due.IncludeContent).
		Scan(&due.StackName, &current.Cadence, &current.HourUTC, &current.MinuteUTC, &current.WeekdayUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// The worker has SELECT-only access to stacks. Recheck the live owner
	// after locking the schedule. Reservation failure rolls back this advance.
	err = tx.QueryRowContext(ctx, `UPDATE stack_backup_schedules s
		SET last_run_at=CASE WHEN $6='' THEN $4::timestamptz ELSE s.last_run_at END,
		    remote_copy_denied_at=CASE WHEN $6='' THEN NULL ELSE $4::timestamptz END,
		    remote_copy_denied_reason=NULLIF($6,''), next_due_at=$5, updated_at=now()
		WHERE s.tenant_id=$1 AND s.stack_id=$2 AND s.node_ref=$3 AND EXISTS (
			SELECT 1 FROM stacks WHERE tenant_id=s.tenant_id AND id=s.stack_id
			AND deleted_at IS NULL AND owner_subject_id=s.owner_id)
		RETURNING s.owner_id`, due.TenantID, due.StackID, due.NodeRef, now.UTC(), current.NextDue(now), denialReason(decision)).Scan(&due.OwnerID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("backup schedule has no current canonical stack owner")
	}
	if err != nil {
		return err
	}
	if !decision.Denied {
		err = reserve(ctx, tx, jobs.BackupPayload{TenantID: due.TenantID, StackID: due.StackID, NodeRef: due.NodeRef, OwnerID: due.OwnerID, StackName: due.StackName,
			IncludeContent: due.IncludeContent}, slot)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if decision.Denied && onDenied != nil {
		onDenied(due, decision)
	}
	return nil
}

func NewStore(db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("backup schedule store requires a database handle")
	}
	return &Store{db: db}, nil
}

// ListDue reads due stacks across tenants through the SECURITY DEFINER
// function. The scanner is control-plane and tenant RLS correctly hides other
// tenants from a tenant-scoped connection, so the listing is delegated rather
// than the connection being granted BYPASSRLS.
func (s *Store) ListDue(ctx context.Context, now time.Time, afterTenant, afterTarget string, limit int) ([]Due, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id, stack_id, owner_id, stack_name, include_content
		FROM techstack_list_due_backup_schedules($1, $2, $3, $4)
	`, now.UTC(), strings.TrimSpace(afterTenant), strings.TrimSpace(afterTarget), limit)
	if err != nil {
		return nil, fmt.Errorf("list due backup schedules: %w", err)
	}
	defer rows.Close()
	due := make([]Due, 0, limit)
	for rows.Next() {
		var item Due
		if err := rows.Scan(&item.TenantID, &item.TargetID, &item.OwnerID, &item.StackName, &item.IncludeContent); err != nil {
			return nil, fmt.Errorf("scan due backup schedule: %w", err)
		}
		// The enumeration target is stack_id or stack_id/node_ref (migration
		// 254): split it back into the stack and its server's node.
		item.StackID, item.NodeRef = backupstore.SplitStackTarget(item.TargetID)
		due = append(due, item)
	}
	return due, rows.Err()
}

// denialReason is empty for an admitted decision.
func denialReason(decision jobs.BackupAdmissionDecision) string {
	if !decision.Denied {
		return ""
	}
	if reason, ok := decision.Details["reason_code"].(string); ok && reason != "" {
		return reason
	}
	return "denied"
}

// RecordAdmission records what the claimed slot came to. Only an admitted slot
// counts as a run; a denied one records that no remote copy was made, and the
// home is asked again in the next night. A home whose plan has no copy, or that
// was deleted, leaves the schedule; the reconciler puts it back once its plan
// includes the copy.
func (s *Store) RecordAdmission(ctx context.Context, tenantID, stackID, nodeRef string, now time.Time, decision jobs.BackupAdmissionDecision) error {
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	hour, minute := copySlot(stackID, nodeRef)
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE stack_backup_schedules
			SET next_due_at = CASE WHEN $5 = '' THEN next_due_at ELSE GREATEST(next_due_at, $7) END,
			    last_run_at = CASE WHEN $5 = '' THEN $4::timestamptz ELSE last_run_at END,
			    remote_copy_denied_at = CASE WHEN $5 = '' THEN NULL ELSE $4::timestamptz END,
			    remote_copy_denied_reason = NULLIF($5, ''), enabled = enabled AND $5 <> $6, updated_at = now()
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
		`, tenantID, stackID, nodeRef, now.UTC(), denialReason(decision), denialNotIncluded, nightly(hour, minute).NextDue(now))
		return err
	})
}

// MarkRan claims a stack's current slot and advances it. It runs before the
// backup is admitted or denied: a stack whose slot is never advanced is
// re-selected on every pass, which turns one denied tenant into an unbounded
// retry loop against the entitlement chain.
//
// The claim is conditional: only an enabled row that is still due at now and
// not locked by another worker advances. A slot another replica claimed (or
// is claiming) returns ErrSlotClaimed, so its backup is enqueued once. So does
// a home with a copy, a restore, an update or another change on it; the next
// pass asks again.
//
// The slot moves only by a pause of copyPauses: a copy whose job is lost is
// tried again then. RecordRemoteCopy sets the real time.
func (s *Store) MarkRan(ctx context.Context, tenantID, stackID, nodeRef string, now time.Time) error {
	tenantID, stackID, nodeRef = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(nodeRef)
	if tenantID == "" || stackID == "" {
		return fmt.Errorf("advancing a backup schedule requires exact tenant and stack identity")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var free bool
		err := tx.QueryRowContext(ctx, `
			SELECT true
			FROM stack_backup_schedules
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND enabled AND next_due_at <= $4
			FOR UPDATE SKIP LOCKED
		`, tenantID, stackID, nodeRef, now.UTC()).Scan(&free)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSlotClaimed
		}
		if err != nil {
			return err
		}
		if busy, err := controlplane.StackBusyTx(ctx, tx, tenantID, stackID); err != nil {
			return err
		} else if busy {
			return ErrSlotClaimed
		}
		hour, minute := copySlot(stackID, nodeRef)
		nextNight := nightly(hour, minute).NextDue(now)
		failed, err := failedCopies(ctx, tx, tenantID, stackID, nodeRef, "", nextNight)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE stack_backup_schedules
			SET next_due_at = $4, updated_at = now()
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
		`, tenantID, stackID, nodeRef, nextTry(now.UTC(), nextNight, failed+1))
		return err
	})
}

func (s *Store) withTenant(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	tx, err := tenantcontext.Database(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// Get reads only the exact tenant's current backup policy projection.
func (s *Store) Get(ctx context.Context, tenantID, stackID, nodeRef string) (Schedule, error) {
	var result Schedule
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(stackID) == "" {
		return result, fmt.Errorf("backup schedule identity is required")
	}
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT tenant_id, stack_id, node_ref, owner_id, include_content, enabled FROM stack_backup_schedules WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3`, tenantID, stackID, strings.TrimSpace(nodeRef)).Scan(&result.TenantID, &result.StackID, &result.NodeRef, &result.OwnerID, &result.IncludeContent, &result.Enabled)
	})
	return result, err
}
