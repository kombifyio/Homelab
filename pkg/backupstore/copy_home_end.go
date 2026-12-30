package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A personal download period belongs to one owner and one period of custody.
// Include the ordinary backup deadline. A different retirement, even of the
// same bucket, must not inherit a later Home Assistant deadline.
// The arguments here are fixed column expressions, never request data.
func homeBinding(tenant, stack, node, owner, bucket, endpoint, access, deadline string) string {
	return fmt.Sprintf(`encode(sha256(convert_to(jsonb_build_array(
     %s, %s, %s, %s, %s, %s, %s,
     extract(epoch from %s))::text, 'UTF8')), 'hex')`, tenant, stack, node, owner, bucket, endpoint, access, deadline)
}

func activeHomeBinding(owner, deadline string) string {
	return homeBinding("tenant_id", "stack_id", "node_ref", owner, "bucket", "endpoint", "token_id", deadline)
}
func formerHomeBinding(owner, deadline string) string {
	return homeBinding("tenant_id", "stack_id", "node_ref", owner, "store_bucket", "store_endpoint", "store_token_id", deadline)
}

// ClearHomeEnd goes with a new custody, a different end or account erasure.
// No old personal notice transfers to the new store or owner.
const ClearHomeEnd = `copies_home_binding = '', copies_home_job = '', copies_home_ended_at = NULL,
 copies_home_notice = '', copies_home_warned_at = NULL`

// HomeEnd is the durable destroy job's evidence at final reconciliation.
// A missing or late warning leaves the full download period intact but
// provides no proof of advance notice. The database supplies the end time.
type HomeEnd struct {
	OwnerID, JobID string
	Notice         string
	WarnedAt       time.Time
}

// LockHomeEndTx waits for in-flight store transitions before the archive
// takes the end timestamp. The home row is already locked. Take current
// stores before former stores, just as a retirement does.
func LockHomeEndTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	for _, q := range []string{
		`SELECT 1 FROM stack_backup_stores WHERE tenant_id=$1 AND stack_id=$2 ORDER BY node_ref FOR UPDATE`,
		`SELECT 1 FROM stack_home_restores WHERE tenant_id=$1 AND stack_id=$2 ORDER BY id FOR UPDATE`,
	} {
		if _, err := tx.ExecContext(ctx, q, tenantID, stackID); err != nil {
			return err
		}
	}
	return nil
}

// ConfirmHomeEndTx must run in the same transaction that archives the home,
// after provider teardown. Other archive paths (including resets) never call
// this. There is deliberately no authorization to purge here.
func ConfirmHomeEndTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string, end HomeEnd, endedAt time.Time) error {
	if strings.TrimSpace(end.OwnerID) == "" || strings.TrimSpace(end.JobID) == "" || endedAt.IsZero() {
		return errors.New("home end requires the owner, destroy job and confirmed end")
	}
	var warnedAt sql.NullTime
	// PostgreSQL persists timestamps at microsecond precision. Rounding an
	// acknowledgement down to a different instant must not make it early.
	if end.Notice != "" && !end.WarnedAt.IsZero() && end.WarnedAt.UTC().Before(endedAt) {
		warnedAt = sql.NullTime{Time: end.WarnedAt.UTC(), Valid: true}
	} else {
		end.Notice = ""
	}
	const record = `SET copies_home_ended_at = $3, copies_home_job = $4, copies_home_notice = $5, copies_home_warned_at = $6
     WHERE tenant_id = $1 AND stack_id = $2 AND copies_home_binding <> '' AND copies_home_ended_at IS NULL
       AND copies_erasure_request = '' AND `
	for _, query := range []string{
		`UPDATE stack_backup_stores ` + record + `wiped_at IS NULL AND token_revoked_at IS NOT NULL AND wipe_after IS NOT NULL AND copies_home_binding = ` + activeHomeBinding("$7::text", "wipe_after"),
		`UPDATE stack_home_restores ` + record + `store_wiped_at IS NULL AND store_given_up AND store_token_revoked_at IS NOT NULL AND store_wipe_after IS NOT NULL AND copies_home_binding = ` + formerHomeBinding("$7::text", "store_wipe_after"),
	} {
		if _, err := tx.ExecContext(ctx, query, tenantID, stackID, endedAt.UTC(), end.JobID, end.Notice, warnedAt, end.OwnerID); err != nil {
			return err
		}
	}
	return nil
}
