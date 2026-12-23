-- 254_backup_store_node.sql
--
-- A remote backup store and schedule per server of a stack (platform-zfxjx0.7,
-- B1): both servers of a Modern Homelab get their own copy, own bucket and own
-- access token, so neither server can read the other's copies. node_ref is the
-- server's node in its kit (home-main, cloud-edge); '' is the one server of
-- every stack that exists today (Basement Kit, Cloud Kit), and every present
-- row keeps it.
--
-- The new unique keys (tenant, stack, node_ref) sit beside the old primary
-- keys, which stay, and every source row keeps working for the running
-- release (its inserts take the default and its ON CONFLICT still matches the
-- old key). Code already writes and reads by the new key, but a second row
-- for one stack cannot exist while the old key stands, so code that wants one
-- reports it as not available yet instead of failing. The contract step that
-- drops the old keys finds the same number in migrations/contract and is held
-- back until every live revision carries this step. It ships as a regular
-- forward-batch migration, not an additive one: the additive allowlist
-- refuses indexes on existing tables and function bodies.
SET LOCAL lock_timeout = '5s';
ALTER TABLE stack_backup_stores
    ADD COLUMN IF NOT EXISTS node_ref text NOT NULL DEFAULT '';
ALTER TABLE stack_backup_schedules
    ADD COLUMN IF NOT EXISTS node_ref text NOT NULL DEFAULT '';
ALTER TABLE stack_backup_usage
    ADD COLUMN IF NOT EXISTS node_ref text NOT NULL DEFAULT '';
ALTER TABLE stack_backup_replacement_handoffs
    ADD COLUMN IF NOT EXISTS node_ref text NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS stack_backup_stores_node_uidx
    ON stack_backup_stores (tenant_id, stack_id, node_ref);
CREATE UNIQUE INDEX IF NOT EXISTS stack_backup_schedules_node_uidx
    ON stack_backup_schedules (tenant_id, stack_id, node_ref);
CREATE UNIQUE INDEX IF NOT EXISTS stack_backup_usage_node_uidx
    ON stack_backup_usage (tenant_id, stack_id, node_ref);

SELECT pg_catalog.set_config(
    'search_path',
    pg_catalog.quote_ident(pg_catalog.current_schema()) || ', pg_catalog, pg_temp',
    true
);

-- The scanner and wipe sweep read the maintenance enumeration (migration
-- 150), whose key (kind, tenant, target) holds one row per stack today. For
-- the two backup kinds the target becomes stack_id || '/' || node_ref when
-- node_ref is set, so each server has its own projection row and deleting one
-- removes only its own. Existing rows (node_ref '') keep target = stack_id
-- and change nothing; the running release never sees a '/' target while no
-- Modern homelab exists. The list functions are unchanged: they return the
-- target as stack_id and Go splits it. Owner, search_path and the revoke
-- from PUBLIC stay exactly as migration 150 left them (CREATE OR REPLACE
-- preserves them).
CREATE OR REPLACE FUNCTION techstack_project_maintenance_enumeration()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    source_kind text;
    scoped_tenant text := NULLIF(pg_catalog.current_setting('app.tenant_id',true),'');
    source_tenant text;
    old_target text;
    new_target text;
BEGIN
    IF TG_TABLE_NAME='guard_reach_states' THEN source_kind:='guard';
    ELSIF TG_TABLE_NAME='stack_backup_schedules' THEN source_kind:='backup_schedule';
    ELSIF TG_TABLE_NAME='stack_backup_stores' THEN source_kind:='backup_wipe';
    ELSE RAISE EXCEPTION 'unassigned maintenance projection source' USING ERRCODE='42501'; END IF;
    IF TG_OP='DELETE' THEN source_tenant:=OLD.tenant_id; ELSE source_tenant:=NEW.tenant_id; END IF;
    IF source_tenant IS DISTINCT FROM scoped_tenant THEN
        RAISE EXCEPTION 'maintenance projection requires exact tenant scope' USING ERRCODE='42501';
    END IF;
    IF TG_OP IN ('DELETE','UPDATE') THEN
        IF source_kind='guard' THEN old_target:=OLD.worker_id;
        ELSIF OLD.node_ref='' THEN old_target:=OLD.stack_id;
        ELSE old_target:=OLD.stack_id || '/' || OLD.node_ref;
        END IF;
        IF OLD.tenant_id IS DISTINCT FROM scoped_tenant THEN
            RAISE EXCEPTION 'maintenance projection cannot move another tenant' USING ERRCODE='42501';
        END IF;
        DELETE FROM techstack_maintenance_enumeration WHERE kind=source_kind AND tenant_id=OLD.tenant_id AND target_id=old_target;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF source_kind='guard' THEN
        INSERT INTO techstack_maintenance_enumeration(kind,tenant_id,target_id,next_due_at,connect_tenant_id,server_id,source_updated_at)
        VALUES(source_kind,NEW.tenant_id,NEW.worker_id,NEW.next_attempt_at,NEW.connect_tenant_id,NEW.server_id,NEW.updated_at)
        ON CONFLICT(kind,tenant_id,target_id) DO UPDATE SET next_due_at=EXCLUDED.next_due_at,connect_tenant_id=EXCLUDED.connect_tenant_id,server_id=EXCLUDED.server_id,source_updated_at=EXCLUDED.source_updated_at;
    ELSIF source_kind='backup_schedule' THEN
      IF NEW.node_ref='' THEN new_target:=NEW.stack_id; ELSE new_target:=NEW.stack_id || '/' || NEW.node_ref; END IF;
      IF NEW.enabled THEN
        INSERT INTO techstack_maintenance_enumeration(kind,tenant_id,target_id,next_due_at,owner_id,stack_name,include_content,source_updated_at)
        VALUES(source_kind,NEW.tenant_id,new_target,NEW.next_due_at,NEW.owner_id,NEW.stack_name,NEW.include_content,NEW.updated_at)
        ON CONFLICT(kind,tenant_id,target_id) DO UPDATE SET next_due_at=EXCLUDED.next_due_at,owner_id=EXCLUDED.owner_id,stack_name=EXCLUDED.stack_name,include_content=EXCLUDED.include_content,source_updated_at=EXCLUDED.source_updated_at;
      END IF;
    ELSIF source_kind='backup_wipe' THEN
      IF NEW.node_ref='' THEN new_target:=NEW.stack_id; ELSE new_target:=NEW.stack_id || '/' || NEW.node_ref; END IF;
      IF NEW.wipe_after IS NOT NULL AND NEW.wiped_at IS NULL THEN
        INSERT INTO techstack_maintenance_enumeration(kind,tenant_id,target_id,next_due_at,token_id,source_updated_at)
        VALUES(source_kind,NEW.tenant_id,new_target,NEW.wipe_after,NEW.token_id,NEW.updated_at)
        ON CONFLICT(kind,tenant_id,target_id) DO UPDATE SET next_due_at=EXCLUDED.next_due_at,token_id=EXCLUDED.token_id,source_updated_at=EXCLUDED.source_updated_at;
      END IF;
    END IF;
    RETURN NEW;
END $$;

-- Migration 150 pinned this function's search_path pg_catalog first; the
-- CREATE OR REPLACE above carries FROM CURRENT, so put the posture back
-- exactly as 150 left it (owner and revoke from PUBLIC are preserved by the
-- replace itself).
DO $maintenance_projection_posture$
DECLARE active_schema text:=current_schema();
BEGIN
    EXECUTE format('ALTER FUNCTION %I.techstack_project_maintenance_enumeration() SET search_path TO pg_catalog,%I,pg_temp', active_schema, active_schema);
END $maintenance_projection_posture$;

-- The replacement handoff guard (205) moves to the per-server key: the
-- DELETE check and the pin immutability now include node_ref, everything
-- else word for word.
CREATE OR REPLACE FUNCTION stack_backup_replacement_handoff_enforce()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    scoped_tenant text := NULLIF(pg_catalog.current_setting('app.tenant_id', true), '');
    sr managed_runtime_support_replacements%ROWTYPE;
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (
            SELECT 1 FROM stack_backup_stores s
            WHERE s.tenant_id = OLD.tenant_id AND s.stack_id = OLD.stack_id AND s.node_ref = OLD.node_ref
        ) THEN
            RAISE EXCEPTION 'stack backup replacement handoffs cannot be deleted' USING ERRCODE = '55000';
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.tenant_id IS DISTINCT FROM scoped_tenant THEN
        RAISE EXCEPTION 'stack backup replacement handoff requires exact tenant scope' USING ERRCODE = '42501';
    END IF;

    SELECT *
    INTO sr
    FROM managed_runtime_support_replacements AS r
    WHERE r.tenant_id = NEW.tenant_id
      AND r.stack_id = NEW.stack_id
      AND r.replacement_id = NEW.replacement_id
      AND r.destination_lease_id = NEW.destination_lease_id
      AND r.destination_server_id = NEW.destination_server_id
      AND r.destination_resource_generation_id = NEW.destination_resource_generation_id
      AND r.customer_accepted_at IS NOT NULL
      AND r.no_charge_confirmed = true
      AND r.target_product_slug = 'ionos-cube-standard-memory';

    IF NOT FOUND THEN
        RAISE EXCEPTION 'backup replacement handoff requires customer-accepted Memory Cube S support replacement'
            USING ERRCODE = '55000';
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
            OR NEW.stack_id IS DISTINCT FROM OLD.stack_id
            OR NEW.node_ref IS DISTINCT FROM OLD.node_ref
            OR NEW.replacement_id IS DISTINCT FROM OLD.replacement_id
            OR NEW.destination_lease_id IS DISTINCT FROM OLD.destination_lease_id
            OR NEW.destination_server_id IS DISTINCT FROM OLD.destination_server_id
            OR NEW.destination_resource_generation_id IS DISTINCT FROM OLD.destination_resource_generation_id
            OR NEW.recipient_owner_public_key IS DISTINCT FROM OLD.recipient_owner_public_key
            OR NEW.recipient_owner_key_id IS DISTINCT FROM OLD.recipient_owner_key_id
            OR NEW.recipient_fingerprint IS DISTINCT FROM OLD.recipient_fingerprint
            OR NEW.recipient_generation IS DISTINCT FROM OLD.recipient_generation
            OR NEW.recipient_site_ref IS DISTINCT FROM OLD.recipient_site_ref
            OR NEW.recipient_node_ref IS DISTINCT FROM OLD.recipient_node_ref THEN
            RAISE EXCEPTION 'staged backup replacement recipient pin is immutable' USING ERRCODE = '55000';
        END IF;
        IF OLD.node_backup_target_ref IS NOT NULL AND (
            NEW.node_backup_target_ref IS DISTINCT FROM OLD.node_backup_target_ref
            OR NEW.node_custody_attestation_ref IS DISTINCT FROM OLD.node_custody_attestation_ref
        ) THEN
            RAISE EXCEPTION 'staged backup replacement node binding is immutable once recorded' USING ERRCODE = '55000';
        END IF;
        IF OLD.status = 'committed' AND NEW.status <> 'committed' THEN
            RAISE EXCEPTION 'committed backup replacement handoff is terminal' USING ERRCODE = '55000';
        END IF;
        IF OLD.status = 'rolled_back' AND NEW.status <> 'rolled_back' THEN
            RAISE EXCEPTION 'rolled_back backup replacement handoff is terminal' USING ERRCODE = '55000';
        END IF;
    END IF;

    IF NEW.status = 'staged' THEN
        IF sr.phase NOT IN ('destination_admitted', 'staging') THEN
            RAISE EXCEPTION 'staging backup replacement handoff requires destination_admitted or staging phase (got %)', sr.phase
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.status = 'committed' THEN
        IF NOT sr.destination_writes_observed OR sr.phase NOT IN ('cutover_in_progress', 'cutover_verified', 'completed') THEN
            RAISE EXCEPTION 'committing backup replacement handoff requires observed destination writes during cutover'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.status = 'rolled_back' THEN
        IF sr.phase IN ('cutover_verified', 'source_decommissioning', 'completed') OR sr.cutover_verified_at IS NOT NULL THEN
            RAISE EXCEPTION 'cannot roll back backup replacement handoff after verified cutover'
                USING ERRCODE = '55000';
        END IF;
        IF sr.destination_writes_observed AND sr.phase <> 'rolled_back' THEN
            RAISE EXCEPTION 'cannot roll back backup replacement handoff after destination writes without conflict reconciliation to rolled_back'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
