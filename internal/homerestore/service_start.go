package homerestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// Start begins the restore the Owner saw as of copyAt and cuts the old server
// off. Everything that can refuse is asked first: the state of the home, whether
// kombify can order the server again, the StackKits release and whether the copy
// can be read. Only then does the home let go of its store and its server. While
// a restore is open, a request for the same copy continues that one, whatever
// its key.
func (s *Service) Start(ctx context.Context, home Home, idempotencyKey string, copyAt time.Time) (*View, error) {
	if s.runtime == nil {
		return nil, &Refusal{Reason: ReasonRestoreNotConfigured}
	}
	f, err := s.facts(ctx, home)
	if err != nil {
		return nil, err
	}
	if started, err := f.started(idempotencyKey, copyAt); err != nil {
		return nil, err
	} else if started {
		return s.resume(ctx, home, f)
	}
	s.withStart(ctx, home, f)
	s.withServer(ctx, home, f)
	s.withRelease(ctx, home, true, f)
	if err := f.startable(copyAt); err != nil {
		return nil, err
	}
	lost, _ := f.lost()
	if err := s.orderable(ctx, home, f, lost); err != nil {
		return nil, err
	}
	checked := *f
	// The check of the usable copy and any provisional store it
	// replaces share the existing preflight budget.
	checkCtx, cancel := context.WithTimeout(ctx, copyCheckWait)
	defer cancel()
	if err := s.copyReadable(checkCtx, f.bucket, f.endpoint); err != nil {
		return nil, err
	}
	var unused *backupstore.KeyChangeInventory
	if f.change != nil {
		if err := s.withTenant(checkCtx, home.TenantID, func(tx *sql.Tx) (err error) {
			unused, err = changingStores(checkCtx, tx, home, false)
			return err
		}); err != nil {
			return nil, err
		}
		if err := s.checkChangingStores(checkCtx, unused); err != nil {
			return nil, err
		}
		if err := s.closeFormerStore(ctx, home, f.change); err != nil {
			return nil, err
		}
	}
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		// Two starts at the same time are one after the other, and what was true
		// before the copy was asked has to be true still.
		if _, err = lockHome(ctx, tx, home); err != nil {
			return err
		}
		if err = backupstore.LockHomeEndTx(ctx, tx, home.TenantID, home.StackID); err != nil {
			return err
		}
		if f, err = readFacts(ctx, tx, home); err != nil {
			return err
		}
		f.oldRelease, f.never, f.notNow, f.start = checked.oldRelease, checked.never, checked.notNow, checked.start
		if started, err := f.started(idempotencyKey, copyAt); err != nil || started {
			return err
		}
		if err = f.startable(copyAt); err != nil {
			return err
		}
		now, _ := f.lost()
		// A change of the key that began, ended or was not closed above: the next
		// try looks at the home again.
		if f.bucket != checked.bucket || f.endpoint != checked.endpoint || now.lease != lost.lease ||
			(f.change == nil) != (checked.change == nil) || f.change != nil && (!f.change.SameStore(checked.change) || !f.change.TokenRevoked) {
			return &Refusal{Reason: ReasonCopyChanged}
		}
		if f.change != nil {
			current, err := changingStores(ctx, tx, home, false)
			if err != nil {
				return err
			}
			if !unused.Same(current) {
				return &Refusal{Reason: ReasonCopyChanged}
			}
			// The home comes back from the copies there are: under the key of kombify.
			if err = backupstore.CancelKeyChange(ctx, tx, home.TenantID, home.StackID, f.change, time.Now()); err != nil {
				return err
			}
		}
		if err = begin(ctx, tx, home, idempotencyKey, f, now); err != nil {
			return err
		}
		f, err = readFacts(ctx, tx, home)
		return err
	}); err != nil {
		return nil, err
	}
	return s.resume(ctx, home, f)
}

// Continue goes on with the open restore of this home and never starts one.
func (s *Service) Continue(ctx context.Context, home Home, copyAt time.Time) (*View, error) {
	f, err := s.facts(ctx, home)
	switch {
	case err != nil:
		return nil, err
	case f.run != nil && f.run.state == stateEnded:
		return nil, &Refusal{Reason: ReasonNoCopy}
	case s.runtime == nil || f.run == nil || f.run.state != stateOpen:
		return nil, &Refusal{Reason: ReasonRestoreNotConfigured}
	case !copyAt.Equal(f.run.recordAt):
		return nil, &Refusal{Reason: ReasonCopyChanged}
	}
	return s.resume(ctx, home, f)
}

// startable refuses a start the state of the home does not allow, or one from
// another copy than the Owner saw.
func (f *facts) startable(copyAt time.Time) error {
	if _, reason := f.refusal(time.Now()); reason != "" {
		return &Refusal{Reason: reason}
	}
	if !copyAt.Equal(f.record.Time) {
		return &Refusal{Reason: ReasonCopyChanged}
	}
	return nil
}

// started reports a restore this request belongs to: the open one, or the one
// the same key started. Another copy than that restore takes is refused.
func (f *facts) started(idempotencyKey string, copyAt time.Time) (bool, error) {
	if f.run == nil || f.run.state != stateOpen && f.run.key != idempotencyKey {
		return false, nil
	}
	if !copyAt.Equal(f.run.recordAt) {
		return false, &Refusal{Reason: ReasonCopyChanged}
	}
	return true, nil
}

// resume takes the next step of a started restore now instead of at the next
// sweep, and gives up a new server that has been silent as long as a lost one.
func (s *Service) resume(ctx context.Context, home Home, f *facts) (*View, error) {
	if f.run.state != stateOpen {
		return s.view(f, home)
	}
	s.open.add(home)
	// A closed browser does not leave half a cut-off.
	step, cancel := context.WithTimeout(context.WithoutCancel(ctx), cutOffWait)
	defer cancel()
	if err := s.advance(step, home.TenantID, home.StackID, true); err != nil {
		return nil, err
	}
	return s.Read(ctx, home)
}

// copyReadable proves that the store of the home can be read and is not empty,
// the same way the restore reads it later: with a read-only access of its own.
// It lists one name and opens nothing, the key of the copies has no part in it.
func (s *Service) copyReadable(ctx context.Context, bucket, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, copyCheckWait)
	defer cancel()
	access, err := s.provider.IssueReadAccess(ctx, bucket, endpoint, copyCheckLifetime)
	if err == nil {
		defer func() {
			revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := s.provider.RevokeToken(revokeCtx, access.TokenID); err != nil {
				// The provider ends it by itself after copyCheckLifetime.
				slog.WarnContext(ctx, "home_restore_check_access_not_revoked", "error", err)
			}
		}()
		err = backupstore.AwaitReadAccess(ctx, bucket, endpoint, access)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, backupstore.ErrStoreEmpty):
		return &Refusal{Reason: ReasonNoCopy}
	default:
		slog.WarnContext(ctx, "home_restore_copy_not_readable", "bucket", bucket, "error", err)
		return &Refusal{Reason: ReasonCopyNotReadable}
	}
}

// begin moves the store of the lost server from the home to the restore. The
// home's next store is a new one with a new key, so nothing the lost server
// still holds opens what comes after it.
func begin(ctx context.Context, tx *sql.Tx, home Home, idempotencyKey string, f *facts, lost *server) error {
	var generation int
	if err := tx.QueryRowContext(ctx, `SELECT generation FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' FOR UPDATE`,
		home.TenantID, home.StackID).Scan(&generation); err != nil {
		return fmt.Errorf("read the store of the home: %w", err)
	}
	next, err := backupstore.NextStoreGeneration(ctx, tx, home.TenantID, home.StackID)
	if err != nil {
		return err
	}
	if err := exactlyOne(tx.ExecContext(ctx, `
		INSERT INTO stack_home_restores (id, tenant_id, stack_id, node_ref, idempotency_key, old_lease_id, old_server_id, copy_at, home_record_at,
			copy_bytes, copy_photos, store_ref, store_bucket, store_endpoint, store_password_enc, store_token_id, store_token_revoked_at, new_server_next_at)
		SELECT $3, b.tenant_id, b.stack_id, b.node_ref, $4, $5, $6, b.last_copy_at, b.home_record_at,
			b.last_copy_bytes, b.copy_photos, $7, o.bucket, o.endpoint, o.kopia_repo_password_enc, o.token_id, o.token_revoked_at, now()
		FROM stack_backup_schedules b JOIN stack_backup_stores o ON o.tenant_id = b.tenant_id AND o.stack_id = b.stack_id AND o.node_ref = b.node_ref
		WHERE b.tenant_id = $1 AND b.stack_id = $2 AND b.node_ref = ''
	`, home.TenantID, home.StackID, uuid.NewString(), idempotencyKey, lost.lease, lost.id, backupstore.StoreRef(home.StackID, generation))); err != nil {
		return fmt.Errorf("record the restore: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET generation = $3 WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		home.TenantID, home.StackID, next); err != nil {
		return fmt.Errorf("give the home a new store: %w", err)
	}
	for _, statement := range []string{
		`UPDATE stack_backup_stores SET wiped_at = now(), token_revoked_at = now(), wipe_after = NULL, ` + backupstore.ClearCopyRelease + `,
			custody_attestation_evidence = NULL, attested_at = NULL,
			recipient_owner_public_key = NULL, recipient_owner_key_id = NULL, recipient_fingerprint = NULL, recipient_generation = NULL,
			recipient_site_ref = NULL, recipient_node_ref = NULL, recipient_pinned_at = NULL,
			node_backup_target_ref = NULL, node_custody_attestation_ref = NULL, node_binding_recorded_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		`UPDATE stack_backup_schedules SET copy_job_id = '', copy_running_since = NULL, first_copy_at = NULL, last_copy_at = NULL,
			last_copy_bytes = NULL, copy_failed_at = NULL, copy_error = '', copy_photos = '[]'::jsonb, recovery_key = '', home_record_at = NULL,
			next_due_at = now() + interval '365 days'
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = ''`,
		// The home has no server now; its next rollout is a first one.
		`UPDATE stacks SET status = 'pending', updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status IN ('running', 'provisioning', 'error')`,
	} {
		if _, err := tx.ExecContext(ctx, statement, home.TenantID, home.StackID); err != nil {
			return fmt.Errorf("detach the lost server from the home: %w", err)
		}
	}
	return nil
}

// cutOff takes the old server's store key, its Homelab credential and its
// addresses away and has the provider remove it. Every step may be repeated.
// Until all of them are done no deploy carries the restore out.
func (s *Service) cutOff(ctx context.Context, home Home, r *run) (closed bool, err error) {
	message := errorText(s.closeOldServer(ctx, home, r))
	err = s.withTenant(context.WithoutCancel(ctx), home.TenantID, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `UPDATE stack_home_restores SET last_error = $3,
			old_server_closed_at = CASE WHEN $3 = '' THEN COALESCE(old_server_closed_at, now()) ELSE old_server_closed_at END
			WHERE tenant_id = $1 AND id = $2 AND state = 'open'`, home.TenantID, r.id, message)
		return execErr
	})
	// The view shows an unfinished cut-off with its error and the way on.
	return message == "", err
}

// errorText is an error as it may be kept and shown.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	message := secrets.Redact(err.Error())
	return strings.ToValidUTF8(message[:min(len(message), maximumError)], "")
}

func (s *Service) closeOldServer(ctx context.Context, home Home, r *run) error {
	if !r.tokenRevoked.Valid {
		if err := s.provider.RevokeToken(ctx, r.storeToken); err != nil {
			return fmt.Errorf("end the old server's access to the copies: %w", err)
		}
		if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_token_revoked_at = now() WHERE tenant_id = $1 AND id = $2`, home.TenantID, r.id)
			return err
		}); err != nil {
			return err
		}
	}
	worker := r.oldWorker
	if worker == "" {
		worker = runtimeidentity.LeaseRuntimeAgentID(home.TenantID, r.oldLease)
	}
	if err := s.guards.RevokeGuardAccess(ctx, home.TenantID, worker, time.Now()); err != nil {
		return fmt.Errorf("end the old server's access to Homelab: %w", err)
	}
	lease := vmlease.LeaseID(r.oldLease)
	status, err := s.runtime.CleanupStatus(ctx, home.TenantID, home.OwnerID, lease)
	if err != nil {
		return fmt.Errorf("read the state of the old server: %w", err)
	}
	if status.Lease.DesiredTerminal && status.ProviderOperation.Found && removalFailure(status) == "" {
		return nil // its removal runs already or is done
	}
	if _, err := s.runtime.Action(ctx, monthlyruntime.ActionRequest{TenantID: home.TenantID, UserID: home.OwnerID, LeaseID: lease,
		Action: serverruntime.RuntimeActionDecommission, Force: true}); err != nil {
		return fmt.Errorf("remove the old server: %w", err)
	}
	return nil
}

// removalFailure names why the provider's removal of a server ended without
// proof that the server is gone. It is empty while the removal runs and once it
// is proven.
func removalFailure(status *monthlyruntime.CleanupReadback) string {
	operation := status.ProviderOperation
	if !operation.Found || !operation.Terminal || operation.FailureReasonCode == "" && operation.AbsenceEvidenceRef != "" {
		return ""
	}
	if operation.FailureReasonCode == "" {
		return "provider.absence_unproven"
	}
	return operation.FailureReasonCode
}
