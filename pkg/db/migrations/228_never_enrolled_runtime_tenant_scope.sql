-- Tenant scope on both sides of a never-enrolled refresh (platform-ihyi6p).
--
-- 208's three refresh triggers compare only COALESCE(NEW.tenant_id,
-- OLD.tenant_id) with the tenant scope of the transaction. On UPDATE that
-- COALESCE is always the new tenant, so the old one was never checked: a
-- session that named the new tenant as its scope passed the trigger, and
-- exactly that session - a superuser, the table owner, any BYPASSRLS role -
-- could change a server's, a job's or a lease row's tenant. An ordinary role
-- was held back only by row security, never by the trigger.
--
-- This migration applies 207's rule for stacks to the three functions: on
-- UPDATE the row's OLD tenant and its NEW tenant must both be the scope, so a
-- tenant change is refused with 42501 by the trigger itself, with no reliance
-- on row security, on the caller's role or on the row being visible. INSERT
-- and DELETE keep their exact check (for DELETE the COALESCE is the old
-- tenant).
--
-- Everything else stays exactly as 208 left it: the same three functions, the
-- same signatures, bodies, SECURITY DEFINER, search_path posture, ownership
-- and revoked PUBLIC, and the same triggers on the seven source tables. No
-- table, policy, grant or trigger is created, altered or dropped and no row is
-- read or written, so a batch that applies this prelocks no table.
--
-- Homelab's governed move of one person's graph (223,
-- homelab_default_tenant_move) is unaffected: it disables these triggers
-- inside its own apply transaction and re-enables them before commit.
--
-- Forward-only, not additive: the check only narrows what a write may do.

SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';
SELECT pg_catalog.set_config(
    'search_path',
    pg_catalog.quote_ident(pg_catalog.current_schema()) || ', pg_catalog, pg_temp',
    true
);

-- Lease-level sources. TG_ARGV[0] names how the written row names its lease:
-- 'id' (techstack_vm_leases), 'lease_id' (reservations, release facts,
-- execution authorities) or 'support_replacement' (source and destination).
CREATE OR REPLACE FUNCTION provider_control_refresh_never_enrolled_runtime_leases()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path FROM CURRENT
AS $$
DECLARE
    refresh_tenant_id text := COALESCE(NEW.tenant_id, OLD.tenant_id);
    scoped_tenant_id text := NULLIF(current_setting('app.tenant_id', true), '');
    key_mode text := TG_ARGV[0];
    affected_tenants text[] := ARRAY[]::text[];
    affected_leases text[] := ARRAY[]::text[];
    entry_index integer;
BEGIN
    IF refresh_tenant_id IS NULL OR BTRIM(refresh_tenant_id) = '' THEN
        RAISE EXCEPTION 'never-enrolled runtime refresh requires an exact tenant'
            USING ERRCODE = '55000';
    END IF;
    IF scoped_tenant_id IS DISTINCT FROM refresh_tenant_id
       OR (TG_OP = 'UPDATE' AND OLD.tenant_id IS DISTINCT FROM scoped_tenant_id) THEN
        RAISE EXCEPTION 'never-enrolled runtime refresh requires the exact tenant scope'
            USING ERRCODE = '42501';
    END IF;
    IF key_mode IS NULL OR key_mode NOT IN ('id', 'lease_id', 'support_replacement') THEN
        RAISE EXCEPTION 'never-enrolled runtime refresh requires a known lease key'
            USING ERRCODE = '55000';
    END IF;

    -- The same tenant key the stale-capacity directory trigger takes on every
    -- write of these five tables, so this adds no new lock or lock order.
    PERFORM pg_catalog.pg_advisory_xact_lock(
        pg_catalog.hashtextextended(
            'providercontrol.stale-capacity-recovery/v1:' || refresh_tenant_id,
            0
        )
    );

    -- plpgsql resolves a row field only when its statement runs, so each
    -- branch reads only the columns of the table its key mode names.
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        IF key_mode = 'id' THEN
            affected_tenants := affected_tenants || ARRAY[OLD.tenant_id];
            affected_leases := affected_leases || ARRAY[OLD.id];
        ELSIF key_mode = 'lease_id' THEN
            affected_tenants := affected_tenants || ARRAY[OLD.tenant_id];
            affected_leases := affected_leases || ARRAY[OLD.lease_id];
        ELSE
            affected_tenants := affected_tenants || ARRAY[OLD.tenant_id, OLD.tenant_id];
            affected_leases := affected_leases || ARRAY[OLD.source_lease_id, OLD.destination_lease_id];
        END IF;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        IF key_mode = 'id' THEN
            affected_tenants := affected_tenants || ARRAY[NEW.tenant_id];
            affected_leases := affected_leases || ARRAY[NEW.id];
        ELSIF key_mode = 'lease_id' THEN
            affected_tenants := affected_tenants || ARRAY[NEW.tenant_id];
            affected_leases := affected_leases || ARRAY[NEW.lease_id];
        ELSE
            affected_tenants := affected_tenants || ARRAY[NEW.tenant_id, NEW.tenant_id];
            affected_leases := affected_leases || ARRAY[NEW.source_lease_id, NEW.destination_lease_id];
        END IF;
    END IF;

    FOR entry_index IN 1 .. COALESCE(pg_catalog.array_length(affected_leases, 1), 0) LOOP
        PERFORM provider_control_rebuild_never_enrolled_runtime_lease(
            affected_tenants[entry_index],
            affected_leases[entry_index]
        );
    END LOOP;

    RETURN COALESCE(NEW, OLD);
END;
$$;

-- One evidence row per server whose own row excludes its lease from the
-- never-enrolled candidates (the two servers NOT EXISTS clauses of 206).
CREATE OR REPLACE FUNCTION provider_control_refresh_never_enrolled_runtime_server()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path FROM CURRENT
AS $$
DECLARE
    server_tenant_id text := COALESCE(NEW.tenant_id, OLD.tenant_id);
    scoped_tenant_id text := NULLIF(current_setting('app.tenant_id', true), '');
    old_excludes boolean := false;
    new_excludes boolean := false;
BEGIN
    IF server_tenant_id IS NULL OR BTRIM(server_tenant_id) = '' THEN
        RAISE EXCEPTION 'never-enrolled server evidence refresh requires an exact tenant'
            USING ERRCODE = '55000';
    END IF;
    IF scoped_tenant_id IS DISTINCT FROM server_tenant_id
       OR (TG_OP = 'UPDATE' AND OLD.tenant_id IS DISTINCT FROM scoped_tenant_id) THEN
        RAISE EXCEPTION 'never-enrolled server evidence refresh requires the exact tenant scope'
            USING ERRCODE = '42501';
    END IF;

    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        old_excludes := OLD.lease_id IS NOT NULL AND COALESCE(
            (
                OLD.desired_state = 'absent'
                AND (
                    OLD.lifecycle_state IN ('decommissioning', 'decommissioned')
                    OR OLD.decommissioned_at IS NOT NULL
                )
            )
            OR OLD.worker_id IS NOT NULL
            OR OLD.last_heartbeat_at IS NOT NULL
            OR OLD.lifecycle_state = 'active'
            OR OLD.connection_state IN ('connected', 'degraded'),
            false
        );
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        new_excludes := NEW.lease_id IS NOT NULL AND COALESCE(
            (
                NEW.desired_state = 'absent'
                AND (
                    NEW.lifecycle_state IN ('decommissioning', 'decommissioned')
                    OR NEW.decommissioned_at IS NOT NULL
                )
            )
            OR NEW.worker_id IS NOT NULL
            OR NEW.last_heartbeat_at IS NOT NULL
            OR NEW.lifecycle_state = 'active'
            OR NEW.connection_state IN ('connected', 'degraded'),
            false
        );
    END IF;

    -- A heartbeat or inventory update keeps the key and the evidence: the
    -- entry is already exact, so nothing is written (163).
    IF TG_OP = 'UPDATE' THEN
        IF OLD.tenant_id IS NOT DISTINCT FROM NEW.tenant_id
           AND OLD.id IS NOT DISTINCT FROM NEW.id
           AND OLD.lease_id IS NOT DISTINCT FROM NEW.lease_id
           AND old_excludes = new_excludes THEN
            RETURN NEW;
        END IF;
    END IF;

    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        DELETE FROM provider_never_enrolled_runtime_server_evidence AS evidence
        WHERE evidence.tenant_id = OLD.tenant_id
          AND evidence.server_id = OLD.id;
    END IF;
    IF new_excludes THEN
        INSERT INTO provider_never_enrolled_runtime_server_evidence (
            tenant_id,
            server_id,
            lease_id,
            refreshed_at
        ) VALUES (
            NEW.tenant_id,
            NEW.id,
            NEW.lease_id,
            clock_timestamp()
        )
        ON CONFLICT (tenant_id, server_id) DO UPDATE
        SET lease_id = EXCLUDED.lease_id,
            refreshed_at = EXCLUDED.refreshed_at;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$;

-- One row per job that keeps the reaper off its stack (206: pending,
-- running or waiting).
CREATE OR REPLACE FUNCTION provider_control_refresh_never_enrolled_runtime_job()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path FROM CURRENT
AS $$
DECLARE
    job_tenant_id text := COALESCE(NEW.tenant_id, OLD.tenant_id);
    scoped_tenant_id text := NULLIF(current_setting('app.tenant_id', true), '');
    old_active boolean := false;
    new_active boolean := false;
BEGIN
    IF job_tenant_id IS NULL OR BTRIM(job_tenant_id) = '' THEN
        RAISE EXCEPTION 'never-enrolled active job refresh requires an exact tenant'
            USING ERRCODE = '55000';
    END IF;
    IF scoped_tenant_id IS DISTINCT FROM job_tenant_id
       OR (TG_OP = 'UPDATE' AND OLD.tenant_id IS DISTINCT FROM scoped_tenant_id) THEN
        RAISE EXCEPTION 'never-enrolled active job refresh requires the exact tenant scope'
            USING ERRCODE = '42501';
    END IF;

    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        old_active := COALESCE(
            OLD.stack_id <> '' AND OLD.state IN ('pending', 'running', 'waiting'),
            false
        );
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        new_active := COALESCE(
            NEW.stack_id <> '' AND NEW.state IN ('pending', 'running', 'waiting'),
            false
        );
    END IF;

    -- Progress, step, log and result updates keep the entry exact.
    IF TG_OP = 'UPDATE' THEN
        IF OLD.tenant_id IS NOT DISTINCT FROM NEW.tenant_id
           AND OLD.id IS NOT DISTINCT FROM NEW.id
           AND OLD.stack_id IS NOT DISTINCT FROM NEW.stack_id
           AND old_active = new_active THEN
            RETURN NEW;
        END IF;
    END IF;

    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        DELETE FROM provider_never_enrolled_runtime_active_jobs AS active_job
        WHERE active_job.tenant_id = OLD.tenant_id
          AND active_job.job_id = OLD.id;
    END IF;
    IF new_active THEN
        INSERT INTO provider_never_enrolled_runtime_active_jobs (
            tenant_id,
            job_id,
            stack_id,
            refreshed_at
        ) VALUES (
            NEW.tenant_id,
            NEW.id,
            NEW.stack_id,
            clock_timestamp()
        )
        ON CONFLICT (tenant_id, job_id) DO UPDATE
        SET stack_id = EXCLUDED.stack_id,
            refreshed_at = EXCLUDED.refreshed_at;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$;

-- The posture 208 gave these functions: the migration owner, a pinned
-- search_path and no EXECUTE for PUBLIC.
DO $never_enrolled_runtime_tenant_scope_posture$
DECLARE
    active_schema text := pg_catalog.current_schema();
    signature text;
BEGIN
    FOREACH signature IN ARRAY ARRAY[
        'provider_control_refresh_never_enrolled_runtime_leases()',
        'provider_control_refresh_never_enrolled_runtime_server()',
        'provider_control_refresh_never_enrolled_runtime_job()'
    ] LOOP
        EXECUTE pg_catalog.format('ALTER FUNCTION %I.%s OWNER TO %I', active_schema, signature, current_user);
        EXECUTE pg_catalog.format('ALTER FUNCTION %I.%s SET search_path TO pg_catalog, %I, pg_temp', active_schema, signature, active_schema);
        EXECUTE pg_catalog.format('REVOKE ALL ON FUNCTION %I.%s FROM PUBLIC', active_schema, signature);
    END LOOP;
END
$never_enrolled_runtime_tenant_scope_posture$;

COMMENT ON FUNCTION provider_control_refresh_never_enrolled_runtime_leases() IS
    'Rebuilds the never-enrolled directory entries of one written lease row, under its exact FORCE-RLS tenant scope, refusing any tenant change.';
COMMENT ON FUNCTION provider_control_refresh_never_enrolled_runtime_server() IS
    'Refreshes the enrollment or decommission evidence of one written server row under its exact FORCE-RLS tenant scope, refusing any tenant change.';
COMMENT ON FUNCTION provider_control_refresh_never_enrolled_runtime_job() IS
    'Refreshes the active-job entry of one written job row under its exact FORCE-RLS tenant scope, refusing any tenant change.';
