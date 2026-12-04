-- 221_security_update_policies.additive.sql
--
-- The customer's security-update authorization (platform-d298i3): one tenant
-- default (server_id = '') and optional per-server overrides. A missing row
-- means the default tier `off`. The CHECK admits only the tiers a customer may
-- select; the modelled tiers opt_out_cvss7 and break_glass cannot be stored.
-- Storing a tier authorizes no remote action by itself: every remote security
-- action also needs a recorded legal approval of its Terms tier
-- (pkg/securityupdate.AuthorizeRemoteAction).
--
-- Row security: forced tenant isolation (app.tenant_id). Every read and write
-- runs inside the tenant transaction of the control-plane store.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE security_update_policies (
    tenant_id text NOT NULL REFERENCES techstack_tenants(id) ON DELETE CASCADE,
    server_id text NOT NULL DEFAULT '',
    tier text NOT NULL CHECK (tier IN ('off', 'advisory_only', 'automatic_checked_fixes')),
    set_by text NOT NULL DEFAULT '',
    set_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, server_id)
);

ALTER TABLE security_update_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE security_update_policies FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON security_update_policies
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Hosted application logins see and change only the verified organisation's
-- rows; the runtime system logins (Guard heartbeat evaluation) may read but
-- never write the customer's authorization.
CREATE POLICY security_update_policies_verified_org ON security_update_policies
    AS RESTRICTIVE FOR ALL TO PUBLIC
    USING (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()))
    WITH CHECK (session_user NOT IN ('techstack_application', 'homelab_application', 'techstack_runtime_system', 'homelab_runtime_system') OR
        tenant_id = (SELECT kombify_ctx.org_id()));

GRANT SELECT, INSERT, UPDATE, DELETE ON security_update_policies TO techstack_application;
