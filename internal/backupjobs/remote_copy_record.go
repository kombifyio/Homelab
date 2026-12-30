package backupjobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// RecordRemoteCopy implements jobs.RemoteCopyLedger. It also sets when the next
// job comes: soon while a copy is being written, after a pause of copyPauses
// when one failed, and otherwise in the rhythm of the plan.
func (s *Store) RecordRemoteCopy(ctx context.Context, tenantID, stackID, nodeRef string, result jobs.RemoteCopyResult) error {
	at := result.At.UTC()
	hour, minute := copySlot(stackID, nodeRef)
	nextNight := nightly(hour, minute).NextDue(at)
	var review keyChangeReview
	record := func(tx *sql.Tx) error {
		if review.stores != nil {
			// A second pass takes the same locks as an Owner's change.
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM stacks WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenantID, stackID); err != nil {
				return err
			}
		}
		due, ok, err := readCopyDue(ctx, tx, tenantID, stackID, nodeRef, result.JobID, at)
		if err != nil || !ok {
			return err
		}
		if review.stores != nil {
			if err := backupstore.LockHomeEndTx(ctx, tx, tenantID, stackID); err != nil {
				return err
			}
		}
		if result.Copy == nil {
			reason, failed, next := result.Failure, true, nextNight
			switch {
			case result.WaitingForRelease:
				reason, failed = copyErrorWaitingForRelease, false
			case result.WaitingForHome:
				reason, failed = copyErrorWaitingForHome, false
				if retry := at.Add(unreachableRetry); retry.Before(nextNight) {
					next = retry
				}
			case result.NothingToCopy:
				reason, failed = "", false
			case result.NeverStarted:
				reason = copyErrorServerUnreachable
				before, err := neverStartedCopies(ctx, tx, tenantID, stackID, nodeRef, result.JobID, nextNight)
				if err != nil {
					return err
				}
				next = nextTry(at, nextNight, before+1)
			default:
				if result.ServerUnreachable {
					reason = copyErrorServerUnreachable
				}
				before, err := failedCopies(ctx, tx, tenantID, stackID, nodeRef, result.JobID, nextNight)
				if err != nil {
					return err
				}
				next = nextTry(at, nextNight, before+1)
			}
			if nodeRef == "" && (result.OtherKey || result.OtherServer) {
				if replaced, err := newStoreForServer(ctx, tx, tenantID, stackID, result, at, next, &review); err != nil || replaced {
					return err
				}
			}
			if len(reason) > maximumCopyError {
				reason = strings.ToValidUTF8(reason[:maximumCopyError], "")
			}
			_, err := tx.ExecContext(ctx, `
				UPDATE stack_backup_schedules SET
					copy_running_since = CASE WHEN $7 THEN copy_running_since END,
					copy_failed_at = CASE WHEN $7 AND copy_running_since IS NOT NULL THEN copy_failed_at WHEN $4 THEN $8::timestamptz END,
					copy_error = $5, next_due_at = $6
				WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $9 AND copy_job_id = $3
			`, tenantID, stackID, result.JobID, failed, reason, due.at(next), result.ServerUnreachable, at, nodeRef)
			return err
		}

		if nodeRef == "" {
			if settled, err := settleKeyChange(ctx, tx, tenantID, stackID, result.JobID, result.Copy, at, due.at(nextNight), &review); err != nil || settled {
				return err
			}
		}
		if err := startWaitingCopies(ctx, tx, tenantID, stackID, nodeRef, at); err != nil {
			return err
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
			return err
		}
		if !since.Valid {
			if !due.claimed {
				return nil
			}
			_, err = tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET next_due_at = $4 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`,
				tenantID, stackID, nodeRef, due.regular)
			return err
		}
		return lookAgain(ctx, tx, tenantID, stackID, nodeRef, at, since.Time)
	}
	if err := s.withTenant(ctx, tenantID, record); !errors.Is(err, errInspectStores) {
		return err
	}
	// The first transaction has rolled back. Leave room in the job's 15s
	// ledger budget for the locked comparison and the result, even on timeout.
	inspect, cancel := context.WithTimeout(ctx, 10*time.Second)
	review.failure = review.stores.Inspect(inspect, s.checkKeyChange)
	cancel()
	return s.withTenant(ctx, tenantID, record)
}

// startWaitingCopies lets the other server of a home copy now when it only
// waited for this one: this server answered about its own copy, so it has its
// store. Without it the Cloud server of a new Modern Homelab, whose slot can lie
// before that of its home server, has no copy for another night. A server whose
// next try is already on its way keeps that one, so it never backs up twice.
func startWaitingCopies(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules c SET next_due_at = $4
		WHERE c.tenant_id = $1 AND c.stack_id = $2 AND c.node_ref <> $3 AND c.enabled AND c.copy_error = $5 AND c.next_due_at > $4
			AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id = c.tenant_id AND j.stack_id = c.stack_id AND j.type = $6
				AND j.state NOT IN ('completed', 'failed', 'cancelled') AND COALESCE(j.payload_json->>'node_ref', '') = c.node_ref)`,
		tenantID, stackID, nodeRef, at, copyErrorWaitingForHome, string(jobs.JobTypeBackup))
	return err
}

// lookAgain sets when to ask for a copy that is still being written.
func lookAgain(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef string, at, since time.Time) error {
	wait := min(max(at.Sub(since)/4, runningCheckMin), runningCheckMax)
	_, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET next_due_at = $4 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND enabled`,
		tenantID, stackID, nodeRef, at.Add(wait))
	return err
}

// newStoreForServer has the next try go into a new, empty store when the server
// can never write into the present one again. A job another one took over from
// decides nothing.
func newStoreForServer(ctx context.Context, tx *sql.Tx, tenantID, stackID string, result jobs.RemoteCopyResult, at, next time.Time, review *keyChangeReview) (bool, error) {
	var currentJob string
	if err := tx.QueryRowContext(ctx, `SELECT copy_job_id FROM stack_backup_schedules WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`,
		tenantID, stackID).Scan(&currentJob); err != nil {
		return false, err
	}
	if currentJob != result.JobID {
		return false, nil
	}
	if result.OtherKey && !result.OtherServer {
		change, err := backupstore.PendingKeyChange(ctx, tx, tenantID, stackID, "")
		if err != nil {
			return false, err
		}
		if change != nil {
			if held, err := review.hold(ctx, tx, tenantID, stackID, change, backupstore.KeyChangeScope{}, at, next); held || err != nil {
				return held, err
			}
		} else if review.stores != nil {
			return true, nil
		}
	}
	return backupstore.NewStoreForServer(ctx, tx, tenantID, stackID, uuid.NewString(), result.OtherServer, at.Add(EarlierStoreKept), next)
}

// settleKeyChange judges the first copies under a new key. Until one of them is
// complete, the row keeps telling of the copies under the former key, because
// the home comes back from those; settled is true then, and next is when an
// incomplete one is followed by another. With the first complete one the new key
// counts, and the caller records that copy. Only the home of one server changes
// its key (backupstore.KeyChange), so its row has no node.
func settleKeyChange(ctx context.Context, tx *sql.Tx, tenantID, stackID, jobID string, copied *stackkitcommand.RemoteCopy, at, next time.Time, review *keyChangeReview) (settled bool, err error) {
	var currentJob string
	var ownerKeepsKey bool
	var running sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT copy_job_id, owner_keeps_key, copy_running_since FROM stack_backup_schedules
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`, tenantID, stackID).Scan(&currentJob, &ownerKeepsKey, &running); err != nil {
		return false, err
	}
	change, err := backupstore.PendingKeyChange(ctx, tx, tenantID, stackID, "")
	if err != nil || change == nil {
		return review.stores != nil, err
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
			next_due_at = $5 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
			tenantID, stackID, at, "the copy under the new key is not complete: "+missing, next)
		return true, err
	}
	scope := backupstore.KeyChangeScope{Finish: true, OwnerTakesKey: !ownerKeepsKey}
	if held, err := review.hold(ctx, tx, tenantID, stackID, change, scope, at, next); held || err != nil {
		return held, err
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

var _ jobs.RemoteCopyLedger = (*Store)(nil)
