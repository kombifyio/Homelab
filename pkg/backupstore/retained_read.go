package backupstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/auth"
)

var (
	// ErrNotRetained: no store that is kept for this person holds the copy, or
	// its time is over.
	ErrNotRetained = errors.New("no store kept for this person holds the copy")
	// ErrReadAccessBusy: a read access to the copies of this home is open or was
	// just made. A home has one at a time.
	ErrReadAccessBusy = errors.New("another read access to the copies of this home is open")

	// errTokenCollision marks an ambiguous provider response whose token ID
	// matches a pre-existing token on the stack row; callers fail closed
	// without revoking that pre-existing token.
	errTokenCollision = errors.New("provider returned a read access token id already assigned to another access")
)

const (
	// retainedReadLifetime covers retainedReadWait and archiveLinkTTL. The provider
	// ends the access by itself then, whatever happens here.
	retainedReadLifetime = 6 * time.Minute
	// retainedReadWait bounds everything until the link is answered.
	retainedReadWait = 60 * time.Second
	// RetainedReadResponseBudget allows the read, revocation after a failed
	// signature and a short margin to send the answer.
	RetainedReadResponseBudget = retainedReadWait + 2*ownerAccessLimit + 10*time.Second
	// retainedReadPause keeps two requests from racing on the retained-read slot.
	retainedReadPause = time.Minute
)

// ReadAccessProvider makes and ends read-only access to one store. *Client is it.
type ReadAccessProvider interface {
	IssueRetainedReadAccess(ctx context.Context, bucket, endpoint string, until time.Time) (ReadAccess, error)
	RevokeToken(ctx context.Context, tokenID string) error
}

// RetainedCopy names one copy in a store that is kept without being used: that of
// a home that ended, or of a server its home was restored from.
type RetainedCopy struct {
	TenantID, StackID string
	// OwnerID is who asks: the owner of the home, or its last one when it ended.
	OwnerID string
	// Target is the store its receipt names (HomeAssistantArchive.Target).
	Target string
	// Generation optionally pins one exact store custody generation
	// (CopyGenerationBinding). Hosted copy downloads always require it.
	Generation  string
	OperationID string
	Receipt     ArchiveReceipt
}

// CopyStoreTarget describes one unambiguous available store generation for a
// home and owner.
type CopyStoreTarget struct {
	Target   string
	Until    time.Time
	Current  bool
	Retained bool
	Removed  bool
}

// SignRetainedArchive links to exactly this copy. It never uses the store's own
// access, which can write and is revoked for good: it has the provider make one
// that only reads this store and ends by itself before the store may be emptied.
// That access is recorded in its own slot on stack_backup_stores (separate from
// the Owner's 7-day copy-key access), where every end of a home, store or
// account ends both, and any failure ends it at once.
func SignRetainedArchive(ctx context.Context, custody *PostgresCustodyStore, provider ReadAccessProvider, c RetainedCopy) (SignedDownload, error) {
	if custody == nil || provider == nil || c.TenantID == "" || c.StackID == "" || c.OwnerID == "" || c.Target == "" {
		return SignedDownload{}, ErrNotRetained
	}
	if err := c.Receipt.valid(); err != nil {
		return SignedDownload{}, err
	}
	if c.OperationID == "" || c.Receipt.ObjectKey != archiveObjectKey(c.OperationID) {
		return SignedDownload{}, errors.New("the receipt names the object of another operation")
	}
	ctx, cancel := context.WithTimeout(ctx, retainedReadWait)
	defer cancel()
	store, former, reserved, claimed, err := custody.claimRetainedRead(ctx, c)
	if err != nil {
		return SignedDownload{}, err
	}
	if former.TokenID != "" {
		if err := revokeOwnerAccess(ctx, custody, provider, former); err != nil {
			return SignedDownload{}, fmt.Errorf("end the read access made before: %w", err)
		}
	}
	access, err := provider.IssueRetainedReadAccess(ctx, store.bucket, store.endpoint, store.until)
	if err != nil {
		return SignedDownload{}, fmt.Errorf("make read access to a retained store: %w", err)
	}
	issuedAt := time.Now().UTC()
	link, err := custody.signWithReadAccess(ctx, c, store, former.TokenID, reserved, claimed, issuedAt, access)
	if err != nil {
		// The caller may be gone, the access must not stay. What cannot be ended
		// now is ended by the next sweep if it was recorded, else by the provider.
		// Never revoke a colliding token ID that belongs to another access.
		if strings.TrimSpace(access.TokenID) != "" && access.TokenID == strings.TrimSpace(access.TokenID) && !errors.Is(err, errTokenCollision) {
			ending, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*ownerAccessLimit)
			defer stop()
			used := OwnerAccess{TenantID: c.TenantID, StackID: c.StackID, TokenID: access.TokenID, RetainedRead: true}
			if endErr := errors.Join(custody.expireOwnerAccess(ending, used), revokeOwnerAccess(ending, custody, provider, used)); endErr != nil {
				slog.WarnContext(ctx, "retained_read_access_not_ended", "stack_id", c.StackID, "expires_at", access.ExpiresAt, "error", endErr)
			}
		}
		return SignedDownload{}, err
	}
	return link, nil
}

type retainedStore struct {
	bucket, endpoint, binding  string
	target, storeRef           string
	generation                 string
	writeID, restoreReadID     string
	until                      time.Time
	isMain                     bool
	current, retained, removed bool
}

type reservedTokens struct{ writeTokenID, ownAccessTokenID string }

func validateRetainedReadAccess(access ReadAccess, store retainedStore, formerTokenID string, reserved reservedTokens, issuedAt time.Time) error {
	if strings.TrimSpace(access.TokenID) == "" || access.TokenID != strings.TrimSpace(access.TokenID) {
		return errors.New("provider returned an incomplete read access")
	}
	if access.TokenID == store.writeID || access.TokenID == store.restoreReadID ||
		access.TokenID == reserved.writeTokenID || access.TokenID == reserved.ownAccessTokenID || (formerTokenID != "" && access.TokenID == formerTokenID) {
		return errTokenCollision
	}
	if strings.TrimSpace(access.AccessKeyID) == "" || strings.TrimSpace(access.SecretAccessKey) == "" {
		return errors.New("provider returned incomplete read access credentials")
	}
	if access.ExpiresAt.IsZero() || !access.ExpiresAt.After(issuedAt) {
		return ErrNotRetained
	}
	if !store.until.IsZero() && access.ExpiresAt.After(store.until) {
		return ErrNotRetained
	}
	if access.ExpiresAt.After(issuedAt.Add(retainedReadLifetime)) {
		return errors.New("provider returned read access exceeding the retained download window")
	}
	return nil
}

func (s *PostgresCustodyStore) signWithReadAccess(ctx context.Context, c RetainedCopy, store retainedStore, formerTokenID string, reserved reservedTokens, claimed, issuedAt time.Time, access ReadAccess) (SignedDownload, error) {
	if err := validateRetainedReadAccess(access, store, formerTokenID, reserved, issuedAt); err != nil {
		return SignedDownload{}, err
	}
	err := AwaitReadAccess(ctx, store.bucket, store.endpoint, access)
	if errors.Is(err, ErrStoreEmpty) {
		return SignedDownload{}, ErrArchiveMissing
	}
	if err != nil {
		return SignedDownload{}, err
	}
	if err := s.recordRetainedRead(ctx, c, store, claimed, access); err != nil {
		return SignedDownload{}, err
	}
	signer, err := newExportSigner(store.endpoint, access.AccessKeyID, access.SecretAccessKey, store.bucket)
	if err != nil {
		return SignedDownload{}, err
	}
	signer.pinnedStackID = c.StackID
	link, err := signer.signArchive(ctx, c.Receipt, access.ExpiresAt)
	if err != nil {
		return SignedDownload{}, err
	}
	if c.Generation != "" {
		if err = s.CheckCopyLinkForGeneration(ctx, c.TenantID, c.StackID, c.OwnerID, c.Target, c.Generation, link, true); err != nil {
			return SignedDownload{}, err
		}
	} else if err = s.CheckCopyLink(ctx, c.TenantID, c.StackID, c.OwnerID, c.Target, link, true); err != nil {
		return SignedDownload{}, err
	}
	if err = s.confirmRetainedReadActive(ctx, c.TenantID, c.StackID, access.TokenID, claimed); err != nil {
		return SignedDownload{}, err
	}
	return link, nil
}

// claimRetainedRead finds the store and reserves the home's dedicated retained
// download slot without touching own_access_*. An active valid retained download
// is never revoked or replaced; only an empty or already-ended slot is claimed.
func (s *PostgresCustodyStore) claimRetainedRead(ctx context.Context, c RetainedCopy) (store retainedStore, former OwnerAccess, reserved reservedTokens, claimed time.Time, err error) {
	former = OwnerAccess{TenantID: c.TenantID, StackID: c.StackID, RetainedRead: true}
	err = s.withTenant(ctx, c.TenantID, func(tx *sql.Tx) error {
		if err := lockOwnerAccess(ctx, tx, c); err != nil {
			return err
		}
		if store, err = s.findRetained(ctx, tx, c); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `UPDATE stack_backup_stores o SET retained_read_claimed_at = now()
			WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = ''
				AND (o.retained_read_claimed_at IS NULL OR o.retained_read_claimed_at < now() - make_interval(secs => $3))
				AND (o.retained_read_token_id = '' OR NOT `+retainedReadActive+`)
			RETURNING o.retained_read_token_id, o.retained_read_claimed_at, o.token_id, o.own_access_token_id`,
			c.TenantID, c.StackID, retainedReadPause.Seconds()).Scan(&former.TokenID, &claimed, &reserved.writeTokenID, &reserved.ownAccessTokenID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReadAccessBusy
		}
		return err
	})
	return store, former, reserved, claimed, err
}

// recordRetainedRead decides again, under the lock every end of a home or an
// account takes first: one that came in the meantime is seen here, and a later
// one finds the access and ends it.
func (s *PostgresCustodyStore) recordRetainedRead(ctx context.Context, c RetainedCopy, store retainedStore, claimed time.Time, access ReadAccess) error {
	return s.withTenant(ctx, c.TenantID, func(tx *sql.Tx) error {
		if err := lockOwnerAccess(ctx, tx, c); err != nil {
			return err
		}
		var writeToken, ownAccessToken, retainedToken string
		if err := tx.QueryRowContext(ctx, `SELECT token_id, own_access_token_id, retained_read_token_id
			FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
			c.TenantID, c.StackID).Scan(&writeToken, &ownAccessToken, &retainedToken); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotRetained
			}
			return err
		}
		if access.TokenID == writeToken || access.TokenID == ownAccessToken || (retainedToken != "" && access.TokenID == retainedToken) {
			return errTokenCollision
		}
		now, err := s.findRetained(ctx, tx, c)
		if err != nil {
			return err
		}
		if access.TokenID == now.writeID || access.TokenID == now.restoreReadID {
			return errTokenCollision
		}
		if now != store || !access.ExpiresAt.After(time.Now()) || !now.until.IsZero() && access.ExpiresAt.After(now.until) {
			return ErrNotRetained
		}
		result, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores
			SET retained_read_token_id = $4, retained_read_expires_at = $5, retained_read_binding = $6
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''
				AND retained_read_claimed_at = $3 AND retained_read_token_id = ''`,
			c.TenantID, c.StackID, claimed, access.TokenID, access.ExpiresAt.UTC(), store.binding)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrReadAccessBusy, err)
		}
		return nil
	})
}

// confirmRetainedReadActive verifies after signing that no concurrent transition
// ended or replaced this download's token while the store was being listed.
func (s *PostgresCustodyStore) confirmRetainedReadActive(ctx context.Context, tenantID, stackID, tokenID string, claimed time.Time) error {
	var active bool
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM stack_backup_stores o
			WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = ''
				AND o.retained_read_token_id = $3 AND o.retained_read_claimed_at = $4
				AND `+retainedReadActive+`)`,
			tenantID, stackID, tokenID, claimed).Scan(&active)
	})
	if err != nil {
		return err
	}
	if !active {
		return ErrNotRetained
	}
	return nil
}

// RetainedUntil answers how long the last owner of a removed home can ask for a
// copy, or the zero time. A copy from a lost server may end earlier.
func RetainedUntil(ctx context.Context, tx *sql.Tx, tenantID, stackID, ownerID string) (time.Time, error) {
	stores, err := copyStores(ctx, tx, tenantID, stackID, ownerID)
	var until time.Time
	for _, store := range stores {
		if store.removed && store.until.After(until) {
			until = store.until
		}
	}
	return until, err
}

// RetainedUntilForGenerations answers the latest personal download deadline of
// a removed home across ONLY the exact, unambiguous confirmed store generations
// recorded in generations (generation binding -> archive target digest).
func (s *PostgresCustodyStore) RetainedUntilForGenerations(ctx context.Context, tx *sql.Tx, tenantID, stackID, ownerID string, generations map[string]string) (time.Time, error) {
	if len(generations) == 0 {
		return time.Time{}, nil
	}
	stores, err := copyStoreList(ctx, tx, s.encryptor, tenantID, stackID, ownerID)
	if err != nil {
		return time.Time{}, err
	}
	counts := map[string]int{}
	for _, store := range stores {
		if store.generation != "" {
			counts[store.generation]++
		}
	}
	var until time.Time
	for _, store := range stores {
		if !store.removed || store.generation == "" || counts[store.generation] != 1 {
			continue
		}
		target, ok := generations[store.generation]
		if !ok || target == "" || store.target != target {
			continue
		}
		if store.until.After(until) {
			until = store.until
		}
	}
	return until, nil
}

func lockOwnerAccess(ctx context.Context, tx *sql.Tx, c RetainedCopy) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`, c.TenantID, c.StackID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotRetained
	}
	return err
}

// findRetained refuses to mint an extra access for the current unretired store
// and refuses missing or ambiguous target/generation matches.
func (s *PostgresCustodyStore) findRetained(ctx context.Context, tx *sql.Tx, c RetainedCopy) (retainedStore, error) {
	stores, err := copyStoreList(ctx, tx, s.encryptor, c.TenantID, c.StackID, c.OwnerID)
	if err != nil {
		return retainedStore{}, err
	}
	var found retainedStore
	matches := 0
	for _, store := range stores {
		if store.target != c.Target {
			continue
		}
		if c.Generation != "" && store.generation != c.Generation {
			continue
		}
		matches++
		found = store
	}
	if matches != 1 || !found.retained {
		return retainedStore{}, ErrNotRetained
	}
	return found, nil
}

// CopyTargets returns the last instant of access to each available store. A
// zero time means that no end is set. Only the bound current store can be
// read without a provider. Nothing is issued or fetched here.
func (s *PostgresCustodyStore) CopyTargets(ctx context.Context, tenantID, stackID, ownerID, bound string, provider bool) (map[string]time.Time, error) {
	targets := map[string]time.Time{}
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		stores, err := copyStores(ctx, tx, tenantID, stackID, ownerID)
		for target, store := range stores {
			if store.current && target == bound || store.retained && provider {
				targets[target] = store.until
			}
		}
		return err
	})
	return targets, err
}

// CopyTargetsByGeneration returns each unambiguous available store generation
// of a home and owner. A generation that matches more than one store row is
// refused. Only the exact bound current store generation can be read without a
// provider.
func (s *PostgresCustodyStore) CopyTargetsByGeneration(ctx context.Context, tenantID, stackID, ownerID, boundTarget, boundGeneration string, provider bool) (map[string]CopyStoreTarget, error) {
	targets := map[string]CopyStoreTarget{}
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		stores, err := copyStoreList(ctx, tx, s.encryptor, tenantID, stackID, ownerID)
		if err != nil {
			return err
		}
		counts := map[string]int{}
		for _, store := range stores {
			if store.generation != "" {
				counts[store.generation]++
			}
		}
		for _, store := range stores {
			if store.generation == "" || counts[store.generation] != 1 {
				continue
			}
			activeMatch := store.current && boundTarget != "" && boundGeneration != "" && store.target == boundTarget && store.generation == boundGeneration
			if activeMatch || (store.retained && provider) {
				targets[store.generation] = CopyStoreTarget{
					Target:   store.target,
					Until:    store.until,
					Current:  store.current,
					Retained: store.retained,
					Removed:  store.removed,
				}
			}
		}
		return nil
	})
	return targets, err
}

// CheckCopyLink repeats the owner and deadline check after the possibly slow
// object listing. Switching to another store or access while it ran is refused.
func (s *PostgresCustodyStore) CheckCopyLink(ctx context.Context, tenantID, stackID, ownerID, target string, link SignedDownload, retained bool) error {
	bound := target
	if retained {
		bound = ""
	}
	targets, err := s.CopyTargets(ctx, tenantID, stackID, ownerID, bound, retained)
	if err != nil {
		return err
	}
	until, ok := targets[target]
	if !ok || !time.Now().Before(link.ExpiresAt) || !until.IsZero() && link.ExpiresAt.After(until) {
		return ErrNotRetained
	}
	return nil
}

// CheckCopyLinkForGeneration repeats the exact owner, store generation and
// deadline check after object listing. Missing, changed or ambiguous
// generations are refused.
func (s *PostgresCustodyStore) CheckCopyLinkForGeneration(ctx context.Context, tenantID, stackID, ownerID, target, generation string, link SignedDownload, retained bool) error {
	if target == "" || generation == "" {
		return ErrNotRetained
	}
	boundTarget, boundGeneration := target, generation
	if retained {
		boundTarget, boundGeneration = "", ""
	}
	targets, err := s.CopyTargetsByGeneration(ctx, tenantID, stackID, ownerID, boundTarget, boundGeneration, retained)
	if err != nil {
		return err
	}
	store, ok := targets[generation]
	if !ok || store.Target != target || !time.Now().Before(link.ExpiresAt) || !store.Until.IsZero() && link.ExpiresAt.After(store.Until) {
		return ErrNotRetained
	}
	return nil
}

// Listing, signing and revocation use the same available stores. A change of
// owner or custody invalidates an issued grant even if the bucket name stays
// the same. The binding contains neither the clear owner ID nor a secret.
const copyReadBinding = `encode(sha256(convert_to(jsonb_build_array(
    s.tenant_id, s.id, s.owner_subject_id, f.bucket, f.endpoint, f.write_id)::text, 'UTF8')), 'hex')`

// The normal backup deadline continues to govern ordinary backups. Only an
// exact home-retirement binding substitutes the personal copy window. Before
// confirmation there is no home deadline. A different end, identity or
// custody cannot turn a pending entry into unbounded access.
var copyStoreHomeBindingMatch = homeBinding("s.tenant_id", "s.id", "f.node_ref", "s.owner_subject_id", "f.bucket", "f.endpoint", "f.write_id", "f.wipe_after")

// copyStoreRowsFrom is the single authoritative join over a stack's unwiped
// current and former managed stores, ended plan schedule, and retention window
// (period.ends_at). Both download availability (availableCopyStores) and
// personal advance-warning eligibility read from it.
var copyStoreRowsFrom = `
        FROM stacks s
        JOIN stack_backup_stores cust ON cust.tenant_id = s.tenant_id AND cust.stack_id = s.id AND cust.node_ref = ''
        CROSS JOIN LATERAL (
            SELECT cust.bucket, cust.endpoint, cust.wipe_after, cust.token_id AS write_id, '' AS read_id, true AS is_main,
                cust.token_revoked_at IS NULL AS usable, cust.node_ref, cust.copies_home_binding, cust.copies_home_ended_at,
                cust.copies_home_notice, cust.copies_home_warned_at, cust.copies_erasure_request,
                cust.generation AS store_generation_num, '' AS former_store_ref, cust.kopia_repo_password_enc AS password_enc
            WHERE cust.wiped_at IS NULL
            UNION ALL
            SELECT store_bucket, store_endpoint, store_wipe_after, store_token_id, read_token_id, false, false,
                node_ref, copies_home_binding, copies_home_ended_at,
                copies_home_notice, copies_home_warned_at, copies_erasure_request,
                -1, store_ref, store_password_enc
            FROM stack_home_restores
            WHERE tenant_id = s.tenant_id AND stack_id = s.id AND node_ref = '' AND store_wiped_at IS NULL
        ) f
        LEFT JOIN stack_backup_schedules plan ON plan.tenant_id = s.tenant_id AND plan.stack_id = s.id
            AND plan.node_ref = '' AND plan.copy_state = 'ended'
        CROSS JOIN LATERAL (
            SELECT least(plan.kept_until, CASE WHEN f.copies_home_binding = '' THEN f.wipe_after
                ELSE f.copies_home_ended_at + interval '720 hours' END) AS ends_at
        ) period`

// copyStoreAvailablePredicate is the authoritative retention-availability check
// shared by availableCopyStores and warning generation-ambiguity counting.
// nowExpr is a fixed SQL expression (clock_timestamp() or a materialized clock
// column), never request data.
func copyStoreAvailablePredicate(nowExpr string) string {
	return `((s.deleted_at IS NULL OR f.wipe_after IS NOT NULL)
            AND (f.copies_home_binding = '' OR (
                f.copies_home_binding = ` + copyStoreHomeBindingMatch + `
                AND f.copies_home_ended_at IS NOT DISTINCT FROM s.deleted_at))
            AND (plan.stack_id IS NULL OR plan.kept_until IS NOT NULL)
            AND (period.ends_at IS NULL OR period.ends_at > ` + nowExpr + `))`
}

var availableCopyStores = copyStoreRowsFrom + `
        WHERE s.owner_subject_id <> '' AND f.copies_erasure_request = ''
            AND ` + copyStoreAvailablePredicate("clock_timestamp()")

// retainedReadActive refers to the current store row o. It also checks the
// current deadline of the original store, including a former server's store.
var retainedReadActive = `(o.retained_read_expires_at > clock_timestamp()
    AND o.retained_read_expires_at IS NOT NULL
    AND o.node_ref = '' AND o.retained_read_binding <> ''
    AND EXISTS (
        SELECT 1 ` + availableCopyStores + `
            AND s.tenant_id = o.tenant_id AND s.id = o.stack_id
            AND (NOT f.is_main OR f.wipe_after IS NOT NULL)
            AND o.retained_read_binding = ` + copyReadBinding + `
            AND (period.ends_at IS NULL
                OR o.retained_read_expires_at <= period.ends_at)
    ))`

// copyStores uses the earlier of the store and plan deadlines. A late sweep
// must never extend access. A removed home needs a recorded deadline for each
// store. The main row also records access issued for a former store.
func copyStores(ctx context.Context, tx *sql.Tx, tenantID, stackID, ownerID string) (map[string]retainedStore, error) {
	list, err := copyStoreList(ctx, tx, nil, tenantID, stackID, ownerID)
	if err != nil {
		return nil, err
	}
	found := map[string]retainedStore{}
	for _, store := range list {
		found[store.target] = store
	}
	return found, nil
}

// copyStoreList names the generation of a store only with an encryptor that opens
// its password. A store whose password does not open has none and so matches no
// recorded copy.
func copyStoreList(ctx context.Context, tx *sql.Tx, encryptor *auth.SecretEncryptor, tenantID, stackID, ownerID string) ([]retainedStore, error) {
	rows, err := tx.QueryContext(ctx, `
        SELECT f.bucket, f.endpoint, period.ends_at, f.is_main,
            f.is_main AND s.deleted_at IS NULL AND f.usable,
            NOT f.is_main OR f.wipe_after IS NOT NULL, s.deleted_at IS NOT NULL,
            f.write_id, f.read_id, `+copyReadBinding+`,
            f.store_generation_num, f.former_store_ref, f.password_enc
        `+availableCopyStores+`
            AND s.tenant_id = $1 AND s.id = $2 AND s.owner_subject_id = $3
        ORDER BY f.is_main DESC, f.bucket, f.write_id`, tenantID, stackID, ownerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var found []retainedStore
	for rows.Next() {
		var store retainedStore
		var until sql.NullTime
		var genNum int
		var formerRef, passwordEncrypted string
		if err := rows.Scan(&store.bucket, &store.endpoint, &until, &store.isMain, &store.current, &store.retained, &store.removed, &store.writeID, &store.restoreReadID, &store.binding, &genNum, &formerRef, &passwordEncrypted); err != nil {
			return nil, err
		}
		store.until = until.Time.UTC()
		targetDigest, storeRef, generation, ok := resolveCopyStoreIdentity(ctx, encryptor, tenantID, stackID, ownerID, store.bucket, store.endpoint, store.isMain, genNum, formerRef, passwordEncrypted)
		if !ok {
			continue
		}
		store.target, store.storeRef, store.generation = targetDigest, storeRef, generation
		found = append(found, store)
	}
	return found, rows.Err()
}

// resolveCopyStoreIdentity validates that bucket/endpoint belong to stackID and
// derives its target digest, storeRef, and (when encryptor is present and opens
// the store password) CopyGenerationBinding.
func resolveCopyStoreIdentity(ctx context.Context, encryptor *auth.SecretEncryptor, tenantID, stackID, ownerID, bucket, endpoint string, isMain bool, genNum int, formerRef, passwordEncrypted string) (targetDigest, storeRef, generation string, ok bool) {
	target, err := AssignedTarget{Endpoint: endpoint, Bucket: bucket, AccessKeyID: "-", SecretAccessKey: "-"}.normalized()
	if err != nil || !isBucketOf(bucket, stackID, "") {
		return "", "", "", false
	}
	targetDigest = target.digest()
	storeRef = strings.TrimSpace(formerRef)
	if isMain && genNum >= 0 {
		storeRef = StoreRef(stackID, genNum)
	}
	if storeRef == "" || bucket != BucketName(storeRef) {
		return targetDigest, "", "", true
	}
	if encryptor != nil {
		password, err := encryptor.Decrypt(passwordEncrypted)
		if err != nil {
			slog.WarnContext(ctx, "copy_store_password_does_not_open", "stack_id", stackID, "store_ref", storeRef)
		} else {
			generation = CopyGenerationBinding(tenantID, stackID, ownerID, storeRef, targetDigest, storeIdentity(password))
		}
	}
	return targetDigest, storeRef, generation, true
}

// expireOwnerAccess marks a recorded access as over, so that the sweep ends it
// when the provider cannot be reached now.
func (s *PostgresCustodyStore) expireOwnerAccess(ctx context.Context, access OwnerAccess) error {
	if strings.TrimSpace(access.TokenID) == "" {
		return nil
	}
	query := `UPDATE stack_backup_stores SET own_access_expires_at = LEAST(own_access_expires_at, now())
		WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND own_access_token_id = $4`
	if access.RetainedRead {
		query = `UPDATE stack_backup_stores SET retained_read_expires_at = LEAST(retained_read_expires_at, now())
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND retained_read_token_id = $4`
	}
	return s.withTenant(ctx, access.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, query, access.TenantID, access.StackID, access.NodeRef, access.TokenID)
		return err
	})
}
