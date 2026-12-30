package homerestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The Owner of a home on a server that kombify operates decides who holds the
// key to the copies in the other location (D-2026-12-22-14, condition 3). By
// default kombify does and brings the home back. Under the Owner's key kombify
// cannot, so the Owner needs a proven way in first.

// Reasons why the key cannot change hands now, beside those of a restore.
const (
	ReasonArchiveUpload     = "home_assistant_upload"
	ReasonHomeChanging      = "home_changing"
	ReasonNotIncluded       = "copy_not_included"
	ReasonCopyRunning       = "copy_running"
	ReasonProtectedCopy     = "protected_home_assistant_copy"
	ReasonRecoveryNotReady  = "recovery_not_ready"
	ReasonServerUnreachable = "server_unreachable"
	ReasonKombifyHoldsKey   = "kombify_holds_key"
	// ReasonFirstCopyPending: the present store has no complete copy yet.
	ReasonFirstCopyPending = "first_copy_pending"
	// ReasonAccessJustMade: another request got an access moments ago.
	ReasonAccessJustMade = "access_just_made"

	// problemCopyFailed: the first copy under the new key did not succeed yet.
	problemCopyFailed = "copy_failed"
)

const (
	// ChangeLimit bounds one change: the question to the server about its
	// recovery key, then the check of the store.
	ChangeLimit = RecoveryCheckWait + copyCheckWait
	// RecoveryCheckWait is how long the server may take to answer. The Guard
	// picks a command up within seconds and runs it within 30.
	RecoveryCheckWait = 50 * time.Second
	// AccessLimit bounds the proof that a new read access works.
	AccessLimit = copyCheckWait
	// ownAccessLifetime is enough for a home with a large photo library on a
	// slow line; the Owner gets another access when it is not.
	ownAccessLifetime = 7 * 24 * time.Hour
	// ownAccessPause: a new access ends the one before, so two of them within a
	// minute are one request too many.
	ownAccessPause = time.Minute
)

// RecoveryCheck asks the home's server whether the Owner's recovery key is set
// up, proven and confirmed. An error means that the server did not answer.
type RecoveryCheck func(ctx context.Context) (confirmed bool, err error)

// CopyKeyView is who holds the key to the home's copies, now and next.
type CopyKeyView struct {
	// Holder is who can open the copies the home would come back from.
	Holder string `json:"holder"`
	// CanChange is false for the reason in Reason.
	CanChange bool           `json:"can_change"`
	Reason    string         `json:"reason_code,omitempty"`
	Change    *CopyKeyChange `json:"change,omitempty"`
	// FormerCopies: the Owner alone holds the key, but earlier copies kombify
	// can still open are not removed yet. The hourly sweep removes them.
	FormerCopies bool `json:"former_copies_remain"`
	// CopyAt is the newest usable copy; with it the Owner under whose key it is
	// can restore alone (POST copy-key/access).
	CopyAt    *time.Time `json:"copy_at,omitempty"`
	OwnAccess bool       `json:"own_access"`
	// OwnAccessUntil is set while an access works. There is one at a time; the
	// Owner can end it (DELETE copy-key/access).
	OwnAccessUntil *time.Time `json:"own_access_until,omitempty"`
	// Earlier are copies only the Owner can open whose server has lost its key.
	Earlier *EarlierCopies `json:"earlier,omitempty"`
}

// EarlierCopies lie in a store the home does not write to any more.
type EarlierCopies struct {
	// CopyAt is absent when no finished copy there was ever recorded.
	CopyAt    *time.Time `json:"copy_at,omitempty"`
	KeptUntil *time.Time `json:"kept_until,omitempty"`
}

// CopyKeyChange is a change that takes effect with the first complete copy
// under the new key. Until then the holder is the one before.
type CopyKeyChange struct {
	Holder     string     `json:"holder"`
	Since      time.Time  `json:"since"`
	Running    bool       `json:"running"`
	NextCopyAt *time.Time `json:"next_copy_at,omitempty"`
	Problem    string     `json:"problem_code,omitempty"`
}

type copyKeyFacts struct {
	*facts
	copying, former bool
	// kept: a former store still keeps copies the home may need.
	kept           bool
	runningSince   sql.NullTime
	failedAt       sql.NullTime
	nextDue        sql.NullTime
	ownAccessUntil sql.NullTime
	copyError      string
}

func readCopyKeyFacts(ctx context.Context, tx *sql.Tx, home Home) (*copyKeyFacts, error) {
	f, err := readFacts(ctx, tx, home)
	if err != nil {
		return nil, err
	}
	k := &copyKeyFacts{facts: f}
	err = tx.QueryRowContext(ctx, `
		SELECT b.copy_running_since, b.copy_failed_at, CASE WHEN b.enabled THEN b.next_due_at END, b.copy_error,
			EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id = b.tenant_id AND j.stack_id = b.stack_id
				AND j.type = $3 AND j.state NOT IN ('completed', 'failed', 'cancelled')
				AND (b.node_ref = '' OR j.id = b.copy_job_id)),
			(SELECT o.own_access_expires_at FROM stack_backup_stores o WHERE o.tenant_id = b.tenant_id AND o.stack_id = b.stack_id AND o.node_ref = b.node_ref
				AND o.own_access_token_id <> '' AND o.own_access_expires_at > now()),
			EXISTS (SELECT 1 FROM stack_home_restores r WHERE r.tenant_id = b.tenant_id AND r.stack_id = b.stack_id AND r.node_ref = b.node_ref
				AND r.store_wiped_at IS NULL AND NOT r.store_given_up)
		FROM stack_backup_schedules b WHERE b.tenant_id = $1 AND b.stack_id = $2 AND b.node_ref = $4
	`, home.TenantID, home.StackID, string(jobs.JobTypeBackup), f.nodeRef).Scan(&k.runningSince, &k.failedAt, &k.nextDue, &k.copyError, &k.copying, &k.ownAccessUntil, &k.kept)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read the copies of the home: %w", err)
	}
	if k.former, err = backupstore.FormerStoresLeft(ctx, tx, home.TenantID, home.StackID, f.nodeRef); err != nil {
		return nil, fmt.Errorf("read the former stores of the home: %w", err)
	}
	return k, nil
}

func (k *copyKeyFacts) ownHardware() bool { return k.modern || k.serverKey }

func (k *copyKeyFacts) holder() string {
	if k.ownKey || k.serverKey || (k.modern && k.nodeRef == modernHomeNodeRef) {
		return keyHeldByOwner
	}
	return keyHeldByKombify
}

func otherHolder(holder string) string {
	if holder == keyHeldByOwner {
		return keyHeldByKombify
	}
	return keyHeldByOwner
}

// next is who holds the key once a change that runs is complete.
func (k *copyKeyFacts) next() string {
	if k.change != nil {
		return otherHolder(k.holder())
	}
	return k.holder()
}

// refusal says why the key cannot change hands now. What only the Owner's own
// key needs is asked for that direction alone.
func (k *copyKeyFacts) keyRefusal() string {
	switch {
	case k.ownHardware():
		return ReasonOwnHardware
	case k.run != nil && k.run.state == stateOpen:
		return ReasonRestoreRunning
	case k.copyState == "paused":
		return ReasonSubscriptionPaused
	case k.copyState == "ended":
		return ReasonSubscriptionEnded
	case k.copyState != "included":
		return ReasonNotIncluded
	case k.busy:
		return ReasonHomeChanging
	case k.copying:
		return ReasonCopyRunning
	case k.change != nil && !k.change.Kept:
		return ReasonFirstCopyPending
	case k.change == nil && (k.hasStore || k.kept) && (!k.hasStore || !k.lastCopy.Valid || !k.record.Valid):
		return ReasonFirstCopyPending
	case k.next() == keyHeldByKombify && k.change == nil && k.oldRelease:
		return ReasonReleaseTooOld
	}
	return ""
}

func (k *copyKeyFacts) keyView() *CopyKeyView {
	reason := k.keyRefusal()
	view := &CopyKeyView{Holder: k.holder(), CanChange: reason == "", Reason: reason, CopyAt: timePointer(k.lastCopy), OwnAccessUntil: timePointer(k.ownAccessUntil)}
	if k.earlier != nil {
		view.Earlier = &EarlierCopies{CopyAt: timePointer(k.earlier.CopyAt), KeptUntil: timePointer(k.earlier.KeptUntil)}
	}
	view.FormerCopies = view.Holder == keyHeldByOwner && !k.ownHardware() && k.former
	view.OwnAccess = view.Holder == keyHeldByOwner && k.lastCopy.Valid && k.record.Valid && k.hasStore
	if k.change == nil {
		return view
	}
	view.Change = &CopyKeyChange{Holder: k.next(), Since: k.change.Since.UTC(), Running: k.runningSince.Valid || k.copying, NextCopyAt: timePointer(k.nextDue)}
	switch {
	case k.copyError == "waiting_for_release":
		view.Change.Problem = ReasonReleaseTooOld
	case !k.failedAt.Valid || view.Change.Running:
	case k.copyError == ReasonServerUnreachable || k.copyError == ReasonArchiveUpload || k.copyError == ReasonCopyChanged ||
		k.copyError == ReasonProtectedCopy || k.copyError == ReasonCopyNotReadable:
		view.Change.Problem = k.copyError
	default:
		view.Change.Problem = problemCopyFailed
	}
	return view
}

func (s *Service) withOwnerKeyRelease(ctx context.Context, home Home, fresh bool, f *facts) {
	f.oldRelease = !s.releaseAtLeast(ctx, home, fresh, stackkitcommand.MinOwnerKeyRelease)
}

// ReadCopyKey returns who holds the key to the home's copies.
func (s *Service) ReadCopyKey(ctx context.Context, home Home) (*CopyKeyView, error) {
	var k *copyKeyFacts
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		k, err = readCopyKeyFacts(ctx, tx, home)
		return err
	}); err != nil {
		return nil, err
	}
	s.withOwnerKeyRelease(ctx, home, false, k.facts)
	return k.keyView(), nil
}

func changingStores(ctx context.Context, tx *sql.Tx, home Home, includeEarlier bool) (*backupstore.KeyChangeInventory, error) {
	inventory, err := backupstore.ReadKeyChangeInventory(ctx, tx, home.TenantID, home.StackID, backupstore.KeyChangeScope{OwnerTakesKey: includeEarlier})
	switch {
	case errors.Is(err, backupstore.ErrArchiveWriting):
		return nil, &Refusal{Reason: ReasonArchiveUpload}
	case errors.Is(err, backupstore.ErrChangingStore):
		return nil, &Refusal{Reason: ReasonCopyChanged}
	}
	return inventory, err
}

func (s *Service) checkChangingStores(ctx context.Context, stores *backupstore.KeyChangeInventory) error {
	ctx, cancel := context.WithTimeout(ctx, copyCheckWait)
	defer cancel()
	err := stores.Inspect(ctx, s.checkKeyChange)
	if errors.Is(err, backupstore.ErrRetainedCopy) {
		return &Refusal{Reason: ReasonProtectedCopy}
	}
	if err != nil {
		return &Refusal{Reason: ReasonCopyNotReadable}
	}
	return nil
}

// ChangeCopyKey has holder keep the key of the home's copies. Everything that
// can refuse is asked before anything is written; for the Owner's own key that
// includes a recovery key the Owner confirmed, because without it nobody could
// open the copies. Asking for the holder there is, or is going to be, changes
// nothing; asking for the one before a running change ends that change.
func (s *Service) ChangeCopyKey(ctx context.Context, home Home, holder, idempotencyKey string, recovery RecoveryCheck) (*CopyKeyView, error) {
	var k *copyKeyFacts
	var stores *backupstore.KeyChangeInventory
	includeEarlier := false
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		k, err = readCopyKeyFacts(ctx, tx, home)
		if err != nil || k.next() == holder || k.keyRefusal() != "" {
			return err
		}
		includeEarlier = k.change == nil && holder == keyHeldByOwner
		stores, err = changingStores(ctx, tx, home, includeEarlier)
		return err
	}); err != nil {
		return nil, err
	}
	s.withOwnerKeyRelease(ctx, home, true, k.facts)
	if k.next() == holder {
		return k.keyView(), nil
	}
	if reason := k.keyRefusal(); reason != "" {
		return nil, &Refusal{Reason: reason}
	}
	if err := s.checkChangingStores(ctx, stores); err != nil {
		return nil, err
	}
	oldRelease, from := k.oldRelease, k.change
	if from != nil {
		if err := s.closeFormerStore(ctx, home, from); err != nil {
			return nil, err
		}
	} else if holder == keyHeldByOwner {
		checkCtx, cancel := context.WithTimeout(ctx, RecoveryCheckWait)
		confirmed, err := recovery(checkCtx)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "copy_key_recovery_unreadable", "stack_id", home.StackID, "error", err)
			return nil, &Refusal{Reason: ReasonServerUnreachable}
		}
		if !confirmed {
			return nil, &Refusal{Reason: ReasonRecoveryNotReady}
		}
	}
	err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		// One change or restore after the other, and no job starts a copy
		// meanwhile. What was true before the server was asked has to be true still.
		if _, err = lockHome(ctx, tx, home); err != nil {
			return err
		}
		if err = backupstore.LockHomeEndTx(ctx, tx, home.TenantID, home.StackID); err != nil {
			return err
		}
		if k, err = readCopyKeyFacts(ctx, tx, home); err != nil {
			return err
		}
		k.oldRelease = oldRelease
		if k.next() == holder {
			return nil
		}
		if reason := k.keyRefusal(); reason != "" {
			return &Refusal{Reason: reason}
		}
		if (k.change == nil) != (from == nil) || from != nil && (!k.change.SameStore(from) || !k.change.TokenRevoked) {
			return &Refusal{Reason: ReasonCopyRunning}
		}
		current, err := changingStores(ctx, tx, home, includeEarlier)
		if err != nil {
			return err
		}
		if !stores.Same(current) {
			return &Refusal{Reason: ReasonCopyChanged}
		}
		nextCopy := backupjobs.NextCopyNight(home.StackID, time.Now())
		switch {
		case k.change == nil:
			err = backupstore.BeginKeyChange(ctx, tx, home.TenantID, home.StackID, uuid.NewString(), idempotencyKey, nextCopy)
		default:
			err = backupstore.CancelKeyChange(ctx, tx, home.TenantID, home.StackID, k.change, nextCopy)
		}
		if errors.Is(err, backupstore.ErrFirstCopyPending) {
			return &Refusal{Reason: ReasonFirstCopyPending}
		}
		if err != nil {
			return err
		}
		k, err = readCopyKeyFacts(ctx, tx, home)
		return err
	})
	if err != nil {
		return nil, err
	}
	k.oldRelease = oldRelease
	view := k.keyView()
	slog.InfoContext(ctx, "copy_key_changed", "stack_id", home.StackID, "holder", view.Holder, "next", k.next())
	return view, nil
}

func lockHome(ctx context.Context, tx *sql.Tx, home Home) (string, error) {
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM stacks WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, home.TenantID, home.StackID); err != nil {
		return "", err
	}
	_, nodeRef, _, err := resolveCopyNode(ctx, tx, home)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM stack_backup_schedules WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 FOR UPDATE`, home.TenantID, home.StackID, nodeRef); err != nil {
		return "", err
	}
	return nodeRef, nil
}

// closeFormerStore ends the access a server once had to the store of before a
// change. Nothing uses it while the change runs; the store gets a new one when
// it is put back.
func (s *Service) closeFormerStore(ctx context.Context, home Home, change *backupstore.KeyChange) error {
	if change.TokenRevoked {
		return nil
	}
	if err := s.provider.RevokeToken(ctx, change.TokenID); err != nil {
		return fmt.Errorf("end the former access to the copies: %w", err)
	}
	return s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		return backupstore.MarkKeyChangeTokenRevoked(ctx, tx, home.TenantID, home.StackID, change)
	})
}

// CopyAccess is what `stackkit backup target restore --key-file` reads on
// standard input. It may only read, holds no key of the copies and ends by
// itself at ExpiresAt.
type CopyAccess struct {
	Target    CopyTarget `json:"target"`
	ExpiresAt time.Time  `json:"expires_at"`
}

type CopyTarget struct {
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	Region          string `json:"region"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	Passphrase      string `json:"passphrase"`
}

// OpenCopyAccess gives the Owner who alone holds the key read access to the
// copies, for a restore without kombify, or to the earlier ones whose server has
// lost its key. It ends the access made before and is proven to work before it is
// returned. A home whose key kombify holds is restored by kombify instead.
func (s *Service) OpenCopyAccess(ctx context.Context, home Home, earlier bool) (*CopyAccess, error) {
	var bucket, endpoint, former, nodeRef string
	var claimed time.Time
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		var err error
		if nodeRef, err = lockHome(ctx, tx, home); err != nil {
			return err
		}
		k, err := readCopyKeyFacts(ctx, tx, home)
		if err != nil {
			return err
		}
		bucket, endpoint = k.bucket, k.endpoint
		switch {
		case earlier && k.earlier == nil:
			return &Refusal{Reason: ReasonNoCopy}
		case earlier:
			bucket, endpoint = k.earlier.Bucket, k.earlier.Endpoint
		case k.holder() != keyHeldByOwner:
			return &Refusal{Reason: ReasonKombifyHoldsKey}
		case !k.lastCopy.Valid || !k.hasStore:
			return &Refusal{Reason: ReasonNoCopy}
		case !k.record.Valid:
			return &Refusal{Reason: ReasonCopyWithoutRecord}
		}
		err = tx.QueryRowContext(ctx, `UPDATE stack_backup_stores SET own_access_claimed_at = now()
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $4 AND (own_access_claimed_at IS NULL OR own_access_claimed_at < now() - make_interval(secs => $3))
			RETURNING own_access_token_id, own_access_claimed_at`, home.TenantID, home.StackID, ownAccessPause.Seconds(), nodeRef).Scan(&former, &claimed)
		if errors.Is(err, sql.ErrNoRows) {
			return &Refusal{Reason: ReasonAccessJustMade}
		}
		return err
	}); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, AccessLimit)
	defer cancel()
	if err := s.endCopyAccess(ctx, home, nodeRef, former); err != nil {
		return nil, err
	}
	access, err := s.provider.IssueReadAccess(ctx, bucket, endpoint, ownAccessLifetime)
	if err == nil {
		if err = backupstore.AwaitReadAccess(ctx, bucket, endpoint, access); err == nil {
			err = s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
				return exactlyOne(tx.ExecContext(ctx, `UPDATE stack_backup_stores SET own_access_token_id = $4, own_access_expires_at = $5
					WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $6 AND own_access_claimed_at = $3`, home.TenantID, home.StackID, claimed, access.TokenID, access.ExpiresAt, nodeRef))
			})
		}
		if err != nil {
			err = errors.Join(err, s.provider.RevokeToken(context.WithoutCancel(ctx), access.TokenID))
		}
	}
	switch {
	case errors.Is(err, backupstore.ErrStoreEmpty):
		return nil, &Refusal{Reason: ReasonNoCopy}
	case err != nil:
		slog.WarnContext(ctx, "copy_key_access_not_issued", "stack_id", home.StackID, "node_ref", nodeRef, "error", err)
		return nil, &Refusal{Reason: ReasonCopyNotReadable}
	}
	slog.InfoContext(ctx, "copy_key_access_issued", "stack_id", home.StackID, "node_ref", nodeRef, "earlier", earlier, "expires_at", access.ExpiresAt)
	return &CopyAccess{ExpiresAt: access.ExpiresAt, Target: CopyTarget{Endpoint: endpoint, Bucket: bucket, Region: "auto",
		AccessKeyID: access.AccessKeyID, SecretAccessKey: access.SecretAccessKey}}, nil
}

// EndCopyAccess ends the access the Owner has to the copies, if there is one, and
// one that is just being made: that one finds its claim moved and is revoked.
func (s *Service) EndCopyAccess(ctx context.Context, home Home) (*CopyKeyView, error) {
	var token, nodeRef string
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		var err error
		if nodeRef, err = lockHome(ctx, tx, home); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `UPDATE stack_backup_stores SET own_access_claimed_at = own_access_claimed_at - interval '1 microsecond'
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 RETURNING own_access_token_id`, home.TenantID, home.StackID, nodeRef).Scan(&token)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		return nil, err
	}
	if err := s.endCopyAccess(ctx, home, nodeRef, token); err != nil {
		return nil, err
	}
	return s.ReadCopyKey(ctx, home)
}

func (s *Service) endCopyAccess(ctx context.Context, home Home, nodeRef, token string) error {
	if token == "" {
		return nil
	}
	if err := s.provider.RevokeToken(ctx, token); err != nil {
		return fmt.Errorf("end the access of the Owner to the copies: %w", err)
	}
	return s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET own_access_token_id = '', own_access_expires_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $4 AND own_access_token_id = $3`, home.TenantID, home.StackID, token, nodeRef)
		return err
	})
}
