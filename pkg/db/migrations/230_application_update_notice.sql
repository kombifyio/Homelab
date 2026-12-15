-- A claim is itself the durable source of any automatic update alert. Mark
-- the specific outcome only when both delivery intents have been recorded.
-- A later failed rollback after an unknown outcome needs its own notice.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE app_update_policy_claims ADD COLUMN notice_enqueued_for text;

CREATE INDEX app_update_pending_notice ON app_update_policy_claims (id)
    WHERE status IN ('outcome_unknown', 'rollback_failed')
      AND notice_enqueued_for IS DISTINCT FROM status;
