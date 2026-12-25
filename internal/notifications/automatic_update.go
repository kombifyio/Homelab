package notifications

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// A committed claim is durable work even when its job observer never ran.
// Keep notification failures independent of the breaker and job recovery.
func (o *Outbox) RunAutomaticUpdateNotices(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var alerts, reads string
	for ctx.Err() == nil {
		pageCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		var err, readErr error
		alerts, err = o.automaticUpdatePage(pageCtx, alerts, initialAlert)
		cancel()
		// A long list of unconfirmed holds must not delay new alerts.
		readCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		reads, readErr = o.automaticUpdatePage(readCtx, reads, observedRelease)
		stop()
		err = errors.Join(err, readErr)
		if err != nil && ctx.Err() == nil {
			// Aggregate by page. Never log the recipient, payload or SQL details.
			reason := "storage_unavailable"
			switch {
			case errors.Is(err, errNoticeBinding):
				reason = "owner_or_job_binding_unavailable"
			case errors.Is(err, errNoticeChannel):
				reason = "outbox_channel_failed_or_mismatched"
			case errors.Is(err, context.DeadlineExceeded):
				reason = "time_budget"
			}
			o.logger.Warn("automatic_update_notice_deferred", "reason", reason)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

const noticePageSize = 32

type noticePass int

const (
	initialAlert noticePass = iota
	observedRelease
)

// A success and an update that did not start are news of the day: claims from
// before this notice existed stay silent.
// The original alert and its follow-up share one claim lock. A subsequent
// rollback failure always gets its own alert, even after an observation.
func (p noticePass) pending() string {
	if p == observedRelease {
		return `status='outcome_unknown' AND notice_enqueued_for='outcome_unknown'`
	}
	return `((status IN ('outcome_unknown','rollback_failed') AND notice_enqueued_for IS DISTINCT FROM status
  AND (status<>'outcome_unknown' OR notice_enqueued_for IS DISTINCT FROM 'outcome_unknown:observed'))
  OR (status='rolled_back' AND notice_enqueued_for IS DISTINCT FROM status
   AND notice_enqueued_for IS DISTINCT FROM 'rolled_back:blocked')
  OR ((status='updated' OR (status='refused' AND reason='checkpoint_failed'))
   AND notice_enqueued_for IS NULL AND updated_at>now()-interval '1 day'))`
}

type noticeClaim struct{ tenantID, id string }

var (
	errNoticeBinding = errors.New("notifications: automatic update binding unavailable")
	errNoticeChannel = errors.New("notifications: automatic update channel failed or mismatched")
)

// Only opaque routing IDs leave the claim directory. Advance past a broken
// binding or busy row, then revisit it on the next sweep. Release the pool
// connection before starting a tenant transaction, including on small pools.
func (o *Outbox) automaticUpdatePage(ctx context.Context, after string, pass noticePass) (string, error) {
	rows, err := tenantcontext.Database(ctx, o.db).QueryContext(ctx, `SELECT tenant_id,id FROM app_update_policy_claims
  WHERE id>$1 AND `+pass.pending()+` ORDER BY id LIMIT $2`, after, noticePageSize)
	if err != nil {
		return after, err
	}
	defer rows.Close()
	page := make([]noticeClaim, 0, noticePageSize)
	for rows.Next() {
		var c noticeClaim
		if err := rows.Scan(&c.tenantID, &c.id); err != nil {
			return after, err
		}
		page = append(page, c)
	}
	if err := rows.Err(); err != nil {
		return after, err
	}
	var firstErr error
	for _, c := range page {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		itemCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := o.enqueueAutomaticUpdate(itemCtx, c, pass)
		cancel()
		after = c.id
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(page) < noticePageSize {
		after = ""
	}
	return after, firstErr
}

func (o *Outbox) enqueueAutomaticUpdate(ctx context.Context, c noticeClaim, pass noticePass) error {
	tx, err := tenantcontext.Begin(ctx, o.db, nil, c.tenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, `SELECT status FROM app_update_policy_claims
  WHERE tenant_id=$1 AND id=$2 AND `+pass.pending()+` FOR UPDATE SKIP LOCKED`, c.tenantID, c.id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Recheck the initiating owner against current membership of the service
	// in the stack and server. An update failure can leave the service stopped
	// or unhealthy and the policy may have been switched off since dispatch.
	n := ApplicationUpdateNotice{TenantID: c.tenantID, JobID: c.id, Result: state, Automatic: true}
	if state == "outcome_unknown" {
		n.Result = "unresolved"
	}
	err = loadUpdateRecipient(ctx, tx, &n, true)
	if errors.Is(err, sql.ErrNoRows) {
		return errNoticeBinding
	}
	if err != nil {
		return err
	}
	if state == "updated" {
		n.Change = o.ApplicationChange(n.image, n.PriorVersion, n.TargetVersion)
	}
	events := n.Events()
	if state == "rolled_back" {
		events = n.rollbackEvents()
		if err := supersedeUnresolved(ctx, tx, n); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SAVEPOINT rollback_channels"); err != nil {
			return err
		}
	}
	if pass == observedRelease {
		events, err = observedUpdateEvents(ctx, tx, n)
		if err != nil || len(events) == 0 {
			return err
		}
		state = "outcome_unknown:observed"
	}
	// Without both versions a success has no line to say. The recipient was
	// checked above, so the claim is handled and not looked at again.
	if len(events) == 0 && (state != "updated" || !n.complete()) {
		return ErrRecipientRequired
	}
	var failed, suppressed bool
	for _, event := range events {
		if pass == observedRelease {
			// A missing or terminal alert suppresses only its own channel. The other
			// channel can still reach its owner and must not be rolled back.
			var previous string
			err := tx.QueryRowContext(ctx, `SELECT CASE WHEN tenant_id=$2 AND auth0_user_id=$3 AND topic_slug=$4
       AND COALESCE(payload_json->>'_delivery_channel','in_app')=$5
       AND payload_json#>>'{_activity_envelope,event_key}'='application.update.unresolved'
       AND payload_json->>'job_id'=$6 AND payload_json->>'service_id'=$7
      THEN status ELSE 'mismatch' END FROM techstack_notification_outbox WHERE idempotency_key=$1 FOR SHARE`,
				event.AfterDeliveryKey, event.TenantID, event.Auth0UserID, event.Topic, event.Channel, n.JobID, n.ServiceID).Scan(&previous)
			if errors.Is(err, sql.ErrNoRows) || previous == "failed" {
				suppressed = true
				continue
			}
			if err != nil {
				return err
			}
			if previous == "mismatch" {
				return errNoticeChannel
			}
		}
		if err := o.EnqueueTx(ctx, tx, event); err != nil {
			return err
		}
		if state == "rolled_back" {
			status, err := o.rollbackChannel(ctx, tx, event)
			if errors.Is(err, errNoticeChannel) {
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT rollback_channels"); err != nil {
					return err
				}
				return blockRollbackNotice(ctx, tx, c)
			}
			if err != nil {
				return err
			}
			failed = failed || status == "failed"
			continue
		}
		if pass == observedRelease {
			status, err := o.observationChannel(ctx, tx, event)
			if err != nil {
				return err
			}
			failed = failed || status == "failed"
			continue
		}
		// An idempotency collision alone is not proof of the right recipient
		// or channel. Preserve the outbox's retry limit on terminal failures.
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM techstack_notification_outbox
  WHERE idempotency_key=$1 AND tenant_id=$2 AND auth0_user_id=$3 AND topic_slug=$4
   AND COALESCE(payload_json->>'_delivery_channel','in_app')=$5 FOR SHARE`,
			event.IdempotencyKey, event.TenantID, event.Auth0UserID, event.Topic, event.Channel).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return errNoticeChannel
		}
		if err != nil {
			return err
		}
		failed = failed || status == "failed"
	}
	if failed {
		if state == "rolled_back" {
			return blockRollbackNotice(ctx, tx, c)
		}
		// Keep any missing sibling channel and surface the failed one.
		if err := tx.Commit(); err != nil {
			return err
		}
		return errNoticeChannel
	}
	// No outcome, lease, breaker, or authority timestamps change here.
	if _, err = tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET notice_enqueued_for=$3
  WHERE tenant_id=$1 AND id=$2`, c.tenantID, c.id, state); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if suppressed {
		return errNoticeChannel
	}
	return nil
}

// The name and image of the service row v, as the inventory records them.
const applicationNameSQL = `COALESCE(NULLIF(btrim(v.metadata_json->>'application_display_name'),''),v.name),
   COALESCE(v.metadata_json->>'image','')`

// ApplicationIdentity reads the name and the image of one application.
func (o *Outbox) ApplicationIdentity(ctx context.Context, tenantID, serviceID string) (name, image string, err error) {
	if o == nil || o.db == nil {
		return "", "", errors.New("notifications: outbox database not configured")
	}
	tx, err := tenantcontext.Begin(ctx, o.db, &sql.TxOptions{ReadOnly: true}, tenantID)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT `+applicationNameSQL+` FROM services v WHERE v.tenant_id=$1 AND v.id=$2`, tenantID, serviceID).Scan(&name, &image)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return name, image, err
}

func loadUpdateRecipient(ctx context.Context, tx *sql.Tx, n *ApplicationUpdateNotice, lock bool) error {
	query := `
  SELECT w.owner_subject_id,v.id,j.payload_json->>'use_case',j.payload_json->>'application_version',
   CASE WHEN c.reason ~ '^[a-z][a-z0-9_]{0,79}$' THEN c.reason ELSE '' END,
   COALESCE(j.result_json#>>'{application_update_outcome,prior,version}',''),` + applicationNameSQL + `
  FROM app_update_policy_claims c
  JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id AND j.type='stackkit_lifecycle'
  JOIN servers s ON s.tenant_id=c.tenant_id AND s.id=c.server_id AND s.stack_id=j.stack_id
  JOIN stacks k ON k.tenant_id=c.tenant_id AND k.id=s.stack_id AND k.owner_subject_id=s.owner_subject_id
  JOIN workers w ON w.tenant_id=c.tenant_id AND w.id=s.worker_id AND w.stack_id=s.stack_id
   AND w.owner_subject_id=s.owner_subject_id AND w.capabilities_json->>'server_id'=s.id
  JOIN services v ON v.tenant_id=c.tenant_id AND v.server_id=s.id AND v.stack_id=k.id
   AND v.id=j.payload_json->>'service_id' AND v.service_key=j.payload_json->>'service_key'
  WHERE c.tenant_id=$1 AND c.id=$2 AND k.deleted_at IS NULL AND s.decommissioned_at IS NULL
   AND w.owner_subject_id<>'' AND w.approved AND lower(w.status) NOT IN ('rejected','revoked')
   AND j.payload_json @> jsonb_build_object(
    'operation','application_update','automatic_policy_authorized',true,'owner_approved',false,
    'automatic_policy_claim_id',c.id,'durable_job_id',c.id,'tenant_id',c.tenant_id,
    'owner_id',w.owner_subject_id,'managed_runtime_server_id',s.id,'stackkit_instance_id',k.stackkit_instance_id,
    'agent_id',COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id',''),w.id),
    'workload_ref',c.workload_ref,'application_digest',c.target_index_digest,
    'expected_old_platform_manifest_digest',c.expected_old_platform_manifest_digest,
    'automatic_execute_before',to_char(c.execute_before AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'))`
	if n.Result == "rolled_back" {
		query += verifiedRollback
	}
	if lock {
		query += " FOR SHARE OF j,s,k,w,v"
	}
	return tx.QueryRowContext(ctx, query, n.TenantID, n.JobID).Scan(&n.OwnerID, &n.ServiceID, &n.UseCase, &n.TargetVersion, &n.ReasonCode,
		&n.PriorVersion, &n.Name, &n.image)
}
