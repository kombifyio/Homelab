SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE app_update_tenant_breakers (
    tenant_id text PRIMARY KEY,
    tripped boolean NOT NULL DEFAULT false,
    reason text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE app_update_policy_claims (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    server_id text NOT NULL,
    workload_ref text NOT NULL,
    status text NOT NULL CHECK (status IN ('claimed', 'dispatched', 'outcome_unknown', 'updated', 'rolled_back', 'rollback_failed', 'refused')),
    expected_old_platform_manifest_digest text NOT NULL,
    target_index_digest text NOT NULL,
    target_platform_manifest_digest text NOT NULL,
    qualification_receipt_sha256 text NOT NULL,
    execute_before timestamptz NOT NULL,
    reason text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS app_update_policy_claims_active_fence
    ON app_update_policy_claims (tenant_id, server_id, workload_ref)
    WHERE status IN ('claimed', 'dispatched', 'outcome_unknown');

GRANT SELECT, INSERT, UPDATE ON app_update_policy_claims TO techstack_application;
GRANT SELECT, INSERT, UPDATE ON app_update_tenant_breakers TO techstack_application;
