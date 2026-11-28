-- 210_stack_applied_states.additive.sql
--
-- What the last verified Apply installed on each node of a kit deployment
-- (platform-pi2zxk, AI Platform ADR 0040 "installed-state rule"). The saved
-- spec says what was asked for; this record says what a pinned StackKits
-- result proved was applied. It is written only by the terminal-job observer
-- (cmd/homelab applied_state_projection.go) from a completed deploy, typed
-- Apply or online Verify result that carries the verified Apply summary, and
-- every other lifecycle change of the deployment marks the row unverified.
--
--   generation         advances on every write that changes the row: a new
--                      verified Apply, an invalidating lifecycle change or a
--                      detected drift. A clean drift check only moves
--                      checked_at and keeps the generation.
--   status             verified (the row names the workloads of the last
--                      verified Apply) or unverified (a lifecycle change ran
--                      after it, or a drift was found; workloads are empty)
--   reason_code        why the row is unverified
--   server_id          the canonical server that held the node when the
--                      verified row was written; the read refuses a row of
--                      another server (a node slot taken over by a new host)
--   release_*          the StackKits release that produced the verified
--                      result, as the node reported it; an unverified row
--                      keeps the release of the typed operation that changed
--                      the node, so a later Verify by that same release can
--                      verify the node again
--   plan_hash,
--   apply_result_hash  the identity of the verified Apply result
--   applied_at         the Apply time the result names
--   verified_at        when Homelab accepted the verified result
--   checked_at         the last clean drift check after verified_at
--   workloads          per applied workload: workload_ref, module_refs and,
--                      when the catalog of the same release resolves them,
--                      use_case and alternative. No address, credential,
--                      artifact path or other node's data.
--   source_job_id,
--   source_operation,
--   observed_at        the job that wrote the row and its terminal time; an
--                      older job never replaces a newer row and the same job
--                      never writes twice (the observer is retried)
--
-- Row security: tenant policy only (app.tenant_id), as in migration 192. The
-- writer is the orchestrator's terminal observer and the reader the owner's
-- server route; both go through the store's withTenant.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';
CREATE TABLE stack_applied_states (
    tenant_id text NOT NULL REFERENCES techstack_tenants(id) ON DELETE CASCADE,
    stack_id text NOT NULL,
    node_ref text NOT NULL,
    server_id text,
    generation bigint NOT NULL,
    status text NOT NULL,
    reason_code text,
    release_version text,
    release_archive_sha256 text,
    release_index_sha256 text,
    plan_hash text,
    apply_result_hash text,
    applied_at timestamptz,
    verified_at timestamptz,
    checked_at timestamptz,
    workloads jsonb NOT NULL DEFAULT '[]'::jsonb,
    source_job_id text NOT NULL,
    source_operation text NOT NULL,
    observed_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, stack_id, node_ref),
    CHECK (BTRIM(stack_id) <> ''),
    CHECK (BTRIM(node_ref) <> ''),
    CHECK (BTRIM(source_job_id) <> ''),
    CHECK (generation >= 1),
    CHECK (status IN ('verified', 'unverified')),
    CHECK (status <> 'verified' OR (apply_result_hash IS NOT NULL AND verified_at IS NOT NULL)),
    CHECK (status <> 'unverified' OR jsonb_array_length(workloads) = 0),
    CHECK (jsonb_typeof(workloads) = 'array' AND jsonb_array_length(workloads) <= 512),
    CHECK (reason_code IS NULL OR reason_code ~ '^[a-z][a-z0-9_]{0,63}$')
);

ALTER TABLE stack_applied_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE stack_applied_states FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON stack_applied_states
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
