-- forward-lock-budget: access-exclusive 11
-- A database that still misses 241 to 246 takes 11 tables ACCESS EXCLUSIVE
-- before this batch runs; this migration adds none to that prelock.
-- Admit the Modern Homelab link renewal job type (platform-zfxjx0.7, S7; brief
-- docs/plans/modern-homelab-brief-s7-link-renewal.md). Only the job type check
-- of public.jobs changes, as in migration 238; previous revisions keep every
-- admitted type and never write the new one. The change runs in a DO block, so
-- the forward runner does not queue a lock on jobs up front: the statements
-- take it themselves when they run. 800 ms is the runner's own limit: a longer
-- wait would queue every reader and writer of jobs behind it. The batch tries
-- again if they cannot get the lock.
SET LOCAL lock_timeout = '800ms';
SET LOCAL statement_timeout = '2min';

DO $modern_link_renew_job_type$
BEGIN
    ALTER TABLE public.jobs DROP CONSTRAINT IF EXISTS jobs_type_check;
    ALTER TABLE public.jobs ADD CONSTRAINT jobs_type_check CHECK (type IN (
        'provision', 'destroy', 'update', 'restart', 'deploy', 'drift_check',
        'drift_resolve', 'stackkit_lifecycle', 'remote_enrollment', 'backup',
        'workload_relocation', 'support_ionos_memory_replacement', 'agent-terminal.ssh',
        'workload_relocation_unwind', 'modern_link_renew'
    ));
END
$modern_link_renew_job_type$;
