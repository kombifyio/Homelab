-- 216_monitoring_alert_states.additive.sql
--
-- Persists AlertEngine evaluation state per (tenant_id, server_id, rule_name)
-- so firing alerts, pending For-duration timers, and PromQL labels survive
-- process restarts and stay isolated per tenant and per server.
--
-- Row security: forced tenant isolation (app.tenant_id). Every read and write
-- runs inside db.BeginTenantTransaction.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE monitoring_alert_states (
    tenant_id text NOT NULL REFERENCES techstack_tenants(id) ON DELETE CASCADE,
    server_id text NOT NULL DEFAULT '',
    rule_name text NOT NULL,
    severity text NOT NULL,
    message text NOT NULL,
    active boolean NOT NULL DEFAULT false,
    value double precision NOT NULL DEFAULT 0,
    labels jsonb NOT NULL DEFAULT '{}'::jsonb,
    active_since timestamptz,
    fired_at timestamptz,
    last_eval timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, server_id, rule_name),
    CHECK (BTRIM(rule_name) <> ''),
    CHECK (BTRIM(severity) <> ''),
    CHECK (jsonb_typeof(labels) = 'object')
);

CREATE INDEX monitoring_alert_states_tenant_active_idx
    ON monitoring_alert_states (tenant_id, active)
    WHERE active = true;

ALTER TABLE monitoring_alert_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE monitoring_alert_states FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON monitoring_alert_states
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON monitoring_alert_states TO techstack_application;
