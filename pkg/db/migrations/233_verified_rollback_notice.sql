-- Keep the existing partial index for unresolved and failed updates. The
-- rollback sweep only needs rows without a matching durable notice.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE INDEX app_update_pending_rollback_notice ON app_update_policy_claims (id) INCLUDE (tenant_id)
    WHERE status = 'rolled_back' AND notice_enqueued_for IS DISTINCT FROM status
      AND notice_enqueued_for IS DISTINCT FROM 'rolled_back:blocked';
