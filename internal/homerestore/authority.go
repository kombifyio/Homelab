package homerestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/managedstackkit"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const maximumError = 1000

// errSuperseded ends a worker whose restore another attempt carries out by now.
var errSuperseded = errors.New("the restore is no longer the one this job carries out")

// Pending implements jobs.HomeRestoreAuthority.
func (s *Service) Pending(ctx context.Context, tenantID, stackID, jobID, serverID string) (*jobs.HomeRestoreRun, error) {
	var run *jobs.HomeRestoreRun
	goesOn := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var id, oldServer, server, copyState string
		var closed, opened, restored sql.NullTime
		var copyGoes, underWay bool
		var attempt int
		err := tx.QueryRowContext(ctx, `
			SELECT r.id, r.old_server_id, r.server_id, r.old_server_closed_at, r.opened_at, r.data_restored_at,
				COALESCE(r.store_wipe_after <= now() + interval '5 minutes', false), `+planStateSQL+`,
				r.attempts, r.job_id = $3 AND r.server_id = $4 AND r.opened_attempt = r.attempts AND r.last_error = '' AND r.data_restored_at IS NULL
			FROM stack_home_restores r
			LEFT JOIN stack_backup_schedules b ON b.tenant_id = r.tenant_id AND b.stack_id = r.stack_id AND b.node_ref = r.node_ref
			WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.state = 'open' FOR UPDATE OF r
		`, tenantID, stackID, jobID, serverID).Scan(&id, &oldServer, &server, &closed, &opened, &restored, &copyGoes, &copyState, &attempt, &underWay)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		switch {
		case err != nil:
			return err
		case serverID == "" || jobID == "":
			return errors.New("the restore names no server or job")
		case !closed.Valid || oldServer == serverID:
			return errors.New("the lost server of this home is not cut off yet; continue the restore first")
		case copyGoes:
			return &Refusal{Reason: ReasonNoCopy}
		}
		if reason := planStops(copyState); reason != "" {
			return &Refusal{Reason: reason}
		}
		sameServer := server == serverID
		run = &jobs.HomeRestoreRun{ID: id, TenantID: tenantID, StackID: stackID, JobID: jobID, ServerID: serverID,
			DataRestored: sameServer && restored.Valid, OutcomeUnknown: sameServer && opened.Valid}
		if underWay && jobs.AfterRestart(ctx) {
			// The server may still read the copy for this attempt: it keeps its
			// access and its number.
			run.Attempt, goesOn = attempt, true
			return nil
		}
		// Another server starts from the beginning: nothing is on it yet. The
		// number of the attempt fences every later step: a worker that lost this
		// job to another one has an older number. A plan that is back takes back
		// the end its copy was given for later.
		return tx.QueryRowContext(ctx, `
			UPDATE stack_home_restores SET attempts = attempts + 1, job_id = $3, server_id = $4, last_error = '', store_wipe_after = NULL, `+backupstore.ClearCopyRelease+`, store_given_up = false,
				opened_at = CASE WHEN server_id = $4 THEN opened_at END,
				data_restored_at = CASE WHEN server_id = $4 THEN data_restored_at END
			WHERE tenant_id = $1 AND id = $2
			RETURNING attempts
		`, tenantID, id, jobID, serverID).Scan(&run.Attempt)
	})
	if err != nil {
		return nil, err
	}
	if run != nil && !goesOn {
		// What an attempt before this one left behind, for example in a crash.
		s.endReadAccessNow(ctx, *run)
	}
	return run, nil
}

// planStateSQL is the state of the plan as Homelab read it last. It is empty
// where that is out of date: the plan was found to be back since (renewed).
const planStateSQL = `CASE WHEN b.terms_checked_at IS NULL THEN '' ELSE b.copy_state END`

// planStops says why a home's plan does not carry a restore, for the page and
// the set-up alike. Copies stay readable for a while after the end of a plan, a
// new server does not come with them.
func planStops(copyState string) string {
	switch copyState {
	case "included", "unknown", "":
		return ""
	case "paused":
		return ReasonSubscriptionPaused
	default:
		return ReasonSubscriptionEnded
	}
}

// Open implements jobs.HomeRestoreAuthority. The record and the notice to the
// Owner are one transaction: no notice, no opening.
func (s *Service) Open(ctx context.Context, run jobs.HomeRestoreRun) error {
	link := "/dashboard?restore=" + url.QueryEscape(run.StackID)
	return s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		var copyAt time.Time
		var owner, name string
		err := tx.QueryRowContext(ctx, `
			UPDATE stack_home_restores r SET opened_at = now(), opened_attempt = r.attempts
			FROM stacks s
			WHERE r.tenant_id = $1 AND r.id = $2 AND r.job_id = $3 AND r.attempts = $4 AND r.state = 'open'
				AND s.tenant_id = r.tenant_id AND s.id = r.stack_id AND s.deleted_at IS NULL
			RETURNING r.home_record_at, s.owner_subject_id, s.name
		`, run.TenantID, run.ID, run.JobID, run.Attempt).Scan(&copyAt, &owner, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return errSuperseded
		}
		if err != nil {
			return err
		}
		return s.outbox.EnqueueTx(ctx, tx, notifications.ProductEvent{
			Topic: noticeTopic, Channel: "in_app", Auth0UserID: owner, TenantID: run.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:home-restore:%s:%d", run.ID, run.Attempt),
			SourceApp:      noticeSourceApp, EventKey: noticeEventKey, SubjectRef: "kit_deployment:" + run.StackID,
			DeepLink: link, GroupKey: "home-restore:" + run.ID, Priority: "high",
			Payload: map[string]any{
				"subject": "kombify opened the copy of " + name,
				"body": "You started the restore of this home. kombify opened its copy of " + copyAt.UTC().Format("2 January 2006, 15:04 UTC") +
					" to put it on the new server.",
				"stack_id": run.StackID, "restore_id": run.ID, "copy_at": copyAt.UTC().Format(time.RFC3339),
				"occurred_at": time.Now().UTC().Format(time.RFC3339Nano), "link_url": link,
			},
		})
	})
}

// Seal implements jobs.HomeRestoreAuthority. It serves only the attempt that
// has told the Owner of this opening.
func (s *Service) Seal(ctx context.Context, run jobs.HomeRestoreRun, recipient jobs.HomeRestoreRecipient) ([]byte, error) {
	store := managedstackkit.HomeRestoreStore{
		TenantID: run.TenantID, RestoreID: run.ID, SiteRef: recipient.SiteRef, NodeRef: recipient.NodeRef,
		RecipientKey: recipient.Public, Challenge: recipient.Challenge, Lifetime: jobs.HomeRestoreReadLifetime,
	}
	var encrypted string
	err := s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT r.store_bucket, r.store_endpoint, r.store_password_enc, COALESCE(b.owner_keeps_key OR b.server_key, false)
			FROM stack_home_restores r
			LEFT JOIN stack_backup_schedules b ON b.tenant_id = r.tenant_id AND b.stack_id = r.stack_id AND b.node_ref = r.node_ref
			WHERE r.tenant_id = $1 AND r.id = $2 AND r.job_id = $3 AND r.attempts = $4 AND r.opened_attempt = $4 AND r.state = 'open'
		`, run.TenantID, run.ID, run.JobID, run.Attempt).Scan(&store.Bucket, &store.Endpoint, &encrypted, &store.OwnerHasKey)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errSuperseded
	}
	if err != nil {
		return nil, fmt.Errorf("read the store of the home: %w", err)
	}
	if store.OwnerHasKey {
		return nil, managedstackkit.ErrOwnerKeepsKey
	}
	// At most one access exists at a time.
	if err := s.endReadAccess(ctx, run); err != nil {
		return nil, err
	}
	if store.Password, err = s.encryptor.Decrypt(encrypted); err != nil {
		return nil, errors.New("the key of the home's copies does not decrypt")
	}
	return managedstackkit.SealHomeRestore(ctx, s.provider, store, func(tokenID string, expires time.Time) error {
		return s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE stack_home_restores SET read_token_id = $4, read_token_expires_at = $5
				WHERE tenant_id = $1 AND id = $2 AND job_id = $3 AND attempts = $6 AND state = 'open' AND read_token_id = ''`,
				run.TenantID, run.ID, run.JobID, tokenID, expires.UTC(), run.Attempt))
		})
	})
}

// endReadAccess revokes the read access a restore still has. A worker whose
// attempt is over reaches only its own access: the present attempt ended that
// one before it recorded another.
func (s *Service) endReadAccess(ctx context.Context, run jobs.HomeRestoreRun) error {
	var tokenID string
	err := s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT read_token_id FROM stack_home_restores WHERE tenant_id = $1 AND id = $2 AND job_id = $3 AND attempts = $4`,
			run.TenantID, run.ID, run.JobID, run.Attempt).Scan(&tokenID)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return errSuperseded
	}
	if err != nil {
		return fmt.Errorf("read the store access of the restore: %w", err)
	}
	if tokenID == "" {
		return nil
	}
	if err := s.provider.RevokeToken(ctx, tokenID); err != nil {
		return fmt.Errorf("end the store access of the restore: %w", err)
	}
	return s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET read_token_id = '', read_token_expires_at = NULL
			WHERE tenant_id = $1 AND id = $2 AND read_token_id = $3`, run.TenantID, run.ID, tokenID)
		return err
	})
}

// outcome is what the Owner reads about a finished restore. People appear as a
// number only.
type outcome struct {
	CopyAt           *time.Time  `json:"copy_at,omitempty"`
	Apps             []itemView  `json:"apps"`
	Photos           []itemView  `json:"photos"`
	Missing          []photoView `json:"missing"`
	DevicesSignedOut int         `json:"devices_signed_out"`
	PeopleSuspended  int         `json:"people_suspended"`
	// DeliverAgain counts the Wallet items the server needs once more.
	DeliverAgain int `json:"deliver_again"`
}

type itemView struct {
	App   string    `json:"app"`
	At    time.Time `json:"at"`
	Bytes int64     `json:"bytes"`
}

func outcomeOf(evidence *stackkitcommand.HomeRestoreEvidence) outcome {
	items := func(source []stackkitcommand.HomeRestoreItem) []itemView {
		views := make([]itemView, 0, len(source))
		for _, item := range source {
			views = append(views, itemView{App: item.App, At: item.At.UTC(), Bytes: item.Bytes})
		}
		return views
	}
	result := outcome{Apps: items(evidence.Data), Photos: items(evidence.Photos), Missing: []photoView{},
		DevicesSignedOut: evidence.DevicesEnded, PeopleSuspended: len(evidence.PeopleSuspended), DeliverAgain: len(evidence.DeliverAgain)}
	if !evidence.Copy.At.IsZero() {
		at := evidence.Copy.At.UTC()
		result.CopyAt = &at
	}
	for _, missing := range evidence.Missing {
		result.Missing = append(result.Missing, photoView{App: missing.App, Reason: missing.Reason})
	}
	return result
}

// Close implements jobs.HomeRestoreAuthority. An access that cannot be revoked
// now does not undo a restored home: Complete tries again, then the hourly sweep
// of the stores (pkg/backupstore), and the provider ends it by itself at
// read_token_expires_at.
func (s *Service) Close(ctx context.Context, run jobs.HomeRestoreRun, evidence *stackkitcommand.HomeRestoreEvidence, failure string) error {
	result := []byte("{}")
	if evidence != nil {
		var err error
		if result, err = json.Marshal(outcomeOf(evidence)); err != nil {
			return err
		}
	}
	failure = strings.ToValidUTF8(failure[:min(len(failure), maximumError)], "")
	err := s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `
			UPDATE stack_home_restores SET last_error = $4,
				data_restored_at = CASE WHEN $5 THEN now() ELSE data_restored_at END,
				result = CASE WHEN $5 THEN $6::jsonb ELSE result END
			WHERE tenant_id = $1 AND id = $2 AND job_id = $3 AND attempts = $7 AND state = 'open'
		`, run.TenantID, run.ID, run.JobID, failure, evidence != nil, string(result), run.Attempt))
	})
	s.endReadAccessNow(ctx, run)
	return err
}

func (s *Service) endReadAccessNow(ctx context.Context, run jobs.HomeRestoreRun) {
	if err := s.endReadAccess(ctx, run); err != nil {
		slog.WarnContext(ctx, "home_restore_read_access_not_revoked", "restore_id", run.ID, "error", err)
	}
}

// Complete implements jobs.HomeRestoreAuthority. The first copy into the new
// store is due at once.
func (s *Service) Complete(ctx context.Context, run jobs.HomeRestoreRun) error {
	s.endReadAccessNow(ctx, run)
	return s.withTenant(ctx, run.TenantID, func(tx *sql.Tx) error {
		// The row of the copies comes first, as in everything that locks both.
		if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET next_due_at = now() WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = '' AND enabled`,
			run.TenantID, run.StackID); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(ctx, `
			UPDATE stack_home_restores SET state = 'restored', restored_at = now(), last_error = '', store_wipe_after = LEAST(store_wipe_after, $4)
			WHERE tenant_id = $1 AND id = $2 AND job_id = $3 AND attempts = $5 AND state = 'open' AND data_restored_at IS NOT NULL
		`, run.TenantID, run.ID, run.JobID, time.Now().UTC().Add(oldStoreKept), run.Attempt))
	})
}

func exactlyOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errSuperseded
	}
	return nil
}
