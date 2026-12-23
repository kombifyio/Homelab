-- Account-table and household-binding coverage for the data-subject participant.
--
-- techstack_runtime_system cannot see household_projection_bindings: migration
-- 168 admits only a verified owner context or techstack_household_worker, and
-- FORCE RLS hides the rows from the table owner as well. The two routines
-- below run as homelab_datasubject_definer, a non-login role. Public
-- tenant_isolation already admits that role for the current app.tenant_id,
-- including DELETE, so this migration does not add those policies. The only
-- new policies are the household read and the cross-tenant anchor reads.
-- They are top-level statements, so the forward lock budget sees every
-- ACCESS EXCLUSIVE table. The routines themselves never create or drop
-- policies.
--
-- forward-lock-budget: access-exclusive 6
--
-- Account tables without owner_subject_id are invisible to the catalog scan.
-- The erase routine deletes this tenant's exact rows and deletes the global
-- user only when no other tenant still anchors it. It does not delete
-- techstack_tenants or auth_config while retained evidence or anyone else's
-- provider rows still reference that tenant, and only when this subject was
-- the sole remaining occupant. Only this subject's own provider rows block
-- the erase. Another member's server, lease or support replacement leaves
-- that member's rows and the tenant shell in place without reporting
-- kept:tenant_container; that outcome is only the sole occupant whose shell
-- could not be deleted. The definer is not granted DELETE on household,
-- provider or evidence tables. techstack_tenants is not locked for policy
-- DDL: its public policy already admits a tenant-scoped delete.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

DO $datasubject_definer_role$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'homelab_datasubject_definer'
    ) THEN
        CREATE ROLE homelab_datasubject_definer
            NOLOGIN NOINHERIT NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
    END IF;
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_roles
        WHERE rolname = 'homelab_datasubject_definer'
          AND (rolcanlogin OR rolinherit OR rolsuper OR rolbypassrls
               OR rolcreatedb OR rolcreaterole OR rolreplication)
    ) THEN
        RAISE EXCEPTION 'homelab_datasubject_definer posture is unsafe' USING ERRCODE = '42501';
    END IF;
END $datasubject_definer_role$;

GRANT USAGE ON SCHEMA public TO homelab_datasubject_definer;
-- Tenant policies call these accessors while the definer deletes account
-- rows. The key table stays ungranted, so verification still cannot read it.
GRANT USAGE ON SCHEMA kombify_ctx TO homelab_datasubject_definer;
GRANT EXECUTE ON FUNCTION kombify_ctx.verified_context(), kombify_ctx.subject(), kombify_ctx.org_id()
    TO homelab_datasubject_definer;

-- SELECT on every tenant-scoped table lets the occupancy scan see a row that
-- would cascade from techstack_tenants. A grant alone is not proof: FORCE
-- RLS still hides a table that has no policy this role can pass. DELETE
-- stays on the account tables, where public tenant_isolation already admits
-- the current app.tenant_id.
DO $datasubject_definer_select$
DECLARE
    rel text;
BEGIN
    FOR rel IN
        SELECT c.relname
        FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public'
          AND c.relkind IN ('r', 'p')
          AND (
              c.relname IN ('techstack_users', 'techstack_tenants', 'techstack_subject_directory')
              OR EXISTS (
                  SELECT 1 FROM pg_catalog.pg_attribute a
                  WHERE a.attrelid = c.oid AND a.attname = 'tenant_id'
                    AND a.attnum > 0 AND NOT a.attisdropped
              )
          )
    LOOP
        EXECUTE format('GRANT SELECT ON TABLE public.%I TO homelab_datasubject_definer', rel);
    END LOOP;
END $datasubject_definer_select$;

-- Public tenant_isolation already admits DELETE of the current tenant.
-- techstack_users has no row security. SELECT FOR UPDATE needs UPDATE.
GRANT SELECT, DELETE ON TABLE
    public.techstack_memberships,
    public.identity_subject_links,
    public.local_auth_identities,
    public.auth_sessions,
    public.audit_events,
    public.activity_log,
    public.auth_config
    TO homelab_datasubject_definer;
GRANT SELECT, DELETE ON TABLE public.techstack_tenants TO homelab_datasubject_definer;
GRANT SELECT, UPDATE, DELETE ON TABLE public.techstack_users TO homelab_datasubject_definer;
GRANT SELECT ON TABLE public.breakglass_admin TO homelab_datasubject_definer;

-- Household bindings are not under tenant_isolation. The anchor checks read
-- other tenants, which tenant_isolation hides. These five policies, plus the
-- directory backfill policy on identity_subject_links, are the six
-- ACCESS EXCLUSIVE tables. The backfill also touches techstack_memberships,
-- which is already in this set. Provider, evidence and techstack_tenants
-- stay on their existing public policies.
DROP POLICY IF EXISTS homelab_datasubject_definer_select ON public.household_projection_bindings;
CREATE POLICY homelab_datasubject_definer_select ON public.household_projection_bindings
    FOR SELECT TO homelab_datasubject_definer USING (true);
DROP POLICY IF EXISTS homelab_datasubject_definer_select ON public.techstack_memberships;
CREATE POLICY homelab_datasubject_definer_select ON public.techstack_memberships
    FOR SELECT TO homelab_datasubject_definer USING (true);
DROP POLICY IF EXISTS homelab_datasubject_definer_select ON public.local_auth_identities;
CREATE POLICY homelab_datasubject_definer_select ON public.local_auth_identities
    FOR SELECT TO homelab_datasubject_definer USING (true);
DROP POLICY IF EXISTS homelab_datasubject_definer_select ON public.auth_sessions;
CREATE POLICY homelab_datasubject_definer_select ON public.auth_sessions
    FOR SELECT TO homelab_datasubject_definer USING (true);
DROP POLICY IF EXISTS homelab_datasubject_definer_select ON public.breakglass_admin;
CREATE POLICY homelab_datasubject_definer_select ON public.breakglass_admin
    FOR SELECT TO homelab_datasubject_definer USING (true);

CREATE FUNCTION public.homelab_datasubject_coverage_inventory(p_tenant text, p_subject text)
RETURNS TABLE(table_name text, row_count bigint, kind text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $inventory$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    live_n bigint := 0;
    tomb_n bigint := 0;
    other_n bigint := 0;
    anchor boolean := false;
    n bigint := 0;
    user_ids text[] := ARRAY[]::text[];
BEGIN
    PERFORM pg_catalog.set_config('lock_timeout'::text, '2s'::text, true);
    IF scoped IS NULL OR p_tenant IS DISTINCT FROM scoped
        OR p_subject IS NULL OR pg_catalog.btrim(p_subject) = ''
        OR p_subject IS DISTINCT FROM pg_catalog.btrim(p_subject) THEN
        RAISE EXCEPTION 'datasubject coverage requires exact tenant scope' USING ERRCODE = '42501';
    END IF;

    IF pg_catalog.to_regclass('public.household_projection_bindings') IS NOT NULL THEN
        SELECT pg_catalog.count(*) FILTER (WHERE action = 'add'),
               pg_catalog.count(*) FILTER (WHERE action = 'remove'),
               pg_catalog.count(*) FILTER (WHERE action NOT IN ('add', 'remove'))
          INTO live_n, tomb_n, other_n
          FROM public.household_projection_bindings
         WHERE tenant_id = scoped AND owner_subject_id = p_subject;
    END IF;
    IF live_n > 0 THEN
        table_name := 'household_projection_bindings'; row_count := live_n; kind := 'household_live'; RETURN NEXT;
    END IF;
    IF tomb_n > 0 THEN
        table_name := 'household_projection_bindings'; row_count := tomb_n; kind := 'household_tombstone'; RETURN NEXT;
    END IF;
    IF other_n > 0 THEN
        table_name := 'household_projection_bindings'; row_count := other_n; kind := 'household_other'; RETURN NEXT;
    END IF;

    SELECT EXISTS(
        SELECT 1 FROM public.techstack_memberships
        WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject)
    ) OR EXISTS(
        SELECT 1 FROM public.identity_subject_links
        WHERE tenant_id = scoped AND subject_id = p_subject
    ) OR EXISTS(
        SELECT 1 FROM public.local_auth_identities
        WHERE tenant_id = scoped AND user_id = p_subject
    ) OR EXISTS(
        SELECT 1 FROM public.auth_sessions
        WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject)
    ) OR (
        EXISTS(SELECT 1 FROM public.techstack_tenants WHERE id = scoped)
        AND EXISTS(
            SELECT 1 FROM public.techstack_subject_directory
            WHERE tenant_id = scoped AND owner_subject_id = p_subject
        )
    ) INTO anchor;

    SELECT COALESCE(pg_catalog.array_agg(DISTINCT ids.uid), ARRAY[]::text[])
      INTO user_ids
      FROM (
        SELECT user_id AS uid FROM public.techstack_memberships
        WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject)
          AND NULLIF(pg_catalog.btrim(user_id), '') IS NOT NULL
        UNION
        SELECT user_id FROM public.local_auth_identities
        WHERE tenant_id = scoped AND user_id = p_subject
        UNION
        SELECT user_id FROM public.auth_sessions
        WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject)
          AND NULLIF(pg_catalog.btrim(user_id), '') IS NOT NULL
        UNION
        SELECT id FROM public.techstack_users WHERE id = p_subject
      ) ids;

    SELECT pg_catalog.count(*) INTO n FROM public.techstack_memberships
     WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject);
    IF n > 0 THEN
        table_name := 'techstack_memberships'; row_count := n; kind := 'account'; RETURN NEXT;
    END IF;
    SELECT pg_catalog.count(*) INTO n FROM public.identity_subject_links
     WHERE tenant_id = scoped AND subject_id = p_subject;
    IF n > 0 THEN
        table_name := 'identity_subject_links'; row_count := n; kind := 'account'; RETURN NEXT;
    END IF;
    SELECT pg_catalog.count(*) INTO n FROM public.local_auth_identities
     WHERE tenant_id = scoped AND (user_id = p_subject OR user_id = ANY(user_ids));
    IF n > 0 THEN
        table_name := 'local_auth_identities'; row_count := n; kind := 'account'; RETURN NEXT;
    END IF;
    SELECT pg_catalog.count(*) INTO n FROM public.auth_sessions
     WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject OR user_id = ANY(user_ids));
    IF n > 0 THEN
        table_name := 'auth_sessions'; row_count := n; kind := 'account'; RETURN NEXT;
    END IF;
    SELECT pg_catalog.count(*) INTO n FROM public.audit_events
     WHERE tenant_id = scoped AND actor_subject_id = p_subject;
    IF n > 0 THEN
        table_name := 'audit_events'; row_count := n; kind := 'account'; RETURN NEXT;
    END IF;
    SELECT pg_catalog.count(*) INTO n FROM public.activity_log
     WHERE tenant_id = scoped AND actor_subject_id = p_subject;
    IF n > 0 THEN
        table_name := 'activity_log'; row_count := n; kind := 'account'; RETURN NEXT;
    END IF;
    IF pg_catalog.to_regclass('public.feature_audit') IS NOT NULL THEN
        EXECUTE 'SELECT count(*) FROM public.feature_audit WHERE tenant_id = $1 AND subject_id = $2'
            INTO n USING scoped, p_subject;
        IF n > 0 THEN
            table_name := 'feature_audit'; row_count := n; kind := 'account'; RETURN NEXT;
        END IF;
    END IF;
    -- Another member still occupies the shell. This subject does not account
    -- for the shared tenant or its auth config. Checked before user_ids is
    -- narrowed to the ids erase would actually delete.
    IF anchor THEN
        SELECT (
            SELECT pg_catalog.count(*) FROM public.techstack_memberships
             WHERE tenant_id = scoped
               AND subject_id IS DISTINCT FROM p_subject
               AND user_id IS DISTINCT FROM p_subject
               AND NOT (user_id = ANY(user_ids))
        ) + (
            SELECT pg_catalog.count(*) FROM public.identity_subject_links
             WHERE tenant_id = scoped AND subject_id IS DISTINCT FROM p_subject
        ) + (
            SELECT pg_catalog.count(*) FROM public.local_auth_identities
             WHERE tenant_id = scoped
               AND user_id IS DISTINCT FROM p_subject
               AND NOT (user_id = ANY(user_ids))
        ) + (
            SELECT pg_catalog.count(*) FROM public.auth_sessions
             WHERE tenant_id = scoped
               AND subject_id IS DISTINCT FROM p_subject
               AND (user_id IS NULL OR user_id IS DISTINCT FROM p_subject)
               AND (user_id IS NULL OR NOT (user_id = ANY(user_ids)))
        ) + (
            SELECT pg_catalog.count(*) FROM public.techstack_subject_directory
             WHERE tenant_id = scoped AND owner_subject_id IS DISTINCT FROM p_subject
        ) + (
            SELECT pg_catalog.count(*) FROM public.household_projection_bindings
             WHERE tenant_id = scoped AND owner_subject_id IS DISTINCT FROM p_subject
        ) INTO n;
    ELSE
        n := 0;
    END IF;
    -- Same cross-tenant anchor check as erase: a user who still belongs to
    -- another tenant, or who is still a break-glass admin, is not deleted.
    IF anchor AND pg_catalog.cardinality(user_ids) > 0 THEN
        SELECT COALESCE(pg_catalog.array_agg(candidate.id), ARRAY[]::text[])
          INTO user_ids
          FROM public.techstack_users AS candidate
         WHERE candidate.id = ANY(user_ids)
           AND NOT EXISTS (
               SELECT 1 FROM public.techstack_memberships AS other_row
                WHERE other_row.tenant_id IS DISTINCT FROM scoped
                  AND (other_row.user_id = candidate.id OR other_row.subject_id = candidate.id)
           )
           AND NOT EXISTS (
               SELECT 1 FROM public.local_auth_identities AS other_row
                WHERE other_row.tenant_id IS DISTINCT FROM scoped
                  AND other_row.user_id = candidate.id
           )
           AND NOT EXISTS (
               SELECT 1 FROM public.auth_sessions AS other_row
                WHERE other_row.tenant_id IS DISTINCT FROM scoped
                  AND (other_row.user_id = candidate.id OR other_row.subject_id = candidate.id)
           )
           AND NOT EXISTS (
               SELECT 1 FROM public.breakglass_admin AS other_row
                WHERE other_row.user_id = candidate.id
           );
        IF pg_catalog.cardinality(user_ids) > 0 THEN
            table_name := 'techstack_users'; row_count := pg_catalog.cardinality(user_ids); kind := 'account'; RETURN NEXT;
        END IF;
    END IF;
    IF anchor AND n = 0 AND EXISTS(SELECT 1 FROM public.techstack_tenants WHERE id = scoped) THEN
        table_name := 'techstack_tenants'; row_count := 1; kind := 'account'; RETURN NEXT;
        SELECT pg_catalog.count(*) INTO n FROM public.auth_config WHERE tenant_id = scoped;
        IF n > 0 THEN
            table_name := 'auth_config'; row_count := n; kind := 'account'; RETURN NEXT;
        END IF;
    END IF;
    RETURN;
END $inventory$;

CREATE FUNCTION public.homelab_datasubject_account_erase(p_tenant text, p_subject text, p_reset boolean)
RETURNS TABLE(table_name text, row_count bigint, outcome text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $erase$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    live_n bigint := 0;
    tomb_n bigint := 0;
    other_binding bigint := 0;
    other_household bigint := 0;
    n bigint := 0;
    own_n bigint := 0;
    other_n bigint := 0;
    provider_blocked boolean := false;
    other_provider bigint := 0;
    evidence_n bigint := 0;
    occupied bigint := 0;
    user_ids text[] := ARRAY[]::text[];
    locked_ids text[] := ARRAY[]::text[];
    deletable_ids text[] := ARRAY[]::text[];
    uid text;
    relname text;
    scanned text;
    tenant_blocked text := '';
    auth_deleted bigint := 0;
    tenant_deleted bigint := 0;
    lease_subject boolean := false;
    provider text[] := ARRAY[
        'servers', 'techstack_vm_leases', 'managed_runtime_support_replacements'
    ];
    evidence text[] := ARRAY[
        'managed_runtime_capacity_reservations', 'managed_runtime_server_slots',
        'provider_stale_capacity_recovery_candidates', 'homelab_identity_mutation_receipts'
    ];
    skipped text[] := ARRAY[
        'techstack_memberships', 'identity_subject_links', 'local_auth_identities', 'auth_sessions',
        'auth_config', 'audit_events', 'activity_log', 'feature_audit', 'techstack_roles',
        'techstack_subject_directory', 'household_projection_bindings',
        'servers', 'techstack_vm_leases', 'managed_runtime_support_replacements',
        'managed_runtime_capacity_reservations', 'managed_runtime_server_slots',
        'provider_stale_capacity_recovery_candidates', 'homelab_identity_mutation_receipts'
    ];
BEGIN
    PERFORM pg_catalog.set_config('lock_timeout', '2s', true);
    IF scoped IS NULL OR p_tenant IS DISTINCT FROM scoped
        OR p_subject IS NULL OR pg_catalog.btrim(p_subject) = ''
        OR p_subject IS DISTINCT FROM pg_catalog.btrim(p_subject) THEN
        RAISE EXCEPTION 'datasubject coverage requires exact tenant scope' USING ERRCODE = '42501';
    END IF;
    IF p_reset THEN
        RETURN;
    END IF;

    IF pg_catalog.to_regclass('public.household_projection_bindings') IS NOT NULL THEN
        SELECT pg_catalog.count(*) FILTER (WHERE owner_subject_id = p_subject AND action = 'add'),
               pg_catalog.count(*) FILTER (WHERE owner_subject_id = p_subject AND action = 'remove'),
               pg_catalog.count(*) FILTER (WHERE owner_subject_id = p_subject AND action NOT IN ('add', 'remove')),
               pg_catalog.count(*) FILTER (WHERE owner_subject_id IS DISTINCT FROM p_subject)
          INTO live_n, tomb_n, other_binding, other_household
          FROM public.household_projection_bindings
         WHERE tenant_id = scoped;
    END IF;
    IF live_n > 0 THEN
        table_name := 'household_projection_bindings'; row_count := live_n; outcome := 'blocked:live_binding'; RETURN NEXT;
    END IF;
    IF tomb_n > 0 THEN
        table_name := 'household_projection_bindings'; row_count := tomb_n; outcome := 'blocked:retained_tombstone'; RETURN NEXT;
    END IF;
    IF other_binding > 0 THEN
        table_name := 'household_projection_bindings'; row_count := other_binding; outcome := 'blocked:unclassified_binding'; RETURN NEXT;
    END IF;
    IF live_n > 0 OR tomb_n > 0 OR other_binding > 0 THEN
        RETURN;
    END IF;

    FOREACH relname IN ARRAY provider LOOP
        IF pg_catalog.to_regclass(format('public.%I', relname)) IS NULL THEN
            CONTINUE;
        END IF;
        IF NOT EXISTS (
            SELECT 1 FROM pg_catalog.pg_attribute
            WHERE attrelid = pg_catalog.to_regclass(format('public.%I', relname))
              AND attname = 'tenant_id' AND attnum > 0 AND NOT attisdropped
        ) OR NOT EXISTS (
            SELECT 1 FROM pg_catalog.pg_attribute
            WHERE attrelid = pg_catalog.to_regclass(format('public.%I', relname))
              AND attname = 'owner_subject_id' AND attnum > 0 AND NOT attisdropped
        ) THEN
            RAISE EXCEPTION 'datasubject provider table % has no tenant and owner subject' , relname
                USING ERRCODE = '55000';
        END IF;
        lease_subject := relname = 'techstack_vm_leases' AND EXISTS (
            SELECT 1 FROM pg_catalog.pg_attribute
            WHERE attrelid = pg_catalog.to_regclass(format('public.%I', relname))
              AND attname = 'subject_id' AND attnum > 0 AND NOT attisdropped
        );
        IF lease_subject THEN
            EXECUTE format(
                'SELECT pg_catalog.count(*) FILTER (WHERE owner_subject_id = $2 OR subject_id = $2), '
                || 'pg_catalog.count(*) FILTER (WHERE owner_subject_id IS DISTINCT FROM $2 AND subject_id IS DISTINCT FROM $2) '
                || 'FROM public.%I WHERE tenant_id = $1', relname)
                INTO own_n, other_n USING scoped, p_subject;
        ELSE
            EXECUTE format(
                'SELECT pg_catalog.count(*) FILTER (WHERE owner_subject_id = $2), '
                || 'pg_catalog.count(*) FILTER (WHERE owner_subject_id IS DISTINCT FROM $2) '
                || 'FROM public.%I WHERE tenant_id = $1', relname)
                INTO own_n, other_n USING scoped, p_subject;
        END IF;
        other_provider := other_provider + other_n;
        IF own_n > 0 THEN
            provider_blocked := true;
            table_name := relname; row_count := own_n; outcome := 'blocked:no_delete_privilege'; RETURN NEXT;
        END IF;
    END LOOP;
    IF provider_blocked THEN
        RETURN;
    END IF;

    FOREACH relname IN ARRAY evidence LOOP
        IF pg_catalog.to_regclass(format('public.%I', relname)) IS NULL THEN
            CONTINUE;
        END IF;
        IF NOT EXISTS (
            SELECT 1 FROM pg_catalog.pg_attribute
            WHERE attrelid = pg_catalog.to_regclass(format('public.%I', relname))
              AND attname = 'tenant_id' AND attnum > 0 AND NOT attisdropped
        ) THEN
            CONTINUE;
        END IF;
        EXECUTE format('SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1', relname)
            INTO n USING scoped;
        evidence_n := evidence_n + n;
    END LOOP;

    SELECT COALESCE(pg_catalog.array_agg(DISTINCT ids.uid), ARRAY[]::text[])
      INTO user_ids
      FROM (
        SELECT user_id AS uid FROM public.techstack_memberships
        WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject)
          AND NULLIF(pg_catalog.btrim(user_id), '') IS NOT NULL
        UNION
        SELECT user_id FROM public.local_auth_identities
        WHERE tenant_id = scoped AND user_id = p_subject
        UNION
        SELECT user_id FROM public.auth_sessions
        WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject)
          AND NULLIF(pg_catalog.btrim(user_id), '') IS NOT NULL
        UNION
        SELECT id FROM public.techstack_users WHERE id = p_subject
      ) ids;

    FOREACH uid IN ARRAY user_ids LOOP
        PERFORM 1 FROM public.techstack_users WHERE id = uid FOR UPDATE;
        IF FOUND THEN
            locked_ids := locked_ids || uid;
        END IF;
    END LOOP;

    DELETE FROM public.auth_sessions
     WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject OR user_id = ANY(user_ids));
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'auth_sessions'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.local_auth_identities
     WHERE tenant_id = scoped AND (user_id = p_subject OR user_id = ANY(user_ids));
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'local_auth_identities'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.audit_events
     WHERE tenant_id = scoped AND actor_subject_id = p_subject;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'audit_events'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.activity_log
     WHERE tenant_id = scoped AND actor_subject_id = p_subject;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'activity_log'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    IF pg_catalog.to_regclass('public.feature_audit') IS NOT NULL THEN
        EXECUTE 'DELETE FROM public.feature_audit WHERE tenant_id = $1 AND subject_id = $2'
            USING scoped, p_subject;
        GET DIAGNOSTICS n = ROW_COUNT;
        IF n > 0 THEN
            table_name := 'feature_audit'; row_count := n; outcome := 'deleted'; RETURN NEXT;
        END IF;
    END IF;
    DELETE FROM public.identity_subject_links
     WHERE tenant_id = scoped AND subject_id = p_subject;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'identity_subject_links'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.techstack_memberships
     WHERE tenant_id = scoped AND (subject_id = p_subject OR user_id = p_subject OR user_id = ANY(user_ids));
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'techstack_memberships'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;

    IF pg_catalog.cardinality(locked_ids) > 0 THEN
        FOREACH uid IN ARRAY locked_ids LOOP
            SELECT pg_catalog.count(*) INTO n FROM public.techstack_memberships
             WHERE tenant_id IS DISTINCT FROM scoped AND (user_id = uid OR subject_id = uid);
            IF n = 0 THEN
                SELECT pg_catalog.count(*) INTO n FROM public.local_auth_identities
                 WHERE tenant_id IS DISTINCT FROM scoped AND user_id = uid;
            END IF;
            IF n = 0 THEN
                SELECT pg_catalog.count(*) INTO n FROM public.auth_sessions
                 WHERE tenant_id IS DISTINCT FROM scoped AND (user_id = uid OR subject_id = uid);
            END IF;
            IF n = 0 AND pg_catalog.to_regclass('public.breakglass_admin') IS NOT NULL THEN
                SELECT pg_catalog.count(*) INTO n FROM public.breakglass_admin WHERE user_id = uid;
            END IF;
            IF n = 0 THEN
                deletable_ids := deletable_ids || uid;
            END IF;
        END LOOP;
        IF pg_catalog.cardinality(deletable_ids) > 0 THEN
            DELETE FROM public.techstack_users WHERE id = ANY(deletable_ids);
            GET DIAGNOSTICS n = ROW_COUNT;
            IF n > 0 THEN
                table_name := 'techstack_users'; row_count := n; outcome := 'deleted'; RETURN NEXT;
            END IF;
        END IF;
    END IF;

    SELECT pg_catalog.count(*) INTO occupied FROM public.techstack_memberships WHERE tenant_id = scoped;
    SELECT occupied + pg_catalog.count(*) INTO occupied FROM public.identity_subject_links WHERE tenant_id = scoped;
    SELECT occupied + pg_catalog.count(*) INTO occupied FROM public.local_auth_identities WHERE tenant_id = scoped;
    SELECT occupied + pg_catalog.count(*) INTO occupied FROM public.auth_sessions WHERE tenant_id = scoped;
    SELECT occupied + pg_catalog.count(*) INTO occupied FROM public.techstack_subject_directory
     WHERE tenant_id = scoped AND owner_subject_id IS DISTINCT FROM p_subject;
    occupied := occupied + other_household;

    FOR relname IN
        SELECT c.relname
        FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace ns ON ns.oid = c.relnamespace
        WHERE ns.nspname = 'public' AND c.relkind IN ('r', 'p')
          AND c.relname <> ALL(skipped)
          AND EXISTS (
              SELECT 1 FROM pg_catalog.pg_attribute a
              WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND a.attnum > 0 AND NOT a.attisdropped
          )
    LOOP
        -- A grant is not a policy. Row security that this role cannot pass
        -- returns zero rows, which must not be read as an empty table.
        -- Only a permissive SELECT/ALL policy for PUBLIC or this role, with
        -- no restrictive policy this role fails, proves the count.
        -- scanned is not a catalog column name: relname is, and a bare
        -- reference would be ambiguous inside this query.
        scanned := relname;
        IF NOT pg_catalog.has_table_privilege(
            'homelab_datasubject_definer', format('public.%I', scanned), 'SELECT'
        ) OR NOT EXISTS (
            SELECT 1
            FROM pg_catalog.pg_class seen
            JOIN pg_catalog.pg_namespace seen_ns ON seen_ns.oid = seen.relnamespace
            WHERE seen_ns.nspname = 'public' AND seen.relname = scanned
              AND (
                  NOT seen.relrowsecurity
                  OR (
                      EXISTS (
                          SELECT 1 FROM pg_catalog.pg_policy pol
                          WHERE pol.polrelid = seen.oid
                            AND pol.polpermissive
                            AND pol.polcmd = ANY (ARRAY['*'::"char", 'r'::"char"])
                            AND (
                                pg_catalog.cardinality(pol.polroles) = 0
                                OR (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = 'homelab_datasubject_definer') = ANY (pol.polroles)
                            )
                            AND (
                                pol.polqual IS NULL
                                OR pg_catalog.pg_get_expr(pol.polqual, pol.polrelid) IN ('true', '(true)')
                                OR pg_catalog.strpos(pg_catalog.pg_get_expr(pol.polqual, pol.polrelid), 'app.tenant_id') > 0
                            )
                      )
                      AND NOT EXISTS (
                          SELECT 1 FROM pg_catalog.pg_policy pol
                          WHERE pol.polrelid = seen.oid
                            AND NOT pol.polpermissive
                            AND pol.polcmd = ANY (ARRAY['*'::"char", 'r'::"char"])
                            AND (
                                pg_catalog.cardinality(pol.polroles) = 0
                                OR (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = 'homelab_datasubject_definer') = ANY (pol.polroles)
                            )
                            AND pol.polqual IS NOT NULL
                            AND pg_catalog.pg_get_expr(pol.polqual, pol.polrelid) NOT IN ('true', '(true)')
                            AND pg_catalog.strpos(pg_catalog.pg_get_expr(pol.polqual, pol.polrelid), 'session_user <>') = 0
                            AND pg_catalog.strpos(pg_catalog.pg_get_expr(pol.polqual, pol.polrelid), 'current_user <>') = 0
                            AND pg_catalog.strpos(pg_catalog.pg_get_expr(pol.polqual, pol.polrelid), 'SESSION_USER <>') = 0
                      )
                  )
              )
        ) THEN
            occupied := occupied + 1;
            EXIT;
        END IF;
        EXECUTE format('SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1', relname) INTO n USING scoped;
        occupied := occupied + n;
        EXIT WHEN occupied > 0;
    END LOOP;

    -- kept:tenant_container only when this subject was the sole occupant and
    -- another provider or evidence row still prevents deleting the shell.
    -- Another member's rows are that member's. This routine does not forget
    -- the subject directory. The caller does that only when no owner-scoped
    -- row remains, so a retained evidence row stays discoverable.
    IF occupied = 0 AND (other_provider > 0 OR evidence_n > 0) THEN
        IF EXISTS (SELECT 1 FROM public.techstack_tenants WHERE id = scoped) THEN
            table_name := 'techstack_tenants'; row_count := 1; outcome := 'kept:tenant_container'; RETURN NEXT;
        END IF;
    ELSIF occupied = 0 AND evidence_n = 0 AND EXISTS(SELECT 1 FROM public.techstack_tenants WHERE id = scoped) THEN
        BEGIN
            DELETE FROM public.auth_config WHERE tenant_id = scoped;
            GET DIAGNOSTICS auth_deleted = ROW_COUNT;
            DELETE FROM public.techstack_tenants WHERE id = scoped;
            GET DIAGNOSTICS tenant_deleted = ROW_COUNT;
        EXCEPTION
            WHEN foreign_key_violation OR restrict_violation OR raise_exception THEN
                -- The block rolls the deletes back. Variable assignments do not,
                -- so a later RETURN NEXT must not report them as deleted.
                tenant_blocked := SQLSTATE;
                auth_deleted := 0;
                tenant_deleted := 0;
        END;
        IF tenant_blocked <> '' THEN
            table_name := 'techstack_tenants'; row_count := 1; outcome := 'blocked:sqlstate_' || tenant_blocked; RETURN NEXT;
        END IF;
        IF auth_deleted > 0 THEN
            table_name := 'auth_config'; row_count := auth_deleted; outcome := 'deleted'; RETURN NEXT;
        END IF;
        IF tenant_deleted > 0 THEN
            table_name := 'techstack_tenants'; row_count := tenant_deleted; outcome := 'deleted'; RETURN NEXT;
        END IF;
    END IF;
    RETURN;
END $erase$;

REVOKE ALL ON FUNCTION public.homelab_datasubject_coverage_inventory(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.homelab_datasubject_account_erase(text, text, boolean) FROM PUBLIC;

DO $datasubject_coverage_grant$
DECLARE
    runtime_role text;
BEGIN
    FOREACH runtime_role IN ARRAY ARRAY['techstack_runtime_system', 'homelab_runtime_system'] LOOP
        IF pg_catalog.to_regrole(runtime_role) IS NULL THEN
            CONTINUE;
        END IF;
        IF EXISTS (
            SELECT 1 FROM pg_catalog.pg_roles
            WHERE rolname = runtime_role AND (rolsuper OR rolbypassrls)
        ) THEN
            RAISE EXCEPTION 'datasubject coverage refuses a superuser or BYPASSRLS runtime role'
                USING ERRCODE = '42501';
        END IF;
        EXECUTE format(
            'GRANT EXECUTE ON FUNCTION public.homelab_datasubject_coverage_inventory(text, text) TO %I',
            runtime_role
        );
        EXECUTE format(
            'GRANT EXECUTE ON FUNCTION public.homelab_datasubject_account_erase(text, text, boolean) TO %I',
            runtime_role
        );
    END LOOP;
END $datasubject_coverage_grant$;

-- SHARE ROW EXCLUSIVE, and on tables already taken ACCESS EXCLUSIVE above.
-- Migration 156 does not attach these account columns.
DROP TRIGGER IF EXISTS techstack_subject_directory_project ON public.techstack_memberships;
CREATE TRIGGER techstack_subject_directory_project
    AFTER INSERT OR UPDATE OF subject_id ON public.techstack_memberships
    FOR EACH ROW EXECUTE FUNCTION public.techstack_project_subject_directory('subject_id');
DROP TRIGGER IF EXISTS techstack_subject_directory_project_user ON public.techstack_memberships;
CREATE TRIGGER techstack_subject_directory_project_user
    AFTER INSERT OR UPDATE OF user_id ON public.techstack_memberships
    FOR EACH ROW EXECUTE FUNCTION public.techstack_project_subject_directory('user_id');
DROP TRIGGER IF EXISTS techstack_subject_directory_project ON public.identity_subject_links;
CREATE TRIGGER techstack_subject_directory_project
    AFTER INSERT OR UPDATE OF subject_id ON public.identity_subject_links
    FOR EACH ROW EXECUTE FUNCTION public.techstack_project_subject_directory('subject_id');

-- Backfill account-only subjects. FORCE RLS would hide other tenants from the
-- migration owner, so the read uses a transient owner policy and drops it
-- before the migration commits. The directory itself has no row security.
-- identity_subject_links is the sixth ACCESS EXCLUSIVE table; memberships
-- is already locked for the cross-tenant anchor policy. The routines above
-- do not create policies.
CREATE POLICY homelab_datasubject_directory_backfill ON public.techstack_memberships
    FOR SELECT TO CURRENT_USER USING (true);
CREATE POLICY homelab_datasubject_directory_backfill ON public.identity_subject_links
    FOR SELECT TO CURRENT_USER USING (true);
INSERT INTO public.techstack_subject_directory (tenant_id, owner_subject_id)
SELECT DISTINCT tenant_id, pg_catalog.btrim(subject_id)
FROM public.techstack_memberships
WHERE NULLIF(pg_catalog.btrim(subject_id), '') IS NOT NULL
ON CONFLICT DO NOTHING;
INSERT INTO public.techstack_subject_directory (tenant_id, owner_subject_id)
SELECT DISTINCT tenant_id, pg_catalog.btrim(user_id)
FROM public.techstack_memberships
WHERE NULLIF(pg_catalog.btrim(user_id), '') IS NOT NULL
  AND pg_catalog.btrim(user_id) IS DISTINCT FROM pg_catalog.btrim(COALESCE(subject_id, ''::text))
ON CONFLICT DO NOTHING;
INSERT INTO public.techstack_subject_directory (tenant_id, owner_subject_id)
SELECT DISTINCT tenant_id, pg_catalog.btrim(subject_id)
FROM public.identity_subject_links
WHERE NULLIF(pg_catalog.btrim(subject_id), '') IS NOT NULL
ON CONFLICT DO NOTHING;
DROP POLICY homelab_datasubject_directory_backfill ON public.techstack_memberships;
DROP POLICY homelab_datasubject_directory_backfill ON public.identity_subject_links;

DO $datasubject_coverage_posture$
DECLARE
    signature text;
    protected text[] := ARRAY[
        'household_projection_bindings',
        'servers',
        'techstack_vm_leases',
        'managed_runtime_support_replacements',
        'managed_runtime_capacity_reservations',
        'managed_runtime_server_slots',
        'provider_stale_capacity_recovery_candidates',
        'homelab_identity_mutation_receipts'
    ];
    rel text;
BEGIN
    -- ALTER FUNCTION OWNER requires the ability to SET ROLE to the new owner,
    -- and that owner needs CREATE on the schema for the transfer. PostgreSQL
    -- 16 records a non-superuser role creator as an admin member granted by
    -- the bootstrap superuser, with INHERIT and SET off, and REVOKE does not
    -- delete that row. A pre-created role needs that same admin membership
    -- from cluster bootstrap. The grant below is recorded to the migration
    -- role, so the following REVOKE removes SET and leaves no way to become
    -- the definer. INHERIT stays off for both grants.
    EXECUTE 'GRANT CREATE ON SCHEMA public TO homelab_datasubject_definer';
    EXECUTE 'GRANT homelab_datasubject_definer TO CURRENT_USER WITH ADMIN FALSE, INHERIT FALSE, SET TRUE';
    FOREACH signature IN ARRAY ARRAY[
        'homelab_datasubject_coverage_inventory(text,text)',
        'homelab_datasubject_account_erase(text,text,boolean)'
    ] LOOP
        EXECUTE format('ALTER FUNCTION public.%s OWNER TO homelab_datasubject_definer', signature);
    END LOOP;
    EXECUTE 'REVOKE homelab_datasubject_definer FROM CURRENT_USER';
    EXECUTE 'REVOKE CREATE ON SCHEMA public FROM homelab_datasubject_definer';

    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_policy
        WHERE polname IN (
            'homelab_datasubject_household_count',
            'homelab_datasubject_membership_span',
            'homelab_datasubject_guard_count',
            'homelab_datasubject_directory_backfill'
        )
    ) OR EXISTS (
        SELECT 1
        FROM pg_catalog.pg_auth_members m
        JOIN pg_catalog.pg_roles granted ON granted.oid = m.roleid
        JOIN pg_catalog.pg_roles member_role ON member_role.oid = m.member
        WHERE granted.rolname = 'homelab_datasubject_definer'
          AND (
              member_role.rolname IS DISTINCT FROM current_user
              OR m.inherit_option
              OR m.set_option
          )
    ) OR EXISTS (
        SELECT 1
        FROM pg_catalog.pg_auth_members m
        JOIN pg_catalog.pg_roles member_role ON member_role.oid = m.member
        WHERE member_role.rolname = 'homelab_datasubject_definer'
    ) THEN
        RAISE EXCEPTION 'datasubject transient read authority not removed' USING ERRCODE = '55000';
    END IF;
    FOREACH rel IN ARRAY protected LOOP
        IF pg_catalog.to_regclass(format('public.%I', rel)) IS NULL THEN
            CONTINUE;
        END IF;
        IF pg_catalog.has_table_privilege('homelab_datasubject_definer', format('public.%I', rel), 'DELETE') THEN
            RAISE EXCEPTION 'datasubject definer holds DELETE on %', rel USING ERRCODE = '42501';
        END IF;
    END LOOP;
    FOREACH signature IN ARRAY ARRAY[
        'homelab_datasubject_coverage_inventory(text,text)',
        'homelab_datasubject_account_erase(text,text,boolean)'
    ] LOOP
        IF NOT EXISTS (
            SELECT 1
            FROM pg_catalog.pg_proc f
            JOIN pg_catalog.pg_namespace n ON n.oid = f.pronamespace
            JOIN pg_catalog.pg_roles owner ON owner.oid = f.proowner
            WHERE n.nspname = 'public' AND f.oid = pg_catalog.to_regprocedure(format('public.%s', signature))
              AND f.prosecdef
              AND owner.rolname = 'homelab_datasubject_definer'
              AND NOT owner.rolcanlogin
              AND NOT owner.rolbypassrls
              AND NOT owner.rolinherit
              AND NOT owner.rolsuper
              AND EXISTS (
                  SELECT 1 FROM pg_catalog.unnest(f.proconfig) configuration
                  WHERE pg_catalog.replace(configuration, ' '::text, ''::text) = 'search_path=pg_catalog,public,pg_temp'
              )
              AND pg_catalog.strpos(f.prosrc, 'CREATE POLICY') = 0
              AND pg_catalog.strpos(f.prosrc, 'DROP POLICY') = 0
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.aclexplode(COALESCE(f.proacl, pg_catalog.acldefault('f', f.proowner))) acl
                  WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
              )
        ) THEN
            RAISE EXCEPTION 'datasubject coverage routine posture is unsafe' USING ERRCODE = '42501';
        END IF;
    END LOOP;
END $datasubject_coverage_posture$;
