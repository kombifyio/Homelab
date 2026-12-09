-- kombify:contract objects=public.operator_self_disclosures,public.operator_self_disclosure_schema_mode,public.techstack_tenants
-- 222_operator_self_disclosure_v2_cutover.sql
-- Release 1b of the two-axis operator profile (tech_affinity x setup_autonomy).
-- Every Release 1a writer takes pg_advisory_xact_lock_shared(684022179318218)
-- before it reads operator_self_disclosure_schema_mode. The exclusive lock below
-- drains in-flight legacy writers, then this transaction flips the singleton,
-- rewrites legacy experience answers and fences the legacy key permanently.
--
-- The backfill rewrites tech_affinity only. setup_autonomy stays unanswered:
-- nobody chose an autonomy level, so none is invented. New stacks of such a
-- person default to tailored (system_default) until the person answers.
--
-- Runs as the NOSUPERUSER NOBYPASSRLS migration owner. Rows are read and written
-- behind the normal FORCE RLS policies after setting the exact tenant GUC.
SELECT pg_catalog.pg_advisory_xact_lock(684022179318218);

SET LOCAL lock_timeout = '5s';
SELECT pg_catalog.set_config(
    'search_path',
    pg_catalog.quote_ident(pg_catalog.current_schema()) || ', pg_catalog, pg_temp',
    true
);

UPDATE operator_self_disclosure_schema_mode SET write_v2 = true WHERE id;

-- Tenant enumeration is the only cross-tenant read. The updated_at trigger is
-- held so the rewrite keeps every original timestamp.
ALTER TABLE techstack_tenants NO FORCE ROW LEVEL SECURITY;
ALTER TABLE operator_self_disclosures DISABLE TRIGGER set_operator_self_disclosures_updated_at;

DO $self_disclosure_v2_backfill$
DECLARE
    scoped_tenant_id text;
BEGIN
    FOR scoped_tenant_id IN
        SELECT tenant.id FROM techstack_tenants AS tenant ORDER BY tenant.id
    LOOP
        PERFORM pg_catalog.set_config('app.tenant_id', scoped_tenant_id, true);

        -- An answered tech_affinity wins, matching the Go canonical form, so
        -- the migration alone never changes a stored compare-and-swap value.
        UPDATE operator_self_disclosures AS disclosure
        SET disclosure_json = CASE
            WHEN disclosure.disclosure_json ? 'tech_affinity'
                THEN disclosure.disclosure_json - 'experience'
            ELSE (disclosure.disclosure_json - 'experience') ||
                CASE disclosure.disclosure_json->>'experience'
                    WHEN 'hands-off' THEN pg_catalog.jsonb_build_object('tech_affinity', 'starter')
                    WHEN 'guided' THEN pg_catalog.jsonb_build_object('tech_affinity', 'everyday')
                    WHEN 'curious' THEN pg_catalog.jsonb_build_object('tech_affinity', 'everyday')
                    WHEN 'techie' THEN pg_catalog.jsonb_build_object('tech_affinity', 'builder')
                    WHEN 'expert' THEN pg_catalog.jsonb_build_object('tech_affinity', 'expert')
                    ELSE '{}'::jsonb
                END
            END
        WHERE disclosure.tenant_id = scoped_tenant_id
          AND disclosure.disclosure_json ? 'experience';

        IF EXISTS (
            SELECT 1 FROM operator_self_disclosures AS remaining
            WHERE remaining.tenant_id = scoped_tenant_id
              AND remaining.disclosure_json ? 'experience'
        ) THEN
            RAISE EXCEPTION 'operator_self_disclosures backfill left legacy experience rows for tenant %', scoped_tenant_id
                USING ERRCODE = '23514';
        END IF;
    END LOOP;
END
$self_disclosure_v2_backfill$;

ALTER TABLE operator_self_disclosures ENABLE TRIGGER set_operator_self_disclosures_updated_at;
ALTER TABLE techstack_tenants FORCE ROW LEVEL SECURITY;

DO $self_disclosure_v2_fence$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_constraint
        WHERE conrelid = 'operator_self_disclosures'::regclass
          AND conname = 'operator_self_disclosures_v2_only'
    ) THEN
        ALTER TABLE operator_self_disclosures ADD CONSTRAINT operator_self_disclosures_v2_only
            CHECK (NOT (disclosure_json ? 'experience'));
    END IF;
END
$self_disclosure_v2_fence$;
