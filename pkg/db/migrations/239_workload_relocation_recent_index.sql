-- The projection index of the owner's moves (homelab/docs/APPLICATION-MOVE-UNWIND.md,
-- sections 9 and 10): the registry reads a tenant's moves newest first to
-- report each workload's move. Expand only: a new partial index, no column,
-- constraint, function or grant changes; previous revisions never read it.
-- Only public.jobs is named, so the forward runner prelocks [jobs] in SHARE
-- mode (CREATE INDEX): reads continue, writes to jobs wait for the build.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE INDEX IF NOT EXISTS jobs_workload_relocation_recent
    ON jobs (tenant_id, created_at DESC)
    WHERE type = 'workload_relocation';
