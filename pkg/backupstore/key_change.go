package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The key of a home's copies changes hands with a store of its own: a key that
// kombify held once opens every copy written under it, so the Owner's key starts
// in an empty store, and so does kombify's when the Owner gives it back.
//
// Until a complete copy lies in the new store, the former one keeps the copies
// the home comes back from. It waits as a row of stack_home_restores without a
// server: `restored_at` is empty while the change runs and names the moment the
// new store took over. stack_backup_schedules.owner_keeps_key and the facts
// about the copies are those of the usable store the whole time.
//
// The functions here run in the caller's transaction, which holds the lock on
// the home's row in stack_backup_schedules and has checked that the change is
// allowed. Only a home with one server can ask for it, so every row here has the
// empty node (migration 254).

// keyChangeRow selects the rows of stack_home_restores that are a change of the
// key and no restore.
const keyChangeRow = `r.old_server_id = ''`

// KeyChange is a change of the key that is not finished, with the former store.
type KeyChange struct {
	ID, IdempotencyKey, Bucket, Endpoint, TokenID string
	TokenRevoked                                  bool
	Since                                         time.Time
	// Kept is false once the former store is emptied or about to be: the plan
	// or the home ended meanwhile.
	Kept     bool
	storeRef string
	// What the home would come back from while the change runs. The schedule row
	// says the same, but a replica of an older version may write there.
	CopyAt, RecordAt time.Time
	Bytes            sql.NullInt64
	Photos           []byte
}

var (
	// ErrFirstCopyPending: the present store has no complete copy yet, so its key
	// cannot change hands.
	ErrFirstCopyPending = errors.New("the home has no complete copy in its present store yet")
	// ErrStoreUnproven: a store of the home would end without a proven successor.
	ErrStoreUnproven = errors.New("no complete copy is proven in the present store of the home")
)

// StoreProof is a complete copy the server reported from the store in Bucket
// after it opened that store with its key.
type StoreProof struct {
	Bucket               string
	CopyAt, HomeRecordAt time.Time
}

// presentStoreComplete is true when the home of the row r can come back without
// r's own store: from its present one, or from the one a running change keeps.
const presentStoreComplete = `EXISTS (SELECT 1 FROM stack_backup_stores o
		JOIN stack_backup_schedules b ON b.tenant_id = o.tenant_id AND b.stack_id = o.stack_id AND b.node_ref = o.node_ref
		LEFT JOIN stack_home_restores p ON p.tenant_id = o.tenant_id AND p.stack_id = o.stack_id AND p.node_ref = o.node_ref
			AND p.old_server_id = '' AND p.restored_at IS NULL
		WHERE o.tenant_id = r.tenant_id AND o.stack_id = r.stack_id AND o.node_ref = r.node_ref
			AND b.last_copy_at IS NOT NULL AND b.home_record_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(b.copy_photos) photo WHERE COALESCE(photo ->> 'time', '') IN ('', '0001-01-01T00:00:00Z'))
			AND CASE WHEN p.id IS NULL THEN o.wiped_at IS NULL AND o.wipe_after IS NULL
				ELSE p.id <> r.id AND p.store_wiped_at IS NULL AND p.store_wipe_after IS NULL END)`

// storeStillNeeded is true for a former store r that is the only place the home
// can come back from.
const storeStillNeeded = `r.store_wiped_at IS NULL AND NOT r.store_given_up
	AND EXISTS (SELECT 1 FROM stacks s WHERE s.tenant_id = r.tenant_id AND s.id = r.stack_id AND s.deleted_at IS NULL)
	AND NOT ` + presentStoreComplete

// Giving up a store closes the way back even when there is time left
// for a personal download. Recheck at the write, after any lock wait.
const formerStoreKept = `r.store_wiped_at IS NULL AND NOT r.store_given_up
	AND r.copies_home_binding = '' AND r.copies_erasure_request = ''
	AND (r.store_wipe_after IS NULL OR r.store_wipe_after > clock_timestamp() + interval '5 minutes')`

// SameStore binds a delayed decision to the exact former generation.
func (c *KeyChange) SameStore(other *KeyChange) bool {
	return c != nil && other != nil && c.ID == other.ID && c.storeRef == other.storeRef &&
		c.Bucket == other.Bucket && c.Endpoint == other.Endpoint && c.TokenID == other.TokenID
}

// PendingKeyChange returns the unfinished change of a home's store, or nil.
func PendingKeyChange(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef string) (*KeyChange, error) {
	change := &KeyChange{}
	err := tx.QueryRowContext(ctx, `
		SELECT r.id, r.idempotency_key, r.store_ref, r.store_bucket, r.store_endpoint, r.store_token_id, r.store_token_revoked_at IS NOT NULL, r.created_at,
			r.copy_at, r.home_record_at, r.copy_bytes, r.copy_photos,
			`+formerStoreKept+`
		FROM stack_home_restores r WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = $3 AND `+keyChangeRow+` AND r.restored_at IS NULL
	`, tenantID, stackID, nodeRef).Scan(&change.ID, &change.IdempotencyKey, &change.storeRef, &change.Bucket, &change.Endpoint, &change.TokenID,
		&change.TokenRevoked, &change.Since, &change.CopyAt, &change.RecordAt, &change.Bytes, &change.Photos, &change.Kept)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the change of the key: %w", err)
	}
	return change, nil
}

// NextStoreGeneration counts past every store the home had, also one that a
// cancelled change left behind.
func NextStoreGeneration(ctx context.Context, tx *sql.Tx, tenantID, stackID string) (int, error) {
	var next int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 + GREATEST(
			COALESCE((SELECT generation FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''), 0),
			COALESCE((SELECT max(COALESCE(substring(store_ref FROM '-r([0-9]{1,6})$'), '0')::integer) FROM stack_home_restores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''), 0))
	`, tenantID, stackID).Scan(&next)
	if err != nil {
		return 0, fmt.Errorf("count the stores of the home: %w", err)
	}
	return next, nil
}

// BeginKeyChange gives the home a new, empty store under the other key. id and
// idempotencyKey name the change, nextCopy is when its first copy is due at the
// latest. The present store has to hold a complete copy, because the home comes
// back from it until the new one does. Only a home without any store changes at
// once.
func BeginKeyChange(ctx context.Context, tx *sql.Tx, tenantID, stackID, id, idempotencyKey string, nextCopy time.Time) error {
	var inUse, complete, ownerKey bool
	err := tx.QueryRowContext(ctx, `
		SELECT o.wiped_at IS NULL, o.wipe_after IS NULL AND b.last_copy_at IS NOT NULL AND b.home_record_at IS NOT NULL, b.owner_keeps_key
		FROM stack_backup_stores o JOIN stack_backup_schedules b ON b.tenant_id = o.tenant_id AND b.stack_id = o.stack_id AND b.node_ref = o.node_ref
		WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = '' FOR UPDATE OF o
	`, tenantID, stackID).Scan(&inUse, &complete, &ownerKey)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && !inUse:
		// FinishKeyChange refuses while a former store still keeps the copies.
		if err = FinishKeyChange(ctx, tx, tenantID, stackID, nil); errors.Is(err, ErrStoreUnproven) {
			err = ErrFirstCopyPending
		}
		if err != nil {
			return err
		}
		return restartCopies(ctx, tx, tenantID, stackID, nextCopy)
	case err != nil:
		return fmt.Errorf("read the store of the home: %w", err)
	case !complete:
		return ErrFirstCopyPending
	}
	if err := keepPresentStore(ctx, tx, tenantID, stackID, id, idempotencyKey, ownerKey, false, sql.NullTime{}); err != nil {
		return err
	}
	return replaceStore(ctx, tx, tenantID, stackID, nextCopy)
}

// keepPresentStore writes the present store of the home as a former one: open
// for a change that starts, or taken over already with the date it is kept to.
func keepPresentStore(ctx context.Context, tx *sql.Tx, tenantID, stackID, id, idempotencyKey string, ownerKey, takenOver bool, keptTo sql.NullTime) error {
	var generation int
	if err := tx.QueryRowContext(ctx, `SELECT generation FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		tenantID, stackID).Scan(&generation); err != nil {
		return fmt.Errorf("read the store of the home: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO stack_home_restores (id, tenant_id, stack_id, node_ref, state, idempotency_key, old_lease_id, old_server_id, copy_at, home_record_at,
			copy_bytes, copy_photos, store_copied, store_owner_key, restored_at, store_wipe_after,
			store_ref, store_bucket, store_endpoint, store_password_enc, store_token_id, store_token_revoked_at)
		SELECT $3, b.tenant_id, b.stack_id, b.node_ref, 'restored', $4, '', '', COALESCE(b.last_copy_at, now()), COALESCE(b.home_record_at, b.last_copy_at, now()),
			b.last_copy_bytes, b.copy_photos, b.last_copy_at IS NOT NULL AND b.home_record_at IS NOT NULL, $6, CASE WHEN $7 THEN now() END, $8,
			$5, o.bucket, o.endpoint, o.kopia_repo_password_enc, o.token_id, o.token_revoked_at
		FROM stack_backup_schedules b JOIN stack_backup_stores o ON o.tenant_id = b.tenant_id AND o.stack_id = b.stack_id AND o.node_ref = b.node_ref
		WHERE b.tenant_id = $1 AND b.stack_id = $2 AND b.node_ref = ''
	`, tenantID, stackID, id, idempotencyKey, StoreRef(stackID, generation), ownerKey, takenOver, keptTo); err != nil {
		return fmt.Errorf("keep the former store of the home: %w", err)
	}
	return nil
}

// replaceStore has the next delivery make a new, empty store. The server stays
// the same, so its pinned recipient does too.
func replaceStore(ctx context.Context, tx *sql.Tx, tenantID, stackID string, nextCopy time.Time) error {
	next, err := NextStoreGeneration(ctx, tx, tenantID, stackID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE stack_backup_stores SET generation = $3, wiped_at = now(), token_revoked_at = now(), wipe_after = NULL, `+ClearCopyRelease+`,
			custody_attestation_evidence = NULL, attested_at = NULL,
			node_backup_target_ref = NULL, node_custody_attestation_ref = NULL, node_binding_recorded_at = NULL
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''
	`, tenantID, stackID, next); err != nil {
		return fmt.Errorf("give the home a new store: %w", err)
	}
	return restartCopies(ctx, tx, tenantID, stackID, nextCopy)
}

// NewStoreForServer gives a home a new, empty store because its server cannot
// open the present one under the Owner's key: its own key for it is gone, or the
// store was set up with another one. The store of before stays as it is. The
// Owner opens it with the recovery key until keptTo, and longer while the new one
// holds no complete copy. While the key changes hands, the new store never became
// the one the home comes back from, so it goes and the former one stays.
// newServer: another machine answers in the place of the server; it is enrolled
// anew. A change cannot complete with a machine that knows nothing of the home,
// so nothing happens then (false).
func NewStoreForServer(ctx context.Context, tx *sql.Tx, tenantID, stackID, id string, newServer bool, keptTo, nextCopy time.Time) (bool, error) {
	change, err := PendingKeyChange(ctx, tx, tenantID, stackID, "")
	if err != nil {
		return false, err
	}
	var inUse, ownerKeepsKey bool
	if err := tx.QueryRowContext(ctx, `
		SELECT o.wiped_at IS NULL AND o.wipe_after IS NULL, b.owner_keeps_key
		FROM stack_backup_stores o JOIN stack_backup_schedules b ON b.tenant_id = o.tenant_id AND b.stack_id = o.stack_id AND b.node_ref = o.node_ref
		WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = '' FOR UPDATE OF o
	`, tenantID, stackID).Scan(&inUse, &ownerKeepsKey); err != nil {
		return false, fmt.Errorf("read the store of the home: %w", err)
	}
	if ownerKeepsKey == (change != nil) || change != nil && newServer || !inUse && !newServer {
		return false, nil
	}
	if inUse {
		if err := keepPresentStore(ctx, tx, tenantID, stackID, id, "server:"+id, change == nil, true, sql.NullTime{Time: keptTo.UTC(), Valid: true}); err != nil {
			return false, err
		}
		if change != nil {
			// Its facts are those of the former store; this one never had any.
			if _, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_given_up = true, store_copied = false, store_wipe_after = now()
				WHERE tenant_id = $1 AND id = $2`, tenantID, id); err != nil {
				return false, fmt.Errorf("give the unfinished store of the home up: %w", err)
			}
		} else {
			if err := endOwnerAccess(ctx, tx, tenantID, stackID); err != nil {
				return false, err
			}
			if err := forgetCopies(ctx, tx, tenantID, stackID); err != nil {
				return false, err
			}
		}
		if err := replaceStore(ctx, tx, tenantID, stackID, nextCopy); err != nil {
			return false, err
		}
	} else if err := restartCopies(ctx, tx, tenantID, stackID, nextCopy); err != nil {
		return false, err
	}
	if newServer {
		if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET
			recipient_owner_public_key = NULL, recipient_owner_key_id = NULL, recipient_fingerprint = NULL, recipient_generation = NULL,
			recipient_site_ref = NULL, recipient_node_ref = NULL, recipient_pinned_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID); err != nil {
			return false, fmt.Errorf("forget the recipient of the former server: %w", err)
		}
	}
	return true, nil
}

// forgetCopies clears what the schedule row says about the copies: they lie in a
// store that is not the present one any more.
func forgetCopies(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET first_copy_at = NULL, last_copy_at = NULL, last_copy_bytes = NULL,
		copy_photos = '[]'::jsonb, recovery_key = '', home_record_at = NULL WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID); err != nil {
		return fmt.Errorf("forget the copies of the former store: %w", err)
	}
	return nil
}

// restartCopies has the next job write into the store the home has now. A job
// that still runs belongs to the other one: its result no longer counts.
func restartCopies(ctx context.Context, tx *sql.Tx, tenantID, stackID string, nextCopy time.Time) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE stack_backup_schedules SET copy_job_id = '', copy_running_since = NULL, copy_failed_at = NULL, copy_error = '',
			next_due_at = LEAST(next_due_at, $3)
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''
	`, tenantID, stackID, nextCopy.UTC()); err != nil {
		return fmt.Errorf("start the copies of the new store: %w", err)
	}
	return nil
}

// CancelKeyChange puts the former store back in its place. The token its server
// had must be revoked at the provider already; the next delivery makes a new one
// for the same copies.
func CancelKeyChange(ctx context.Context, tx *sql.Tx, tenantID, stackID string, change *KeyChange, nextCopy time.Time) error {
	if !change.Kept || !change.TokenRevoked {
		return errors.New("the former store of the home cannot be put back")
	}
	var generation int
	var made, ownerKeepsKey bool
	if err := tx.QueryRowContext(ctx, `SELECT o.generation, o.wiped_at IS NULL, b.owner_keeps_key FROM stack_backup_stores o
		JOIN stack_backup_schedules b ON b.tenant_id = o.tenant_id AND b.stack_id = o.stack_id AND b.node_ref = o.node_ref
		WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = '' FOR UPDATE OF o`,
		tenantID, stackID).Scan(&generation, &made, &ownerKeepsKey); err != nil {
		return fmt.Errorf("read the store of the home: %w", err)
	}
	former := formerGeneration(change.storeRef, stackID)
	if StoreRef(stackID, former) != change.storeRef {
		return errors.New("the former store of the home has an unknown name")
	}
	statement := `
		WITH former AS (SELECT * FROM stack_home_restores r WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = '' AND r.id = $3
			AND r.store_ref = $5 AND r.store_token_id = $6 AND r.store_bucket = $7 AND r.store_endpoint = $8
			AND r.store_token_revoked_at IS NOT NULL AND r.state = 'restored' AND ` + keyChangeRow + ` AND r.restored_at IS NULL
			AND ` + formerStoreKept + ` FOR UPDATE),
		unused AS (SELECT * FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''),
		put_back AS (
			UPDATE stack_backup_stores o SET generation = $4, bucket = former.store_bucket, endpoint = former.store_endpoint,
				kopia_repo_password_enc = former.store_password_enc, token_id = former.store_token_id, token_revoked_at = former.store_token_revoked_at,
				wipe_after = NULL, ` + ClearCopyRelease + `, wiped_at = NULL, custody_attestation_evidence = NULL, attested_at = NULL,
				node_backup_target_ref = NULL, node_custody_attestation_ref = NULL, node_binding_recorded_at = NULL
			FROM former WHERE o.tenant_id = former.tenant_id AND o.stack_id = former.stack_id AND o.node_ref = former.node_ref
				AND o.copies_home_binding = '' AND o.copies_erasure_request = '' AND o.wipe_after IS NULL
				AND (o.copies_write_until IS NULL OR o.copies_write_until <= clock_timestamp())
			RETURNING o.tenant_id, o.stack_id, o.node_ref)
	`
	arguments := []any{tenantID, stackID, change.ID, former, change.storeRef, change.TokenID, change.Bucket, change.Endpoint}
	if made {
		// The unused store waits in the row instead and is emptied by the next sweep.
		statement += `UPDATE stack_home_restores r SET ` + ClearCopyRelease + `, store_ref = $9, store_bucket = unused.bucket, store_endpoint = unused.endpoint,
				store_password_enc = unused.kopia_repo_password_enc, store_token_id = unused.token_id, store_token_revoked_at = unused.token_revoked_at,
				store_wipe_after = now(), store_given_up = true, store_owner_key = NOT $10, store_copied = false, restored_at = now()
			FROM unused, put_back p WHERE r.tenant_id = p.tenant_id AND r.stack_id = p.stack_id AND r.node_ref = p.node_ref AND r.id = $3`
		arguments = append(arguments, StoreRef(stackID, generation), ownerKeepsKey)
	} else {
		statement += `DELETE FROM stack_home_restores r USING put_back p WHERE r.tenant_id = p.tenant_id AND r.stack_id = p.stack_id AND r.node_ref = p.node_ref AND r.id = $3`
	}
	if err := recordedStoreChange(tx.ExecContext(ctx, statement, arguments...)); err != nil {
		return fmt.Errorf("put the former store of the home back: %w", err)
	}
	// The row speaks of the store that is back, whatever was written meanwhile.
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET last_copy_at = $3, home_record_at = $4, last_copy_bytes = $5, copy_photos = $6::jsonb
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`, tenantID, stackID, change.CopyAt, change.RecordAt, change.Bytes, string(change.Photos)); err != nil {
		return fmt.Errorf("record the copies of the store that is back: %w", err)
	}
	return restartCopies(ctx, tx, tenantID, stackID, nextCopy)
}

func formerGeneration(storeRef, stackID string) int {
	number, found := strings.CutPrefix(storeRef, stackID+"-r")
	if !found {
		return 0
	}
	generation, err := strconv.Atoi(number)
	if err != nil {
		return 0
	}
	return generation
}

// FinishKeyChange ends a change, on one condition for every caller: proof is a
// complete copy in exactly the store the home has now, or no store of the home is
// left that has to keep a copy (they were given up or emptied). Otherwise nothing
// changes and the error is ErrStoreUnproven.
//
// The other key counts then, and the next sweep empties the former store. Once
// the Owner alone holds the key, no earlier store that kombify can open outlives
// it, also none of a lost server.
func FinishKeyChange(ctx context.Context, tx *sql.Tx, tenantID, stackID string, proof *StoreProof) error {
	var allowed bool
	var err error
	if proof == nil {
		err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM stack_backup_stores o WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = ''
				AND o.wiped_at IS NULL AND (o.wipe_after IS NULL OR o.wipe_after > now()))
			AND NOT EXISTS (SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = ''
				AND r.store_wiped_at IS NULL AND NOT r.store_given_up)`, tenantID, stackID).Scan(&allowed)
	} else if !proof.CopyAt.IsZero() && !proof.HomeRecordAt.IsZero() {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM stack_backup_stores o WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = ''
			AND o.wiped_at IS NULL AND o.wipe_after IS NULL AND o.bucket = $3)`, tenantID, stackID, proof.Bucket).Scan(&allowed)
	}
	if err != nil {
		return fmt.Errorf("check the stores of the home: %w", err)
	}
	if !allowed {
		return ErrStoreUnproven
	}
	var ownerKeepsKey bool
	if err := tx.QueryRowContext(ctx, `UPDATE stack_backup_schedules SET owner_keeps_key = NOT owner_keeps_key WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''
		RETURNING owner_keeps_key`, tenantID, stackID).Scan(&ownerKeepsKey); err != nil {
		return fmt.Errorf("record who holds the key of the copies: %w", err)
	}
	if !ownerKeepsKey {
		if err := endOwnerAccess(ctx, tx, tenantID, stackID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stack_home_restores r SET
			restored_at = CASE WHEN `+keyChangeRow+` THEN COALESCE(r.restored_at, now()) ELSE r.restored_at END,
			store_wipe_after = LEAST(r.store_wipe_after, now()), store_given_up = true
		WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = '' AND r.state = 'restored'
			AND (`+keyChangeRow+` AND r.restored_at IS NULL OR $3 AND NOT r.store_owner_key AND r.store_wiped_at IS NULL)`, tenantID, stackID, ownerKeepsKey); err != nil {
		return fmt.Errorf("end the former stores of the home: %w", err)
	}
	return nil
}

// MarkKeyChangeTokenRevoked records that the token of the former store is gone
// at the provider.
func MarkKeyChangeTokenRevoked(ctx context.Context, tx *sql.Tx, tenantID, stackID string, change *KeyChange) error {
	result, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_token_revoked_at = COALESCE(store_token_revoked_at, clock_timestamp())
		WHERE tenant_id = $1 AND id = $2 AND store_token_id = $3 AND old_server_id = '' AND restored_at IS NULL
			AND stack_id = $4 AND node_ref = '' AND store_ref = $5 AND store_bucket = $6 AND store_endpoint = $7`,
		tenantID, change.ID, change.TokenID, stackID, change.storeRef, change.Bucket, change.Endpoint)
	return recordedStoreChange(result, err)
}

// FormerStoresLeft reports a former store of the home's server that kombify
// can still open and that is not emptied yet.
func FormerStoresLeft(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef string) (bool, error) {
	var left bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = $3
		AND r.store_wiped_at IS NULL AND r.restored_at IS NOT NULL AND NOT r.store_owner_key)`, tenantID, stackID, nodeRef).Scan(&left)
	return left, err
}

// EarlierStore is a store only the Owner can open whose server has lost its key.
type EarlierStore struct {
	Bucket, Endpoint string
	// CopyAt is not valid when no finished copy in it was ever recorded.
	CopyAt, KeptUntil sql.NullTime
}

// NewestEarlierStore returns the newest one for nodeRef that is still kept, or nil.
func NewestEarlierStore(ctx context.Context, tx *sql.Tx, tenantID, stackID, nodeRef string) (*EarlierStore, error) {
	store := &EarlierStore{}
	err := tx.QueryRowContext(ctx, `SELECT r.store_bucket, r.store_endpoint, CASE WHEN r.store_copied THEN r.home_record_at END, r.store_wipe_after
		FROM stack_home_restores r WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.node_ref = $3 AND `+keyChangeRow+` AND r.store_owner_key
			AND r.restored_at IS NOT NULL AND r.store_wiped_at IS NULL AND NOT r.store_given_up
			AND (r.store_wipe_after > now() + interval '5 minutes' OR `+storeStillNeeded+`)
		ORDER BY r.store_copied DESC, r.created_at DESC LIMIT 1`, tenantID, stackID, nodeRef).Scan(&store.Bucket, &store.Endpoint, &store.CopyAt, &store.KeptUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the earlier store of the home: %w", err)
	}
	return store, nil
}
