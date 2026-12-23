-- An account erasure also answers for the rows that name the person in another
-- column than owner_subject_id.
--
-- Migration 248 left such rows in a shared tenant without a word, and in the
-- tenant of a sole person they kept the tenant. docs/CONFIGURATION.md "Person
-- columns" lists every such column with its class:
--   * own settings of the person, and messages addressed to them: deleted;
--   * records of what the person did in the tenant: they stay unchanged, because
--     the tenant's history and other members rely on them, and are reported;
--   * app workloads at a provider: one that is not proven gone keeps the
--     erasure open, as a live server or lease does. An ended one is a record.
-- A record never blocks an erasure.
--
-- The caller sets app.datasubject_outcomes to 'all' to get the two new outcomes,
-- 'retained' and, with p_reset, 'live'. The release still running does not set it
-- and refuses an outcome it does not know. It gets every other answer.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

GRANT DELETE ON TABLE public.feature_preferences, public.feature_consents,
    public.failure_telemetry_preferences, public.techstack_notification_outbox
    TO homelab_datasubject_definer;

-- As in 248: the migration role takes the owner's rights for this replacement.
DO $datasubject_definer_rights$
BEGIN
    EXECUTE 'GRANT homelab_datasubject_definer TO CURRENT_USER WITH ADMIN FALSE, INHERIT TRUE, SET FALSE';
END $datasubject_definer_rights$;

-- Only the changed parts of the routine of 248. Each old part must be there
-- exactly once.
DO $person_rows$
DECLARE
    definition text := pg_catalog.pg_get_functiondef('public.homelab_datasubject_account_erase(text,text,boolean)'::regprocedure);
    part text[];
    parts constant text[] := ARRAY[
    [$old$    own_left boolean := false;
$old$, $new$    own_left boolean := false;
    all_outcomes constant boolean := COALESCE(pg_catalog.current_setting('app.datasubject_outcomes', true) = 'all', false);
    -- App workloads: table, and when a row r is proven to have ended. Only the
    -- release with the provider's evidence of absence proves it. Any other or
    -- unknown state counts as live, also a command without its generation.
    workloads constant text[] := ARRAY[
        ['fly_machine_generations', 'r.released'],
        ['fly_machine_commands', 'EXISTS (SELECT 1 FROM public.fly_machine_generations g WHERE g.tenant_id = r.tenant_id AND g.generation_id = r.generation_id AND g.released)'],
        ['ionos_pool_commands', 'EXISTS (SELECT 1 FROM public.ionos_pool_generations g WHERE g.tenant_id = r.tenant_id AND g.generation_id = r.generation_id AND g.released)'],
        ['managed_app_slot_reservations', 'r.state = ''released''']
    ];
    -- Settings of the person and messages addressed to them. They go.
    settings constant text[] := ARRAY[
        ['feature_preferences', 'subject_id'],
        ['feature_consents', 'subject_id'],
        ['failure_telemetry_preferences', 'subject_id'],
        ['techstack_notification_outbox', 'auth0_user_id']
    ];
    -- Records of the tenant, with the columns that can name the person. They stay
    -- and are reported. The columns also hold machine names; only the ids of the
    -- person count.
    records constant text[] := ARRAY[
        ['app_update_policy_claims', 'hold_cleared_by', 'hold_cleared_by'],
        ['breakglass_admin', 'user_id', 'user_id'],
        ['client_pairing_codes', 'issued_by_subject_id', 'issued_by_subject_id'],
        ['failure_resolution_outcomes', 'recorded_by', 'recorded_by'],
        ['fly_machine_commands', 'subject_id', 'subject_id'],
        ['fly_machine_generations', 'subject_id', 'subject_id'],
        ['guard_posture_repairs', 'requested_by', 'requested_by'],
        ['guard_reach_states', 'public_enabled_by', 'public_enabled_by'],
        ['guard_repair_policies', 'approved_by', 'approved_by'],
        ['guard_repair_policy_versions', 'approved_by', 'approved_by'],
        ['guard_tenant_handoffs', 'confirmed_by', 'confirmed_by'],
        ['household_identity_refs', 'cloud_subject', 'cloud_subject'],
        ['household_projection_bindings', 'cloud_subject', 'cloud_subject'],
        ['ionos_pool_commands', 'subject_id', 'subject_id'],
        ['managed_app_slot_reservations', 'subject_id', 'subject_id'],
        ['managed_runtime_support_replacements', 'authorized_by', 'customer_accepted_by'],
        ['owner_spec_tokens', 'owner_id', 'owner_id'],
        ['provider_credential_handles', 'subject_id', 'subject_id'],
        ['provider_provision_discovery_observations', 'requested_by_subject_id', 'requested_by_subject_id'],
        ['provider_provision_resolution_decisions', 'operator_subject_id', 'operator_subject_id'],
        ['ril_action_transition_audit', 'actor_subject_id', 'actor_subject_id'],
        ['ril_commands', 'actor_subject_id', 'actor_subject_id'],
        ['ril_workflow_runs', 'owner_id', 'owner_id'],
        ['security_update_policies', 'set_by', 'set_by'],
        ['services', 'mutation_lock_actor', 'mutation_lock_actor'],
        ['stack_backup_schedules', 'owner_id', 'owner_id'],
        ['techstack_maintenance_enumeration', 'owner_id', 'owner_id'],
        ['techstack_vm_lease_operation_journal', 'actor', 'actor'],
        ['tofu_states', 'locked_by_subject_id', 'locked_by_subject_id'],
        ['typed_agent_command_revisions', 'actor_id', 'actor_id'],
        ['worker_identities', 'approved_by', 'approved_by']
    ];
$new$],
    [$old$        'feature_audit', 'household_projection_bindings'
    ];
$old$, $new$        'feature_audit', 'household_projection_bindings', 'ionos_pool_generations', 'ionos_pool_commands',
        'fly_machine_generations', 'fly_machine_commands', 'managed_app_slot_reservations',
        'feature_preferences', 'feature_consents', 'failure_telemetry_preferences', 'techstack_notification_outbox'
    ];
$new$],
    [$old$    PERFORM pg_catalog.set_config('lock_timeout', '2s', true);
$old$, $new$    -- The count takes no lock and leaves the caller's later deletes their timeout.
    IF NOT p_reset THEN
        PERFORM pg_catalog.set_config('lock_timeout', '2s', true);
    END IF;
$new$],
    [$old$    IF p_reset THEN
        RETURN;
    END IF;
$old$, $new$    -- With p_reset nothing is deleted or locked. It only counts live workloads.
    IF p_reset AND NOT all_outcomes THEN
        RETURN;
    END IF;
$new$],
    [$old$    PERFORM 1 FROM public.techstack_tenants WHERE id = scoped FOR UPDATE;
$old$, $new$    IF NOT p_reset THEN
        PERFORM 1 FROM public.techstack_tenants WHERE id = scoped FOR UPDATE;
    END IF;
$new$],
    [$old$        IF n > 1 THEN
$old$, $new$        -- The count blocks nothing here. It drops the unproven second id, so an
        -- app of another person is never taken for one of the subject.
        IF n > 1 AND p_reset THEN
            own_ids := ARRAY[p_subject];
        ELSIF n > 1 THEN
$new$],
    [$old$        IF n > 0 THEN
            account_blocked := true;
            table_name := 'auth_sessions'$old$, $new$        IF n > 0 AND p_reset THEN
            own_ids := ARRAY[p_subject];
        ELSIF n > 0 THEN
            account_blocked := true;
            table_name := 'auth_sessions'$new$],
    [$old$    IF pg_catalog.to_regclass('public.household_projection_bindings') IS NOT NULL THEN
        SELECT$old$, $new$    FOREACH person_row SLICE 1 IN ARRAY workloads LOOP
        EXECUTE format('SELECT pg_catalog.count(*) FROM public.%I r WHERE r.tenant_id = $1 AND pg_catalog.btrim(r.subject_id) = ANY ($2) AND (%s) IS NOT TRUE',
            person_row[1], person_row[2]) INTO n USING scoped, own_ids;
        IF n > 0 THEN
            account_blocked := true;
            table_name := person_row[1]; row_count := n;
            outcome := CASE WHEN p_reset THEN 'live' ELSE 'blocked:live_resource' END; RETURN NEXT;
        END IF;
    END LOOP;
    IF account_blocked OR p_reset THEN
        RETURN;
    END IF;

    IF pg_catalog.to_regclass('public.household_projection_bindings') IS NOT NULL THEN
        SELECT$new$],
    [$old$    DELETE FROM public.identity_subject_links
$old$, $new$    FOREACH person_row SLICE 1 IN ARRAY settings LOOP
        EXECUTE format('DELETE FROM public.%I WHERE tenant_id = $1 AND pg_catalog.btrim(%I) = ANY ($2)', person_row[1], person_row[2])
            USING scoped, own_ids;
        GET DIAGNOSTICS n = ROW_COUNT;
        IF n > 0 THEN
            table_name := person_row[1]; row_count := n; outcome := 'deleted'; RETURN NEXT;
        END IF;
        -- As for the account rows below: a row that something hid from the delete
        -- must not end silently.
        EXECUTE format('SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1 AND pg_catalog.btrim(%I) = ANY ($2)', person_row[1], person_row[2])
            INTO n USING scoped, own_ids;
        IF n > 0 THEN
            own_left := true;
            table_name := person_row[1]; row_count := n; outcome := 'blocked:own_rows_remain'; RETURN NEXT;
        END IF;
    END LOOP;
    DELETE FROM public.identity_subject_links
$new$],
    [$old$    -- The caller forgets the entry of p_subject itself.
    IF occupied > 0 THEN
$old$, $new$    -- The caller forgets the entry of p_subject itself.
    IF occupied > 0 THEN
        -- The tenant belongs to others too. What names the person as a record of
        -- it stays, and is said after all deletes: a row that went with a server
        -- or stack does not count. Without others the answer for the tenant below
        -- names every table that keeps it. An unreadable table has no count.
        IF all_outcomes THEN
            FOREACH person_row SLICE 1 IN ARRAY records LOOP
                n := 0;
                IF person_row[1] <> ALL (unreadable) THEN
                    EXECUTE format('SELECT pg_catalog.count(*) FROM public.%I WHERE tenant_id = $1 AND (pg_catalog.btrim(%I) = ANY ($2) OR pg_catalog.btrim(%I) = ANY ($2))',
                        person_row[1], person_row[2], person_row[3]) INTO n USING scoped, own_ids;
                    CONTINUE WHEN n = 0;
                END IF;
                table_name := person_row[1]; row_count := n; outcome := 'retained'; RETURN NEXT;
            END LOOP;
        END IF;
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
END $person_rows$;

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
