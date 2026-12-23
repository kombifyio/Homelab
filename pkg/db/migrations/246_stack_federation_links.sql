-- 246_stack_federation_links.sql
--
-- The inter-site link of a Modern Homelab (platform-zfxjx0.7, S7; design
-- docs/plans/modern-homelab-fabric-end-to-end.md 6.10, brief
-- docs/plans/modern-homelab-brief-s7-link-renewal.md). One row per kit
-- deployment whose Modern rollout completed its live Verify. The terminal-job
-- observer writes it from the deploy job's `modern_rollout` record and from
-- each renewal job's `modern_link_renewal` record; the renewal sweeper claims
-- due rows and records why it enqueued nothing. Public facts only: no key,
-- lease or certificate bytes.
--
--   fabric_ref, binding_hash, spec_stack_id,
--   home_node_ref, cloud_node_ref   the binding every link step is checked
--                                   against
--   plan_hash, home_spec_path       the plan both nodes applied and Home's
--                                   node spec file, which the live Verify is
--                                   bound to
--   home/cloud_server_id,
--   home/cloud_agent_id,
--   cloud_address                   the nodes and the Cloud's public IPv4 the
--                                   link was bound to
--   lease_issued_at,
--   lease_not_after                 the newest lease both servers installed
--   home/cloud_kernel               that install's answer per node: installed,
--                                   or pending-apply (the kernel link is down)
--   certificate_valid_until         the member evidence certificate's expiry
--   bundle_expires_at               the member identity bundle's expiry; null
--                                   until Home has identity-joined the member
--   member_identity                 the Cloud member's sign-in state its last
--                                   live Verify reported (joined, or waiting
--                                   for the person's confirmation at home)
--   link_up, link_code,
--   observed_at                     the last live Verify of both nodes
--   state                           active, or removed once a deletion of the
--                                   deployment was requested: never renewed
--   outcome, reason_code,
--   reason_server_id                the last renewal decision: renewed,
--                                   waiting (the sweeper enqueued nothing),
--                                   failed (retried with backoff) or
--                                   needs_person (no renewal until a rollout)
--   attempts, next_attempt_at       consecutive failures and the earliest next
--                                   try; claimed_until is the sweeper's claim
--                                   while a renewal job is queued
--   source_job_id, source_at        the job that wrote the row and when it
--                                   ended; an older one never replaces it
--
-- Row security: forced tenant isolation (app.tenant_id), as migration 216.
-- Every read and write runs inside the store's withTenant.
--
-- Not marked additive: the table and every grant below must arrive together.
-- Both hosted logins check at boot that they hold each tenant table, and
-- account erasure treats a table it cannot read as occupied.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE stack_federation_links (
    tenant_id text NOT NULL REFERENCES techstack_tenants(id) ON DELETE CASCADE,
    -- Any removal of the stack row (account erasure deletes a subject's
    -- stacks) takes the link row with it: erasure deletes only rows with an
    -- owner_subject_id, and a left link row would keep the tenant occupied.
    stack_id text NOT NULL,
    fabric_ref text NOT NULL,
    binding_hash text NOT NULL,
    spec_stack_id text NOT NULL,
    home_node_ref text NOT NULL,
    cloud_node_ref text NOT NULL,
    plan_hash text NOT NULL,
    home_spec_path text NOT NULL,
    home_server_id text NOT NULL,
    cloud_server_id text NOT NULL,
    home_agent_id text NOT NULL,
    cloud_agent_id text NOT NULL,
    cloud_address text NOT NULL,
    lease_issued_at timestamptz NOT NULL,
    lease_not_after timestamptz NOT NULL,
    home_kernel text NOT NULL DEFAULT 'installed',
    cloud_kernel text NOT NULL DEFAULT 'installed',
    certificate_valid_until timestamptz,
    bundle_expires_at timestamptz,
    member_identity text NOT NULL DEFAULT '',
    link_up boolean NOT NULL DEFAULT false,
    link_code text NOT NULL DEFAULT '',
    observed_at timestamptz NOT NULL,
    state text NOT NULL DEFAULT 'active',
    outcome text NOT NULL DEFAULT 'renewed',
    reason_code text NOT NULL DEFAULT '',
    reason_server_id text NOT NULL DEFAULT '',
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    claimed_until timestamptz,
    source_job_id text NOT NULL,
    source_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, stack_id),
    FOREIGN KEY (tenant_id, stack_id) REFERENCES stacks (tenant_id, id) ON DELETE CASCADE,
    CHECK (BTRIM(stack_id) <> ''),
    CHECK (fabric_ref ~ '^federation-link-fabric://sha256/[0-9a-f]{64}$'),
    CHECK (BTRIM(home_spec_path) <> ''),
    CHECK (home_kernel IN ('installed', 'pending-apply')),
    CHECK (cloud_kernel IN ('installed', 'pending-apply')),
    CHECK (state IN ('active', 'removed')),
    CHECK (outcome IN ('renewed', 'waiting', 'failed', 'needs_person')),
    CHECK (attempts >= 0),
    CHECK (lease_not_after > lease_issued_at)
);

CREATE INDEX stack_federation_links_due_idx
    ON stack_federation_links (tenant_id, next_attempt_at)
    WHERE state = 'active';

ALTER TABLE stack_federation_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE stack_federation_links FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON stack_federation_links
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON stack_federation_links TO techstack_application;
-- A native install may lack the system login (as in migration 237).
DO $$ BEGIN
    IF to_regrole('techstack_runtime_system') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.stack_federation_links TO techstack_runtime_system;
    END IF;
END $$;
-- Account erasure (242) counts the rows of every table with a tenant_id
-- column as homelab_datasubject_definer.
GRANT SELECT ON TABLE public.stack_federation_links TO homelab_datasubject_definer;

COMMENT ON TABLE stack_federation_links IS
    'Modern Homelab inter-site link: public binding facts, lease/certificate/bundle expiry, the last link observation and the renewal decision; no key material.';
