-- Scope pre-234 automatic-update failures like scoped ones. A claim recorded
-- before migration 234 has no application_module or target_version, so the
-- release predicate of 234/235 cannot bind it to an application; those
-- failures used to trip the tenant-wide breaker in app_update_tenant_breakers
-- and block every unrelated application in the tenant. The claim row still
-- carries tenant, server, workload and the failed target digest, which is
-- enough to hold exactly that failed release: the same digest on the same
-- workload stays blocked, a newer qualified digest passes, and every other
-- application proceeds. Unknown outcomes keep their existing per-workload
-- fence. Explicit owner stops (the update behavior setting and signed
-- running intent, rechecked at reservation and dispatch) and fleet
-- qualification withdrawal are unchanged and remain independent.
--
-- Widening only: CREATE OR REPLACE preserves the function signature,
-- invoker rights (235) and every existing row. The hold-clear check loses
-- only its application_module requirement so the owner can release a legacy
-- hold exactly like a scoped one; an older binary never writes a cleared
-- legacy row (its release path requires a module), so the widening is safe
-- while revisions overlap. An uncleared legacy failure stays held.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE OR REPLACE FUNCTION app_update_release_held(
    p_tenant text, p_server text, p_workload text, p_module text,
    p_target text, p_version text
) RETURNS boolean LANGUAGE sql STABLE SECURITY INVOKER
    SET search_path = pg_catalog, public, pg_temp AS $held$
    WITH candidate AS (
        SELECT array_replace(regexp_match(p_version,
            '^v?([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?(?:\.([0-9]+))?(?:[-+_][a-zA-Z0-9][a-zA-Z0-9_.+-]*)?$')::numeric[], NULL, 0) AS rank
    )
    SELECT COALESCE(btrim(p_module),'') = '' OR COALESCE(btrim(p_target),'') = ''
        OR candidate.rank IS NULL
        OR EXISTS (
            SELECT 1 FROM app_update_policy_claims c
             WHERE c.tenant_id = p_tenant AND c.server_id = p_server
               AND c.workload_ref = p_workload AND c.status = 'outcome_unknown'
        )
        OR EXISTS (
            SELECT 1 FROM app_update_policy_claims c
             WHERE c.tenant_id = p_tenant AND c.application_module = p_module
               AND c.status IN ('rolled_back','rollback_failed') AND c.hold_cleared_at IS NULL
               AND (c.target_index_digest = p_target OR
                    (candidate.rank > array_replace(regexp_match(c.target_version,
                    '^v?([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?(?:\.([0-9]+))?(?:[-+_][a-zA-Z0-9][a-zA-Z0-9_.+-]*)?$')::numeric[], NULL, 0)) IS NOT TRUE)
        )
        OR EXISTS (
            SELECT 1 FROM app_update_policy_claims c
             WHERE c.tenant_id = p_tenant AND c.server_id = p_server
               AND c.workload_ref = p_workload AND c.application_module IS NULL
               AND c.target_index_digest = p_target
               AND c.status IN ('rolled_back','rollback_failed') AND c.hold_cleared_at IS NULL
        )
      FROM candidate
$held$;

ALTER TABLE app_update_policy_claims
    DROP CONSTRAINT app_update_hold_clear,
    ADD CONSTRAINT app_update_hold_clear CHECK (
        (hold_cleared_at IS NULL AND hold_cleared_by IS NULL) OR
        (hold_cleared_at IS NOT NULL AND hold_cleared_by IS NOT NULL
         AND btrim(hold_cleared_by) <> '' AND status IN ('rolled_back','rollback_failed'))
    ) NOT VALID;

CREATE INDEX app_update_held_legacy_release
    ON app_update_policy_claims (tenant_id, server_id, workload_ref, target_index_digest)
    WHERE application_module IS NULL AND status IN ('rolled_back','rollback_failed')
      AND hold_cleared_at IS NULL;
