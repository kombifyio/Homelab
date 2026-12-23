-- An erasure also finds a personal tenant that no other row names any more.
--
-- The subject directory (migrations 156 and 242) learns a person from rows with
-- an owner, from memberships and from identity links. It is the only way from an
-- opaque subject reference to a tenant. A personal tenant (usr:<account id>)
-- without any of these rows still contains the account id, but every later
-- erasure answered that nothing is held.
--
-- Two ways lead to such a tenant, and each has its part here:
--   * The routine of migration 242 deleted the account rows and the directory
--     entry of a person and could leave the tenant and its auth_config. 248 ended
--     that, so the backfill below runs once for the tenants that are left.
--   * A sign-in writes the tenant, the user with the e-mail address and the
--     membership in three transactions. When it breaks off before the last one
--     and the person never returns, the first two rows stay. The trigger is for
--     this one case: it lists a new personal tenant together with its row.
--
-- The entry only makes the tenant reachable by its exact reference. What an
-- erasure deletes is still decided by homelab_datasubject_account_erase
-- (migrations 248 and 250), which takes the entry along with the tenant. No
-- erasure starts here, and this migration deletes nothing.
--
-- The backfill leaves a tenant alone in which any row names another person: a
-- directory entry, an account row, a household binding or an owned row. The
-- person of its id has no row there, or 156 and 242 had listed them. Listed
-- again, an erased person would stay listed for good, and would count as somebody
-- else when the other person is erased (migrations 242 and 245). All that is left
-- of the first person in such a tenant is the tenant id itself, wherever a row
-- repeats it. That is accepted: the tenant is the other person's, and goes with
-- the erasure of the last person in it.
--
-- Alone this migration takes 1 table. A database that also still misses 241 to
-- 250 takes them all in one batch, 18 tables.
-- forward-lock-budget: access-exclusive 18
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

-- The account id in a personal tenant id, exactly as it stands there, or NULL.
-- The writers of a tenant trim the account id first, so an id with white space or
-- a control character is nobody's: trimmed, it could lead to a real person. The
-- list is written out because a character class depends on the collation.
CREATE FUNCTION public.homelab_personal_tenant_subject(p_tenant text)
RETURNS text LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp AS $subject$
    SELECT CASE WHEN pg_catalog.starts_with(p_tenant, 'usr:') AND length(p_tenant) > 4
                 AND p_tenant !~ '[\u0001-\u0020\u007F-\u00A0\u1680\u180E\u2000-\u200F\u2028-\u202F\u205F-\u206F\u3000\uFEFF]' COLLATE "C"
                THEN pg_catalog.substr(p_tenant, 5) END
$subject$;
REVOKE ALL ON FUNCTION public.homelab_personal_tenant_subject(text) FROM PUBLIC;

CREATE FUNCTION public.homelab_project_personal_tenant_directory()
RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $project$
DECLARE
    subject text := public.homelab_personal_tenant_subject(NEW.id);
BEGIN
    IF subject IS NOT NULL THEN
        INSERT INTO public.techstack_subject_directory (tenant_id, owner_subject_id)
        VALUES (NEW.id, subject) ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END $project$;
REVOKE ALL ON FUNCTION public.homelab_project_personal_tenant_directory() FROM PUBLIC;

-- Row security also hides other tenants from the table owner, so the read of the
-- tenants uses a transient policy, as in migrations 156 and 242. Its table lock is
-- held until the commit: a tenant is either read here or meets the trigger, and
-- nobody joins a tenant meanwhile.
CREATE POLICY homelab_personal_tenant_backfill ON public.techstack_tenants
    FOR SELECT TO CURRENT_USER USING (true);
CREATE TRIGGER homelab_personal_tenant_directory_project
    AFTER INSERT ON public.techstack_tenants
    FOR EACH ROW EXECUTE FUNCTION public.homelab_project_personal_tenant_directory();

-- Household bindings are visible to the definer only. As in 248, the migration
-- role takes its rights for this read and returns them below.
DO $datasubject_definer_rights$
BEGIN
    EXECUTE 'GRANT homelab_datasubject_definer TO CURRENT_USER WITH ADMIN FALSE, INHERIT TRUE, SET FALSE';
END $datasubject_definer_rights$;

DO $personal_tenant_backfill$
DECLARE
    previous_tenant text := pg_catalog.current_setting('app.tenant_id', true);
    candidate record;
    person_column record;
    shared boolean;
    listed bigint := 0;
    left_alone bigint := 0;
BEGIN
    FOR candidate IN
        SELECT personal.id, personal.subject
          FROM (SELECT t.id, public.homelab_personal_tenant_subject(t.id) AS subject FROM public.techstack_tenants t) personal
         WHERE personal.subject IS NOT NULL
           AND NOT EXISTS (SELECT 1 FROM public.techstack_subject_directory d
                            WHERE d.tenant_id = personal.id AND d.owner_subject_id = personal.subject)
         ORDER BY personal.id
    LOOP
        PERFORM pg_catalog.set_config('app.tenant_id', candidate.id, true);
        shared := false;
        -- The person columns of 248: the account tables, and every owned row.
        FOR person_column IN
            SELECT c.relname, a.attname
              FROM pg_catalog.pg_class c
              JOIN pg_catalog.pg_namespace ns ON ns.oid = c.relnamespace
              JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
             WHERE ns.nspname = 'public' AND c.relkind IN ('r', 'p')
               AND (a.attname = 'owner_subject_id'
                    OR (c.relname IN ('techstack_memberships', 'identity_subject_links', 'local_auth_identities', 'auth_sessions')
                        AND a.attname IN ('user_id', 'subject_id'))
                    OR (c.relname = 'techstack_vm_leases' AND a.attname = 'subject_id'))
               AND EXISTS (
                   SELECT 1 FROM pg_catalog.pg_attribute t
                   WHERE t.attrelid = c.oid AND t.attname = 'tenant_id' AND t.attnum > 0 AND NOT t.attisdropped
               )
             ORDER BY c.relname <> 'techstack_subject_directory', c.relname, a.attname
        LOOP
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I WHERE tenant_id = $1 AND pg_catalog.btrim(%I) NOT IN ('''', $2))',
                person_column.relname, person_column.attname) INTO shared USING candidate.id, candidate.subject;
            EXIT WHEN shared;
        END LOOP;
        IF shared THEN
            left_alone := left_alone + 1;
        ELSE
            INSERT INTO public.techstack_subject_directory (tenant_id, owner_subject_id)
            VALUES (candidate.id, candidate.subject) ON CONFLICT DO NOTHING;
            listed := listed + 1;
        END IF;
    END LOOP;
    PERFORM pg_catalog.set_config('app.tenant_id', COALESCE(previous_tenant, ''), true);
    RAISE NOTICE 'personal tenants without an entry: % listed, % left to another person', listed, left_alone;
END $personal_tenant_backfill$;
DROP POLICY homelab_personal_tenant_backfill ON public.techstack_tenants;

DO $datasubject_definer_returned$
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
END $datasubject_definer_returned$;
