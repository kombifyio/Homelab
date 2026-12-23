package notifications

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Only the Guard report transaction writes a revision, digest and evidence.
// Read the last accepted sample from the job, never a partial attempt, raw
// command output or the shorter-lived command history. Project public fields
// inside tenant scope. A replacement installation cannot inherit a sample.
func observedUpdateEvents(ctx context.Context, tx *sql.Tx, n ApplicationUpdateNotice) ([]ProductEvent, error) {
	var kind, version, offered, authorityExp, issued, expires, observed string
	var now time.Time
	prefix := fmt.Sprintf("observe.%x.", sha256.Sum256([]byte(n.TenantID+"\x00"+n.JobID)))
	err := tx.QueryRowContext(ctx, `
 SELECT e->>'observation', COALESCE(e->>'version',''), d->>'offered_at', d->>'authority_expires_at',
  r->>'issued_at', r->>'expires_at', e->>'observed_at', clock_timestamp()
 FROM app_update_policy_claims c
 JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id
 JOIN servers s ON s.tenant_id=c.tenant_id AND s.id=c.server_id
 JOIN worker_identities wi ON wi.tenant_id=c.tenant_id AND wi.worker_id=s.worker_id
 JOIN services v ON v.tenant_id=c.tenant_id AND v.server_id=s.id AND v.id=$3
 CROSS JOIN LATERAL (SELECT j.payload_json->'automatic_update_dispatch' AS d) original
 CROSS JOIN LATERAL (SELECT d#>'{observations,-1}' AS r,
  CASE WHEN jsonb_typeof(d->'observations')='array' THEN jsonb_array_length(d->'observations') END AS attempts) sample
 CROSS JOIN LATERAL (SELECT r->'evidence' AS e) measured
 WHERE c.tenant_id=$1 AND c.id=$2 AND c.status='outcome_unknown'
  AND v.management_state='managed' AND wi.state='bound' AND wi.revoked_at IS NULL
  AND d->>'host_thumbprint'=wi.key_thumbprint AND wi.key_thumbprint<>''
  AND d->>'command_id'=c.id AND d->>'server_id'=c.server_id AND d->>'stack_id'=j.stack_id
  AND d->>'tenant_id'=c.tenant_id AND d->>'workload_ref'=c.workload_ref
  AND d->>'agent_id'=j.payload_json->>'agent_id' AND d->>'instance_id'=j.payload_json->>'stackkit_instance_id'
  AND d->>'offered_at'<>'' AND d->>'authority_expires_at'<>'' AND d->>'payload_digest' ~ '^[0-9a-f]{64}$'
  AND attempts BETWEEN 1 AND 3 AND r->>'command_id'=$4::text||attempts::text
  AND r->>'issued_at'<>'' AND r->>'expires_at'<>'' AND e->>'observed_at'<>''
  AND r->>'revision' ~ '^[1-9][0-9]*$' AND r->>'worker_generation' ~ '^[0-9]+$'
  AND r->>'payload_digest' ~ '^[0-9a-f]{64}$' AND r->>'result_digest' ~ '^[0-9a-f]{64}$'
  AND e->>'apiVersion'='stackkit.application-release-observation/v1'
  AND e->>'capability_sha256'=d->>'capability_sha256' AND d->>'capability_sha256' ~ '^sha256:[0-9a-f]{64}$'
  AND (
   (e->>'observation'='unresolved' AND attempts=3 AND NOT (e ? 'runtime' OR e ? 'version') AND e->>'reason_code'<>'')
   OR (
    e->>'capability_id'=d->>'capability_id' AND d->>'capability_id'<>''
    AND e->>'node_ref'=d->>'node_ref' AND d->>'node_ref'<>'' AND e->>'workload_ref'=c.workload_ref
    AND e->>'use_case'=j.payload_json->>'use_case' AND e->>'target_digest'=c.target_index_digest
    AND e#>>'{runtime,health}'='healthy' AND e#>>'{runtime,os}'=d#>>'{release,platform_os}'
    AND e#>>'{runtime,architecture}'=d#>>'{release,platform_arch}' AND NOT (e ? 'reason_code')
    AND e->>'version' ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$'
    AND (
     (e->>'observation'='target_running' AND e->>'operation_state' IN ('checkpointed','finalized')
      AND e->>'version'=j.payload_json->>'application_version'
      AND e#>>'{runtime,platform_manifest_digest}'=c.target_platform_manifest_digest)
     OR (e->>'observation'='prior_running' AND e->>'operation_state' IN ('rolled-back','finalized')
      AND e#>>'{runtime,platform_manifest_digest}'=c.expected_old_platform_manifest_digest)
    )
   )
  )`, n.TenantID, n.JobID, n.ServiceID, prefix).Scan(&kind, &version, &offered, &authorityExp, &issued, &expires, &observed, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sample, e1 := time.Parse(time.RFC3339Nano, observed)
	first, e2 := time.Parse(time.RFC3339Nano, issued)
	last, e3 := time.Parse(time.RFC3339Nano, expires)
	offeredAt, e4 := time.Parse(time.RFC3339Nano, offered)
	authorityExpires, e5 := time.Parse(time.RFC3339Nano, authorityExp)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil ||
		sample.IsZero() || offeredAt.IsZero() || !offeredAt.Before(authorityExpires) ||
		first.Before(authorityExpires) || sample.Before(first) || !sample.Before(last) ||
		sample.After(now) || last.Sub(first) > time.Minute {
		return nil, errNoticeBinding
	}
	return n.checkedEvents(kind, version, sample.UTC()), nil
}

// Keep the original incident and correct order independently on each channel.
// No read, even of a healthy prior image, establishes how the update ended.
func (n ApplicationUpdateNotice) checkedEvents(kind, version string, at time.Time) []ProductEvent {
	if !stackkitcommand.ValidApplicationUseCase(n.UseCase) {
		return nil
	}
	var result, description string
	switch kind {
	case "target_running":
		result, description = "observed_target", "the requested version"
	case "prior_running":
		result, description = "observed_prior", "the previous version"
	case "unresolved":
		result = "observed_unresolved"
	default:
		return nil
	}
	when := at.Format("02 Jan 2006 at 15:04:05 UTC")
	body := fmt.Sprintf("On %s, Guard could not confirm which version of %s was running.", when, n.UseCase)
	if kind != "unresolved" {
		body = fmt.Sprintf("On %s, Guard saw %s %s (%s) running.", when, n.UseCase, version, description)
	}
	body += " The update result is still unknown. Open Services to review the application."
	events := n.Events()
	for i := range events {
		event := &events[i]
		event.AfterDeliveryKey = event.IdempotencyKey
		event.IdempotencyKey = fmt.Sprintf("homelab:application-update:%s:%s:%s", n.JobID, result, event.Channel)
		event.GroupKey = "homelab:application-update:check:" + n.JobID
		event.EventKey = "application.update." + result
		event.Priority = "normal"
		event.Payload = map[string]any{"subject": "Application update check", "body": body,
			"service_id": n.ServiceID, "use_case": n.UseCase, "job_id": n.JobID,
			"link_url": event.DeepLink, "observed_at": at.Format(time.RFC3339Nano)}
		if version != "" {
			event.Payload["observed_version"] = version
		}
	}
	return events
}

// Validate the entire stored projection (including webOrigin-resolved links and
// envelope fields) on an idempotency conflict and again at delivery.
func (o *Outbox) observationChannel(ctx context.Context, tx *sql.Tx, e ProductEvent) (string, error) {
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

func isObservationNotice(e ProductEvent) bool {
	if e.Topic == "application.update" && strings.HasPrefix(e.EventKey, "application.update.observed_") {
		return true
	}
	if !strings.HasPrefix(e.IdempotencyKey, "homelab:application-update:") {
		return false
	}
	for _, suffix := range []string{
		":observed_target:in_app", ":observed_target:push",
		":observed_prior:in_app", ":observed_prior:push",
		":observed_unresolved:in_app", ":observed_unresolved:push",
	} {
		if strings.HasSuffix(e.IdempotencyKey, suffix) {
			return true
		}
	}
	return false
}

// A queued check can outlive an ownership change or resolution. Rebuild its
// public projection at delivery and refuse stale or crossed outbox entries.
// No share locks here. Enqueue takes the claim before the outbox row, and
// this transaction already holds the outbox row.
func (o *Outbox) currentObservation(ctx context.Context, tx *sql.Tx, event ProductEvent) (bool, error) {
	if strings.TrimSpace(event.TenantID) == "" || strings.TrimSpace(event.Auth0UserID) == "" {
		return false, nil
	}
	job, _ := event.Payload["job_id"].(string)
	if strings.TrimSpace(job) == "" {
		return false, nil
	}
	if err := tenantcontext.ApplyTenant(ctx, tx, event.TenantID); err != nil {
		return false, err
	}
	n := ApplicationUpdateNotice{TenantID: event.TenantID, JobID: job, Result: "unresolved"}
	if err := loadUpdateRecipient(ctx, tx, &n, false); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if n.OwnerID != event.Auth0UserID {
		return false, nil
	}
	events, err := observedUpdateEvents(ctx, tx, n)
	if errors.Is(err, errNoticeBinding) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, expected := range events {
		if expected.IdempotencyKey != event.IdempotencyKey {
			continue
		}
		_, err := o.observationChannel(ctx, tx, expected)
		if errors.Is(err, errNoticeChannel) {
			return false, nil
		}
		return err == nil, err
	}
	return false, nil
}
