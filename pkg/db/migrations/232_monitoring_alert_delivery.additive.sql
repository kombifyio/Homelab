-- Stage each outbox write with the alert transition under the existing
-- tenant policy. Empty defaults keep prior runtimes and active timers valid.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE monitoring_alert_states
    ADD COLUMN pending_deliveries jsonb NOT NULL DEFAULT '{}';
ALTER TABLE monitoring_alert_states
    ADD COLUMN delivery_revision bigint NOT NULL DEFAULT 0;
