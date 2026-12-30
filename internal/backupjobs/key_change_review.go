package backupjobs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
)

var errInspectStores = errors.New("inspect the retiring stores outside the backup transaction")

// Even a change begun on a different revision must keep the personal
// download. Only a job about to retire a store needs this second look.
type keyChangeReview struct {
	change  *backupstore.KeyChange
	stores  *backupstore.KeyChangeInventory
	owner   string
	failure error
}

// hold returns true when the job has been accounted for without giving up
// any store. A failed inventory waits for the next planned copy. An immediate
// retry of the whole job would stop the applications all over again.
func (r *keyChangeReview) hold(ctx context.Context, tx *sql.Tx, tenant, stack string, change *backupstore.KeyChange, scope backupstore.KeyChangeScope, at, next time.Time) (bool, error) {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT b.owner_id FROM stack_backup_schedules b
 JOIN stacks s ON s.id=b.stack_id AND s.tenant_id=b.tenant_id AND s.owner_subject_id=b.owner_id
 WHERE b.tenant_id=$1 AND b.stack_id=$2 AND b.node_ref='' AND b.copy_state=$3 AND s.deleted_at IS NULL`, tenant, stack, copyIncluded).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	reason := "copy_changed"
	if owner != "" && change.Kept {
		stores, err := backupstore.ReadKeyChangeInventory(ctx, tx, tenant, stack, scope)
		switch {
		case errors.Is(err, backupstore.ErrArchiveWriting):
			reason = "home_assistant_upload"
		case errors.Is(err, backupstore.ErrChangingStore):
		case err != nil:
			return true, err
		case r.stores == nil:
			r.change, r.stores, r.owner = change, stores, owner
			return true, errInspectStores
		case r.owner != owner || !change.SameStore(r.change) || !r.stores.Same(stores):
		case errors.Is(r.failure, backupstore.ErrRetainedCopy):
			reason = "protected_home_assistant_copy"
		case r.failure != nil:
			reason = "copy_not_readable"
		default:
			return false, nil
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET copy_running_since=NULL, copy_failed_at=$3,copy_error=$4,next_due_at=$5
 WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=''`, tenant, stack, at, reason, next)
	return true, err
}
