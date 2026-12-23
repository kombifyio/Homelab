-- forward-lock-budget: access-exclusive 5
-- An account erasure may remove the person's apps that still run at a provider.
--
-- The custody of these apps (migrations 202 and 204) admits only the
-- application login with the signed context of the owning person. An erasure
-- has no such context: it reaches Homelab as service work and runs on the
-- system login. That login may now remove an app of the tenant it has selected.
-- The write condition of each table admits from it only what a removal writes:
--   * a generation that has ended, or the machine a removal found at Fly. A
--     provision starts without a machine, so it is refused;
--   * a slot only as released, which the trigger of 202 refuses for a new slot;
--   * a command that is a decommission. Another open command of the app it may
--     only mark as reconciled, never answer.
-- The triggers of 202 and 204 keep every binding immutable, and a generation or
-- slot ends only with the provider's evidence of absence.
-- That the app belongs to the erased person is checked on the locked rows by the
-- same code that serves the person. Nothing changes for the application login
-- (206) and for the reads of the erasure routine (248).
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

ALTER POLICY fly_machines_verified_identity ON public.fly_machine_generations
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true))
        OR current_user = 'homelab_datasubject_definer')
    WITH CHECK ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true)
            AND (released OR machine_id <> '')));
ALTER POLICY fly_machines_verified_identity ON public.fly_machine_commands
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true))
        OR current_user = 'homelab_datasubject_definer')
    WITH CHECK ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true)
            AND (action = 'decommission' OR (reconciled AND result IS NULL AND refusal IS NULL))));
ALTER POLICY ionos_pool_verified_identity ON public.ionos_pool_generations
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true))
        OR current_user = 'homelab_datasubject_definer')
    WITH CHECK ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true)
            AND released));
ALTER POLICY ionos_pool_verified_identity ON public.ionos_pool_commands
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true))
        OR current_user = 'homelab_datasubject_definer')
    WITH CHECK ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true)
            AND (action = 'decommission' OR (reconciled AND result IS NULL AND refusal IS NULL))));
ALTER POLICY managed_app_slot_verified_identity ON public.managed_app_slot_reservations
    USING ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true))
        OR current_user = 'homelab_datasubject_definer')
    WITH CHECK ((session_user IN ('techstack_application', 'homelab_application') AND tenant_id = (SELECT kombify_ctx.org_id()) AND subject_id = (SELECT kombify_ctx.subject()))
        OR (session_user IN ('techstack_runtime_system', 'homelab_runtime_system') AND tenant_id = current_setting('app.tenant_id', true)
            AND state = 'released'));

-- The erasure routine blocks every erasure while a restriction on these tables has
-- a form it does not know. It learns the new form of the policies above in the
-- same transaction. As in 250, each old part must be there exactly once.
DO $datasubject_definer_rights$
BEGIN
    EXECUTE 'GRANT homelab_datasubject_definer TO CURRENT_USER WITH ADMIN FALSE, INHERIT TRUE, SET FALSE';
END $datasubject_definer_rights$;

DO $definer_exempt$
DECLARE
    definition text := pg_catalog.pg_get_functiondef('public.homelab_datasubject_account_erase(text,text,boolean)'::regprocedure);
    part text[];
    parts constant text[] := ARRAY[
        [$old$(((SESSION_USER = ANY (ARRAY['techstack_application'::name, 'homelab_application'::name])) AND (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id))) OR (CURRENT_USER = 'homelab_datasubject_definer'::name))$old$,
         $new$(((SESSION_USER = ANY (ARRAY['techstack_application'::name, 'homelab_application'::name])) AND (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id))) OR ((SESSION_USER = ANY (ARRAY['techstack_runtime_system'::name, 'homelab_runtime_system'::name])) AND (tenant_id = current_setting('app.tenant_id'::text, true))) OR (CURRENT_USER = 'homelab_datasubject_definer'::name))$new$],
        [$old$(((SESSION_USER = ANY (ARRAY['techstack_application'::name, 'homelab_application'::name])) AND (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id)) AND (subject_id = ( SELECT kombify_ctx.subject() AS subject))) OR (CURRENT_USER = 'homelab_datasubject_definer'::name))$old$,
         $new$(((SESSION_USER = ANY (ARRAY['techstack_application'::name, 'homelab_application'::name])) AND (tenant_id = ( SELECT kombify_ctx.org_id() AS org_id)) AND (subject_id = ( SELECT kombify_ctx.subject() AS subject))) OR ((SESSION_USER = ANY (ARRAY['techstack_runtime_system'::name, 'homelab_runtime_system'::name])) AND (tenant_id = current_setting('app.tenant_id'::text, true))) OR (CURRENT_USER = 'homelab_datasubject_definer'::name))$new$]
    ];
BEGIN
    FOREACH part SLICE 1 IN ARRAY parts LOOP
        IF length(definition) - length(replace(definition, part[1], '')) IS DISTINCT FROM length(part[1]) THEN
            RAISE EXCEPTION 'datasubject account erase is not at the expected version: %', part[1] USING ERRCODE = '55000';
        END IF;
        definition := replace(definition, part[1], part[2]);
    END LOOP;
    EXECUTE definition;
    -- The routine must know the restriction of each of the five tables.
    IF (SELECT count(*) FROM pg_catalog.pg_policy pol
         WHERE NOT pol.polpermissive AND pol.polcmd = '*'
           AND pol.polrelid IN ('public.fly_machine_generations'::regclass, 'public.fly_machine_commands'::regclass,
               'public.ionos_pool_generations'::regclass, 'public.ionos_pool_commands'::regclass,
               'public.managed_app_slot_reservations'::regclass)
           AND pg_catalog.pg_get_expr(pol.polqual, pol.polrelid) = ANY (ARRAY[parts[1][2], parts[2][2]])) <> 5 THEN
        RAISE EXCEPTION 'datasubject account erase does not know the provider app policies' USING ERRCODE = '55000';
    END IF;
END $definer_exempt$;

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
