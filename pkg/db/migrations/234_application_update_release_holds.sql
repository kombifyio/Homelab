-- A claim is the durable hold. Do not infer the origin of a pre-existing
-- tenant stop from a reason or a timestamp. Leave those stops untouched.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE app_update_policy_claims
    ADD COLUMN application_module text,
    ADD COLUMN target_version text,
    ADD COLUMN hold_cleared_at timestamptz,
    ADD COLUMN hold_cleared_by text,
    ADD CONSTRAINT app_update_release_identity CHECK (
        (application_module IS NULL AND target_version IS NULL) OR
        (application_module IS NOT NULL AND btrim(application_module) <> ''
         AND target_version IS NOT NULL AND target_version ~ '^v?[0-9]+(\.[0-9]+){0,3}([-+_][a-zA-Z0-9][a-zA-Z0-9_.+-]*)?$')
    ) NOT VALID,
    ADD CONSTRAINT app_update_hold_clear CHECK (
        (hold_cleared_at IS NULL AND hold_cleared_by IS NULL) OR
        (hold_cleared_at IS NOT NULL AND hold_cleared_by IS NOT NULL
         AND btrim(hold_cleared_by) <> '' AND application_module IS NOT NULL
         AND status IN ('rolled_back','rollback_failed'))
    ) NOT VALID;

CREATE INDEX app_update_held_release
    ON app_update_policy_claims (tenant_id, application_module)
    WHERE status IN ('rolled_back','rollback_failed') AND hold_cleared_at IS NULL;

-- Call only after locking the tenant row. The verified offer already
-- satisfies feed, version, architecture and policy checks. This predicate
-- can only veto an offer. Compare four numeric components with zero padding
-- like appcatalog.CompareVersions. A retag of the failed digest never wins.
CREATE FUNCTION app_update_release_held(
    p_tenant text, p_server text, p_workload text, p_module text,
    p_target text, p_version text
) RETURNS boolean LANGUAGE sql STABLE SECURITY INVOKER AS $held$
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
      FROM candidate
$held$;
REVOKE ALL ON FUNCTION app_update_release_held(text,text,text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION app_update_release_held(text,text,text,text,text,text) TO techstack_application;
