-- Add the externally driven observe receipt to the existing typed-operation
-- job ledger. Previous revisions retain every admitted job type.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_type_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_type_check CHECK (type IN (
    'provision', 'destroy', 'update', 'restart', 'deploy', 'drift_check',
    'drift_resolve', 'stackkit_lifecycle', 'remote_enrollment', 'backup',
    'workload_relocation', 'support_ionos_memory_replacement', 'agent-terminal.ssh'
));
