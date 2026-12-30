-- 261_support_replacement_offer_limits.sql
-- forward-lock-budget: access-exclusive 1
--
-- Consent, closing reason and the fleet-wide limit of the free memory move
-- (D-2026-12-27-05). Expand only: the previous revision inserts with defaults
-- and selects its own column list.

SET LOCAL lock_timeout = '5s';

ALTER TABLE managed_runtime_support_replacements
    ADD COLUMN IF NOT EXISTS reason_category text NOT NULL DEFAULT 'unspecified'
        CHECK (reason_category IN ('unspecified', 'out_of_memory', 'memory_pressure', 'too_small_for_apps')),
    ADD COLUMN IF NOT EXISTS owner_decision_ref text,
    ADD COLUMN IF NOT EXISTS consent_version text,
    ADD COLUMN IF NOT EXISTS closed_reason text
        CHECK (closed_reason IN ('declined', 'withdrawn', 'expired'));

-- One owner decision admits one move beyond the limit.
CREATE UNIQUE INDEX IF NOT EXISTS managed_runtime_support_replacements_owner_decision_uidx
    ON managed_runtime_support_replacements (owner_decision_ref)
    WHERE owner_decision_ref IS NOT NULL AND phase NOT IN ('rolled_back', 'cancelled');

-- The limit counts across all accounts. The owner of the table stays under
-- FORCE RLS and reads other tenants only while the function below says so.
DO $policy$
BEGIN
    EXECUTE pg_catalog.format(
        'CREATE POLICY support_replacement_fleet_read ON managed_runtime_support_replacements FOR SELECT TO %I USING (pg_catalog.current_setting(''homelab.support_replacement_fleet_read'', true) = ''on'')',
        current_user);
END
$policy$;

-- No tenant, person, server or free text leaves this function.
CREATE OR REPLACE FUNCTION managed_runtime_support_replacement_fleet()
RETURNS TABLE (
    phase text,
    reason_category text,
    authorized_at timestamptz,
    customer_accepted_at timestamptz,
    settled_at timestamptz,
    server_exists boolean
)
LANGUAGE plpgsql
SECURITY DEFINER
VOLATILE
SET search_path FROM CURRENT
AS $$
#variable_conflict use_column
DECLARE
    item managed_runtime_support_replacements%ROWTYPE;
    scoped text := current_setting('app.tenant_id', true);
BEGIN
    PERFORM set_config('homelab.support_replacement_fleet_read', 'on', true);
    FOR item IN SELECT * FROM managed_runtime_support_replacements LOOP
        PERFORM set_config('app.tenant_id', item.tenant_id, true);
        phase := item.phase;
        reason_category := item.reason_category;
        authorized_at := item.authorized_at;
        customer_accepted_at := item.customer_accepted_at;
        settled_at := item.settled_at;
        -- A recreate keeps the slot on Memory Cube S, so a finished move counts
        -- while its slot holds any server from the destination onwards. A move
        -- that was undone counts only while its own destination is left.
        server_exists := item.destination_generation_ordinal IS NOT NULL AND EXISTS (
            SELECT 1
            FROM managed_runtime_server_slot_generations AS g
            WHERE g.tenant_id = item.tenant_id
              AND g.slot_id = item.runtime_slot_id
              AND g.generation_ordinal >= item.destination_generation_ordinal
              AND (item.phase NOT IN ('rolled_back', 'cancelled')
                   OR g.resource_generation_id::text = item.destination_resource_generation_id)
              AND NOT EXISTS (
                  SELECT 1
                  FROM managed_runtime_capacity_release_facts AS freed
                  WHERE freed.tenant_id = g.tenant_id
                    AND freed.lease_id = g.lease_id
                    AND freed.resource_generation_id = g.resource_generation_id
              )
        );
        RETURN NEXT;
    END LOOP;
    PERFORM set_config('homelab.support_replacement_fleet_read', '', true);
    PERFORM set_config('app.tenant_id', coalesce(scoped, ''), true);
END;
$$;

DO $posture$
DECLARE
    active_schema text := current_schema();
BEGIN
    EXECUTE pg_catalog.format(
        'ALTER FUNCTION %I.managed_runtime_support_replacement_fleet() SET search_path TO pg_catalog, %I, pg_temp',
        active_schema, active_schema);
    EXECUTE pg_catalog.format(
        'REVOKE ALL ON FUNCTION %I.managed_runtime_support_replacement_fleet() FROM PUBLIC',
        active_schema);
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'techstack_provider_control_runtime') THEN
        EXECUTE pg_catalog.format(
            'GRANT EXECUTE ON FUNCTION %I.managed_runtime_support_replacement_fleet() TO techstack_provider_control_runtime',
            active_schema);
    END IF;
END
$posture$;
