package homerestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/kombifyio/homelab/internal/managedstackkit"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A support move brings a home to a bigger server through the same copy, the
// same store access and the same restore as a lost one. The home keeps its
// store: its old server is stopped and removed, not lost.

const (
	// moveCopyWithin is how old the newest copy with the settings may be. The
	// final copy of a move is one more of the same kind.
	moveCopyWithin = 8 * 24 * time.Hour
	moveCopyWait   = 5 * time.Minute
)

// NewForMoves returns a service that can only end a move that began elsewhere:
// it opens no copy, since it could not tell the Owner.
func NewForMoves(db *sql.DB, encryptor *auth.SecretEncryptor, provider managedstackkit.ReadAccessIssuer, guards GuardAccess) (*Service, error) {
	if db == nil || encryptor == nil || provider == nil || guards == nil {
		return nil, errors.New("support move: database, encryption key, store provider and Guard access are required")
	}
	return &Service{db: db, encryptor: encryptor, provider: provider, guards: guards}, nil
}

// AdmitMove implements jobs.SupportReplacementCopies.
func (s *Service) AdmitMove(ctx context.Context, home jobs.SupportReplacementHome) (jobs.SupportReplacementCopyStore, error) {
	var none jobs.SupportReplacementCopyStore
	if s.outbox == nil {
		return none, jobs.NewPermanentError(&Refusal{Reason: ReasonRestoreNotConfigured})
	}
	var f *facts
	var copying bool
	err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) (err error) {
		if f, err = readFacts(ctx, tx, Home{TenantID: home.TenantID, OwnerID: home.OwnerID, StackID: home.StackID}); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM stack_backup_schedules WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' AND copy_running_since IS NOT NULL)
				OR EXISTS (SELECT 1 FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND type = $3 AND state NOT IN ('completed', 'failed', 'cancelled'))
		`, home.TenantID, home.StackID, string(jobs.JobTypeBackup)).Scan(&copying)
	})
	if err != nil {
		return none, err
	}
	if reason := f.moveRefusal(home, time.Now()); reason != "" {
		return none, jobs.NewPermanentError(&Refusal{Reason: reason})
	}
	if copying {
		return none, &jobs.JobWaitError{Reason: jobs.WaitReasonManagedRuntimeProvider, Message: "a copy of the home is still being written",
			ResumeAfter: moveCopyWait, Cause: &Refusal{Reason: ReasonCopyRunning}}
	}
	if err := s.copyReadable(ctx, f.bucket, f.endpoint); err != nil {
		return none, err
	}
	return jobs.SupportReplacementCopyStore{Bucket: f.bucket, RecordAt: f.record.Time.UTC()}, nil
}

// moveRefusal says why the copies of this home would not bring it back complete.
func (f *facts) moveRefusal(home jobs.SupportReplacementHome, now time.Time) string {
	switch {
	case f.modern:
		return ReasonOwnHardware
	case f.ownKey || f.serverKey:
		return ReasonOwnerHoldsKey
	case f.run != nil && f.run.state == stateOpen, f.change != nil:
		return ReasonRestoreRunning
	}
	if reason := f.moveCopyRefusal(home.HoldsPhotos, now); reason != "" {
		return reason
	}
	for _, server := range f.servers {
		if !server.gone && server.id != home.SourceServerID && server.id != home.DestinationServerID {
			return ReasonSeveralServers
		}
	}
	return ""
}

// moveCopyRefusal says what the newest copy lacks.
func (f *facts) moveCopyRefusal(holdsPhotos bool, now time.Time) string {
	switch {
	case f.copyState != "included":
		if reason := planStops(f.copyState); reason != "" {
			return reason
		}
		return ReasonPlanUnreadable
	case !f.lastCopy.Valid || !f.hasStore:
		return ReasonNoCopy
	case !f.record.Valid || now.Sub(f.record.Time) > moveCopyWithin:
		return ReasonCopyWithoutRecord
	case !f.photosComeAlong(holdsPhotos):
		return ReasonPhotosNotCopied
	}
	return ""
}

// photosComeAlong: every photo library of the home is in the newest copy.
func (f *facts) photosComeAlong(holdsPhotos bool) bool {
	var libraries []stackkitcommand.RemotePhotoCopy
	if err := json.Unmarshal(f.photos, &libraries); err != nil {
		return false
	}
	for _, library := range libraries {
		if library.State != stackkitcommand.RemoteCopySucceeded {
			return false
		}
	}
	return !holdsPhotos && len(libraries) == 0 || f.photosInPlan && len(libraries) > 0
}

// HoldCopies implements jobs.SupportReplacementCopies.
func (s *Service) HoldCopies(ctx context.Context, tenantID, stackID string) error {
	return s.setNextCopy(ctx, tenantID, stackID, true)
}

// ResumeCopies implements jobs.SupportReplacementCopies.
func (s *Service) ResumeCopies(ctx context.Context, tenantID, stackID string) error {
	return s.setNextCopy(ctx, tenantID, stackID, false)
}

func (s *Service) setNextCopy(ctx context.Context, tenantID, stackID string, hold bool) error {
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE stack_backup_schedules
			SET next_due_at = CASE WHEN $3::boolean THEN GREATEST(next_due_at, now() + interval '24 hours') ELSE now() END
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' AND enabled
		`, tenantID, stackID, hold)
		return err
	})
}

// OpenMove implements jobs.SupportReplacementCopies. No notice, no opening.
func (s *Service) OpenMove(ctx context.Context, home jobs.SupportReplacementHome, copyAt time.Time) error {
	if s.outbox == nil {
		return &Refusal{Reason: ReasonRestoreNotConfigured}
	}
	return s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM stacks WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3 AND deleted_at IS NULL`,
			home.TenantID, home.StackID, home.OwnerID).Scan(&name); err != nil {
			return fmt.Errorf("read the home: %w", err)
		}
		link := "/dashboard?memory_upgrade=" + url.QueryEscape(home.StackID)
		return s.outbox.EnqueueTx(ctx, tx, notifications.ProductEvent{
			Topic: noticeTopic, Channel: "in_app", Auth0UserID: home.OwnerID, TenantID: home.TenantID,
			IdempotencyKey: "homelab:memory-upgrade-copy:" + home.ReplacementID,
			SourceApp:      noticeSourceApp, EventKey: noticeEventKey, SubjectRef: "kit_deployment:" + home.StackID,
			DeepLink: link, GroupKey: "memory-upgrade:" + home.ReplacementID, Priority: "high",
			Payload: map[string]any{
				"subject": "kombify opened the copy of " + name,
				"body": "You agreed to move this home to a server with more memory. kombify opened its copy of " + copyAt.UTC().Format("2 January 2006, 15:04 UTC") +
					" to put it on the new server.",
				"stack_id": home.StackID, "replacement_id": home.ReplacementID, "copy_at": copyAt.UTC().Format(time.RFC3339),
				"occurred_at": time.Now().UTC().Format(time.RFC3339Nano), "link_url": link,
			},
		})
	})
}

// SealMove implements jobs.SupportReplacementCopies.
func (s *Service) SealMove(ctx context.Context, home jobs.SupportReplacementHome, recipient jobs.HomeRestoreRecipient, issued func(tokenID string) error) ([]byte, error) {
	store := managedstackkit.HomeRestoreStore{
		TenantID: home.TenantID, RestoreID: home.ReplacementID, SiteRef: recipient.SiteRef, NodeRef: recipient.NodeRef,
		RecipientKey: recipient.Public, Challenge: recipient.Challenge, Lifetime: jobs.HomeRestoreReadLifetime,
	}
	var encrypted string
	if err := s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT o.bucket, o.endpoint, o.kopia_repo_password_enc, b.owner_keeps_key OR b.server_key
			FROM stack_backup_stores o JOIN stack_backup_schedules b ON b.tenant_id = o.tenant_id AND b.stack_id = o.stack_id AND b.node_ref = o.node_ref
			WHERE o.tenant_id = $1 AND o.stack_id = $2 AND o.node_ref = '' AND o.wiped_at IS NULL AND o.wipe_after IS NULL
		`, home.TenantID, home.StackID).Scan(&store.Bucket, &store.Endpoint, &encrypted, &store.OwnerHasKey)
	}); err != nil {
		return nil, fmt.Errorf("read the store of the home: %w", err)
	}
	if store.OwnerHasKey {
		return nil, managedstackkit.ErrOwnerKeepsKey
	}
	var err error
	if store.Password, err = s.encryptor.Decrypt(encrypted); err != nil {
		return nil, errors.New("the key of the home's copies does not decrypt")
	}
	return managedstackkit.SealHomeRestore(ctx, s.provider, store, func(tokenID string, _ time.Time) error { return issued(tokenID) })
}

// EndReadAccess implements jobs.SupportReplacementCopies.
func (s *Service) EndReadAccess(ctx context.Context, tokenID string) error {
	return s.provider.RevokeToken(ctx, tokenID)
}

// HandOverStore implements jobs.SupportReplacementCopies. A store without an
// access keeps its copies and their key (Custodian.Ensure), and what the old
// server proved about itself goes with its access.
func (s *Service) HandOverStore(ctx context.Context, tenantID, stackID string) error {
	var tokenID string
	var revoked bool
	if err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT token_id, token_revoked_at IS NOT NULL FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' AND wiped_at IS NULL`,
			tenantID, stackID).Scan(&tokenID, &revoked)
	}); err != nil {
		return fmt.Errorf("read the store of the home: %w", err)
	}
	if revoked {
		return nil
	}
	if err := s.provider.RevokeToken(ctx, tokenID); err != nil {
		return fmt.Errorf("end the old server's access to the copies: %w", err)
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_backup_stores SET token_revoked_at = now(),
			custody_attestation_evidence = NULL, attested_at = NULL,
			recipient_owner_public_key = NULL, recipient_owner_key_id = NULL, recipient_fingerprint = NULL, recipient_generation = NULL,
			recipient_site_ref = NULL, recipient_node_ref = NULL, recipient_pinned_at = NULL,
			node_backup_target_ref = NULL, node_custody_attestation_ref = NULL, node_binding_recorded_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' AND token_id = $3`, tenantID, stackID, tokenID)
		return err
	})
}

// RetireServer implements jobs.SupportReplacementCopies.
func (s *Service) RetireServer(ctx context.Context, tenantID string, gone jobs.SupportReplacementGoneServer) error {
	var worker string
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(worker_id, '') FROM servers WHERE tenant_id = $1 AND id = $2`, tenantID, gone.ServerID).Scan(&worker)
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if worker == "" {
		worker = runtimeidentity.LeaseRuntimeAgentID(tenantID, gone.LeaseID)
	}
	return s.guards.RevokeGuardAccess(ctx, tenantID, worker, time.Now())
}

var _ jobs.SupportReplacementCopies = (*Service)(nil)
