-- An account that ever shared a home can be deleted, and the tenant of a person
-- who was alone in it goes with everything it holds.
--
-- 1. household_projection_bindings kept every member an owner ever added, also
--    after the removal, and its trigger refuses each DELETE (migration 168). The
--    erasure answered with a block that nothing could lift: whoever shared a home
--    once could never delete the account. The rows direct projections of this
--    owner at the owner's own stacks. Without owner and stacks nothing is left to
--    direct, so they go.
--    A person who is a member of somebody else's household leaves it without a
--    name, user name, e-mail address or account id: the reference goes, and the
--    projection stays only as an anonymous removal. Its cloud_subject becomes
--    'erased:' and the digest of the pair, which is also the key the owner's
--    server knows the projection by. So a removal that Cloud sends later still
--    ends the access on that server, and the owner's household goes on. Such a
--    person often has no other row in Homelab, so the lookup finds them here.
-- 2. The tenant of the last person stayed for good as soon as one row was left
--    that hangs on no stack, server or worker by foreign key: the command
--    history, alerts, agent enrollments, pairing codes, wrapped recovery keys.
--    Nobody can reach that tenant again. Its content goes now, but only when no
--    other person is known in it and no row in it has another owner. A table
--    this migration does not name still keeps the tenant and is reported.
--
-- The account routine belongs to homelab_datasubject_definer, and a release
-- refuses to start when that role may delete provider or household rows
-- (verifyDatasubjectDefinerPrivileges). Two routines of the table owner delete
-- instead, each for the current tenant only. Only the definer may call them.
-- The append-only triggers keep refusing every DELETE, with one exception: the
-- table owner while such a routine has named the row's tenant in
-- homelab.datasubject_tenant_erase. That setting alone admits nobody, because
-- the runtime login is not the table owner.
--
-- CREATE POLICY locks the three household tables for a moment.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

CREATE OR REPLACE FUNCTION public.household_projection_binding_monotonic()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public
AS $$
DECLARE
    erasing constant boolean := COALESCE(NULLIF(pg_catalog.current_setting('homelab.datasubject_tenant_erase', true), '') = OLD.tenant_id, false)
        AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID);
    returns boolean;
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF erasing THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'household projection bindings and tombstones are retained';
    END IF;
    -- The erasure takes the person out of the row: exactly this pair's digest,
    -- never another person, and never a live projection.
    IF erasing AND NEW.action = 'remove' AND NEW.revision >= OLD.revision
       AND NEW.cloud_subject = 'erased:' || pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(OLD.owner_subject_id || E'\n' || OLD.cloud_subject, 'UTF8')), 'hex')
       AND ROW(NEW.tenant_id, NEW.owner_subject_id, NEW.created_at)
           IS NOT DISTINCT FROM ROW(OLD.tenant_id, OLD.owner_subject_id, OLD.created_at) THEN
        RETURN NEW;
    END IF;
    -- The same person added again later: only the account id behind the digest
    -- takes the row back, and only with a newer add.
    returns := NEW.action = 'add' AND NEW.revision > OLD.revision
        AND OLD.cloud_subject = 'erased:' || pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(OLD.owner_subject_id || E'\n' || NEW.cloud_subject, 'UTF8')), 'hex');
    IF ROW(NEW.tenant_id, NEW.owner_subject_id, NEW.created_at)
       IS DISTINCT FROM ROW(OLD.tenant_id, OLD.owner_subject_id, OLD.created_at)
       OR (NOT returns AND ROW(NEW.cloud_subject, NEW.username) IS DISTINCT FROM ROW(OLD.cloud_subject, OLD.username))
       OR (OLD.stack_id <> '' AND NEW.stack_id IS DISTINCT FROM OLD.stack_id)
       OR (OLD.agent_id <> '' AND ROW(NEW.agent_id, NEW.stackkit_instance_id)
           IS DISTINCT FROM ROW(OLD.agent_id, OLD.stackkit_instance_id)) THEN
        RAISE EXCEPTION 'household projection target and person are immutable';
    END IF;
    IF NEW.revision < OLD.revision OR
       (NEW.revision = OLD.revision AND ROW(NEW.action, NEW.effect_digest)
           IS DISTINCT FROM ROW(OLD.action, OLD.effect_digest)) THEN
        RAISE EXCEPTION 'household projection generation cannot regress or conflict';
    END IF;
    IF OLD.stack_id = '' AND NEW.stack_id <> '' AND NEW.action <> 'add' THEN
        RAISE EXCEPTION 'a targetless removal cannot select a new node';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.reject_ril_audit_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_tenant_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'RIL audit rows are append-only';
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_credential_handle_reject_delete()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_catalog, pg_temp
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_tenant_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'credential custody handles cannot be deleted'
        USING ERRCODE = '55000';
END;
$$;

-- The audit of a move out of the shared tenant names the person as actor, subject
-- and target. It goes with the tenant it moved to.
CREATE OR REPLACE FUNCTION public.homelab_default_tenant_moves_append_only()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF NULLIF(pg_catalog.current_setting('homelab.datasubject_tenant_erase', true), '') = OLD.to_tenant
           AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
            RETURN OLD;
        END IF;
    END IF;
    RAISE EXCEPTION 'homelab_default_tenant_moves is append-only' USING ERRCODE = '42501';
END;
$$;

-- Row security is forced, so it holds for the table owner too. Every other
-- tenant table admits the current tenant; these two know only the verified
-- owner and the household worker. The table owner reaches the rows of the tenant
-- being erased and, outside such an erasure, none.
DO $household_owner_policies$
DECLARE
    rel text;
BEGIN
    FOREACH rel IN ARRAY ARRAY['household_projection_bindings', 'household_projection_attempts'] LOOP
        EXECUTE format('CREATE POLICY datasubject_tenant_erase_read ON public.%I FOR SELECT TO %I USING (tenant_id = NULLIF(current_setting(''homelab.datasubject_tenant_erase'', true), ''''))',
            rel, current_user);
        EXECUTE format('CREATE POLICY datasubject_tenant_erase_delete ON public.%I FOR DELETE TO %I USING (tenant_id = NULLIF(current_setting(''homelab.datasubject_tenant_erase'', true), ''''))',
            rel, current_user);
    END LOOP;
    EXECUTE format('CREATE POLICY datasubject_tenant_erase_update ON public.household_projection_bindings FOR UPDATE TO %I USING (tenant_id = NULLIF(current_setting(''homelab.datasubject_tenant_erase'', true), '''')) WITH CHECK (tenant_id = NULLIF(current_setting(''homelab.datasubject_tenant_erase'', true), ''''))',
        current_user);
    -- The lookup below reads the member rows of the one reference it was asked for.
    FOREACH rel IN ARRAY ARRAY['household_projection_bindings', 'household_identity_refs'] LOOP
        EXECUTE format('CREATE POLICY datasubject_member_lookup ON public.%I FOR SELECT TO %I USING (public.techstack_subject_ref(btrim(cloud_subject)) = NULLIF(current_setting(''homelab.datasubject_member_ref'', true), ''''))',
            rel, current_user);
    END LOOP;
END $household_owner_policies$;

-- The lookup of migration 156, which also finds a person by the household of
-- somebody else. They are not listed in the directory: everyone listed there
-- counts as one of the people of the tenant, and a member is none.
CREATE OR REPLACE FUNCTION public.techstack_lookup_subject_directory(p_ref text)
RETURNS TABLE(tenant_id text, owner_subject_id text)
LANGUAGE plpgsql SECURITY DEFINER VOLATILE
SET search_path = pg_catalog, public, pg_temp AS $lookup$
BEGIN
    IF p_ref IS NULL OR p_ref !~ '^sr1_[A-Za-z0-9_-]{43}$' THEN
        RAISE EXCEPTION 'exact subject ref required' USING ERRCODE = '22023';
    END IF;
    PERFORM pg_catalog.set_config('homelab.datasubject_member_ref', p_ref, true);
    RETURN QUERY SELECT listed.tenant, listed.subject FROM (
            SELECT d.tenant_id AS tenant, d.owner_subject_id AS subject FROM public.techstack_subject_directory d WHERE d.subject_ref = p_ref
            UNION
            SELECT b.tenant_id, pg_catalog.btrim(b.cloud_subject) FROM public.household_projection_bindings b
             WHERE public.techstack_subject_ref(pg_catalog.btrim(b.cloud_subject)) = p_ref
            UNION
            SELECT r.tenant_id, pg_catalog.btrim(r.cloud_subject) FROM public.household_identity_refs r
             WHERE public.techstack_subject_ref(pg_catalog.btrim(r.cloud_subject)) = p_ref
        ) listed ORDER BY listed.tenant LIMIT 64;
    PERFORM pg_catalog.set_config('homelab.datasubject_member_ref', '', true);
END $lookup$;

-- The household rows of a person in one tenant: the projections they directed at
-- others go with the last command of each, and in the household of another owner
-- they become an anonymous removal. The digests are those internal/household
-- builds: the key of a projection from the pair, the keys of its follow-up
-- removals from pair, server and agent, and the user name from the account id.
--
-- A user name that is not derived from the account id was adopted from an old
-- reference and may be a part of the e-mail address. It cannot be told again
-- from a later removal, so that row gives up its server too, and the removal
-- goes the way of every account without a projection
-- (internal/household/legacy_removal.go).
CREATE FUNCTION public.homelab_datasubject_household_erase(p_ids text[])
RETURNS TABLE(table_name text, row_count bigint)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $household$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    removal_digest constant text := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to('{"action":"remove","set":false}', 'UTF8')), 'hex');
    pair record;
    pair_key text;
    derived_name text;
    held public.household_projection_bindings%ROWTYPE;
    names text[];
    addresses text[];
    commands text[];
    earlier bigint;
    n bigint;
    bindings_n bigint := 0;
    refs_n bigint := 0;
BEGIN
    IF scoped IS NULL OR pg_catalog.cardinality(p_ids) IS NOT DISTINCT FROM 0 OR p_ids IS NULL THEN
        RAISE EXCEPTION 'household erase requires tenant and person' USING ERRCODE = '42501';
    END IF;
    PERFORM pg_catalog.set_config('homelab.datasubject_tenant_erase', scoped, true);
    DELETE FROM public.household_projection_attempts a
     USING public.household_projection_bindings b
     WHERE a.tenant_id = scoped AND b.tenant_id = scoped
       AND pg_catalog.btrim(b.owner_subject_id) = ANY (p_ids)
       AND (a.projection_key = pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(b.owner_subject_id || E'\n' || b.cloud_subject, 'UTF8')), 'hex')
            OR b.cloud_subject = 'erased:' || a.projection_key
            OR (b.agent_id <> '' AND a.agent_id = b.agent_id));
    DELETE FROM public.household_projection_bindings b
     WHERE b.tenant_id = scoped AND pg_catalog.btrim(b.owner_subject_id) = ANY (p_ids);
    GET DIAGNOSTICS bindings_n = ROW_COUNT;

    FOR pair IN
        SELECT b.owner_subject_id AS owner, b.cloud_subject AS person FROM public.household_projection_bindings b
         WHERE b.tenant_id = scoped AND pg_catalog.btrim(b.cloud_subject) = ANY (p_ids)
        UNION
        SELECT r.owner_subject_id, r.cloud_subject FROM public.household_identity_refs r
         WHERE r.tenant_id = scoped AND pg_catalog.btrim(r.cloud_subject) = ANY (p_ids)
    LOOP
        pair_key := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pair.owner || E'\n' || pair.person, 'UTF8')), 'hex');
        derived_name := 'member-' || pg_catalog.left(pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pair.person, 'UTF8')), 'hex'), 20);
        -- Waits for a projection step that holds the row. A later one finds the
        -- anonymous row and cannot bring the person back.
        SELECT * INTO held FROM public.household_projection_bindings b
         WHERE b.tenant_id = scoped AND b.owner_subject_id = pair.owner AND b.cloud_subject = pair.person FOR UPDATE;
        SELECT COALESCE(pg_catalog.array_agg(r.username), '{}') || derived_name || COALESCE(held.username, derived_name),
               COALESCE(pg_catalog.array_agg(pg_catalog.lower(r.email)), '{}')
          INTO names, addresses
          FROM public.household_identity_refs r
         WHERE r.tenant_id = scoped AND r.owner_subject_id = pair.owner AND r.cloud_subject = pair.person;

        WITH gone AS (
            DELETE FROM public.household_projection_attempts a
             WHERE a.tenant_id = scoped
               AND (a.projection_key = pair_key
                    OR a.command_json->>'householdUsername' = derived_name
                    OR pg_catalog.lower(a.command_json->>'householdEmail') = ANY (addresses)
                    OR a.projection_key IN (
                        SELECT pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(step || E'\n' || pair.owner || E'\n' || pair.person || E'\n'
                                   || server.id || E'\n' || a.agent_id || E'\n' || a.stackkit_instance_id, 'UTF8')), 'hex')
                          FROM pg_catalog.unnest(ARRAY['household-server-removal', 'household-legacy-list', 'household-legacy-remove']) step,
                               (SELECT s.id FROM public.stacks s WHERE s.tenant_id = scoped UNION SELECT held.stack_id) server))
            RETURNING a.command_id
        )
        SELECT COALESCE(pg_catalog.array_agg(gone.command_id), '{}') INTO commands FROM gone;
        -- The commands themselves, and the answers that list the household. A
        -- lost command is sent again without the person; an answer that arrives
        -- for a missing row is refused.
        DELETE FROM public.typed_agent_commands c
         WHERE c.tenant_id = scoped AND c.command_family = 'stackkit'
           AND CASE WHEN c.command_id = ANY (commands) THEN true
                    WHEN c.command_json->>'operation' LIKE 'STACKKIT\_OPERATION\_HOUSEHOLD\_%' OR c.command_json->>'operation' LIKE 'STACKKIT\_OPERATION\_AGENT\_LINK\_%' THEN
                        c.command_json->>'householdProjectionKey' = pair_key
                        OR c.command_json->>'householdUsername' = derived_name
                        OR (c.state IN ('completed', 'failed') AND c.command_json->>'householdUsername' = ANY (names))
                        OR pg_catalog.lower(c.command_json->>'householdEmail') = ANY (addresses)
                        OR EXISTS (
                            SELECT 1 FROM pg_catalog.unnest(ARRAY[c.command_json->>'agentLinkRequest', c.result_json->>'commandResultJson']) held_text,
                                          pg_catalog.unnest(addresses || pg_catalog.lower(pair.person)) wanted
                             WHERE pg_catalog.strpos(pg_catalog.lower(pg_catalog.encode(pg_catalog.decode(held_text, 'base64'), 'escape')),
                                                        pg_catalog.encode(pg_catalog.convert_to(wanted, 'UTF8'), 'escape')) > 0)
                    ELSE false END;

        DELETE FROM public.household_identity_refs r
         WHERE r.tenant_id = scoped AND r.owner_subject_id = pair.owner AND r.cloud_subject = pair.person;
        GET DIAGNOSTICS n = ROW_COUNT;
        refs_n := refs_n + n;
        IF held.cloud_subject IS NOT NULL THEN
            -- The release before this one could write the person beside the
            -- anonymous row. One row per pair stays, with the later generation.
            SELECT b.revision INTO earlier FROM public.household_projection_bindings b
             WHERE b.tenant_id = scoped AND b.owner_subject_id = pair.owner AND b.cloud_subject = 'erased:' || pair_key;
            DELETE FROM public.household_projection_bindings b
             WHERE b.tenant_id = scoped AND b.owner_subject_id = pair.owner AND b.cloud_subject = 'erased:' || pair_key;
            UPDATE public.household_projection_bindings b
               SET cloud_subject = 'erased:' || pair_key, username = 'removed-' || pg_catalog.left(pair_key, 20),
                   action = 'remove', effect_digest = removal_digest, revision = GREATEST(b.revision, COALESCE(earlier, 0)),
                   stack_id = CASE WHEN held.username = derived_name THEN b.stack_id ELSE '' END,
                   agent_id = CASE WHEN held.username = derived_name THEN b.agent_id ELSE '' END,
                   stackkit_instance_id = CASE WHEN held.username = derived_name THEN b.stackkit_instance_id ELSE '' END,
                   updated_at = pg_catalog.now()
             WHERE b.tenant_id = scoped AND b.owner_subject_id = pair.owner AND b.cloud_subject = pair.person;
            GET DIAGNOSTICS n = ROW_COUNT;
            bindings_n := bindings_n + n;
        END IF;
    END LOOP;
    PERFORM pg_catalog.set_config('homelab.datasubject_tenant_erase', '', true);
    IF refs_n > 0 THEN
        table_name := 'household_identity_refs'; row_count := refs_n; RETURN NEXT;
    END IF;
    IF bindings_n > 0 THEN
        table_name := 'household_projection_bindings'; row_count := bindings_n; RETURN NEXT;
    END IF;
END $household$;
REVOKE ALL ON FUNCTION public.homelab_datasubject_household_erase(text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.homelab_datasubject_household_erase(text[]) TO homelab_datasubject_definer;

-- What a tenant holds besides its owned rows: table, and which of its rows r go.
-- Referencing tables come first. An app workload goes only with the provider's
-- evidence that it ended, a credential handle only when no provider operation
-- is left that could name it. Everything else that is left keeps the tenant.
CREATE FUNCTION public.homelab_datasubject_tenant_content_erase()
RETURNS TABLE(table_name text, row_count bigint)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $content$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    no_provider_work constant text := 'NOT EXISTS (SELECT 1 FROM public.provider_operations o WHERE o.tenant_id = r.tenant_id)';
    content constant text[] := ARRAY[
        ['ril_action_transition_audit', 'true'],
        ['ril_execution_lease_audit', 'true'],
        ['ril_action_execution_ledger', 'true'],
        ['ril_workflow_timers', 'true'],
        ['ril_workflow_steps', 'true'],
        ['ril_workflow_runs', 'true'],
        ['ril_heal_events', 'true'],
        ['ril_commands', 'true'],
        ['ril_servers', 'true'],
        ['typed_agent_command_revisions', 'true'],
        ['typed_agent_commands', 'true'],
        ['techstack_ril_lease_expiry_index', 'true'],
        ['techstack_ril_queue_expiry_index', 'true'],
        ['household_projection_attempts', 'true'],
        ['techstack_agent_enrollments', 'true'],
        ['guard_drive_health_outbox', 'true'],
        ['guard_drive_health', 'true'],
        ['guard_command_round_trips', 'true'],
        ['guard_key_custody', 'true'],
        ['guard_posture_repairs', 'true'],
        ['guard_repair_policies', 'true'],
        ['guard_repair_policy_versions', 'true'],
        ['guard_telemetry_cursors', 'true'],
        ['monitoring_alert_states', 'true'],
        ['security_update_policies', 'true'],
        ['app_update_policy_claims', 'true'],
        ['stack_applied_states', 'true'],
        ['user_notice_admissions', 'true'],
        ['advanced_capability_issuances', 'true'],
        ['advanced_trust_bindings', 'true'],
        ['failure_occurrences', 'true'],
        ['failure_resolution_outcomes', 'true'],
        ['home_assistant_owner_bindings', 'true'],
        ['home_assistant_operations', 'true'],
        ['home_assistant_recovery_keys', 'true'],
        ['client_pairing_codes', 'true'],
        ['wallet_items', 'true'],
        ['server_port_reservation_claims', 'true'],
        ['agent_commands', 'true'],
        ['precheck_results', 'true'],
        ['drift_results', 'true'],
        ['tofu_states', 'true'],
        ['services', 'true'],
        ['nodes', 'true'],
        ['jobs', 'true'],
        ['pocketbase_migration_runs', 'true'],
        ['techstack_instances', 'true'],
        ['fly_machine_commands', 'EXISTS (SELECT 1 FROM public.fly_machine_generations g WHERE g.tenant_id = r.tenant_id AND g.generation_id = r.generation_id AND g.released)'],
        ['fly_machine_generations', 'r.released'],
        ['ionos_pool_commands', 'EXISTS (SELECT 1 FROM public.ionos_pool_generations g WHERE g.tenant_id = r.tenant_id AND g.generation_id = r.generation_id AND g.released)'],
        ['ionos_pool_generations', 'r.released'],
        ['managed_app_slot_reservations', 'r.state = ''released'''],
        ['provider_credential_handles', no_provider_work],
        ['provider_control_runnable_tenants', no_provider_work],
        ['provider_decommission_wait_tenants', no_provider_work],
        ['provider_incident_pending_dispatch_tenants', no_provider_work],
        ['techstack_maintenance_enumeration', 'true']
    ];
    entry text[];
    n bigint;
BEGIN
    IF scoped IS NULL THEN
        RAISE EXCEPTION 'tenant content erase requires a tenant' USING ERRCODE = '42501';
    END IF;
    PERFORM pg_catalog.set_config('homelab.datasubject_tenant_erase', scoped, true);
    FOREACH entry SLICE 1 IN ARRAY content LOOP
        CONTINUE WHEN pg_catalog.to_regclass(format('public.%I', entry[1])) IS NULL;
        EXECUTE format('DELETE FROM public.%I r WHERE r.tenant_id = $1 AND %s', entry[1], entry[2]) USING scoped;
        GET DIAGNOSTICS n = ROW_COUNT;
        IF n > 0 THEN
            table_name := entry[1]; row_count := n; RETURN NEXT;
        END IF;
    END LOOP;
    IF pg_catalog.to_regclass('public.homelab_default_tenant_moves') IS NOT NULL THEN
        DELETE FROM public.homelab_default_tenant_moves WHERE to_tenant = scoped;
        GET DIAGNOSTICS n = ROW_COUNT;
        IF n > 0 THEN
            table_name := 'homelab_default_tenant_moves'; row_count := n; RETURN NEXT;
        END IF;
    END IF;
    PERFORM pg_catalog.set_config('homelab.datasubject_tenant_erase', '', true);
END $content$;
REVOKE ALL ON FUNCTION public.homelab_datasubject_tenant_content_erase() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.homelab_datasubject_tenant_content_erase() TO homelab_datasubject_definer;

-- The account routine calls both. Its owner is the definer role; the migration
-- login borrows it for this change and gives it back below.
DO $datasubject_account_erase_borrow$
BEGIN
    EXECUTE 'GRANT homelab_datasubject_definer TO CURRENT_USER WITH ADMIN FALSE, INHERIT TRUE, SET FALSE';
END $datasubject_account_erase_borrow$;

DO $tenant_content$
DECLARE
    definition text := pg_catalog.pg_get_functiondef('public.homelab_datasubject_account_erase(text,text,boolean)'::regprocedure);
    part text[];
    parts constant text[] := ARRAY[
        [$old$    live_n bigint := 0;
    tomb_n bigint := 0;
    other_binding bigint := 0;
    n bigint := 0;
$old$, $new$    n bigint := 0;
    -- Rows of an owner table that are not the subject's, or have no owner.
    strangers bigint := 0;
    content_tables text[] := ARRAY[]::text[];
    content_rows bigint[] := ARRAY[]::bigint[];
$new$],
        [$old$    IF pg_catalog.to_regclass('public.household_projection_bindings') IS NOT NULL THEN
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
$old$, $new$    -- The caller has deleted the subject's stacks. A projection at one of them
    -- has no target any more, live or withdrawn. In somebody else's household
    -- the subject leaves an anonymous removal.
    FOR table_name, row_count IN SELECT gone.table_name, gone.row_count FROM public.homelab_datasubject_household_erase(own_ids) gone LOOP
        outcome := 'deleted'; RETURN NEXT;
    END LOOP;
$new$],
        [$old$        ['household_identity_refs', 'cloud_subject', 'cloud_subject'],
        ['household_projection_bindings', 'cloud_subject', 'cloud_subject'],
$old$, $new$$new$],
        [$old$        IF relname = ANY (unreadable) THEN
            IF pg_catalog.cardinality(own_ids) > 1 THEN
$old$, $new$        IF relname = ANY (unreadable) THEN
            strangers := strangers + 1;
            IF pg_catalog.cardinality(own_ids) > 1 THEN
$new$],
        [$old$                        SELECT 1 FROM public.techstack_subject_directory d
                         WHERE d.tenant_id = $1 AND d.owner_subject_id = pg_catalog.btrim(r.%2$I)))
               FROM public.%1$I r WHERE r.tenant_id = $1',
            relname, owner_column) INTO linked_n, other_n USING scoped, own_ids, p_subject;
        occupied := occupied + other_n;
$old$, $new$                        SELECT 1 FROM public.techstack_subject_directory d
                         WHERE d.tenant_id = $1 AND d.owner_subject_id = pg_catalog.btrim(r.%2$I))),
                    pg_catalog.count(*) FILTER (WHERE COALESCE(pg_catalog.btrim(r.%2$I) <> ALL ($2), true))
               FROM public.%1$I r WHERE r.tenant_id = $1',
            relname, owner_column) INTO linked_n, other_n, n USING scoped, own_ids, p_subject;
        occupied := occupied + other_n;
        strangers := strangers + n;
$new$],
        [$old$    -- Nobody else is known. Every other row of the tenant keeps it: such a row
    -- is not this subject's to drop unseen. Only the audit and activity rows that
    -- name no person do not count, because they go with the tenant.
$old$, $new$    -- Nobody else is known, and no row has another owner or none: what the tenant
    -- holds besides was this person's alone, and nobody can reach it again. It
    -- goes, also when something else keeps the tenant itself. A refused delete
    -- undoes this step only; the scan below then names what keeps the tenant.
    -- What the step deleted is said after it, because the rollback would not
    -- take back a row that was already returned.
    IF strangers = 0 AND pg_catalog.cardinality(holders) = 0 THEN
        BEGIN
            SELECT COALESCE(pg_catalog.array_agg(gone.table_name), '{}'), COALESCE(pg_catalog.array_agg(gone.row_count), '{}')
              INTO content_tables, content_rows
              FROM public.homelab_datasubject_tenant_content_erase() gone;
        EXCEPTION
            WHEN foreign_key_violation OR restrict_violation OR raise_exception OR object_not_in_prerequisite_state THEN
                content_tables := ARRAY[]::text[];
        END;
        FOR i IN 1 .. pg_catalog.cardinality(content_tables) LOOP
            table_name := content_tables[i]; row_count := content_rows[i]; outcome := 'deleted'; RETURN NEXT;
        END LOOP;
    END IF;

    -- Every other row of the tenant keeps it: such a row is not this subject's to
    -- drop unseen. Only the audit and activity rows that name no person do not
    -- count, because they go with the tenant.
$new$]
    ];
BEGIN
    FOREACH part SLICE 1 IN ARRAY parts LOOP
        IF length(definition) - length(replace(definition, part[1], '')) IS DISTINCT FROM length(part[1]) THEN
            RAISE EXCEPTION 'datasubject account erase is not at the expected version: %', part[1] USING ERRCODE = '55000';
        END IF;
        definition := replace(definition, part[1], part[2]);
    END LOOP;
    EXECUTE definition;
END $tenant_content$;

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
END $datasubject_account_erase_posture$;
