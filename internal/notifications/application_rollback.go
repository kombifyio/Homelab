package notifications

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

const rollbackMessageID = "homelab.application.update.rolled_back"

// A claim status or an observation of the previous image alone is not a
// settlement. Match the authority's finalized receipt to the original offer,
// installed service and bound host. A delayed notice must not require a live
// maintenance window or an unexpired grant.
const verifiedRollback = `
 AND c.status='rolled_back' AND v.management_state='managed'
 AND EXISTS (
   SELECT 1 FROM worker_identities wi
   CROSS JOIN LATERAL (SELECT j.payload_json->'automatic_update_dispatch' AS d,
     j.result_json->'application_update_outcome' AS r) proof
   WHERE wi.tenant_id=c.tenant_id AND wi.worker_id=w.id AND wi.state='bound'
    AND wi.revoked_at IS NULL AND wi.key_thumbprint<>'' AND wi.key_thumbprint=d->>'host_thumbprint'
    AND d @> jsonb_build_object('command_id',c.id,'tenant_id',c.tenant_id,
      'server_id',c.server_id,'stack_id',j.stack_id,'instance_id',k.stackkit_instance_id,
      'workload_ref',c.workload_ref,'agent_id',j.payload_json->>'agent_id')
    AND d->>'offered_at'<>'' AND d->>'capability_id'<>''
    AND d->>'capability_sha256' ~ '^sha256:[0-9a-f]{64}$' AND d->>'payload_digest' ~ '^[0-9a-f]{64}$'
    AND j.result_json->'service_action_receipt' @> jsonb_build_object(
      'service_id',v.id,'kit_deployment_id',j.stack_id,'action','application_update',
      'version',j.payload_json->>'application_version','digest',c.target_index_digest)
    AND r->>'operation_id'<>'' AND r#>>'{prior,digest}' ~ '^sha256:[0-9a-f]{64}$'
    AND r#>>'{verified_runtime,observed_at}'<>''
    AND r @> jsonb_build_object('result','rolled_back','operation_state','finalized',
      'target_tested',true,'workload_ref',c.workload_ref,
      'target',jsonb_build_object('version',j.payload_json->>'application_version','digest',c.target_index_digest),
      'verified_runtime',jsonb_build_object('apiVersion','stackkit.application-update-runtime/v1',
        'operation_id',r->>'operation_id','workload_ref',c.workload_ref,'health','healthy',
        'image_digest',r#>>'{prior,digest}','platform_manifest_digest',c.expected_old_platform_manifest_digest))
 )`

// Called only by the automatic claim worker after the receipt and recipient
// checks. Clean manual rollbacks remain silent.
func (n ApplicationUpdateNotice) rollbackEvents() []ProductEvent {
	return n.events("Automatic update rolled back",
		"The previous version was restored and passed its health check. Automatic updates were paused. Open the application to review the update.",
		rollbackMessageID, "warning", "normal")
}

// Retire alerts and observations only for the same tenant, job, service,
// event and channel. A queued copy for a former owner must also stay private.
func supersedeUnresolved(ctx context.Context, tx *sql.Tx, n ApplicationUpdateNotice) error {
	_, err := tx.ExecContext(ctx, `UPDATE techstack_notification_outbox o
 SET status='failed',last_error='superseded by verified rollback',updated_at=now()
 FROM (VALUES ('unresolved'),('observed_prior'),('observed_target'),('observed_unresolved')) AS events(kind)
 CROSS JOIN (VALUES ('in_app'),('push')) AS channels(channel)
 WHERE o.idempotency_key='homelab:application-update:'||$2::text||':'||kind||':'||channel
   AND o.tenant_id=$1 AND o.topic_slug='application.update'
   AND o.payload_json->>'job_id'=$2 AND o.payload_json->>'service_id'=$3
   AND COALESCE(o.payload_json->>'_delivery_channel','in_app')=channel
   AND o.payload_json#>>'{_activity_envelope,event_key}'='application.update.'||kind
   AND o.status IN ('pending','retrying')`, n.TenantID, n.JobID, n.ServiceID)
	return err
}

// A conflicting idempotency key cannot be repaired by another sweep. Keep
// an explicit failure marker, distinct from acceptance of both channels.
func blockRollbackNotice(ctx context.Context, tx *sql.Tx, c noticeClaim) error {
	if _, err := tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET notice_enqueued_for='rolled_back:blocked'
  WHERE tenant_id=$1 AND id=$2 AND status='rolled_back'`, c.tenantID, c.id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return errNoticeChannel
}

// Validate the entire stored projection on an idempotency conflict and again
// at delivery. An earlier enqueue does not prove that the owner is still current.
func (o *Outbox) rollbackChannel(ctx context.Context, tx *sql.Tx, e ProductEvent) (string, error) {
	payload, err := o.outboxPayload(e)
	if err != nil {
		return "", err
	}
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM techstack_notification_outbox
  WHERE idempotency_key=$1 AND tenant_id=$2 AND auth0_user_id=$3 AND topic_slug=$4
   AND payload_json=$5::jsonb FOR SHARE`, e.IdempotencyKey, e.TenantID, e.Auth0UserID, e.Topic, string(payload)).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNoticeChannel
	}
	return status, err
}

func isRollbackNotice(e ProductEvent) bool {
	envelope, _ := e.Payload[activityEnvelopePayloadKey].(map[string]any)
	if activityEnvelopeString(envelope, "event_key") == "application.update.rolled_back" {
		return true
	}
	key := e.IdempotencyKey
	return strings.HasPrefix(key, "homelab:application-update:") &&
		(strings.HasSuffix(key, ":rolled_back:in_app") || strings.HasSuffix(key, ":rolled_back:push"))
}

func (o *Outbox) currentRollback(ctx context.Context, tx *sql.Tx, event ProductEvent) (bool, error) {
	if err := tenantcontext.ApplyTenant(ctx, tx, event.TenantID); err != nil {
		return false, err
	}
	job, _ := event.Payload["job_id"].(string)
	n := ApplicationUpdateNotice{TenantID: event.TenantID, JobID: job, Result: "rolled_back"}
	if err := loadUpdateRecipient(ctx, tx, &n, false); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	for _, e := range n.rollbackEvents() {
		if e.IdempotencyKey != event.IdempotencyKey {
			continue
		}
		_, err := o.rollbackChannel(ctx, tx, e)
		if errors.Is(err, errNoticeChannel) {
			return false, nil
		}
		return err == nil, err
	}
	return false, nil
}
