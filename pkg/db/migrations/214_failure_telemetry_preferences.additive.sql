SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE failure_telemetry_preferences (
    tenant_id text NOT NULL REFERENCES techstack_tenants(id) ON DELETE CASCADE,
    subject_id text NOT NULL,
    enabled boolean NOT NULL,
    PRIMARY KEY (tenant_id, subject_id)
);

ALTER TABLE failure_telemetry_preferences ENABLE ROW LEVEL SECURITY;
ALTER TABLE failure_telemetry_preferences FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON failure_telemetry_preferences
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE POLICY failure_telemetry_verified_subject ON failure_telemetry_preferences
    AS RESTRICTIVE FOR ALL TO PUBLIC
    USING (session_user NOT IN ('techstack_application', 'homelab_application') OR
        (tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject())))
    WITH CHECK (session_user NOT IN ('techstack_application', 'homelab_application', 'techstack_runtime_system', 'homelab_runtime_system') OR
        (tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject())));
