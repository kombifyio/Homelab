-- 265_ril_incidents.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- Tenant-isolated deduplicated incident store for adopted Home Assistant RIL
-- incidents (AP16.1, K37 / K39 / K41). Stores no credentials or tokens:
-- only tenant/server/service/container identity, episode state, readback lock
-- status, functional-check status, and bounded prior episode summaries.

SET LOCAL lock_timeout = '5s';

CREATE TABLE ril_incidents (
    tenant_id TEXT NOT NULL,
    incident_key TEXT NOT NULL,
    owner_subject_id TEXT NOT NULL,
    server_id TEXT NOT NULL,
    service_id TEXT NOT NULL,
    container_id TEXT NOT NULL DEFAULT '',
    episode_id TEXT NOT NULL,
    status TEXT NOT NULL,
    action_card_id TEXT NOT NULL DEFAULT '',
    last_execution_id TEXT NOT NULL DEFAULT '',
    readback_required BOOLEAN NOT NULL DEFAULT FALSE,
    functional_check_status TEXT NOT NULL DEFAULT 'not_run',
    recurrence_count INTEGER NOT NULL DEFAULT 0,
    state_json JSONB NOT NULL,
    opened_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    closed_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, incident_key),
    FOREIGN KEY (tenant_id, server_id) REFERENCES servers (tenant_id, id) ON DELETE CASCADE
);

CREATE INDEX idx_ril_incidents_tenant_server_service
    ON ril_incidents (tenant_id, server_id, service_id, updated_at DESC);

CREATE INDEX idx_ril_incidents_tenant_action_card
    ON ril_incidents (tenant_id, action_card_id)
    WHERE action_card_id <> '';

CREATE INDEX idx_ril_incidents_tenant_active
    ON ril_incidents (tenant_id, status, updated_at DESC)
    WHERE status <> 'closed';

ALTER TABLE ril_incidents ENABLE ROW LEVEL SECURITY;
ALTER TABLE ril_incidents FORCE ROW LEVEL SECURITY;

CREATE POLICY ril_incidents_tenant_isolation ON ril_incidents
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Hosted application logins see and change only the verified organisation's
-- rows (Constitution 14); runtime system logins (Guard inventory projection)
-- and self-hosted roles remain bounded by ril_incidents_tenant_isolation.
CREATE POLICY ril_incidents_verified_org ON ril_incidents
    AS RESTRICTIVE FOR ALL TO PUBLIC
    USING (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()))
    WITH CHECK (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()));

GRANT SELECT, INSERT, UPDATE, DELETE ON ril_incidents TO techstack_application;
