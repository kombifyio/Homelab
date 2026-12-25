-- 257_restore_checks.sql
--
-- Every home proves again about every four weeks that its backup can be restored
-- (platform-7rni.10.99). One row per server whose restore test Homelab repeats.
-- The proof itself stays where it always was: the newest verified restore is the
-- Guard's receipt (guard_posture_states.backup_last_restore_at). This table only
-- says when the next test starts and how the last tries ended.
--
--   node_ref          the server's node (migration 254); '' is the one server of
--                     a home
--   next_due_at       the night slot of the next test
--   started_at        a test was started and its job is not settled yet. Set
--                     together with the claim, so two processes never start one
--                     test twice
--   job_id            the restore_drill job of that test, or of the last one. Its
--                     result names the receipt of a test that passed; that counts
--                     as the proof until the Guard, which looks every few hours,
--                     has read the same receipt
--   waiting_code      why the due test has not started: the server is off or
--                     busy, there is no room, or no backup to test. A code, never
--                     a text, and no failure
--   waiting_since     since when it waits
--   failed_at         the newest test failed; the next passed one clears it
--   failure_code      what failed, as a code
--   failures          failed tests in a row; each one makes the next pause longer
--   passed_notice_at  when the household last read that a test passed, at most
--                     once in a calendar month per home
--   failed_notice_at  when it last read that a test failed, at most every four
--                     weeks
--   failed_notice_job the job that open line is about; the next passed test
--                     closes the line and clears this
--
-- A revision that does not know this table never reads or writes it. Not marked
-- additive: the table and its row security must arrive together.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE stack_restore_checks (
    tenant_id text NOT NULL,
    stack_id text NOT NULL,
    node_ref text NOT NULL DEFAULT '',
    next_due_at timestamptz NOT NULL,
    started_at timestamptz,
    job_id text NOT NULL DEFAULT '',
    waiting_code text NOT NULL DEFAULT '',
    waiting_since timestamptz,
    failed_at timestamptz,
    failure_code text NOT NULL DEFAULT '',
    failures integer NOT NULL DEFAULT 0 CHECK (failures >= 0),
    passed_notice_at timestamptz,
    failed_notice_at timestamptz,
    failed_notice_job text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, stack_id, node_ref),
    CHECK (length(waiting_code) <= 64 AND length(failure_code) <= 64),
    FOREIGN KEY (tenant_id, stack_id) REFERENCES stacks (tenant_id, id) ON DELETE CASCADE
);

ALTER TABLE stack_restore_checks ENABLE ROW LEVEL SECURITY;
ALTER TABLE stack_restore_checks FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON stack_restore_checks
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
GRANT SELECT, INSERT, UPDATE, DELETE ON stack_restore_checks TO techstack_application;
-- A native install may lack the system login (as in migration 237).
DO $$ BEGIN
    IF to_regrole('techstack_runtime_system') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON public.stack_restore_checks TO techstack_runtime_system;
    END IF;
END $$;
-- Account erasure counts the rows of every table with a tenant_id column.
GRANT SELECT ON TABLE public.stack_restore_checks TO homelab_datasubject_definer;
CREATE TRIGGER set_stack_restore_checks_updated_at BEFORE UPDATE ON stack_restore_checks
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
