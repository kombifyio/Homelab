-- Admit the job a person starts to confirm a server at home
-- (platform-zfxjx0.11): "Confirm on your home server" of a Modern Homelab and
-- the join of a further server to the homelab's sign-in. The table refused the
-- type, so the button answered "Not confirmed. Try again." every time; only the
-- question at the end of a deploy, which is no job of its own, reached the home.
-- Only the job type check of public.jobs changes, as in migration 247; previous
-- revisions keep every admitted type. The change runs in a DO block, so the
-- forward runner does not queue a lock on jobs up front: the statements take it
-- themselves when they run. 800 ms is the runner's own limit; the batch tries
-- again if they cannot get the lock.
SET LOCAL lock_timeout = '800ms';
SET LOCAL statement_timeout = '2min';

DO $homelab_identity_join_job_type$
BEGIN
    ALTER TABLE public.jobs DROP CONSTRAINT IF EXISTS jobs_type_check;
    ALTER TABLE public.jobs ADD CONSTRAINT jobs_type_check CHECK (type IN (
        'provision', 'destroy', 'update', 'restart', 'deploy', 'drift_check',
        'drift_resolve', 'stackkit_lifecycle', 'remote_enrollment', 'backup',
        'workload_relocation', 'support_ionos_memory_replacement', 'agent-terminal.ssh',
        'workload_relocation_unwind', 'modern_link_renew', 'homelab_identity_join'
    ));
END
$homelab_identity_join_job_type$;
