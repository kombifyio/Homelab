-- 275_own_application_recipes.sql
-- forward-lock-budget: access-exclusive 1
--
-- What a homelab keeps of an own application that was created on one of its
-- servers and answered there, so the same application needs no research the
-- next time. recipe_json is a homelab.app-recipe/v1 document: image, storage,
-- memory, the names of settings and secrets. The writer keeps no address, no
-- value the person gave and no secret in it. owner_subject_id is who created
-- the application last, so the row goes with the account.
--
-- Not marked additive: account erasure has to read the table from the start.

SET LOCAL lock_timeout = '5s';

CREATE TABLE own_application_recipes (
    tenant_id TEXT NOT NULL REFERENCES techstack_tenants(id) ON DELETE CASCADE,
    recipe_key TEXT NOT NULL,
    owner_subject_id TEXT NOT NULL,
    recipe_json JSONB NOT NULL,
    proven_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, recipe_key),
    CHECK (recipe_key ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND length(recipe_key) <= 64),
    CHECK (btrim(owner_subject_id) <> ''),
    CHECK (jsonb_typeof(recipe_json) = 'object')
);

ALTER TABLE own_application_recipes ENABLE ROW LEVEL SECURITY;
ALTER TABLE own_application_recipes FORCE ROW LEVEL SECURITY;

CREATE POLICY own_application_recipes_tenant_isolation ON own_application_recipes
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE POLICY own_application_recipes_verified_org ON own_application_recipes
    AS RESTRICTIVE FOR ALL TO PUBLIC
    USING (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()))
    WITH CHECK (session_user NOT IN ('techstack_application', 'homelab_application') OR
        tenant_id = (SELECT kombify_ctx.org_id()));

GRANT SELECT, INSERT, UPDATE, DELETE ON own_application_recipes TO techstack_application;
-- A native install may lack the system login (as in migration 237).
DO $$ BEGIN
    IF to_regrole('techstack_runtime_system') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.own_application_recipes TO techstack_runtime_system;
    END IF;
END $$;
-- Account erasure counts the rows of every table with a tenant_id column.
GRANT SELECT ON TABLE public.own_application_recipes TO homelab_datasubject_definer;
