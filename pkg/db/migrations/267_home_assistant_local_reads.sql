-- 267_home_assistant_local_reads.sql
-- forward-lock-budget: access-exclusive 1
--
-- The one question Homelab may ask an adopted Home Assistant without holding an
-- access token of it (platform-m09kf.17.1.10). key_enc is Homelab's own private
-- key, encrypted; grant_json is what the owner confirmed in Home Assistant and
-- holds no secret; mark is the last one Home Assistant gave, empty until its
-- first signed answer. narrow_since is when that first came: from then on no access
-- token stands in for the read, also after its key was removed. The row ends with
-- its service. When the approval of the application ends, everything but narrow_since goes.
--
-- Not marked additive: account erasure has to read the table from the start. A revision that
-- does not know the table leaves the rows of a home it removes; the reconcile of removed homes
-- of the next one clears them.

SET LOCAL lock_timeout = '5s';

CREATE TABLE home_assistant_local_reads (
    tenant_id TEXT NOT NULL,
    service_id TEXT NOT NULL,
    owner_subject_id TEXT NOT NULL,
    server_id TEXT NOT NULL,
    container_id TEXT NOT NULL,
    key_enc TEXT NOT NULL,
    endpoint TEXT,
    installation TEXT,
    grant_json JSONB,
    mark TEXT NOT NULL DEFAULT '',
    narrow_since TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, service_id),
    FOREIGN KEY (tenant_id, service_id) REFERENCES services (tenant_id, id) ON DELETE CASCADE,
    CHECK (num_nulls(endpoint, installation, grant_json) IN (0, 3)),
    CHECK (mark = '' OR (grant_json IS NOT NULL AND narrow_since IS NOT NULL))
);

-- One Home Assistant proves one application, never two. An attempt it has not answered holds nothing.
CREATE UNIQUE INDEX idx_home_assistant_local_reads_installation
    ON home_assistant_local_reads (tenant_id, installation) WHERE mark <> '';

ALTER TABLE home_assistant_local_reads ENABLE ROW LEVEL SECURITY;
ALTER TABLE home_assistant_local_reads FORCE ROW LEVEL SECURITY;

CREATE POLICY home_assistant_local_reads_tenant_isolation ON home_assistant_local_reads
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE POLICY home_assistant_local_reads_verified_org ON home_assistant_local_reads
    AS RESTRICTIVE FOR ALL TO PUBLIC
    USING (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()))
    WITH CHECK (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()));

GRANT SELECT, INSERT, UPDATE, DELETE ON home_assistant_local_reads TO techstack_application;
-- A native install may lack the system login (as in migration 237).
DO $$ BEGIN
    IF to_regrole('techstack_runtime_system') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.home_assistant_local_reads TO techstack_runtime_system;
    END IF;
END $$;
-- Account erasure counts the rows of every table with a tenant_id column.
GRANT SELECT ON TABLE public.home_assistant_local_reads TO homelab_datasubject_definer;
