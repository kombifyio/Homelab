-- An account erasure ends with the tenant gone, or says why it is not.
--
-- homelab_datasubject_account_erase (migration 242) asked for a policy for
-- PUBLIC with cardinality(polroles) = 0, but pg_policy stores PUBLIC as {0}.
-- The first tenant table with row security therefore counted as unreadable and
-- as an occupant, and the scan ended there: the tenant and its auth_config were
-- neither deleted nor reported, and the erasure looked complete. The id of a
-- personal tenant contains the person's account id.
--
-- This migration replaces that routine. Its owner, search_path and callers stay
-- as 242 left them:
--   * PUBLIC is role oid 0, in the permissive and in the restrictive test.
--   * A table the definer cannot read never ends the scan. If nobody else is
--     known in the tenant, each such table is returned as blocked:unreadable,
--     so the erasure stays open and names it. If somebody else is known, the
--     tenant stays anyway and nothing blocks. A table that decides what is left
--     of the subject itself (account, household, provider) always blocks.
--   * For the sole occupant the routine always answers for the tenant:
--     deleted, blocked:<cause> or kept:tenant_container. 242 kept the tenant
--     silently when any other row of it was left. A kept tenant is answered
--     together with every table that keeps it.
--   * The tenant row is locked before the first account row. 242 took no lock,
--     so a row written meanwhile was lost to the cascade, or a row of the
--     subject itself counted as somebody else.
--   * A membership can name a user id and another subject id, and the subject
--     directory gets an entry for each. The second id counts as the subject only
--     when that membership proves it and nothing contradicts it; a contradicted
--     pair blocks. 242 always took it for somebody else and ended without an
--     answer. A session proves nothing: it goes as one row, and its other id
--     stays another person.
--   * Somebody else is only who a row of the tenant names. A row of the subject
--     that is still there at the end blocks.
--   * Row security counts as passed only for the exact policies this schema has.
--   * audit_events and activity_log rows that name no person belong to the
--     tenant of the sole occupant and are deleted with it. 242 let one such row
--     keep the tenant. A row with any other actor names a person and keeps it.
--
-- Six tables failed the corrected test, each for a real reason:
--   * ionos_pool_generations, ionos_pool_commands, managed_app_slot_reservations,
--     fly_machine_generations and fly_machine_commands admit only the
--     application login, through a restrictive policy for PUBLIC. That policy
--     now names the definer as an alternative. The permissive tenant_isolation
--     still limits it to the current tenant, and it holds SELECT only. The rows
--     are custody of provider workloads, so any of them keeps the tenant.
--   * household_projection_attempts has a policy for the household worker only.
--     The definer gets one for the current tenant, for SELECT.
--
-- Eleven tables hold one row per tenant that wakes a background sweep. Such a
-- row names no person, but 242 counts it as an occupant, and stack_tenant_directory
-- keeps it for good, so no person who ever had a stack would lose the tenant.
-- They no longer count and go with the tenant, through a helper of the table
-- owner that only the definer may call. The definer gets no DELETE for that.
--
-- Alone this migration takes these 6 tables. A database that also still misses
-- 241 to 247 takes them all in one batch, 16 tables.
-- forward-lock-budget: access-exclusive 16
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

-- Only the read side changes. WITH CHECK stays as migration 206 left it.
ALTER POLICY ionos_pool_verified_identity ON public.ionos_pool_generations
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()))
        OR current_user = 'homelab_datasubject_definer');
ALTER POLICY ionos_pool_verified_identity ON public.ionos_pool_commands
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR current_user = 'homelab_datasubject_definer');
ALTER POLICY managed_app_slot_verified_identity ON public.managed_app_slot_reservations
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR current_user = 'homelab_datasubject_definer');
ALTER POLICY fly_machines_verified_identity ON public.fly_machine_generations
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR current_user = 'homelab_datasubject_definer');
ALTER POLICY fly_machines_verified_identity ON public.fly_machine_commands
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR current_user = 'homelab_datasubject_definer');
CREATE POLICY homelab_datasubject_definer_select ON public.household_projection_attempts
    FOR SELECT TO homelab_datasubject_definer USING (tenant_id = current_setting('app.tenant_id', true));

-- Tables created after 242 got no SELECT from it.
DO $datasubject_definer_select$
DECLARE
    rel text;
BEGIN
    FOR rel IN
        SELECT c.relname
        FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
          AND EXISTS (
              SELECT 1 FROM pg_catalog.pg_attribute a
              WHERE a.attrelid = c.oid AND a.attname = 'tenant_id'
                AND a.attnum > 0 AND NOT a.attisdropped
          )
          AND NOT pg_catalog.has_table_privilege('homelab_datasubject_definer', c.oid, 'SELECT')
    LOOP
        EXECUTE format('GRANT SELECT ON TABLE public.%I TO homelab_datasubject_definer', rel);
    END LOOP;
END $datasubject_definer_select$;

-- The wake rows have no row security and no foreign key to the tenant. The
-- helper works on the current tenant only, and only once the tenant is gone.
CREATE FUNCTION public.homelab_tenant_wake_rows_erase()
RETURNS void
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $wake$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
BEGIN
    IF scoped IS NULL OR EXISTS (SELECT 1 FROM public.techstack_tenants WHERE id = scoped) THEN
        RAISE EXCEPTION 'wake rows go only with their tenant' USING ERRCODE = '42501';
    END IF;
    DELETE FROM public.app_update_tenant_breakers WHERE tenant_id = scoped;
    DELETE FROM public.drift_schedule_tenants WHERE tenant_id = scoped;
    DELETE FROM public.guard_drive_health_tenants WHERE tenant_id = scoped;
    DELETE FROM public.job_execution_reclaim_tenants WHERE tenant_id = scoped;
    DELETE FROM public.pending_job_tenants WHERE tenant_id = scoped;
    DELETE FROM public.ril_signal_delivery_tenants WHERE tenant_id = scoped;
    DELETE FROM public.ril_workflow_tenants WHERE tenant_id = scoped;
    DELETE FROM public.server_maintenance_tenants WHERE tenant_id = scoped;
    DELETE FROM public.server_registry_outbox_prune_tenants WHERE tenant_id = scoped;
    DELETE FROM public.server_registry_sweep_tenants WHERE tenant_id = scoped;
    DELETE FROM public.stack_tenant_directory WHERE tenant_id = scoped;
END $wake$;
REVOKE ALL ON FUNCTION public.homelab_tenant_wake_rows_erase() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.homelab_tenant_wake_rows_erase() TO homelab_datasubject_definer;

-- SELECT ... FOR UPDATE on the tenant row needs UPDATE on one column. The
-- definer already holds DELETE on the table, and set_updated_at overwrites this
-- column on every update.
GRANT UPDATE (updated_at) ON TABLE public.techstack_tenants TO homelab_datasubject_definer;

-- An erasure also forgets the other directory entries of the person. The
-- function deletes one entry of the current tenant and nothing else.
GRANT EXECUTE ON FUNCTION public.techstack_forget_subject_directory(text, text) TO homelab_datasubject_definer;

-- Replacing a routine needs the rights of its owner. The migration role holds
-- only ADMIN on the definer, so it takes them for this one statement. CREATE OR
-- REPLACE keeps owner and grants.
DO $datasubject_definer_rights$
BEGIN
    EXECUTE 'GRANT homelab_datasubject_definer TO CURRENT_USER WITH ADMIN FALSE, INHERIT TRUE, SET FALSE';
END $datasubject_definer_rights$;

CREATE OR REPLACE FUNCTION public.homelab_datasubject_account_erase(p_tenant text, p_subject text, p_reset boolean)
RETURNS TABLE(table_name text, row_count bigint, outcome text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $erase$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    live_n bigint := 0;
    tomb_n bigint := 0;
    other_binding bigint := 0;
    n bigint := 0;
    own_n bigint := 0;
    account_blocked boolean := false;
    occupied bigint := 0;
    own_ids text[] := ARRAY[]::text[];
    linked_ids text[];
    linked_n bigint := 0;
    other_n bigint := 0;
    own_left boolean := false;
    user_ids text[] := ARRAY[]::text[];
    locked_ids text[] := ARRAY[]::text[];
    deletable_ids text[] := ARRAY[]::text[];
    uid text;
    relname text;
    unreadable text[];
    holders text[] := ARRAY[]::text[];
    holder_rows bigint[] := ARRAY[]::bigint[];
    tenant_blocked text := '';
    auth_deleted bigint := 0;
    audit_deleted bigint := 0;
    activity_deleted bigint := 0;
    tenant_deleted bigint := 0;
    lease_subject boolean := false;
    owner_column text;
    provider text[] := ARRAY[
        'servers', 'techstack_vm_leases', 'managed_runtime_support_replacements'
    ];
    -- One row per tenant that wakes a background sweep. It names no person,
    -- and homelab_tenant_wake_rows_erase removes it with the tenant.
    wake text[] := ARRAY[
        'app_update_tenant_breakers', 'drift_schedule_tenants', 'guard_drive_health_tenants',
        'job_execution_reclaim_tenants', 'pending_job_tenants', 'ril_signal_delivery_tenants',
        'ril_workflow_tenants', 'server_maintenance_tenants', 'server_registry_outbox_prune_tenants',
        'server_registry_sweep_tenants', 'stack_tenant_directory'
    ];
    -- What is left of this subject itself is decided here.
    account text[] := ARRAY[
        'techstack_memberships', 'identity_subject_links', 'local_auth_identities', 'auth_sessions',
        'techstack_subject_directory', 'auth_config', 'techstack_roles', 'audit_events', 'activity_log',
        'feature_audit', 'household_projection_bindings'
    ];
    -- Counted as persons, or deleted with the tenant.
    uncounted text[] := ARRAY[
        'techstack_memberships', 'identity_subject_links', 'local_auth_identities', 'auth_sessions',
        'techstack_subject_directory', 'auth_config', 'techstack_roles'
    ];
    -- The columns that name a person. Such a row names the subject, somebody else
    -- or nobody.
    person_rows constant text[] := ARRAY[
        ['techstack_memberships', 'user_id', 'subject_id'],
        ['identity_subject_links', 'subject_id', 'subject_id'],
        ['local_auth_identities', 'user_id', 'user_id'],
        ['auth_sessions', 'user_id', 'subject_id'],
        ['household_projection_bindings', 'owner_subject_id', 'owner_subject_id']
    ];
    person_row text[];
    -- The policies of this schema that let the definer read every row of the
    -- current tenant, exactly as pg_get_expr prints them. A new form is
    -- unreadable until it is added here.
    admits constant text[] := ARRAY[
        'true',
        $sql$(tenant_id = current_setting('app.tenant_id'::text, true))$sql$,
        $sql$(tenant_id = NULLIF(current_setting('app.tenant_id'::text, true), ''::text))$sql$
    ];
    -- Restrictions that name the definer as their own alternative.
    definer_exempt constant text[] := ARRAY[
        $sql$(((SESSION_USER = ANY (ARRAY['techstack_application'::name, 'homelab_application'::name])) AND (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id))) OR (CURRENT_USER = 'homelab_datasubject_definer'::name))$sql$,
        $sql$(((SESSION_USER = ANY (ARRAY['techstack_application'::name, 'homelab_application'::name])) AND (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id)) AND (subject_id = ( SELECT kombify_ctx.subject() AS subject))) OR (CURRENT_USER = 'homelab_datasubject_definer'::name))$sql$
    ];
    -- Restrictions for the logins in restricted_logins only.
    login_exempt constant text[] := ARRAY[
        $sql$((SESSION_USER <> ALL (ARRAY['techstack_application'::name, 'homelab_application'::name])) OR (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id)))$sql$,
        $sql$((SESSION_USER <> ALL (ARRAY['techstack_application'::name, 'homelab_application'::name])) OR ((tenant_id = ( SELECT kombify_ctx.org_id() AS org_id)) AND (subject_id = ( SELECT kombify_ctx.subject() AS subject))))$sql$,
        $sql$((SESSION_USER <> ALL (ARRAY['techstack_application'::name, 'homelab_application'::name])) OR ((tenant_id = ( SELECT kombify_ctx.org_id() AS org_id)) AND (owner_subject_id = ( SELECT kombify_ctx.subject() AS subject))))$sql$,
        $sql$((SESSION_USER <> ALL (ARRAY['techstack_backup_worker'::name, 'homelab_backup_worker'::name])) OR (CURRENT_USER <> ALL (ARRAY['techstack_backup_worker'::name, 'homelab_backup_worker'::name])) OR (type = 'backup'::text))$sql$,
        $sql$((SESSION_USER <> ALL (ARRAY['techstack_backup_worker'::name, 'homelab_backup_worker'::name])) OR ((command_family = 'stackkit'::text) AND ((command_json ->> 'operation'::text) = 'STACKKIT_OPERATION_BACKUP_RUN'::text)))$sql$,
        $sql$((SESSION_USER <> ALL (ARRAY['techstack_household_worker'::name, 'homelab_household_worker'::name])) OR ((command_family = 'stackkit'::text) AND ((command_json ->> 'operation'::text) = ANY (ARRAY['STACKKIT_OPERATION_HOUSEHOLD_PROJECT'::text, 'STACKKIT_OPERATION_HOUSEHOLD_LIST'::text, 'STACKKIT_OPERATION_HOUSEHOLD_REMOVE'::text]))))$sql$
    ];
    restricted_logins constant text[] := ARRAY[
        'techstack_application', 'homelab_application', 'techstack_backup_worker', 'homelab_backup_worker',
        'techstack_household_worker', 'homelab_household_worker'
    ];
    -- The rows of audit_events and activity_log that name no person. The holder
    -- scan and the delete use the same text, so a row is either deleted with the
    -- tenant or keeps it. Besides no actor, only these writers put something
    -- else than a person's subject there:
    --   * the workflow of a provider incident is owned by the tenant itself
    --     (internal/providerincidents/dispatcher.go, pkg/ril/workflow/pg_store.go);
    --   * the two request journals of the privileged issuer hold the service name
    --     of the calling deployment (internal/executioncustody/replay.go).
    -- Any other actor counts as a person. A new writer that records a machine
    -- keeps the tenant until it is added here.
    no_person_activity constant text := $sql$COALESCE(actor_subject_id, '') = ''$sql$;
    no_person_audit constant text := $sql$(
        COALESCE(actor_subject_id, '') = ''
        OR (actor_subject_id = tenant_id AND resource_type = 'ril_workflow_run'
            AND starts_with(action, 'ril.workflow.') AND starts_with(resource_id, 'provider-incident-'))
        OR (actor_subject_id ~ '^[a-z0-9][a-z0-9._-]{0,127}$'
            AND (resource_type, action) IN (('native_gateway_admission', 'execution.gateway.bound'),
                                            ('native_gateway_admission', 'execution.gateway.created'),
                                            ('native_execution_request', 'execution.request.admitted')))
    )$sql$;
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

    -- A grant is not a policy. Row security that this role cannot pass returns
    -- zero rows, which must not be read as an empty table. A count is proven by
    -- a permissive SELECT/ALL policy that applies to this role and admits the
    -- whole tenant, and by no restrictive policy it may fail. A permissive
    -- policy without USING admits nothing, a restrictive one restricts nothing.
    -- pg_policy stores PUBLIC as role oid 0.
    WITH applied AS (
        SELECT pol.polrelid, pol.polpermissive, pg_catalog.pg_get_expr(pol.polqual, pol.polrelid) AS qual
          FROM pg_catalog.pg_policy pol
         WHERE pol.polcmd = ANY (ARRAY['*'::"char", 'r'::"char"])
           AND EXISTS (
               SELECT 1 FROM pg_catalog.unnest(pol.polroles) applies(role)
               WHERE CASE WHEN applies.role = 0 THEN true
                          ELSE pg_catalog.pg_has_role('homelab_datasubject_definer', applies.role, 'USAGE') END
           )
    )
    SELECT COALESCE(pg_catalog.array_agg(c.relname::text ORDER BY c.relname), '{}') INTO unreadable
      FROM pg_catalog.pg_class c
      JOIN pg_catalog.pg_namespace ns ON ns.oid = c.relnamespace
     WHERE ns.nspname = 'public' AND c.relkind IN ('r', 'p')
       AND EXISTS (
           SELECT 1 FROM pg_catalog.pg_attribute a
           WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND a.attnum > 0 AND NOT a.attisdropped
       )
       AND (
           NOT pg_catalog.has_table_privilege('homelab_datasubject_definer', c.oid, 'SELECT')
           OR (c.relrowsecurity AND NOT EXISTS (
               SELECT 1 FROM applied
               WHERE applied.polrelid = c.oid AND applied.polpermissive
                 AND COALESCE(applied.qual = ANY (admits), false)
           ))
           OR (c.relrowsecurity AND EXISTS (
               SELECT 1 FROM applied
               WHERE applied.polrelid = c.oid AND NOT applied.polpermissive AND applied.qual IS NOT NULL
                 AND NOT (applied.qual = ANY (admits || definer_exempt)
                          OR (applied.qual = ANY (login_exempt) AND session_user <> ALL (restricted_logins)))
           ))
       );
    -- These tables decide what is left of this subject itself, so an unknown
    -- count blocks whoever else is in the tenant.
    FOREACH relname IN ARRAY unreadable LOOP
        IF relname = ANY(provider || account) THEN
            account_blocked := true;
            table_name := relname; row_count := 0; outcome := 'blocked:unreadable'; RETURN NEXT;
        END IF;
    END LOOP;
    IF account_blocked THEN
        RETURN;
    END IF;

    -- The tenant row is locked before every user and account row and until the
    -- caller ends the transaction. An insert into a table with a foreign key to
    -- the tenant locks in this order too: first the tenant (FOR KEY SHARE), then
    -- the user. An open insert is waited for and then seen; a later one waits,
    -- and is refused when the tenant is gone. So nobody loses a row to the
    -- cascade. identity_subject_links has no such foreign key: a link committed
    -- during this routine is found by the last check, a later one is not.
    PERFORM 1 FROM public.techstack_tenants WHERE id = scoped FOR UPDATE;

    -- Ids are compared trimmed, as the directory stores them. A second id is the
    -- subject's own only if one membership here pairs the two, no other
    -- membership here names either, and no membership or session of any tenant
    -- pairs the second id with a third. Local identities, break-glass admins and
    -- identity links hold a single id, so they pair nothing. A pair that fails
    -- this may join two people: nothing is deleted.
    own_ids := ARRAY[p_subject];
    SELECT pg_catalog.array_agg(DISTINCT named.id) INTO linked_ids
      FROM public.techstack_memberships m
      CROSS JOIN LATERAL (VALUES (pg_catalog.btrim(m.user_id)), (pg_catalog.btrim(m.subject_id))) named(id)
     WHERE m.tenant_id = scoped AND p_subject IN (pg_catalog.btrim(m.user_id), pg_catalog.btrim(m.subject_id))
       AND named.id NOT IN ('', p_subject);
    IF linked_ids IS NOT NULL THEN
        own_ids := own_ids || linked_ids;
        -- The proving membership is one of the first kind.
        SELECT pg_catalog.count(*) INTO n
          FROM (SELECT tenant_id, pg_catalog.btrim(user_id) AS a, pg_catalog.btrim(subject_id) AS b FROM public.techstack_memberships) m
         WHERE (m.tenant_id = scoped AND (m.a = ANY (own_ids) OR m.b = ANY (own_ids)))
            OR (m.a = ANY (linked_ids) AND m.b <> ALL (own_ids || ''::text))
            OR (m.b = ANY (linked_ids) AND m.a <> ALL (own_ids || ''::text));
        IF n > 1 THEN
            account_blocked := true;
            table_name := 'techstack_memberships'; row_count := n; outcome := 'blocked:ambiguous_identity'; RETURN NEXT;
        END IF;
        SELECT pg_catalog.count(*) INTO n
          FROM (SELECT pg_catalog.btrim(user_id) AS a, pg_catalog.btrim(subject_id) AS b FROM public.auth_sessions) s
         WHERE (s.a = ANY (linked_ids) AND s.b <> ALL (own_ids || ''::text))
            OR (s.b = ANY (linked_ids) AND s.a <> ALL (own_ids || ''::text));
        IF n > 0 THEN
            account_blocked := true;
            table_name := 'auth_sessions'; row_count := n; outcome := 'blocked:ambiguous_identity'; RETURN NEXT;
        END IF;
        IF account_blocked THEN
            RETURN;
        END IF;
    END IF;

    IF pg_catalog.to_regclass('public.household_projection_bindings') IS NOT NULL THEN
        SELECT pg_catalog.count(*) FILTER (WHERE pg_catalog.btrim(owner_subject_id) = ANY (own_ids) AND action = 'add'),
               pg_catalog.count(*) FILTER (WHERE pg_catalog.btrim(owner_subject_id) = ANY (own_ids) AND action = 'remove'),
               pg_catalog.count(*) FILTER (WHERE pg_catalog.btrim(owner_subject_id) = ANY (own_ids) AND action NOT IN ('add', 'remove'))
          INTO live_n, tomb_n, other_binding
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
                'SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1 AND (owner_subject_id = $2 OR subject_id = $2)', relname)
                INTO own_n USING scoped, p_subject;
        ELSE
            EXECUTE format(
                'SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1 AND owner_subject_id = $2', relname)
                INTO own_n USING scoped, p_subject;
        END IF;
        IF own_n > 0 THEN
            account_blocked := true;
            table_name := relname; row_count := own_n; outcome := 'blocked:no_delete_privilege'; RETURN NEXT;
        END IF;
    END LOOP;
    IF account_blocked THEN
        RETURN;
    END IF;

    -- In id order, so two erasures never lock the same users crosswise. A user is
    -- found by the exact id that a row of the person holds: trimming that id could
    -- lead to the row of somebody else.
    SELECT COALESCE(pg_catalog.array_agg(DISTINCT ids.uid ORDER BY ids.uid), ARRAY[]::text[])
      INTO user_ids
      FROM (
        SELECT p_subject AS uid
        UNION
        SELECT pg_catalog.unnest(ARRAY[user_id, subject_id]) FROM public.techstack_memberships
        WHERE tenant_id = scoped AND (pg_catalog.btrim(user_id) = ANY (own_ids) OR pg_catalog.btrim(subject_id) = ANY (own_ids))
        UNION
        SELECT user_id FROM public.local_auth_identities
        WHERE tenant_id = scoped AND pg_catalog.btrim(user_id) = ANY (own_ids)
        UNION
        SELECT user_id FROM public.auth_sessions
        WHERE tenant_id = scoped AND pg_catalog.btrim(user_id) = ANY (own_ids)
      ) ids
     WHERE pg_catalog.btrim(ids.uid) = ANY (own_ids);

    FOREACH uid IN ARRAY user_ids LOOP
        PERFORM 1 FROM public.techstack_users WHERE id = uid FOR UPDATE;
        IF FOUND THEN
            locked_ids := locked_ids || uid;
        END IF;
    END LOOP;

    DELETE FROM public.auth_sessions
     WHERE tenant_id = scoped AND (pg_catalog.btrim(subject_id) = ANY (own_ids) OR pg_catalog.btrim(user_id) = ANY (own_ids));
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'auth_sessions'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.local_auth_identities
     WHERE tenant_id = scoped AND pg_catalog.btrim(user_id) = ANY (own_ids);
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'local_auth_identities'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.audit_events
     WHERE tenant_id = scoped AND pg_catalog.btrim(actor_subject_id) = ANY (own_ids);
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'audit_events'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.activity_log
     WHERE tenant_id = scoped AND pg_catalog.btrim(actor_subject_id) = ANY (own_ids);
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'activity_log'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    IF pg_catalog.to_regclass('public.feature_audit') IS NOT NULL THEN
        EXECUTE 'DELETE FROM public.feature_audit WHERE tenant_id = $1 AND pg_catalog.btrim(subject_id) = ANY ($2)'
            USING scoped, own_ids;
        GET DIAGNOSTICS n = ROW_COUNT;
        IF n > 0 THEN
            table_name := 'feature_audit'; row_count := n; outcome := 'deleted'; RETURN NEXT;
        END IF;
    END IF;
    DELETE FROM public.identity_subject_links
     WHERE tenant_id = scoped AND pg_catalog.btrim(subject_id) = ANY (own_ids);
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'identity_subject_links'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;
    DELETE FROM public.techstack_memberships
     WHERE tenant_id = scoped AND (pg_catalog.btrim(subject_id) = ANY (own_ids) OR pg_catalog.btrim(user_id) = ANY (own_ids));
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN
        table_name := 'techstack_memberships'; row_count := n; outcome := 'deleted'; RETURN NEXT;
    END IF;

    IF pg_catalog.cardinality(locked_ids) > 0 THEN
        FOREACH uid IN ARRAY locked_ids LOOP
            SELECT pg_catalog.count(*) INTO n FROM public.techstack_memberships
             WHERE tenant_id IS DISTINCT FROM scoped AND pg_catalog.btrim(uid) IN (pg_catalog.btrim(user_id), pg_catalog.btrim(subject_id));
            IF n = 0 THEN
                SELECT pg_catalog.count(*) INTO n FROM public.local_auth_identities
                 WHERE tenant_id IS DISTINCT FROM scoped AND pg_catalog.btrim(user_id) = pg_catalog.btrim(uid);
            END IF;
            IF n = 0 THEN
                SELECT pg_catalog.count(*) INTO n FROM public.auth_sessions
                 WHERE tenant_id IS DISTINCT FROM scoped AND pg_catalog.btrim(uid) IN (pg_catalog.btrim(user_id), pg_catalog.btrim(subject_id));
            END IF;
            IF n = 0 AND pg_catalog.to_regclass('public.breakglass_admin') IS NOT NULL THEN
                SELECT pg_catalog.count(*) INTO n FROM public.breakglass_admin WHERE pg_catalog.btrim(user_id) = pg_catalog.btrim(uid);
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

    -- Who is left. Only a row that names another person makes the tenant somebody
    -- else's. A row that still names the subject must not end silently: something
    -- hid it from the deletes above. A row that names nobody keeps the tenant.
    FOREACH person_row SLICE 1 IN ARRAY person_rows LOOP
        EXECUTE format(
            'SELECT pg_catalog.count(*) FILTER (WHERE own), pg_catalog.count(*) FILTER (WHERE NOT own AND other),
                    pg_catalog.count(*) FILTER (WHERE NOT own AND NOT other)
               FROM (SELECT COALESCE(pg_catalog.btrim(%2$I) = ANY ($2), false) OR COALESCE(pg_catalog.btrim(%3$I) = ANY ($2), false) AS own,
                            COALESCE(pg_catalog.btrim(%2$I), '''') <> '''' OR COALESCE(pg_catalog.btrim(%3$I), '''') <> '''' AS other
                       FROM public.%1$I WHERE tenant_id = $1) person',
            person_row[1], person_row[2], person_row[3]) INTO own_n, other_n, n USING scoped, own_ids;
        occupied := occupied + other_n;
        IF own_n > 0 THEN
            own_left := true;
            table_name := person_row[1]; row_count := own_n; outcome := 'blocked:own_rows_remain'; RETURN NEXT;
        END IF;
        -- The scan below counts the household rows itself.
        IF n > 0 AND person_row[1] <> 'household_projection_bindings' THEN
            holders := holders || person_row[1];
            holder_rows := holder_rows || n;
        END IF;
    END LOOP;
    -- The caller deletes the owned rows that name exactly the subject, and counts
    -- them again. Rows under the second id or a padded one block. A directory
    -- entry alone names nobody, because it outlives its rows; an entry with an
    -- owned row does.
    FOR relname, owner_column IN
        SELECT c.relname, a.attname
          FROM pg_catalog.pg_class c
          JOIN pg_catalog.pg_namespace ns ON ns.oid = c.relnamespace
          JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
         WHERE ns.nspname = 'public' AND c.relkind IN ('r', 'p')
           AND (a.attname = 'owner_subject_id' OR (c.relname = 'techstack_vm_leases' AND a.attname = 'subject_id'))
           AND c.relname <> ALL (ARRAY['techstack_subject_directory', 'household_projection_bindings'])
           AND EXISTS (
               SELECT 1 FROM pg_catalog.pg_attribute t
               WHERE t.attrelid = c.oid AND t.attname = 'tenant_id' AND t.attnum > 0 AND NOT t.attisdropped
           )
         ORDER BY c.relname, a.attname
    LOOP
        IF relname = ANY (unreadable) THEN
            IF pg_catalog.cardinality(own_ids) > 1 THEN
                own_left := true;
                table_name := relname; row_count := 0; outcome := 'blocked:unreadable'; RETURN NEXT;
            END IF;
            CONTINUE;
        END IF;
        EXECUTE format(
            'SELECT pg_catalog.count(*) FILTER (WHERE pg_catalog.btrim(r.%2$I) = ANY ($2) AND r.%2$I <> $3),
                    pg_catalog.count(*) FILTER (WHERE pg_catalog.btrim(r.%2$I) <> ALL ($2) AND EXISTS (
                        SELECT 1 FROM public.techstack_subject_directory d
                         WHERE d.tenant_id = $1 AND d.owner_subject_id = pg_catalog.btrim(r.%2$I)))
               FROM public.%1$I r WHERE r.tenant_id = $1',
            relname, owner_column) INTO linked_n, other_n USING scoped, own_ids, p_subject;
        occupied := occupied + other_n;
        IF linked_n > 0 THEN
            own_left := true;
            table_name := relname; row_count := linked_n; outcome := 'blocked:linked_id_rows'; RETURN NEXT;
        END IF;
    END LOOP;
    IF own_left THEN
        RETURN;
    END IF;
    -- The caller forgets the entry of p_subject itself.
    IF occupied > 0 THEN
        FOREACH uid IN ARRAY own_ids LOOP
            IF uid <> p_subject THEN
                PERFORM public.techstack_forget_subject_directory(scoped, uid);
            END IF;
        END LOOP;
        RETURN;
    END IF;

    -- Nobody else is known. Every other row of the tenant keeps it: such a row
    -- is not this subject's to drop unseen. Only the audit and activity rows that
    -- name no person do not count, because they go with the tenant.
    FOR relname IN
        SELECT c.relname
        FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace ns ON ns.oid = c.relnamespace
        WHERE ns.nspname = 'public' AND c.relkind IN ('r', 'p')
          AND c.relname <> ALL(uncounted || wake || unreadable)
          AND EXISTS (
              SELECT 1 FROM pg_catalog.pg_attribute a
              WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND a.attnum > 0 AND NOT a.attisdropped
          )
        ORDER BY c.relname
    LOOP
        EXECUTE format('SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1', relname)
            || CASE relname
                   WHEN 'audit_events' THEN ' AND (' || no_person_audit || ') IS NOT TRUE'
                   WHEN 'activity_log' THEN ' AND (' || no_person_activity || ') IS NOT TRUE'
                   ELSE ''
               END
            INTO n USING scoped;
        IF n > 0 THEN
            holders := holders || relname;
            holder_rows := holder_rows || n;
        END IF;
    END LOOP;
    -- A table this role cannot read may still name somebody, so it keeps the
    -- erasure open unless another member's provider rows already prove that the
    -- tenant stays. Then it is named among what keeps the tenant, with no count.
    IF NOT holders && provider AND pg_catalog.cardinality(unreadable) > 0 THEN
        FOREACH relname IN ARRAY unreadable LOOP
            table_name := relname; row_count := 0; outcome := 'blocked:unreadable'; RETURN NEXT;
        END LOOP;
        RETURN;
    END IF;
    FOREACH relname IN ARRAY unreadable LOOP
        holders := holders || relname;
        holder_rows := holder_rows || 0::bigint;
    END LOOP;

    -- The sole occupant always gets an answer for the tenant: deleted, blocked
    -- or kept:tenant_container. A kept tenant is followed by one row per table
    -- that keeps it, with the same outcome: a release that knows only the first
    -- row reads them alike.
    -- That also holds when only other rows are left of a tenant.
    -- A kept tenant keeps every directory entry, so the next erasure finds it. A
    -- deleted one takes them along; the caller forgets the one of p_subject.
    IF pg_catalog.cardinality(holders) > 0 THEN
        table_name := 'techstack_tenants'; row_count := 1; outcome := 'kept:tenant_container'; RETURN NEXT;
        FOR i IN 1 .. pg_catalog.cardinality(holders) LOOP
            table_name := holders[i]; row_count := holder_rows[i]; RETURN NEXT;
        END LOOP;
    ELSE
        BEGIN
            DELETE FROM public.auth_config WHERE tenant_id = scoped;
            GET DIAGNOSTICS auth_deleted = ROW_COUNT;
            EXECUTE 'DELETE FROM public.audit_events WHERE tenant_id = $1 AND ' || no_person_audit USING scoped;
            GET DIAGNOSTICS audit_deleted = ROW_COUNT;
            EXECUTE 'DELETE FROM public.activity_log WHERE tenant_id = $1 AND ' || no_person_activity USING scoped;
            GET DIAGNOSTICS activity_deleted = ROW_COUNT;
            DELETE FROM public.techstack_tenants WHERE id = scoped;
            GET DIAGNOSTICS tenant_deleted = ROW_COUNT;
            PERFORM public.homelab_tenant_wake_rows_erase();
            FOR uid IN SELECT owner_subject_id FROM public.techstack_subject_directory
                        WHERE tenant_id = scoped AND owner_subject_id <> p_subject LOOP
                PERFORM public.techstack_forget_subject_directory(scoped, uid);
            END LOOP;
        EXCEPTION
            WHEN foreign_key_violation OR restrict_violation OR raise_exception OR object_not_in_prerequisite_state THEN
                -- The triggers that keep rows raise the last two. The block rolls
                -- the deletes back. Variable assignments do not,
                -- so a later RETURN NEXT must not report them as deleted.
                tenant_blocked := SQLSTATE;
                auth_deleted := 0;
                audit_deleted := 0;
                activity_deleted := 0;
                tenant_deleted := 0;
        END;
        IF tenant_blocked <> '' THEN
            table_name := 'techstack_tenants'; row_count := 1; outcome := 'blocked:sqlstate_' || tenant_blocked; RETURN NEXT;
        END IF;
        IF auth_deleted > 0 THEN
            table_name := 'auth_config'; row_count := auth_deleted; outcome := 'deleted'; RETURN NEXT;
        END IF;
        -- The subject's own rows of these tables were returned above. The caller
        -- adds both numbers.
        IF audit_deleted > 0 THEN
            table_name := 'audit_events'; row_count := audit_deleted; outcome := 'deleted'; RETURN NEXT;
        END IF;
        IF activity_deleted > 0 THEN
            table_name := 'activity_log'; row_count := activity_deleted; outcome := 'deleted'; RETURN NEXT;
        END IF;
        IF tenant_deleted > 0 THEN
            table_name := 'techstack_tenants'; row_count := tenant_deleted; outcome := 'deleted'; RETURN NEXT;
        END IF;
    END IF;
    RETURN;
END $erase$;

DO $datasubject_account_erase_posture$
BEGIN
    EXECUTE 'REVOKE homelab_datasubject_definer FROM CURRENT_USER';
    IF EXISTS (
        SELECT 1
        FROM pg_catalog.pg_auth_members m
        JOIN pg_catalog.pg_roles granted ON granted.oid = m.roleid
        JOIN pg_catalog.pg_roles member_role ON member_role.oid = m.member
        WHERE granted.rolname = 'homelab_datasubject_definer'
          AND (member_role.rolname IS DISTINCT FROM current_user OR m.inherit_option OR m.set_option)
    ) THEN
        RAISE EXCEPTION 'datasubject definer rights not returned' USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM pg_catalog.pg_proc f
        JOIN pg_catalog.pg_roles owner ON owner.oid = f.proowner
        WHERE f.oid = 'public.homelab_datasubject_account_erase(text,text,boolean)'::regprocedure
          AND f.prosecdef
          AND owner.rolname = 'homelab_datasubject_definer'
          AND EXISTS (
              SELECT 1 FROM pg_catalog.unnest(f.proconfig) configuration
              WHERE pg_catalog.replace(configuration, ' '::text, ''::text) = 'search_path=pg_catalog,public,pg_temp'
          )
          AND NOT EXISTS (
              SELECT 1 FROM pg_catalog.aclexplode(COALESCE(f.proacl, pg_catalog.acldefault('f', f.proowner))) acl
              WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
          )
    ) THEN
        RAISE EXCEPTION 'datasubject account erase posture is unsafe' USING ERRCODE = '42501';
    END IF;
END $datasubject_account_erase_posture$;
