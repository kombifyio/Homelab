-- Provider rows of an erased subject: removed once absence is proven.
--
-- An account erasure could never finish while the person still had a
-- decommissioned server or an archived lease. Append-only provider custody
-- (lease journal, execution authority, operation ledger, slots, capacity)
-- references those rows with ON DELETE RESTRICT and refuses every DELETE, and
-- migration 242 therefore reports them as blocked.
--
-- homelab_datasubject_provider_erase deletes exactly that graph for one
-- subject in the current tenant, inside the caller's transaction:
--   * Every lease must be archived and every provider resource generation it
--     ever had must carry a terminal fact the provider ledger wrote (capacity
--     release, resource-free terminalization, absent decommission receipt,
--     never-dispatched retirement), or the lease must be a pre-ledger one
--     whose custody was resolved. Otherwise it deletes nothing and returns
--     blocked:<cause>.
--     A provider operation that is still open blocks as well.
--   * A row of another member that hangs on the graph blocks the erasure. It
--     is never deleted or changed. A stack or worker without an owner counts
--     as the subject's own only when the tenant knows nobody else.
--   * Capacity evidence (reservations, slots, release and retirement facts,
--     provider absence observations) is retained. It cannot stay in place,
--     because it references the deleted lease and stack, so it is copied
--     unchanged to techstack_archive.erased_provider_evidence first.
--
-- The routine belongs to the migration owner, who owns the tables, like every
-- other bounded routine. This migration grants nobody EXECUTE: the release that
-- knows the routine grants it when it prepares the runtime login, because a
-- running release refuses to start with a login that can do more than it knows.
-- The login gets no table privilege. homelab_datasubject_definer gets nothing: it still holds no
-- DELETE on provider rows. The append-only triggers keep refusing every
-- DELETE, with one exception: the table owner while this routine has named the
-- row's tenant in homelab.datasubject_provider_erase. That setting alone
-- admits nobody, because the runtime login is not the table owner.
--
-- No table is locked for DDL. CREATE OR REPLACE FUNCTION takes no table lock
-- and the only new table is empty.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

-- The schema exists since migration 193.
CREATE TABLE techstack_archive.erased_provider_evidence (
    tenant_id text NOT NULL,
    subject_id text NOT NULL,
    source_table text NOT NULL,
    row_digest text NOT NULL,
    row_json jsonb NOT NULL,
    archived_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, subject_id, source_table, row_digest)
);

COMMENT ON TABLE techstack_archive.erased_provider_evidence IS
    'Retained provider capacity evidence of erased subjects, one unchanged row copy each. archived_at starts the evidence retention. Written only by homelab_datasubject_provider_erase; no application login can read it.';

-- The append-only guards of the deleted graph. Each body is the current one
-- with the erasure exception in front of its refusal.
CREATE OR REPLACE FUNCTION public.techstack_vm_lease_operation_journal_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'VM lease operation journal rows are append-only and cannot be %',
        CASE TG_OP WHEN 'UPDATE' THEN 'updated' ELSE 'deleted' END
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_execution_reject_delete()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'provider execution ledger rows are append-only and cannot be deleted'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_execution_claim_reject_delete()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'provider execution claims are retained and cannot be deleted'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.runtime_lease_execution_authority_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'runtime lease execution authority cannot be %',
        CASE TG_OP WHEN 'UPDATE' THEN 'changed' ELSE 'deleted' END
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.server_provider_resource_binding_guard()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_catalog, pg_temp
AS $$
DECLARE
    operation_lease_id text;
    operation_server_id text;
    operation_server_generation bigint;
    operation_resource_generation_id uuid;
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'server provider resource bindings are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT
        operation.lease_id,
        operation.command_json #>> '{command,runtime_server_id}',
        NULLIF(operation.command_json->>'runtime_server_generation', '')::bigint,
        (operation.command_json #>> '{command,resource_generation_id}')::uuid
    INTO
        operation_lease_id,
        operation_server_id,
        operation_server_generation,
        operation_resource_generation_id
    FROM provider_operations AS operation
    WHERE operation.tenant_id = NEW.tenant_id
      AND operation.operation_id = NEW.operation_id;

    IF operation_lease_id IS DISTINCT FROM NEW.lease_id
       OR operation_server_id IS DISTINCT FROM NEW.server_id
       OR operation_server_generation IS DISTINCT FROM NEW.server_generation
       OR operation_resource_generation_id IS DISTINCT FROM NEW.resource_generation_id THEN
        RAISE EXCEPTION 'provider resource binding does not match its immutable operation generation'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.runtime_lease_idempotency_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'runtime lease idempotency records are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_provision_dispatch_guard_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_catalog, pg_temp
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'provider provision dispatch guards are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_provision_resolution_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = "$user", public
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'provider provision discovery and resolution rows are append-only'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.managed_runtime_capacity_reservation_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'managed runtime capacity reservations are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_resource_free_terminalization_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_catalog, pg_temp
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'resource-free provider terminalization facts are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.managed_runtime_capacity_release_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_catalog, pg_temp
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'managed runtime capacity release facts are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.managed_runtime_capacity_quarantine_retirement_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'managed runtime capacity quarantine retirements are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE OR REPLACE FUNCTION public.reject_managed_runtime_slot_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'managed runtime slot identity is immutable';
END;
$$;

CREATE OR REPLACE FUNCTION public.enforce_managed_runtime_generation_transition()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'managed runtime generation custody is immutable';
    END IF;
    IF OLD.tenant_id <> NEW.tenant_id
       OR OLD.slot_id <> NEW.slot_id
       OR OLD.provider_id <> NEW.provider_id
       OR OLD.lease_id <> NEW.lease_id
       OR OLD.runtime_server_id <> NEW.runtime_server_id
       OR OLD.resource_generation_id <> NEW.resource_generation_id
       OR OLD.generation_ordinal <> NEW.generation_ordinal
       OR OLD.provision_operation_id <> NEW.provision_operation_id
       OR OLD.intent_digest <> NEW.intent_digest
       OR OLD.created_at <> NEW.created_at THEN
        RAISE EXCEPTION 'managed runtime generation identity is immutable';
    END IF;
    IF OLD.state <> 'active' OR NEW.state <> 'quarantined' THEN
        RAISE EXCEPTION 'managed runtime generation permits only active to quarantined';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.provider_absence_observation_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND NULLIF(pg_catalog.current_setting('homelab.datasubject_provider_erase', true), '') = OLD.tenant_id
       AND current_user = (SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND to_jsonb(NEW) IS NOT DISTINCT FROM to_jsonb(OLD) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'provider absence observations are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION public.homelab_datasubject_provider_erase(p_tenant text, p_subject text, p_apply boolean)
RETURNS TABLE(table_name text, row_count bigint, outcome text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $erase$
DECLARE
    scoped text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    leases text[];
    server_ids text[];
    slots text[];
    operations text[];
    locked_operations text[];
    sole boolean;
    foreign_stacks text[];
    foreign_workers text[];
    n bigint;
    n2 bigint;
    blocked boolean := false;
    step text[];
    -- Deleted in this order: every table comes before the ones it references.
    -- $1 tenant, $2 leases, $3 servers, $4 slots, $5 operations, $6 subject.
    -- The predicates are fixed text of this routine, never input.
    graph text[] := ARRAY[
        ['provider_incident_advisory_attempts', 'incident_key IN (SELECT i.incident_key FROM public.provider_incidents i WHERE i.tenant_id = $1 AND i.lease_id = ANY($2))'],
        ['provider_incidents', 'lease_id = ANY($2)'],
        ['provider_provision_resolution_decisions', 'operation_id = ANY($5)'],
        ['provider_provision_discovery_observations', 'operation_id = ANY($5)'],
        ['provider_provision_wait_recovery', 'operation_id = ANY($5)'],
        ['provider_operation_resource_free_terminalizations', 'lease_id = ANY($2)'],
        ['provider_absence_observations', 'operation_id = ANY($5)'],
        ['provider_operation_evidence', 'operation_id = ANY($5)'],
        ['provider_operation_execution_claims', 'operation_id = ANY($5)'],
        ['provider_async_requests', 'operation_id = ANY($5)'],
        ['server_provider_resource_bindings', 'lease_id = ANY($2)'],
        ['provider_provision_dispatch_guards', 'lease_id = ANY($2)'],
        ['substrate_guest_leases', 'lease_id = ANY($2)'],
        ['managed_runtime_support_replacements', 'owner_subject_id = $6'],
        ['managed_runtime_capacity_release_facts', 'lease_id = ANY($2)'],
        ['managed_runtime_capacity_quarantine_retirements', 'lease_id = ANY($2)'],
        ['managed_runtime_capacity_reservations', 'lease_id = ANY($2)'],
        ['managed_runtime_server_slot_generations', 'slot_id = ANY($4)'],
        ['managed_runtime_server_slots', 'slot_id = ANY($4)'],
        ['runtime_lease_idempotency_records', 'lease_id = ANY($2)'],
        ['provider_operation_resources', 'operation_id = ANY($5)'],
        ['provider_operation_receipts', 'operation_id = ANY($5)'],
        ['provider_operations', 'lease_id = ANY($2)'],
        ['provider_desired_spec_revisions', 'lease_id = ANY($2)'],
        ['runtime_lease_execution_authorities', 'lease_id = ANY($2)'],
        ['techstack_vm_lease_operation_journal', 'lease_id = ANY($2)'],
        -- The lease is optional here; the binding also holds its stack back.
        ['home_assistant_owner_bindings', '(lease_id = ANY($2) OR stack_id IN (SELECT k.id FROM public.stacks k WHERE k.tenant_id = $1 AND k.owner_subject_id = $6))'],
        ['stack_routing_desired', 'server_id = ANY($3)'],
        ['services', 'server_id = ANY($3)'],
        -- Holds back the claim and reservation rows a server delete cascades to.
        ['server_port_reservation_claims', 'server_id = ANY($3)'],
        ['substrate_bindings', 'server_id = ANY($3)'],
        ['stack_applied_states', 'server_id = ANY($3)'],
        ['security_update_policies', 'server_id = ANY($3)'],
        ['monitoring_alert_states', 'server_id = ANY($3)'],
        ['guard_posture_repairs', 'server_id = ANY($3)'],
        ['guard_drive_health', 'server_id = ANY($3)'],
        ['app_update_policy_claims', 'server_id = ANY($3)'],
        ['techstack_maintenance_enumeration', 'server_id = ANY($3)']
    ];
    -- Copied to the archive before the graph goes.
    retained text[] := ARRAY[
        'managed_runtime_capacity_reservations', 'managed_runtime_server_slots',
        'managed_runtime_capacity_release_facts', 'managed_runtime_capacity_quarantine_retirements',
        'provider_absence_observations'
    ];
    -- Projections the lease and server triggers maintain; what is left of the
    -- deleted rows goes last.
    projections text[] := ARRAY[
        ['provider_managed_lease_renewal_directory', 'lease_id = ANY($2)'],
        ['provider_never_enrolled_runtime_leases', 'lease_id = ANY($2)'],
        ['provider_never_enrolled_runtime_server_evidence', 'server_id = ANY($3)']
    ];
BEGIN
    PERFORM pg_catalog.set_config('lock_timeout', '2s', true);
    IF scoped IS NULL OR p_tenant IS DISTINCT FROM scoped
        OR p_subject IS NULL OR pg_catalog.btrim(p_subject) = ''
        OR p_subject IS DISTINCT FROM pg_catalog.btrim(p_subject) THEN
        RAISE EXCEPTION 'datasubject provider erase requires exact tenant scope' USING ERRCODE = '42501';
    END IF;

    IF p_apply THEN
        -- The locks keep a concurrent teardown or re-admission of these rows
        -- out until the erasure commits. Provider control locks an operation
        -- before its lease and server and before the owner's capacity, so the
        -- order here is the same. A support replacement locks its own row
        -- before any of them.
        PERFORM 1 FROM public.managed_runtime_support_replacements
          WHERE tenant_id = scoped AND owner_subject_id = p_subject
          ORDER BY replacement_id FOR UPDATE;
        SELECT COALESCE(pg_catalog.array_agg(o.operation_id), '{}') INTO locked_operations FROM (
            SELECT operation_id FROM public.provider_operations
             WHERE tenant_id = scoped AND lease_id IN (
                 SELECT id FROM public.techstack_vm_leases
                  WHERE tenant_id = scoped AND (owner_subject_id = p_subject OR subject_id = p_subject))
             ORDER BY operation_id FOR UPDATE) o;
        PERFORM 1 FROM public.techstack_vm_leases
          WHERE tenant_id = scoped AND (owner_subject_id = p_subject OR subject_id = p_subject)
          ORDER BY id FOR UPDATE;
        PERFORM 1 FROM public.servers
          WHERE tenant_id = scoped AND owner_subject_id = p_subject ORDER BY id FOR UPDATE;
        -- Every managed admission of this owner takes this lock first
        -- (providercontrol.capacity).
        PERFORM pg_catalog.pg_advisory_xact_lock(
            pg_catalog.hashtext(scoped), pg_catalog.hashtext('providercontrol.capacity:owner_subject:' || p_subject));
        -- Read after the last lock: each statement sees what was committed
        -- while it waited.
        SELECT COALESCE(pg_catalog.array_agg(id), '{}') INTO leases FROM public.techstack_vm_leases
          WHERE tenant_id = scoped AND (owner_subject_id = p_subject OR subject_id = p_subject);
        SELECT COALESCE(pg_catalog.array_agg(id), '{}') INTO server_ids FROM public.servers
          WHERE tenant_id = scoped AND owner_subject_id = p_subject;
        SELECT COALESCE(pg_catalog.array_agg(s.slot_id), '{}') INTO slots FROM public.managed_runtime_server_slots s
          WHERE s.tenant_id = scoped AND (s.owner_subject_id = p_subject OR EXISTS (
              SELECT 1 FROM public.managed_runtime_server_slot_generations g
              WHERE g.tenant_id = scoped AND g.slot_id = s.slot_id
                AND (g.lease_id = ANY(leases) OR g.runtime_server_id = ANY(server_ids))));
        SELECT COALESCE(pg_catalog.array_agg(operation_id), '{}') INTO operations FROM public.provider_operations
          WHERE tenant_id = scoped AND lease_id = ANY(leases);

        -- An open operation may still change the provider or write its receipt.
        -- One that arrived before the lease was locked is not held here and
        -- counts too. A provision that never got a resource stays pending for
        -- good; the terminalization of its exact head closes it.
        SELECT pg_catalog.count(*) INTO n FROM public.provider_operations o
         WHERE o.tenant_id = scoped AND o.operation_id = ANY(operations)
           AND (o.operation_id <> ALL(locked_operations)
                OR (o.status = 'pending' AND NOT EXISTS (
                    SELECT 1 FROM public.provider_operation_resource_free_terminalizations f
                    WHERE f.tenant_id = scoped AND f.operation_id = o.operation_id AND o.operation = 'provision'
                      AND f.head_sequence = o.head_sequence AND f.head_receipt_digest = o.head_receipt_digest)));
        IF n > 0 THEN
            blocked := true;
            table_name := 'provider_operations'; row_count := n; outcome := 'blocked:operation_in_flight'; RETURN NEXT;
        END IF;

        -- A lease is terminal when it is archived and every provider resource
        -- generation it ever had is proven absent. Without any generation
        -- trace only provider control's own binding proves that nothing was
        -- dispatched. A pre-ledger lease has no such ledger: its retirement
        -- (migration 055, never dispatched) or its owner's custody resolution
        -- is the proof. What is unknown counts as not proven.
        SELECT pg_catalog.count(*) FILTER (WHERE proof.archived IS NOT TRUE),
               pg_catalog.count(*) FILTER (WHERE proof.archived IS TRUE AND proof.absent IS NOT TRUE)
          INTO n, n2
          FROM public.techstack_vm_leases l
          CROSS JOIN LATERAL (
              SELECT EXISTS (
                  SELECT 1 FROM public.managed_runtime_capacity_quarantine_retirements q
                  WHERE q.tenant_id = scoped AND q.lease_id = l.id AND q.resource_generation_id = l.resource_generation_id
              ) AS retired,
              EXISTS (
                  SELECT 1 FROM public.runtime_lease_execution_authorities a
                  WHERE a.tenant_id = scoped AND a.lease_id = l.id
                    AND a.execution_authority IN ('homelab_provider_control', 'techstack_provider_control')
              ) AS native
          ) custody
          CROSS JOIN LATERAL (
              SELECT pg_catalog.count(*) FILTER (WHERE NOT (
                         EXISTS (SELECT 1 FROM public.managed_runtime_capacity_release_facts f
                                 WHERE f.tenant_id = scoped AND f.lease_id = l.id AND f.resource_generation_id::text = trace.generation)
                         OR EXISTS (SELECT 1 FROM public.provider_operation_resource_free_terminalizations f
                                 WHERE f.tenant_id = scoped AND f.lease_id = l.id AND f.resource_generation_id::text = trace.generation)
                         OR EXISTS (SELECT 1 FROM public.managed_runtime_capacity_quarantine_retirements f
                                 WHERE f.tenant_id = scoped AND f.lease_id = l.id AND f.resource_generation_id::text = trace.generation)
                         OR EXISTS (SELECT 1 FROM public.provider_operations o
                                 WHERE o.tenant_id = scoped AND o.lease_id = l.id AND o.operation = 'decommission'
                                   AND o.status = 'succeeded' AND o.phase = 'absent'
                                   AND o.command_json #>> '{command,resource_generation_id}' = trace.generation)
                     )) AS unproven
              FROM (
                  SELECT r.resource_generation_id::text AS generation FROM public.managed_runtime_capacity_reservations r
                   WHERE r.tenant_id = scoped AND r.lease_id = l.id
                  UNION SELECT g.resource_generation_id::text FROM public.managed_runtime_server_slot_generations g
                   WHERE g.tenant_id = scoped AND g.lease_id = l.id
                  UNION SELECT b.resource_generation_id::text FROM public.server_provider_resource_bindings b
                   WHERE b.tenant_id = scoped AND b.lease_id = l.id
                  UNION SELECT s.resource_generation_id::text FROM public.substrate_guest_leases s
                   WHERE s.tenant_id = scoped AND s.lease_id = l.id
                  UNION SELECT o.command_json #>> '{command,resource_generation_id}' FROM public.provider_operations o
                   WHERE o.tenant_id = scoped AND o.lease_id = l.id AND o.operation <> 'plan'
              ) trace
          ) generations
          CROSS JOIN LATERAL (
              SELECT COALESCE(l.desired_state = 'absent' OR custody.retired, false) AS archived,
                     COALESCE(CASE
                         WHEN custody.native OR custody.retired THEN generations.unproven = 0
                         ELSE l.lease_json #>> '{metadata,custody_resolution_status}' = 'resolved'
                             AND NOT EXISTS (SELECT 1 FROM public.provider_operations o
                                             WHERE o.tenant_id = scoped AND o.lease_id = l.id)
                     END, false) AS absent
          ) proof
         WHERE l.tenant_id = scoped AND l.id = ANY(leases);
        IF n > 0 THEN
            blocked := true;
            table_name := 'techstack_vm_leases'; row_count := n; outcome := 'blocked:live_resource'; RETURN NEXT;
        END IF;
        IF n2 > 0 THEN
            blocked := true;
            table_name := 'techstack_vm_leases'; row_count := n2; outcome := 'blocked:absence_unproven'; RETURN NEXT;
        END IF;

        -- A server is terminal when it is decommissioned or was never
        -- provisioned. A provider handle on a server that is not
        -- decommissioned is unproven, also when its lease is terminal.
        SELECT pg_catalog.count(*) INTO n FROM public.servers s
         WHERE s.tenant_id = scoped AND s.id = ANY(server_ids)
           AND s.lifecycle_state IS DISTINCT FROM 'decommissioned'
           AND (s.provider_ref IS NOT NULL
                OR (s.lifecycle_state NOT IN ('planned', 'failed')
                    AND NOT (s.worker_id IS NULL AND EXISTS (
                        SELECT 1 FROM public.managed_runtime_capacity_quarantine_retirements q
                        JOIN public.techstack_vm_leases l
                          ON l.tenant_id = q.tenant_id AND l.id = q.lease_id AND l.resource_generation_id = q.resource_generation_id
                        WHERE q.tenant_id = scoped AND q.lease_id = s.lease_id))));
        IF n > 0 THEN
            blocked := true;
            table_name := 'servers'; row_count := n; outcome := 'blocked:live_resource'; RETURN NEXT;
        END IF;

        SELECT pg_catalog.count(*) INTO n FROM public.provider_operation_execution_claims c
         WHERE c.tenant_id = scoped AND c.operation_id = ANY(operations)
           AND c.state = 'active' AND c.lease_expires_at > pg_catalog.clock_timestamp();
        IF n > 0 THEN
            blocked := true;
            table_name := 'provider_operation_execution_claims'; row_count := n; outcome := 'blocked:operation_in_flight'; RETURN NEXT;
        END IF;

        SELECT pg_catalog.count(*) INTO n FROM public.managed_runtime_support_replacements r
         WHERE r.tenant_id = scoped AND r.owner_subject_id = p_subject
           AND r.phase NOT IN ('authorized', 'accepted', 'completed', 'rolled_back', 'cancelled');
        IF n > 0 THEN
            blocked := true;
            table_name := 'managed_runtime_support_replacements'; row_count := n; outcome := 'blocked:replacement_active'; RETURN NEXT;
        END IF;

        -- Nothing of another member may hang on the graph, in either direction.
        -- Stacks and workers may lack an owner. Then they are the subject's
        -- when the tenant's directory names nobody else, apart from the
        -- subject's own account id; with other people around nobody can say
        -- whose they are, and they count as foreign.
        sole := NOT EXISTS (
            SELECT 1 FROM public.techstack_subject_directory d
             WHERE d.tenant_id = scoped AND d.owner_subject_id IS DISTINCT FROM p_subject
               AND NOT EXISTS (SELECT 1 FROM public.techstack_memberships m
                               WHERE m.tenant_id = scoped AND m.subject_id = p_subject AND m.user_id = d.owner_subject_id));
        SELECT COALESCE(pg_catalog.array_agg(k.id), '{}') INTO foreign_stacks FROM public.stacks k
         WHERE k.tenant_id = scoped AND k.owner_subject_id IS DISTINCT FROM p_subject
           AND NOT (sole AND NULLIF(pg_catalog.btrim(k.owner_subject_id), '') IS NULL);
        SELECT COALESCE(pg_catalog.array_agg(w.id), '{}') INTO foreign_workers FROM public.workers w
         WHERE w.tenant_id = scoped AND w.owner_subject_id IS DISTINCT FROM p_subject
           AND NOT (NULLIF(pg_catalog.btrim(w.owner_subject_id), '') IS NULL
                    AND (sole OR EXISTS (SELECT 1 FROM public.servers s
                                         WHERE s.tenant_id = scoped AND s.id = ANY(server_ids) AND s.worker_id = w.id)));
        SELECT pg_catalog.count(*) INTO n FROM (
            SELECT 1 FROM public.techstack_vm_leases l
             WHERE l.tenant_id = scoped AND l.id = ANY(leases)
               AND (COALESCE(l.owner_subject_id, p_subject) <> p_subject OR COALESCE(l.subject_id, p_subject) <> p_subject
                    OR (l.server_id IS NOT NULL AND l.server_id <> ALL(server_ids)))
            UNION ALL SELECT 1 FROM public.techstack_vm_leases l
             WHERE l.tenant_id = scoped AND l.server_id = ANY(server_ids) AND l.id <> ALL(leases)
            UNION ALL SELECT 1 FROM public.servers s
             WHERE s.tenant_id = scoped AND ((s.id = ANY(server_ids) AND s.lease_id IS NOT NULL AND s.lease_id <> ALL(leases))
                                             OR (s.lease_id = ANY(leases) AND s.id <> ALL(server_ids)))
            UNION ALL SELECT 1 FROM public.managed_runtime_capacity_reservations r
             WHERE r.tenant_id = scoped AND r.lease_id = ANY(leases) AND r.owner_subject_id IS DISTINCT FROM p_subject
            UNION ALL SELECT 1 FROM public.managed_runtime_server_slots s
             WHERE s.tenant_id = scoped AND s.slot_id = ANY(slots)
               AND (s.owner_subject_id IS DISTINCT FROM p_subject OR s.stack_id = ANY(foreign_stacks))
            UNION ALL SELECT 1 FROM public.managed_runtime_server_slot_generations g
             WHERE g.tenant_id = scoped AND g.slot_id = ANY(slots)
               AND (g.lease_id <> ALL(leases) OR g.runtime_server_id <> ALL(server_ids))
            -- A replacement names both runtimes by plain ids. Ids of rows that
            -- no longer exist belong to nobody.
            UNION ALL SELECT 1 FROM public.managed_runtime_support_replacements r
             WHERE r.tenant_id = scoped AND r.owner_subject_id IS DISTINCT FROM p_subject
               AND (r.source_lease_id = ANY(leases) OR r.destination_lease_id = ANY(leases)
                    OR r.source_server_id = ANY(server_ids) OR r.destination_server_id = ANY(server_ids)
                    OR r.runtime_slot_id = ANY(slots))
            UNION ALL SELECT 1 FROM public.managed_runtime_support_replacements r
             WHERE r.tenant_id = scoped AND r.owner_subject_id = p_subject
               AND (r.stack_id = ANY(foreign_stacks)
                    OR EXISTS (SELECT 1 FROM public.techstack_vm_leases l WHERE l.tenant_id = scoped
                               AND l.id IN (r.source_lease_id, r.destination_lease_id) AND l.id <> ALL(leases))
                    OR EXISTS (SELECT 1 FROM public.servers s WHERE s.tenant_id = scoped
                               AND s.id IN (r.source_server_id, r.destination_server_id) AND s.id <> ALL(server_ids))
                    OR EXISTS (SELECT 1 FROM public.managed_runtime_server_slots s WHERE s.tenant_id = scoped
                               AND s.slot_id = r.runtime_slot_id AND s.slot_id <> ALL(slots)))
            UNION ALL SELECT 1 FROM public.managed_runtime_capacity_release_facts f
             WHERE f.tenant_id = scoped AND f.server_id = ANY(server_ids) AND f.lease_id <> ALL(leases)
            UNION ALL SELECT 1 FROM public.server_provider_resource_bindings b
             WHERE b.tenant_id = scoped AND b.server_id = ANY(server_ids) AND b.lease_id <> ALL(leases)
            UNION ALL SELECT 1 FROM public.provider_operation_resource_free_terminalizations f
             WHERE f.tenant_id = scoped AND f.server_id = ANY(server_ids) AND f.lease_id <> ALL(leases)
            UNION ALL SELECT 1 FROM public.substrate_guest_leases g
             WHERE g.tenant_id = scoped AND (g.server_id = ANY(server_ids) OR g.substrate_server_id = ANY(server_ids))
               AND g.lease_id <> ALL(leases)
            UNION ALL SELECT 1 FROM public.substrate_bindings b
             WHERE b.tenant_id = scoped AND b.server_id = ANY(server_ids) AND b.worker_id = ANY(foreign_workers)
            UNION ALL SELECT 1 FROM public.ril_action_cards c
             WHERE c.tenant_id = scoped AND c.server_id = ANY(server_ids) AND c.owner_subject_id IS DISTINCT FROM p_subject
            UNION ALL SELECT 1 FROM public.stack_routing_desired d
             WHERE d.tenant_id = scoped AND d.server_id = ANY(server_ids) AND d.owner_subject_id IS DISTINCT FROM p_subject
            UNION ALL SELECT 1 FROM public.services v
             WHERE v.tenant_id = scoped AND v.server_id = ANY(server_ids) AND v.stack_id = ANY(foreign_stacks)
            UNION ALL SELECT 1 FROM public.stack_applied_states a
             WHERE a.tenant_id = scoped AND a.server_id = ANY(server_ids) AND a.stack_id = ANY(foreign_stacks)
            UNION ALL SELECT 1 FROM public.server_port_claim_generations c
             WHERE c.tenant_id = scoped AND c.server_id = ANY(server_ids) AND c.stack_id = ANY(foreign_stacks)
            UNION ALL SELECT 1 FROM public.home_assistant_owner_bindings b
             WHERE b.tenant_id = scoped AND b.lease_id = ANY(leases) AND b.stack_id = ANY(foreign_stacks)
            UNION ALL SELECT 1 FROM public.home_assistant_owner_bindings b
              JOIN public.stacks k ON k.tenant_id = b.tenant_id AND k.id = b.stack_id AND k.owner_subject_id = p_subject
              JOIN public.techstack_vm_leases l ON l.tenant_id = b.tenant_id AND l.id = b.lease_id
             WHERE b.tenant_id = scoped AND l.id <> ALL(leases)
        ) foreign_rows;
        IF n > 0 THEN
            blocked := true;
            table_name := 'servers'; row_count := n; outcome := 'blocked:foreign_reference'; RETURN NEXT;
        END IF;
        IF blocked THEN
            RETURN;
        END IF;

        PERFORM pg_catalog.set_config('homelab.datasubject_provider_erase', scoped, true);
        FOREACH step SLICE 1 IN ARRAY graph LOOP
            IF step[1] = ANY(retained) THEN
                EXECUTE format(
                    'INSERT INTO techstack_archive.erased_provider_evidence (tenant_id, subject_id, source_table, row_digest, row_json) '
                    || 'SELECT $1, $6, %L, pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.to_jsonb(t.*)::text, ''UTF8'')), ''hex''), pg_catalog.to_jsonb(t.*) '
                    || 'FROM public.%I t WHERE t.tenant_id = $1 AND %s ON CONFLICT DO NOTHING',
                    step[1], step[1], step[2]) USING scoped, leases, server_ids, slots, operations, p_subject;
            END IF;
            EXECUTE format('DELETE FROM public.%I WHERE tenant_id = $1 AND %s', step[1], step[2])
                USING scoped, leases, server_ids, slots, operations, p_subject;
            GET DIAGNOSTICS n = ROW_COUNT;
            -- A retained table's rows moved; only the archive count reports them.
            IF n > 0 AND step[1] <> ALL(retained) THEN
                table_name := step[1]; row_count := n; outcome := 'deleted'; RETURN NEXT;
            END IF;
        END LOOP;
        -- Server and lease reference each other with RESTRICT, which is never
        -- deferred. One statement removes both before either check runs.
        WITH gone_leases AS (
            DELETE FROM public.techstack_vm_leases WHERE tenant_id = scoped AND id = ANY(leases) RETURNING 1
        ), gone_servers AS (
            DELETE FROM public.servers WHERE tenant_id = scoped AND id = ANY(server_ids) RETURNING 1
        )
        SELECT (SELECT pg_catalog.count(*) FROM gone_leases), (SELECT pg_catalog.count(*) FROM gone_servers) INTO n, n2;
        IF n > 0 THEN
            table_name := 'techstack_vm_leases'; row_count := n; outcome := 'deleted'; RETURN NEXT;
        END IF;
        IF n2 > 0 THEN
            table_name := 'servers'; row_count := n2; outcome := 'deleted'; RETURN NEXT;
        END IF;
        FOREACH step SLICE 1 IN ARRAY projections LOOP
            EXECUTE format('DELETE FROM public.%I WHERE tenant_id = $1 AND %s', step[1], step[2])
                USING scoped, leases, server_ids;
        END LOOP;
        PERFORM pg_catalog.set_config('homelab.datasubject_provider_erase', '', true);
    END IF;

    RETURN QUERY
        SELECT e.source_table, pg_catalog.count(*), 'retained'::text
        FROM techstack_archive.erased_provider_evidence e
        WHERE e.tenant_id = scoped AND e.subject_id = p_subject
        GROUP BY e.source_table;
    IF p_apply THEN
        RETURN;
    END IF;
    -- Before the erasure the caller already counts the evidence tables that
    -- name an owner. These three do not, so they are counted through the lease.
    RETURN QUERY
        SELECT found.source, pg_catalog.count(*), 'retained'::text
        FROM public.techstack_vm_leases l
        CROSS JOIN LATERAL (
            SELECT 'managed_runtime_capacity_release_facts'::text AS source
              FROM public.managed_runtime_capacity_release_facts f WHERE f.tenant_id = scoped AND f.lease_id = l.id
            UNION ALL SELECT 'managed_runtime_capacity_quarantine_retirements'
              FROM public.managed_runtime_capacity_quarantine_retirements q WHERE q.tenant_id = scoped AND q.lease_id = l.id
            UNION ALL SELECT 'provider_absence_observations'
              FROM public.provider_absence_observations a
              JOIN public.provider_operations o ON o.tenant_id = a.tenant_id AND o.operation_id = a.operation_id
             WHERE a.tenant_id = scoped AND o.lease_id = l.id
        ) found
        WHERE l.tenant_id = scoped AND (l.owner_subject_id = p_subject OR l.subject_id = p_subject)
        GROUP BY found.source;
END $erase$;

REVOKE ALL ON FUNCTION public.homelab_datasubject_provider_erase(text, text, boolean) FROM PUBLIC;

-- The runtime login gets EXECUTE from its preparation by the release that knows
-- the routine (InstallApplicationCapabilities), not here.
DO $provider_erase_executors$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_proc f
        CROSS JOIN LATERAL pg_catalog.aclexplode(COALESCE(f.proacl, pg_catalog.acldefault('f', f.proowner))) acl
        WHERE f.oid = 'public.homelab_datasubject_provider_erase(text,text,boolean)'::regprocedure
          AND acl.grantee <> f.proowner
    ) THEN
        RAISE EXCEPTION 'datasubject provider erase is executable by another role' USING ERRCODE = '42501';
    END IF;
END $provider_erase_executors$;
