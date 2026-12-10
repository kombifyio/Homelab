-- Move one real person's stacks, their dependent rows and their workers out of
-- the shared fallback tenant `default` into the person's own tenant
-- usr:<sub> (incident platform-5oo7ft, platform-liod5u).
--
-- The containment of the incident archived the `default` memberships of the
-- real users who held one. Their stacks stayed in `default`, so since then no
-- person sees them, their owners included. Nothing in the product could move
-- them: the tenant-scope triggers (migration 207 on stacks, 153-155 and 208 on
-- the stack dependents, and the maintenance, capacity and RIL projections)
-- refuse every change of tenant_id, because they compare the row's old and new
-- tenant with the single tenant scope of the transaction. That stays the rule.
--
-- This migration creates only new objects: the append-only audit table
-- homelab_default_tenant_moves and the routines. It changes no existing table,
-- policy or trigger (the first 223 did, and its ACCESS EXCLUSIVE prelocks on
-- about 60 hot tables never drained under live Guard traffic at the
-- 2026-12-10 06:45 delivery; it was never applied).
--
-- The exemption lives only inside one apply transaction of
-- homelab_default_tenant_move(), which only the owner of the stack tables can
-- run:
--   * after its own SHARE ROW EXCLUSIVE locks and the recomputed plan, for
--     exactly the tables that hold rows of this person, it creates an
--     owner-only policy that admits usr:<sub> rows (the owner can already
--     reach usr:<sub> through app.tenant_id; the policy only lets the old row
--     and the new row live in the one statement the composite (tenant_id, id)
--     foreign keys need) and disables the tenant-scope triggers that refuse a
--     tenant change (207 on stacks, 153-155 and 208 on jobs and servers, the
--     maintenance and RIL projections);
--   * it moves the rows with fixed predicates that name only this person's
--     graph in the source tenant and, where a table has an owner column, only
--     rows owned by the person;
--   * it re-enables the triggers and drops the policy in the same
--     transaction, then lets the triggers write the new tenant's projections
--     by touching the moved rows under the usr:<sub> scope.
-- Nothing persists: no other session ever sees the policy or a disabled
-- trigger (DDL is transactional), and there is no setting anyone could set to
-- open a path. Any error rolls all of it back. The plan does no DDL.
--
-- Every apply writes one append-only audit row per person
-- (homelab_default_tenant_moves): actor, subject, from and to tenant, counts,
-- plan digest, selection, run and time. The routine returns counts only.
--
-- Forward-only. Delivery prelocks the tables a batch names outside function
-- bodies; this body names no existing table there, so it takes no lock on
-- one.

SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';
SELECT pg_catalog.set_config(
    'search_path',
    pg_catalog.quote_ident(pg_catalog.current_schema()) || ', pg_catalog, pg_temp',
    true
);

CREATE TABLE IF NOT EXISTS homelab_default_tenant_moves (
    move_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    subject_id text NOT NULL CHECK (BTRIM(subject_id) <> '' AND subject_id = BTRIM(subject_id)),
    from_tenant text NOT NULL CHECK (BTRIM(from_tenant) <> '' AND from_tenant NOT LIKE 'org\_%' AND from_tenant NOT LIKE 'usr:%'),
    to_tenant text NOT NULL,
    actor text NOT NULL CHECK (BTRIM(actor) <> ''),
    run_id text NOT NULL CHECK (BTRIM(run_id) <> ''),
    plan_digest text NOT NULL CHECK (plan_digest ~ '^[0-9a-f]{64}$'),
    subject_digest text NOT NULL CHECK (subject_digest ~ '^[0-9a-f]{64}$'),
    counts jsonb NOT NULL CHECK (jsonb_typeof(counts) = 'object'),
    selection_mode text NOT NULL CHECK (selection_mode IN ('retired_by_run', 'subjects', 'all_real_owners')),
    selection_digest text NOT NULL CHECK (selection_digest ~ '^[0-9a-f]{64}$'),
    selected_count integer NOT NULL CHECK (selected_count > 0),
    excluded_digest text NOT NULL CHECK (excluded_digest ~ '^[0-9a-f]{64}$'),
    excluded_count integer NOT NULL CHECK (excluded_count >= 0),
    moved_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT homelab_default_tenant_moves_target CHECK (to_tenant = 'usr:' || subject_id)
);
REVOKE ALL ON TABLE homelab_default_tenant_moves FROM PUBLIC;

CREATE OR REPLACE FUNCTION homelab_default_tenant_moves_append_only()
RETURNS trigger
LANGUAGE plpgsql
SET search_path FROM CURRENT
AS $$
BEGIN
    RAISE EXCEPTION 'homelab_default_tenant_moves is append-only' USING ERRCODE = '42501';
END;
$$;
REVOKE ALL ON FUNCTION homelab_default_tenant_moves_append_only() FROM PUBLIC;
DROP TRIGGER IF EXISTS homelab_default_tenant_moves_append_only ON homelab_default_tenant_moves;
CREATE TRIGGER homelab_default_tenant_moves_append_only
BEFORE UPDATE OR DELETE ON homelab_default_tenant_moves
FOR EACH ROW EXECUTE FUNCTION homelab_default_tenant_moves_append_only();
DROP TRIGGER IF EXISTS homelab_default_tenant_moves_no_truncate ON homelab_default_tenant_moves;
CREATE TRIGGER homelab_default_tenant_moves_no_truncate
BEFORE TRUNCATE ON homelab_default_tenant_moves
FOR EACH STATEMENT EXECUTE FUNCTION homelab_default_tenant_moves_append_only();

-- The tables one person's stack graph spans and the move may rewrite. Every
-- other table that links to a moved stack, worker, server, node or homelab
-- (managed provider custody, immutable receipts, household bindings, ...)
-- blocks the move instead; the routine reports it by table.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_table_names()
RETURNS text[]
LANGUAGE sql
IMMUTABLE
SET search_path FROM CURRENT
AS $$
    SELECT ARRAY[
        'stacks', 'homelabs', 'workers', 'servers', 'nodes', 'services', 'jobs', 'agent_commands', 'drift_results',
        'precheck_results', 'wallet_items', 'tofu_states', 'pairing_tokens', 'activity_log', 'ril_servers',
        'ril_action_cards', 'ril_commands', 'ril_heal_events', 'ril_signal_outbox', 'wizard_runs',
        'stack_routing_desired', 'stack_routing_idempotency', 'stack_backup_stores', 'stack_backup_usage',
        'stack_backup_schedules', 'owner_spec_tokens', 'stack_origin_certificates', 'stack_domain_monitoring',
        'stack_spec_files', 'stack_disk_archive', 'stack_applied_states', 'user_notice_admissions',
        'advanced_capability_issuances', 'advanced_trust_bindings', 'server_port_claim_generations',
        'server_port_reservation_claims', 'server_maintenance_jobs', 'guard_reach_states', 'worker_identities',
        'worker_proof_jtis', 'guard_telemetry_cursors', 'guard_repair_policies', 'guard_repair_policy_versions',
        'guard_posture_states', 'guard_posture_findings', 'guard_posture_repairs', 'guard_drive_health',
        'guard_drive_health_outbox', 'guard_key_custody', 'server_inventory_snapshots', 'server_metric_samples',
        'server_state_transitions', 'server_guard_source_epochs', 'server_port_reservations',
        'server_port_runtime_facts', 'server_port_runtime_observations', 'server_registry_outbox',
        'monitoring_alert_states', 'security_update_policies', 'app_update_policy_claims'
    ]::text[];
$$;

-- The tenant-scope triggers that refuse a tenant change, as table.trigger;
-- the apply disables them only for its own move and re-enables them before
-- it commits.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_scope_triggers()
RETURNS text[]
LANGUAGE sql
IMMUTABLE
SET search_path FROM CURRENT
AS $$
    SELECT ARRAY[
        'stacks.drift_schedule_wake', 'stacks.stack_tenant_directory_wake',
        'jobs.jobs_refresh_never_enrolled_active_jobs', 'jobs.jobs_refresh_provider_decommission_wait_tenant',
        'jobs.jobs_refresh_provider_provision_wait_recovery',
        'servers.servers_refresh_never_enrolled_evidence', 'servers.servers_refresh_stale_capacity_recovery',
        'guard_reach_states.project_guard_maintenance_enumeration',
        'stack_backup_schedules.project_backup_schedule_enumeration',
        'stack_backup_stores.project_backup_wipe_enumeration',
        'ril_action_cards.ril_lease_expiry_update'
    ]::text[];
$$;

-- The owner of the stack tables: the one role the routine admits and the
-- owner of every routine here.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_owner_role()
RETURNS name
LANGUAGE sql
STABLE
SET search_path FROM CURRENT
AS $$
    SELECT role.rolname
    FROM pg_catalog.pg_class AS relation
    JOIN pg_catalog.pg_roles AS role ON role.oid = relation.relowner
    WHERE relation.oid = pg_catalog.to_regclass(pg_catalog.current_schema() || '.stacks');
$$;

-- The plan and the apply of one move, as one routine so both compute the same
-- plan. The selection has a named mode, recorded on every audit row with a
-- digest of the full subject list:
--   retired_by_run   p_selector = {run}: every subject whose `default`
--                    membership that run of prd-homelab-default-membership-retire
--                    archived;
--   subjects         p_selector = the explicit subject list;
--   all_real_owners  p_selector empty: every owner of a stack or worker in
--                    `default` that is a real person.
-- The shared test and demo subjects are not recorded in this database, so
-- p_excluded carries them; all_real_owners refuses to run without
-- them, and every mode refuses an excluded subject. Embedded here: machine
-- clients (@clients), device operators (a `local` membership), subjects
-- without an active personal home, malformed subjects. Returns counts only,
-- never a subject or an id.
--
-- The plan digest is an identity and blocker CAS: it binds the person, the
-- primary key of every row to move and every blocker, not the row contents.
-- A row changing in place keeps the digest; a row appearing, leaving or
-- blocking changes it. Apply holds SHARE ROW EXCLUSIVE locks on the moved
-- tables while it runs (writers wait, readers do not), and ACCESS EXCLUSIVE
-- on the tables that hold this person's rows while it creates and drops its
-- transaction-local policy: run it in a quiet window with a lock timeout.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move(
    p_mode text,
    p_selector text[],
    p_excluded text[],
    p_apply boolean,
    p_expected_digest text,
    p_actor text,
    p_run text,
    p_from_tenant text DEFAULT 'default'
)
RETURNS jsonb
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path FROM CURRENT
AS $$
DECLARE
    from_tenant constant text := COALESCE(NULLIF(BTRIM(p_from_tenant), ''), 'default');
    retire_operation constant text := 'prd-homelab-default-membership-retire';
    previous_scope text := COALESCE(current_setting('app.tenant_id', true), '');
    links constant text[] := ARRAY['stack_id', 'worker_id', 'server_id', 'node_id', 'homelab_id',
                                   'runtime_agent_id', 'runtime_server_id'];
    -- Projections of the tenant-scope triggers; a moved id leaves no entry here.
    directories constant text[] := ARRAY['techstack_maintenance_enumeration', 'techstack_ril_lease_expiry_index',
        'provider_never_enrolled_runtime_active_jobs', 'provider_never_enrolled_runtime_server_evidence',
        'provider_never_enrolled_runtime_leases', 'provider_stale_capacity_recovery_candidates',
        'provider_managed_lease_renewal_directory', 'techstack_subject_directory', 'techstack_ril_queue_expiry_index',
        'stack_tenant_directory', 'drift_schedule_tenants'];
    gated constant text[] := ARRAY['stacks', 'jobs', 'servers', 'guard_reach_states', 'stack_backup_schedules',
                                   'stack_backup_stores', 'ril_action_cards'];
    subjects text[];
    subject text;
    target text;
    stack_ids text[]; worker_ids text[]; server_ids text[]; node_ids text[]; homelab_ids text[];
    deleted_stack_ids text[];
    deleted_expr text;
    subject_deleted jsonb;
    all_deleted jsonb := '{}'::jsonb;
    deleted_total bigint := 0;
    excluded text[] := ARRAY(SELECT DISTINCT BTRIM(entry) FROM unnest(COALESCE(p_excluded, ARRAY[]::text[])) AS entry
                             WHERE BTRIM(entry) <> '' ORDER BY 1);
    selection_digest text;
    excluded_digest text;
    live_window constant interval := interval '5 minutes';
    subject_workers jsonb;
    touched_tables text[];
    touched_triggers text[];
    all_workers jsonb := '{}'::jsonb;
    out_of_scope bigint := 0;
    other_tenant text;
    remaining_owner_rows bigint;
    source_owner_rows bigint;
    moved_tables text[];
    table_name text;
    predicate text;
    key_expr text;
    owner_col boolean;
    row_count bigint;
    statement text;
    subject_rows jsonb;
    subject_blocked jsonb;
    subject_digest text;
    subject_keys text;
    all_rows jsonb := '{}'::jsonb;
    all_blocked jsonb := '{}'::jsonb;
    subject_digests text[] := ARRAY[]::text[];
    per_subject jsonb := '[]'::jsonb;
    plan_digest text;
    rows_total bigint := 0;
    blocked_total bigint := 0;
    moved_count bigint;
    default_before jsonb;
    default_after bigint;
    plans jsonb := '[]'::jsonb;
    plan jsonb;
    caller_posture boolean;
BEGIN
    -- Only the owner of the stack tables (the migration role) runs the move:
    -- the trigger gates admit no other role. A member logs in and SET ROLEs.
    SELECT relation.relowner = (SELECT role.oid FROM pg_catalog.pg_roles AS role WHERE role.rolname = current_user)
    INTO caller_posture
    FROM pg_catalog.pg_class AS relation WHERE relation.oid = 'stacks'::regclass;
    IF NOT COALESCE(caller_posture, false) THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: the move runs as the owner of the stack tables (SET ROLE to it)'
            USING ERRCODE = '42501';
    END IF;
    IF p_mode IS NULL OR p_mode NOT IN ('retired_by_run', 'subjects', 'all_real_owners') THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: the selection mode is retired_by_run, subjects or all_real_owners'
            USING ERRCODE = '22023';
    END IF;
    IF p_mode = 'retired_by_run' AND (cardinality(COALESCE(p_selector, ARRAY[]::text[])) <> 1
                                      OR p_selector[1] !~ '^[1-9][0-9]{0,19}$') THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: retired_by_run takes exactly one containment run id'
            USING ERRCODE = '22023';
    END IF;
    IF p_mode = 'subjects' AND cardinality(COALESCE(p_selector, ARRAY[]::text[])) = 0 THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: subjects takes a non-empty subject list'
            USING ERRCODE = '22023';
    END IF;
    -- A source other than `default` is one configured tenant, named
    -- explicitly with an explicit subject list; never an organization or a
    -- personal tenant. Each subject must not be a member there (checked per
    -- person below).
    IF from_tenant <> 'default' AND (
        p_mode <> 'subjects' OR from_tenant LIKE 'org\_%' OR from_tenant LIKE 'usr:%' OR from_tenant ~ '[[:space:][:cntrl:]]'
    ) THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: a source other than default is one configured tenant with an explicit subject list, never org_* or usr:*'
            USING ERRCODE = '22023';
    END IF;
    IF from_tenant <> 'default' THEN
        PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);
        IF NOT EXISTS (SELECT 1 FROM techstack_tenants AS tenant WHERE tenant.id = from_tenant) THEN
            RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: the source tenant is not a configured tenant'
                USING ERRCODE = '22023';
        END IF;
    END IF;
    IF p_mode = 'all_real_owners' AND (cardinality(COALESCE(p_selector, ARRAY[]::text[])) <> 0 OR cardinality(excluded) = 0) THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: all_real_owners takes no selector and needs the shared test and demo subjects to exclude'
            USING ERRCODE = '22023';
    END IF;
    IF p_apply AND (p_expected_digest IS NULL OR p_expected_digest !~ '^[0-9a-f]{64}$'
                    OR BTRIM(COALESCE(p_actor, '')) = '' OR BTRIM(COALESCE(p_run, '')) = '') THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: apply needs the plan digest, the actor and the run'
            USING ERRCODE = '22023';
    END IF;

    SELECT array_agg(entry ORDER BY entry) INTO moved_tables
    FROM unnest(homelab_default_tenant_move_table_names()) AS entry;
    SELECT string_agg(entry, ', ' ORDER BY entry) INTO statement
    FROM unnest(moved_tables) AS entry
    WHERE NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_attribute AS attribute
        WHERE attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(entry))
          AND attribute.attname = 'tenant_id' AND NOT attribute.attisdropped
    ) OR NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS key
        WHERE key.indrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(entry)) AND key.indisprimary
    );
    IF statement IS NOT NULL THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_REFUSED: moved table without tenant_id or primary key: %', statement
            USING ERRCODE = '55000';
    END IF;

    IF p_apply THEN
        -- Writers of the moved tables wait until the move commits; readers do
        -- not. The plan is recomputed under these locks, so it cannot change
        -- between the digest check and the move.
        PERFORM pg_catalog.set_config('lock_timeout', '5s', true);
        -- No deferred check may be pending when the move toggles triggers.
        SET CONSTRAINTS ALL IMMEDIATE;
        FOREACH table_name IN ARRAY moved_tables LOOP
            EXECUTE pg_catalog.format('LOCK TABLE %I IN SHARE ROW EXCLUSIVE MODE', table_name);
        END LOOP;
        LOCK TABLE techstack_tenants, techstack_memberships IN SHARE MODE;
    END IF;

    PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);
    IF p_mode = 'retired_by_run' THEN
        SELECT COALESCE(array_agg(DISTINCT membership.user_id ORDER BY membership.user_id), ARRAY[]::text[])
        INTO subjects
        FROM techstack_memberships AS membership
        WHERE membership.tenant_id = from_tenant AND membership.status = 'archived'
          AND membership.metadata_json ->> 'retired_by' = retire_operation
          AND membership.metadata_json ->> 'run' = p_selector[1];
    ELSIF p_mode = 'subjects' THEN
        subjects := ARRAY(SELECT DISTINCT entry FROM unnest(p_selector) AS entry ORDER BY 1);
    ELSE
        -- Every owner of a stack (live or deleted) or a worker in `default`
        -- that is not excluded; whether each is a real person is checked below
        -- like in every mode.
        SELECT COALESCE(array_agg(DISTINCT owner.subject ORDER BY owner.subject), ARRAY[]::text[])
        INTO subjects
        FROM (
            SELECT stack.owner_subject_id AS subject FROM stacks AS stack WHERE stack.tenant_id = from_tenant
            UNION SELECT worker.owner_subject_id FROM workers AS worker WHERE worker.tenant_id = from_tenant
        ) AS owner
        WHERE NULLIF(BTRIM(owner.subject), '') IS NOT NULL AND NOT (owner.subject = ANY (excluded))
          AND owner.subject NOT LIKE '%@clients';
    END IF;
    selection_digest := encode(sha256(convert_to(array_to_string(subjects, E'\n'), 'UTF8')), 'hex');
    excluded_digest := encode(sha256(convert_to(array_to_string(excluded, E'\n'), 'UTF8')), 'hex');

    FOREACH subject IN ARRAY subjects LOOP
        target := 'usr:' || subject;
        subject_rows := '{}'::jsonb;
        subject_blocked := '{}'::jsonb;
        PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);

        -- A real person: a usable subject, not a shared test or demo subject,
        -- not a machine client, not an account-free device operator.
        IF subject IS NULL OR subject = '' OR subject <> BTRIM(subject) OR subject ~ '[[:space:][:cntrl:]]'
           OR length(subject) > 255 OR subject LIKE 'usr:%' OR subject LIKE '%@clients'
           OR subject = ANY (excluded) THEN
            subject_blocked := subject_blocked || jsonb_build_object('subject_not_a_real_person', 1);
        ELSIF EXISTS (
            SELECT 1 FROM techstack_memberships AS membership
            WHERE membership.tenant_id = from_tenant AND membership.user_id = subject
              AND membership.provider_key = 'local'
        ) THEN
            subject_blocked := subject_blocked || jsonb_build_object('subject_is_device_operator', 1);
        END IF;
        IF from_tenant <> 'default' AND EXISTS (
            SELECT 1 FROM techstack_memberships AS membership
            WHERE membership.tenant_id = from_tenant AND membership.user_id = subject
        ) THEN
            subject_blocked := subject_blocked || jsonb_build_object('subject_is_member_of_source', 1);
        END IF;

        -- The personal home exists and is active, the way sign-in creates it.
        PERFORM pg_catalog.set_config('app.tenant_id', target, true);
        IF NOT EXISTS (
            SELECT 1 FROM techstack_tenants AS tenant
            JOIN techstack_memberships AS membership
              ON membership.tenant_id = tenant.id AND membership.user_id = subject AND membership.status = 'active'
            WHERE tenant.id = target AND tenant.status = 'active'
        ) THEN
            subject_blocked := subject_blocked || jsonb_build_object('personal_home_not_active', 1);
        END IF;
        PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);

        -- The person's stack graph in `default`.
        SELECT COALESCE(array_agg(stack.id ORDER BY stack.id), ARRAY[]::text[]) INTO stack_ids
        FROM stacks AS stack WHERE stack.tenant_id = from_tenant AND stack.owner_subject_id = subject;
        SELECT COALESCE(array_agg(homelab.id ORDER BY homelab.id), ARRAY[]::text[]) INTO homelab_ids
        FROM homelabs AS homelab
        WHERE homelab.tenant_id = from_tenant
          AND (homelab.owner_subject_id = subject
               OR homelab.id IN (SELECT stack.homelab_id FROM stacks AS stack
                                 WHERE stack.tenant_id = from_tenant AND stack.id = ANY (stack_ids)));
        SELECT COALESCE(array_agg(worker.id ORDER BY worker.id), ARRAY[]::text[]) INTO worker_ids
        FROM workers AS worker
        WHERE worker.tenant_id = from_tenant AND (worker.owner_subject_id = subject OR worker.stack_id = ANY (stack_ids));
        SELECT COALESCE(array_agg(server.id ORDER BY server.id), ARRAY[]::text[]) INTO server_ids
        FROM servers AS server
        WHERE server.tenant_id = from_tenant
          AND (server.owner_subject_id = subject OR server.stack_id = ANY (stack_ids) OR server.worker_id = ANY (worker_ids));
        SELECT COALESCE(array_agg(DISTINCT linked.id ORDER BY linked.id), ARRAY[]::text[]) INTO worker_ids
        FROM (
            SELECT unnest(worker_ids) AS id
            UNION SELECT server.worker_id FROM servers AS server
                  WHERE server.tenant_id = from_tenant AND server.id = ANY (server_ids) AND server.worker_id IS NOT NULL
        ) AS linked
        WHERE EXISTS (SELECT 1 FROM workers AS worker WHERE worker.tenant_id = from_tenant AND worker.id = linked.id);
        SELECT COALESCE(array_agg(node.id ORDER BY node.id), ARRAY[]::text[]) INTO node_ids
        FROM nodes AS node
        WHERE node.tenant_id = from_tenant AND (node.stack_id = ANY (stack_ids) OR node.worker_id = ANY (worker_ids));

        -- Soft-deleted stacks move with their dependents, counted apart. Only
        -- ids and counts are read: no archive, spec or secret content.
        SELECT COALESCE(array_agg(stack.id ORDER BY stack.id), ARRAY[]::text[]) INTO deleted_stack_ids
        FROM stacks AS stack
        WHERE stack.tenant_id = from_tenant AND stack.id = ANY (stack_ids) AND stack.deleted_at IS NOT NULL;
        subject_deleted := '{}'::jsonb;

        -- Rows per moved table, their keys for the digest, and foreign owners.
        subject_keys := '';
        FOREACH table_name IN ARRAY moved_tables LOOP
            predicate := homelab_default_tenant_move_predicate(table_name, 'moved');
            SELECT string_agg(pg_catalog.format('moved.%I::text', attribute.attname), ' || ''|'' || '
                              ORDER BY array_position(key.indkey::int2[], attribute.attnum))
            INTO key_expr
            FROM pg_catalog.pg_index AS key
            JOIN pg_catalog.pg_attribute AS attribute
              ON attribute.attrelid = key.indrelid AND attribute.attnum = ANY (key.indkey::int2[])
            WHERE key.indrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(table_name)) AND key.indisprimary
              AND attribute.attname <> 'tenant_id';
            EXECUTE pg_catalog.format(
                'SELECT count(*), COALESCE(string_agg(%L || '':'' || (%s), E''\n'' ORDER BY (%s)), '''') '
                'FROM %I AS moved WHERE moved.tenant_id = %L AND (%s)',
                table_name, key_expr, key_expr, table_name, from_tenant, predicate)
            INTO row_count, statement
            USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
            IF row_count > 0 THEN
                subject_rows := subject_rows || jsonb_build_object(table_name, row_count);
                subject_keys := subject_keys || statement || E'\n';
                deleted_expr := CASE
                    WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                                 WHERE attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(table_name))
                                   AND attribute.attname = 'deleted_at' AND NOT attribute.attisdropped)
                        THEN 'moved.deleted_at IS NOT NULL'
                    WHEN table_name <> 'stacks' AND EXISTS (SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                                 WHERE attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(table_name))
                                   AND attribute.attname = 'stack_id' AND NOT attribute.attisdropped)
                        THEN 'moved.stack_id = ANY ($6)'
                    ELSE 'false' END;
                EXECUTE pg_catalog.format('SELECT count(*) FROM %I AS moved WHERE moved.tenant_id = %L AND (%s) AND (%s)',
                    table_name, from_tenant, predicate, deleted_expr)
                INTO row_count
                USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids, deleted_stack_ids;
                IF row_count > 0 THEN
                    subject_deleted := subject_deleted || jsonb_build_object(table_name, row_count);
                END IF;
            END IF;
            SELECT EXISTS (
                SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                WHERE attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(table_name))
                  AND attribute.attname = 'owner_subject_id' AND NOT attribute.attisdropped
            ) INTO owner_col;
            IF owner_col AND table_name IN ('stacks', 'servers', 'guard_reach_states', 'ril_action_cards') THEN
                EXECUTE pg_catalog.format(
                    'SELECT count(*) FROM %I AS moved WHERE moved.tenant_id = %L AND (%s) '
                    'AND NULLIF(BTRIM(moved.owner_subject_id), '''') IS NULL',
                    table_name, from_tenant, predicate)
                INTO row_count
                USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
                IF row_count > 0 THEN
                    subject_blocked := subject_blocked || jsonb_build_object('row_without_owner:' || table_name, row_count);
                END IF;
            END IF;
            IF owner_col THEN
                EXECUTE pg_catalog.format(
                    'SELECT count(*) FROM %I AS moved WHERE moved.tenant_id = %L AND (%s) '
                    'AND NULLIF(BTRIM(moved.owner_subject_id), '''') IS NOT NULL AND moved.owner_subject_id <> $6',
                    table_name, from_tenant, predicate)
                INTO row_count
                USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids, subject;
                IF row_count > 0 THEN
                    subject_blocked := subject_blocked || jsonb_build_object('row_of_another_owner:' || table_name, row_count);
                END IF;
            END IF;
            IF EXISTS (
                SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                WHERE attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(table_name))
                  AND attribute.attname = 'lease_id' AND NOT attribute.attisdropped
            ) THEN
                EXECUTE pg_catalog.format(
                    'SELECT count(*) FROM %I AS moved WHERE moved.tenant_id = %L AND (%s) AND moved.lease_id IS NOT NULL',
                    table_name, from_tenant, predicate)
                INTO row_count
                USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
                IF row_count > 0 THEN
                    subject_blocked := subject_blocked || jsonb_build_object('managed_runtime_lease:' || table_name, row_count);
                END IF;
            END IF;
        END LOOP;

        -- Rows that cannot move as they are.
        -- Workers: a live Guard (approved, not revoked, and its device-reported
        -- last_seen_at or the server-side updated_at within the offline
        -- window of guardcompat.OfflineAfter) moves only with an acknowledged
        -- rebind; every other worker moves with its stack (its Guard, if it
        -- ever returns, signs in again).
        WITH graph_worker AS (
            SELECT worker.*,
                   COALESCE(worker.approved, false) AND COALESCE(worker.status, '') NOT IN ('rejected', 'revoked')
                   AND (COALESCE(worker.last_seen_at > clock_timestamp() - live_window, false)
                        OR COALESCE(worker.updated_at > clock_timestamp() - live_window, false)) AS live,
                   COALESCE((
                       worker.resources_json -> 'guard_tenant_rebind' ->> 'from_tenant_id' = from_tenant
                       AND worker.resources_json -> 'guard_tenant_rebind' ->> 'to_tenant_id' = target
                       AND worker.resources_json -> 'guard_tenant_rebind' ->> 'subject_id' = subject
                       AND worker.resources_json -> 'guard_tenant_rebind' ->> 'runtime_agent_id' = worker.id
                       AND NULLIF(worker.resources_json -> 'guard_tenant_rebind' ->> 'staged_at', '') IS NOT NULL
                       AND (worker.resources_json -> 'guard_tenant_rebind' ->> 'not_after')::timestamptz > clock_timestamp()
                   ), false) AS acknowledged
            FROM workers AS worker
            WHERE worker.tenant_id = from_tenant AND worker.id = ANY (worker_ids)
        )
        SELECT jsonb_build_object(
            'workers_live_rebind', count(*) FILTER (WHERE live AND acknowledged),
            'workers_offline_moved', count(*) FILTER (WHERE NOT live),
            'workers_blocked_live_needs_guard_rebind', count(*) FILTER (WHERE live AND NOT acknowledged))
        INTO subject_workers FROM graph_worker;
        row_count := (subject_workers ->> 'workers_blocked_live_needs_guard_rebind')::bigint;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_worker_live_needs_guard_rebind', row_count);
        END IF;
        SELECT count(*) INTO row_count FROM workers AS worker
        WHERE worker.tenant_id = from_tenant AND worker.id = ANY (worker_ids)
          AND (NULLIF(worker.capabilities_json ->> 'lease_id', '') IS NOT NULL
               OR NULLIF(worker.capabilities_json ->> 'runtime_lease_id', '') IS NOT NULL);
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('worker_managed_runtime', row_count);
        END IF;
        SELECT count(*) INTO row_count FROM jobs AS job
        WHERE job.tenant_id = from_tenant AND job.stack_id = ANY (stack_ids)
          AND job.state IN ('pending', 'running', 'waiting');
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('job_active', row_count);
        END IF;
        SELECT count(*) INTO row_count FROM servers AS server
        WHERE server.tenant_id = from_tenant AND server.id = ANY (server_ids) AND server.instance_id IS NOT NULL;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_instance_bound', row_count);
        END IF;
        -- A ciphertext sealed to the tenant cannot change tenant: the RIL
        -- issued lease binds its tenant (SealRILIssuedLease). The backup store
        -- secrets are sealed without the tenant and move as they are.
        SELECT count(*) INTO row_count FROM ril_action_cards AS card
        WHERE card.tenant_id = from_tenant AND (card.stack_id = ANY (stack_ids) OR card.server_id = ANY (server_ids))
          AND card.issued_lease_ciphertext IS NOT NULL;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_tenant_bound_ciphertext:ril_action_cards', row_count);
        END IF;
        -- An outbox row not yet delivered carries a payload written for the
        -- old tenant; it moves once delivered.
        SELECT count(*) INTO row_count FROM ril_signal_outbox AS entry
        WHERE entry.tenant_id = from_tenant AND entry.server_id = ANY (server_ids)
          AND entry.delivered_at IS NULL AND entry.failed_at IS NULL;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_outbox_pending:ril_signal_outbox', row_count);
        END IF;
        SELECT count(*) INTO row_count FROM server_registry_outbox AS entry
        WHERE entry.tenant_id = from_tenant AND entry.server_id = ANY (server_ids) AND entry.published_at IS NULL;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_outbox_pending:server_registry_outbox', row_count);
        END IF;
        SELECT count(*) INTO row_count FROM guard_drive_health_outbox AS entry
        WHERE entry.tenant_id = from_tenant AND entry.server_id = ANY (server_ids) AND entry.delivered_at IS NULL;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_outbox_pending:guard_drive_health_outbox', row_count);
        END IF;
        SELECT count(*) INTO row_count FROM stacks AS stack
        WHERE stack.tenant_id = from_tenant AND stack.homelab_id = ANY (homelab_ids) AND NOT (stack.id = ANY (stack_ids));
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('homelab_shared_with_other_stacks', row_count);
        END IF;

        -- Every other table that links to the graph blocks the move: by a
        -- link column ...
        FOR table_name IN
            SELECT relation.relname
            FROM pg_catalog.pg_class AS relation
            JOIN pg_catalog.pg_namespace AS namespace ON namespace.oid = relation.relnamespace
            WHERE namespace.nspname = pg_catalog.current_schema() AND relation.relkind IN ('r', 'p')
              AND NOT (relation.relname = ANY (moved_tables)) AND NOT (relation.relname = ANY (directories))
              AND EXISTS (SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                          WHERE attribute.attrelid = relation.oid AND attribute.attname = 'tenant_id' AND NOT attribute.attisdropped)
              AND EXISTS (SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                          WHERE attribute.attrelid = relation.oid AND attribute.attname = ANY (links) AND NOT attribute.attisdropped)
            ORDER BY relation.relname
        LOOP
            EXECUTE pg_catalog.format('SELECT count(*) FROM %I AS moved WHERE moved.tenant_id = %L AND (%s)',
                table_name, from_tenant, homelab_default_tenant_move_predicate(table_name, 'moved'))
            INTO row_count
            USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
            IF row_count > 0 THEN
                subject_blocked := subject_blocked || jsonb_build_object('linked_table:' || table_name, row_count);
            END IF;
        END LOOP;
        -- ... or by a foreign key into a moved row.
        FOR statement IN
            SELECT pg_catalog.format(
                'SELECT %L, count(*) FROM %s AS child WHERE child.tenant_id = %L AND EXISTS ('
                'SELECT 1 FROM %s AS moved WHERE moved.tenant_id = %L AND (%s) AND (%s) = (%s))',
                child.relname, constraint_row.conrelid::regclass, from_tenant, constraint_row.confrelid::regclass,
                from_tenant, homelab_default_tenant_move_predicate(parent.relname, 'moved'),
                (SELECT string_agg(pg_catalog.format('child.%I', attribute.attname), ', ' ORDER BY position.ordinality)
                 FROM unnest(constraint_row.conkey) WITH ORDINALITY AS position(attnum, ordinality)
                 JOIN pg_catalog.pg_attribute AS attribute
                   ON attribute.attrelid = constraint_row.conrelid AND attribute.attnum = position.attnum),
                (SELECT string_agg(pg_catalog.format('moved.%I', attribute.attname), ', ' ORDER BY position.ordinality)
                 FROM unnest(constraint_row.confkey) WITH ORDINALITY AS position(attnum, ordinality)
                 JOIN pg_catalog.pg_attribute AS attribute
                   ON attribute.attrelid = constraint_row.confrelid AND attribute.attnum = position.attnum))
            FROM pg_catalog.pg_constraint AS constraint_row
            JOIN pg_catalog.pg_class AS child ON child.oid = constraint_row.conrelid
            JOIN pg_catalog.pg_class AS parent ON parent.oid = constraint_row.confrelid
            WHERE constraint_row.contype = 'f'
              AND parent.relname = ANY (moved_tables) AND NOT (child.relname = ANY (moved_tables))
              AND NOT (child.relname = ANY (directories))
              AND EXISTS (SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                          WHERE attribute.attrelid = child.oid AND attribute.attname = 'tenant_id' AND NOT attribute.attisdropped)
            ORDER BY child.relname, constraint_row.conname
        LOOP
            EXECUTE statement INTO table_name, row_count
            USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
            IF row_count > 0 THEN
                subject_blocked := subject_blocked || jsonb_build_object(
                    'referencing_table:' || table_name,
                    COALESCE((subject_blocked ->> ('referencing_table:' || table_name))::bigint, 0) + row_count);
            END IF;
        END LOOP;

        -- Informational: the person's stacks and workers in a tenant that is
        -- neither `default` nor their own stay where they are.
        FOR other_tenant IN
            SELECT DISTINCT entry.tenant_id FROM techstack_subject_directory AS entry
            WHERE entry.owner_subject_id = subject AND entry.tenant_id NOT IN (from_tenant, target)
        LOOP
            PERFORM pg_catalog.set_config('app.tenant_id', other_tenant, true);
            out_of_scope := out_of_scope
                + (SELECT count(*) FROM stacks AS stack WHERE stack.tenant_id = other_tenant AND stack.owner_subject_id = subject)
                + (SELECT count(*) FROM workers AS worker WHERE worker.tenant_id = other_tenant AND worker.owner_subject_id = subject);
        END LOOP;
        PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);

        subject_digest := encode(sha256(convert_to(
            'homelab.default-tenant-move/v1' || E'\n' || subject || E'\n' || subject_keys
            || subject_blocked::text, 'UTF8')), 'hex');
        subject_digests := subject_digests || subject_digest;
        plans := plans || jsonb_build_array(jsonb_build_object(
            'subject', subject, 'digest', subject_digest, 'rows', subject_rows, 'deleted', subject_deleted,
            'worker_counts', subject_workers,
            'blocked', subject_blocked,
            'stacks', to_jsonb(stack_ids), 'workers', to_jsonb(worker_ids), 'servers', to_jsonb(server_ids),
            'nodes', to_jsonb(node_ids), 'homelabs', to_jsonb(homelab_ids)));
    END LOOP;

    -- Counts only from here on: no subject, id or row leaves the routine.
    SELECT COALESCE(array_agg(digest ORDER BY digest), ARRAY[]::text[]) INTO subject_digests FROM unnest(subject_digests) AS digest;
    plan_digest := encode(sha256(convert_to('homelab.default-tenant-move/v2' || E'\n' || p_mode || E'\n'
        || selection_digest || E'\n' || excluded_digest || E'\n' || array_to_string(subject_digests, E'\n'), 'UTF8')), 'hex');
    FOR plan IN SELECT value FROM jsonb_array_elements(plans) ORDER BY value ->> 'digest' LOOP
        moved_count := (SELECT COALESCE(sum(value::bigint), 0) FROM jsonb_each_text(plan -> 'rows'));
        row_count := (SELECT COALESCE(sum(value::bigint), 0) FROM jsonb_each_text(plan -> 'blocked'));
        rows_total := rows_total + moved_count;
        blocked_total := blocked_total + row_count;
        per_subject := per_subject || jsonb_build_array(jsonb_build_object('rows', moved_count, 'blocked', row_count));
        SELECT COALESCE(jsonb_object_agg(key, COALESCE((all_rows ->> key)::bigint, 0) + value::bigint), '{}'::jsonb)
        INTO subject_rows FROM jsonb_each_text(plan -> 'rows');
        all_rows := all_rows || subject_rows;
        SELECT COALESCE(jsonb_object_agg(key, COALESCE((all_deleted ->> key)::bigint, 0) + value::bigint), '{}'::jsonb)
        INTO subject_rows FROM jsonb_each_text(plan -> 'deleted');
        all_deleted := all_deleted || subject_rows;
        SELECT COALESCE(jsonb_object_agg(key, COALESCE((all_workers ->> key)::bigint, 0) + value::bigint), '{}'::jsonb)
        INTO subject_rows FROM jsonb_each_text(plan -> 'worker_counts');
        all_workers := all_workers || subject_rows;
        deleted_total := deleted_total + (SELECT COALESCE(sum(value::bigint), 0) FROM jsonb_each_text(plan -> 'deleted'));
        SELECT COALESCE(jsonb_object_agg(key, COALESCE((all_blocked ->> key)::bigint, 0) + value::bigint), '{}'::jsonb)
        INTO subject_blocked FROM jsonb_each_text(plan -> 'blocked');
        all_blocked := all_blocked || subject_blocked;
    END LOOP;

    PERFORM pg_catalog.set_config('app.tenant_id', 'default', true);
    remaining_owner_rows := homelab_default_tenant_move_remaining(excluded);
    PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);
    source_owner_rows := homelab_default_tenant_move_owner_rows(from_tenant, subjects);
    IF NOT p_apply OR rows_total = 0 THEN
        PERFORM pg_catalog.set_config('app.tenant_id', previous_scope, true);
        RETURN jsonb_build_object(
            'operation', 'homelab-default-tenant-move', 'mode', CASE WHEN p_apply THEN 'apply' ELSE 'plan' END,
            'state', CASE WHEN rows_total = 0 AND blocked_total = 0 THEN 'nothing_to_move'
                          WHEN blocked_total > 0 THEN 'blocked' ELSE 'planned' END,
            'subjects', jsonb_array_length(plans), 'plan_digest', plan_digest,
            'rows_total', CASE WHEN p_apply THEN 0 ELSE rows_total END,
            'rows', CASE WHEN p_apply THEN '{}'::jsonb ELSE all_rows END,
            'moved_live', CASE WHEN p_apply THEN '{}'::jsonb ELSE homelab_default_tenant_move_live(all_rows, all_deleted) END,
            'moved_deleted', CASE WHEN p_apply THEN '{}'::jsonb ELSE all_deleted END,
            'moved_deleted_total', CASE WHEN p_apply THEN 0 ELSE deleted_total END,
            'workers', CASE WHEN p_apply THEN '{}'::jsonb ELSE all_workers END,
            'selection_mode', p_mode, 'excluded_count', cardinality(excluded),
            'out_of_scope_rows', out_of_scope, 'real_owner_rows_in_default', remaining_owner_rows,
            'source', CASE WHEN from_tenant = 'default' THEN 'default' ELSE 'configured' END,
            'selected_owner_rows_in_source', source_owner_rows,
            'blocked_total', blocked_total, 'blocked', all_blocked, 'per_subject', per_subject);
    END IF;
    IF blocked_total > 0 THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_BLOCKED: % blocking row(s); plan again', blocked_total
            USING ERRCODE = '55000';
    END IF;
    IF plan_digest <> p_expected_digest THEN
        RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_PLAN_MISMATCH: the plan changed since it was reviewed; plan again'
            USING ERRCODE = '40001';
    END IF;

    -- Apply, one person at a time, inside the caller's one transaction.
    FOR plan IN SELECT value FROM jsonb_array_elements(plans) ORDER BY value ->> 'digest' LOOP
        subject := plan ->> 'subject';
        target := 'usr:' || subject;
        CONTINUE WHEN (SELECT COALESCE(sum(value::bigint), 0) FROM jsonb_each_text(plan -> 'rows')) = 0;
        SELECT array_agg(value ORDER BY value) INTO stack_ids FROM jsonb_array_elements_text(plan -> 'stacks');
        SELECT array_agg(value ORDER BY value) INTO worker_ids FROM jsonb_array_elements_text(plan -> 'workers');
        SELECT array_agg(value ORDER BY value) INTO server_ids FROM jsonb_array_elements_text(plan -> 'servers');
        SELECT array_agg(value ORDER BY value) INTO node_ids FROM jsonb_array_elements_text(plan -> 'nodes');
        SELECT array_agg(value ORDER BY value) INTO homelab_ids FROM jsonb_array_elements_text(plan -> 'homelabs');
        stack_ids := COALESCE(stack_ids, ARRAY[]::text[]); worker_ids := COALESCE(worker_ids, ARRAY[]::text[]);
        server_ids := COALESCE(server_ids, ARRAY[]::text[]); node_ids := COALESCE(node_ids, ARRAY[]::text[]);
        homelab_ids := COALESCE(homelab_ids, ARRAY[]::text[]);

        INSERT INTO homelab_default_tenant_moves (subject_id, from_tenant, to_tenant, actor, run_id, plan_digest, subject_digest,
                                                  counts, selection_mode, selection_digest, selected_count, excluded_digest, excluded_count)
        VALUES (subject, from_tenant, target, BTRIM(p_actor), BTRIM(p_run), plan_digest, plan ->> 'digest',
                jsonb_build_object('moved', plan -> 'rows', 'moved_deleted', plan -> 'deleted', 'workers', plan -> 'worker_counts'),
                p_mode, selection_digest, cardinality(subjects), excluded_digest, cardinality(excluded));

        -- The default row counts before, for the untouched-rows proof.
        default_before := '{}'::jsonb;
        FOREACH table_name IN ARRAY moved_tables LOOP
            EXECUTE pg_catalog.format('SELECT count(*) FROM %I WHERE tenant_id = %L', table_name, from_tenant) INTO row_count;
            default_before := default_before || jsonb_build_object(table_name, row_count);
        END LOOP;

        -- The tables that hold this person's rows, and their tenant-scope
        -- triggers that refuse a tenant change.
        SELECT array_agg(entry ORDER BY entry) INTO touched_tables
        FROM jsonb_object_keys(plan -> 'rows') AS entry;
        SELECT COALESCE(array_agg(entry ORDER BY entry), ARRAY[]::text[]) INTO touched_triggers
        FROM unnest(homelab_default_tenant_move_scope_triggers()) AS entry
        WHERE split_part(entry, '.', 1) = ANY (touched_tables)
          AND EXISTS (SELECT 1 FROM pg_catalog.pg_trigger AS trigger_row
                      WHERE trigger_row.tgrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(split_part(entry, '.', 1)))
                        AND trigger_row.tgname = split_part(entry, '.', 2) AND NOT trigger_row.tgisinternal);

        -- Transaction-local exemption: an owner-only policy for exactly
        -- usr:<sub> and the scope triggers off, only on these tables, only
        -- until the move statement is done.
        FOREACH table_name IN ARRAY touched_tables LOOP
            IF EXISTS (SELECT 1 FROM pg_catalog.pg_class AS relation
                       WHERE relation.oid = pg_catalog.to_regclass(pg_catalog.quote_ident(table_name)) AND relation.relrowsecurity) THEN
                EXECUTE pg_catalog.format(
                    'CREATE POLICY homelab_default_tenant_move ON %I AS PERMISSIVE FOR ALL TO %I USING (tenant_id = %L) WITH CHECK (tenant_id = %L)',
                    table_name, current_user, target, target);
            END IF;
        END LOOP;
        FOREACH statement IN ARRAY touched_triggers LOOP
            EXECUTE pg_catalog.format('ALTER TABLE %I DISABLE TRIGGER %I', split_part(statement, '.', 1), split_part(statement, '.', 2));
        END LOOP;

        -- The move: one statement, so the composite (tenant_id, id) keys are
        -- checked once every table moved. Each table's predicate names only
        -- this person's graph in the source tenant; where the table has an
        -- owner column, only rows owned by the person (or, outside the tables
        -- the plan requires an owner on, with no owner) move.
        SELECT 'WITH ' || string_agg(pg_catalog.format(
                   'm%s AS (UPDATE %I AS moved SET tenant_id = $6 WHERE moved.tenant_id = %L AND (%s)%s RETURNING 1)',
                   ordinality, entry.table_name, from_tenant,
                   homelab_default_tenant_move_predicate(entry.table_name, 'moved'),
                   CASE
                       WHEN entry.table_name IN ('stacks', 'servers', 'guard_reach_states', 'ril_action_cards')
                           THEN ' AND moved.owner_subject_id = $7'
                       WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_attribute AS attribute
                                    WHERE attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(entry.table_name))
                                      AND attribute.attname = 'owner_subject_id' AND NOT attribute.attisdropped)
                           THEN ' AND COALESCE(NULLIF(BTRIM(moved.owner_subject_id), ''''), $7) = $7'
                       ELSE '' END), ', ' ORDER BY ordinality)
               || ' SELECT jsonb_object_agg(moved_count.table_name, moved_count.moved) FROM (VALUES '
               || string_agg(pg_catalog.format('(%L, (SELECT count(*) FROM m%s))', entry.table_name, ordinality),
                             ', ' ORDER BY ordinality)
               || ') AS moved_count(table_name, moved)'
        INTO statement
        FROM unnest(touched_tables) WITH ORDINALITY AS entry(table_name, ordinality);
        EXECUTE statement INTO subject_rows USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids, target, subject;
        SELECT COALESCE(jsonb_object_agg(key, value), '{}'::jsonb) INTO subject_rows
        FROM jsonb_each(subject_rows) WHERE value::text <> '0';
        IF subject_rows <> plan -> 'rows' THEN
            RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_POSTCONDITION: moved rows differ from the plan'
                USING ERRCODE = '40001';
        END IF;

        FOREACH statement IN ARRAY touched_triggers LOOP
            EXECUTE pg_catalog.format('ALTER TABLE %I ENABLE TRIGGER %I', split_part(statement, '.', 1), split_part(statement, '.', 2));
        END LOOP;
        FOREACH table_name IN ARRAY touched_tables LOOP
            EXECUTE pg_catalog.format('DROP POLICY IF EXISTS homelab_default_tenant_move ON %I', table_name);
        END LOOP;

        -- Projections the disabled triggers keep: drop the moved ids' source
        -- entries, then let the triggers write usr:<sub>'s by touching the
        -- moved rows under the usr:<sub> scope.
        DELETE FROM techstack_maintenance_enumeration AS entry
        WHERE entry.tenant_id = from_tenant
          AND ((entry.kind = 'guard' AND entry.target_id = ANY (worker_ids))
               OR (entry.kind IN ('backup_schedule', 'backup_wipe') AND entry.target_id = ANY (stack_ids)));
        DELETE FROM techstack_ril_lease_expiry_index AS entry
        WHERE entry.tenant_id = from_tenant AND entry.card_id IN (
            SELECT card.id FROM ril_action_cards AS card WHERE card.tenant_id = target
              AND (card.stack_id = ANY (stack_ids) OR card.server_id = ANY (server_ids)));
        DELETE FROM provider_never_enrolled_runtime_server_evidence AS entry
        WHERE entry.tenant_id = from_tenant AND entry.server_id = ANY (server_ids);
        PERFORM pg_catalog.set_config('app.tenant_id', target, true);
        FOREACH table_name IN ARRAY gated LOOP
            CONTINUE WHEN NOT (table_name = ANY (touched_tables));
            EXECUTE pg_catalog.format('UPDATE %I AS moved SET tenant_id = tenant_id WHERE moved.tenant_id = %L AND (%s)',
                table_name, target, homelab_default_tenant_move_predicate(table_name, 'moved'))
            USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
        END LOOP;

        -- Postconditions: nothing of the graph is left in `default`, and every
        -- other `default` row is still there.
        PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);
        FOREACH table_name IN ARRAY moved_tables LOOP
            EXECUTE pg_catalog.format('SELECT count(*) FROM %I AS moved WHERE moved.tenant_id = %L AND (%s)',
                table_name, from_tenant, homelab_default_tenant_move_predicate(table_name, 'moved'))
            INTO row_count USING stack_ids, worker_ids, server_ids, node_ids, homelab_ids;
            EXECUTE pg_catalog.format('SELECT count(*) FROM %I WHERE tenant_id = %L', table_name, from_tenant) INTO default_after;
            IF row_count <> 0
               OR default_after <> (default_before ->> table_name)::bigint - COALESCE((plan -> 'rows' ->> table_name)::bigint, 0) THEN
                RAISE EXCEPTION 'HOMELAB_DEFAULT_TENANT_MOVE_POSTCONDITION: % rows of default changed beyond the plan', table_name
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    END LOOP;

    PERFORM pg_catalog.set_config('app.tenant_id', 'default', true);
    remaining_owner_rows := homelab_default_tenant_move_remaining(excluded);
    PERFORM pg_catalog.set_config('app.tenant_id', from_tenant, true);
    source_owner_rows := homelab_default_tenant_move_owner_rows(from_tenant, subjects);
    PERFORM pg_catalog.set_config('app.tenant_id', previous_scope, true);
    RETURN jsonb_build_object(
        'operation', 'homelab-default-tenant-move', 'mode', 'apply', 'state', 'moved',
        'subjects', jsonb_array_length(plans), 'plan_digest', plan_digest,
        'rows_total', rows_total, 'rows', all_rows,
        'moved_live', homelab_default_tenant_move_live(all_rows, all_deleted), 'moved_deleted', all_deleted,
        'moved_deleted_total', deleted_total, 'workers', all_workers,
        'selection_mode', p_mode, 'excluded_count', cardinality(excluded),
        'out_of_scope_rows', out_of_scope, 'real_owner_rows_in_default', remaining_owner_rows,
        'source', CASE WHEN from_tenant = 'default' THEN 'default' ELSE 'configured' END,
        'selected_owner_rows_in_source', source_owner_rows,
        'blocked_total', 0, 'blocked', '{}'::jsonb,
        'per_subject', per_subject);
END;
$$;

-- Informational: stacks and workers in `default` whose owner is a person
-- (non-empty, not excluded, not a machine client). Read under the caller's
-- `default` scope.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_remaining(p_excluded text[])
RETURNS bigint
LANGUAGE sql
STABLE
SET search_path FROM CURRENT
AS $$
    SELECT (SELECT count(*) FROM stacks AS stack
            WHERE stack.tenant_id = 'default' AND NULLIF(BTRIM(stack.owner_subject_id), '') IS NOT NULL
              AND NOT (stack.owner_subject_id = ANY (p_excluded)) AND stack.owner_subject_id NOT LIKE '%@clients')
         + (SELECT count(*) FROM workers AS worker
            WHERE worker.tenant_id = 'default' AND NULLIF(BTRIM(worker.owner_subject_id), '') IS NOT NULL
              AND NOT (worker.owner_subject_id = ANY (p_excluded)) AND worker.owner_subject_id NOT LIKE '%@clients');
$$;

-- Informational: the selected persons' stacks and workers still in the
-- source tenant. Read under the caller's source scope.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_owner_rows(p_tenant text, p_subjects text[])
RETURNS bigint
LANGUAGE sql
STABLE
SET search_path FROM CURRENT
AS $$
    SELECT (SELECT count(*) FROM stacks AS stack WHERE stack.tenant_id = p_tenant AND stack.owner_subject_id = ANY (p_subjects))
         + (SELECT count(*) FROM workers AS worker WHERE worker.tenant_id = p_tenant AND worker.owner_subject_id = ANY (p_subjects));
$$;

-- Per table: all rows minus the soft-deleted ones (counts only).
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_live(p_rows jsonb, p_deleted jsonb)
RETURNS jsonb
LANGUAGE sql
IMMUTABLE
SET search_path FROM CURRENT
AS $$
    SELECT COALESCE(jsonb_object_agg(entry.key, entry.value::bigint - COALESCE((p_deleted ->> entry.key)::bigint, 0))
                    FILTER (WHERE entry.value::bigint - COALESCE((p_deleted ->> entry.key)::bigint, 0) > 0), '{}'::jsonb)
    FROM jsonb_each_text(p_rows) AS entry;
$$;

-- The row predicate of one table: its own id when it is a graph table, and
-- every link column it has. $1 stacks, $2 workers, $3 servers, $4 nodes,
-- $5 homelabs.
CREATE OR REPLACE FUNCTION homelab_default_tenant_move_predicate(p_table text, p_alias text)
RETURNS text
LANGUAGE sql
STABLE
SET search_path FROM CURRENT
AS $$
    SELECT COALESCE(string_agg(condition, ' OR ' ORDER BY condition), 'false')
    FROM (
        SELECT pg_catalog.format('%I.id = ANY ($%s)', p_alias, seed.parameter) AS condition
        FROM (VALUES ('stacks', 1), ('workers', 2), ('servers', 3), ('nodes', 4), ('homelabs', 5)) AS seed(table_name, parameter)
        WHERE seed.table_name = p_table
        UNION ALL
        SELECT pg_catalog.format('%I.%I = ANY ($%s)', p_alias, link.column_name, link.parameter)
        FROM (VALUES ('stack_id', 1), ('worker_id', 2), ('runtime_agent_id', 2), ('server_id', 3),
                     ('runtime_server_id', 3), ('node_id', 4), ('homelab_id', 5)) AS link(column_name, parameter)
        JOIN pg_catalog.pg_attribute AS attribute
          ON attribute.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident(p_table))
         AND attribute.attname = link.column_name AND NOT attribute.attisdropped
    ) AS conditions;
$$;

DO $default_tenant_move_posture$
DECLARE
    active_schema text := pg_catalog.current_schema();
    owner_role name := homelab_default_tenant_move_owner_role();
    signature text;
BEGIN
    IF owner_role IS NULL OR NOT pg_catalog.pg_has_role(current_user, owner_role, 'MEMBER') THEN
        RAISE EXCEPTION 'migration 223 must run as a member of the owner of the stack tables' USING ERRCODE = '42501';
    END IF;
    FOREACH signature IN ARRAY ARRAY[
        'homelab_default_tenant_move_table_names()',
        'homelab_default_tenant_move_scope_triggers()',
        'homelab_default_tenant_move_owner_role()',
        'homelab_default_tenant_move(text,text[],text[],boolean,text,text,text,text)',
        'homelab_default_tenant_move_predicate(text,text)',
        'homelab_default_tenant_moves_append_only()',
        'homelab_default_tenant_move_live(jsonb,jsonb)',
        'homelab_default_tenant_move_remaining(text[])',
        'homelab_default_tenant_move_owner_rows(text,text[])'
    ] LOOP
        EXECUTE pg_catalog.format('ALTER FUNCTION %I.%s OWNER TO %I', active_schema, signature, owner_role);
        EXECUTE pg_catalog.format('ALTER FUNCTION %I.%s SET search_path TO pg_catalog, %I, pg_temp', active_schema, signature, active_schema);
        EXECUTE pg_catalog.format('REVOKE ALL ON FUNCTION %I.%s FROM PUBLIC', active_schema, signature);
    END LOOP;
END
$default_tenant_move_posture$;

COMMENT ON TABLE homelab_default_tenant_moves IS
    'Append-only audit of moves out of the shared default tenant into usr:<sub> (platform-liod5u).';
COMMENT ON FUNCTION homelab_default_tenant_move(text, text[], text[], boolean, text, text, text, text) IS
    'Plan (counts only) or apply the move of real persons'' stack graphs from default to usr:<sub>, CAS on the plan digest (platform-liod5u).';
