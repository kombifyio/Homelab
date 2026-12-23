-- 255_home_restore.sql
-- forward-lock-budget: access-exclusive 5
--
-- A home whose managed server is lost comes back from its copy in another
-- location (platform-7rni.10.67, D-2026-12-22-14). Only its Owner starts that.
-- One row per restore; at most one per home is open.
--
--   state               open      started, the home is not back yet
--                       restored  the home runs on the new server
--                       ended     the copy went for good before that: the account
--                                 was erased, or the plan ended 30 days ago. No
--                                 server is ordered any more, and a new plan does
--                                 not bring it back
--   old_lease_id,
--   old_server_id       the server that was cut off
--   copy_at, home_record_at,
--   copy_bytes, copy_photos      the copy the Owner saw before the start
--   store_*             the store of the lost server. The home gets a new one
--                       with a new key. This one is kept until the home is back
--                       and is emptied store_wipe_after, 30 days later; the end
--                       of the plan or of the home empties it too.
--                       store_password_enc is the ciphertext moved
--                       here from stack_backup_stores, never a plain value.
--   read_token_id,
--   read_token_expires_at        the read-only access to that store of the
--                       running attempt. Its secret is never stored; the
--                       provider ends it at that time also without Homelab.
--   new_server          the order of the server that replaces the lost one: what
--                       is ordered, as which lease, and which providers turned it
--                       down. Homelab orders it itself once the old one is gone,
--                       writes the order down first and sends it then.
--   new_server_error    why the order did not go through last, without any secret
--   new_server_next_at  when Homelab looks at it again; also keeps two processes
--                       from working on one restore at the same time
--   attempts, job_id, server_id  the deploy job that works on it or did last
--                       attempts fences: a worker that lost the job to a later
--                       attempt can neither open, seal nor finish anything
--   opened_at, opened_attempt    when and in which attempt the copy was last
--                       opened for server_id; the Owner is told each time, and
--                       only that attempt gets an access
--   data_restored_at    the home's data and settings are on server_id
--   last_error          why the last attempt ended, without any secret
--   result              what came back and what did not, without any person
--
--   node_ref            the server's node (migration 254). Only a home with one
--                       server can be restored, so it is '' today.
--
-- stack_backup_stores.generation counts the stores a home had: every new server
-- gets a store of its own. stack_backup_schedules.home_record_at is the newest
-- copy that also holds the settings and keys of the server; from an older one no
-- server can be built. owner_keeps_key is the Owner's choice to be the only one
-- who can open the copies of a server that kombify operates.
--
-- The rows hang on the schedule row, which goes with its stack: a reference to
-- stacks itself would lock that table against the live traffic.
--
-- The hourly sweep of the stores reads this table per tenant. The projection of
-- migration 150 stays as it is, so a version that does not know this table never
-- meets one of its stores.
--
-- Not marked additive: the table and its row security must arrive together.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE stack_backup_stores
    ADD COLUMN IF NOT EXISTS generation integer NOT NULL DEFAULT 0;
ALTER TABLE stack_backup_schedules
    ADD COLUMN IF NOT EXISTS home_record_at timestamptz,
    ADD COLUMN IF NOT EXISTS owner_keeps_key boolean NOT NULL DEFAULT false;

CREATE TABLE stack_home_restores (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    stack_id text NOT NULL,
    node_ref text NOT NULL DEFAULT '',
    state text NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'restored', 'ended')),
    idempotency_key text NOT NULL,
    old_lease_id text NOT NULL,
    old_server_id text NOT NULL,
    copy_at timestamptz NOT NULL,
    home_record_at timestamptz NOT NULL,
    copy_bytes bigint,
    copy_photos jsonb NOT NULL DEFAULT '[]'::jsonb,
    store_ref text NOT NULL,
    store_bucket text NOT NULL CHECK (BTRIM(store_bucket) <> ''),
    store_endpoint text NOT NULL CHECK (store_endpoint ~ '^https://'),
    store_password_enc text NOT NULL CHECK (store_password_enc LIKE 'enc:v1:%'),
    store_token_id text NOT NULL,
    store_token_revoked_at timestamptz,
    store_wipe_after timestamptz,
    store_wiped_at timestamptz,
    read_token_id text NOT NULL DEFAULT '',
    read_token_expires_at timestamptz,
    old_server_closed_at timestamptz,
    new_server jsonb NOT NULL DEFAULT '{}'::jsonb,
    new_server_error text NOT NULL DEFAULT '',
    new_server_next_at timestamptz,
    attempts integer NOT NULL DEFAULT 0,
    job_id text NOT NULL DEFAULT '',
    server_id text NOT NULL DEFAULT '',
    opened_at timestamptz,
    opened_attempt integer NOT NULL DEFAULT 0,
    data_restored_at timestamptz,
    restored_at timestamptz,
    last_error text NOT NULL DEFAULT '',
    result jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (state <> 'open' OR store_wiped_at IS NULL),
    FOREIGN KEY (tenant_id, stack_id, node_ref) REFERENCES stack_backup_schedules (tenant_id, stack_id, node_ref) ON DELETE CASCADE
);
CREATE UNIQUE INDEX stack_home_restores_open ON stack_home_restores (tenant_id, stack_id) WHERE state = 'open';
CREATE INDEX stack_home_restores_stack ON stack_home_restores (tenant_id, stack_id, created_at DESC);

ALTER TABLE stack_home_restores ENABLE ROW LEVEL SECURITY;
ALTER TABLE stack_home_restores FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON stack_home_restores
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
GRANT SELECT, INSERT, UPDATE, DELETE ON stack_home_restores TO techstack_application;
-- A native install may lack the system login (as in migration 237).
DO $$ BEGIN
    IF to_regrole('techstack_runtime_system') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.stack_home_restores TO techstack_runtime_system;
    END IF;
END $$;
-- Account erasure counts the rows of every table with a tenant_id column.
GRANT SELECT ON TABLE public.stack_home_restores TO homelab_datasubject_definer;
CREATE TRIGGER set_stack_home_restores_updated_at BEFORE UPDATE ON stack_home_restores
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
