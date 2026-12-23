-- One bounded latest request per applied workload. The reader also checks
-- the applied generation so that replacing the installation invalidates
-- every previous observation immediately. Inherits tenant RLS.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE stack_applied_states
    ADD COLUMN inspection_source jsonb,
    ADD COLUMN update_inspections jsonb NOT NULL DEFAULT '{}'::jsonb;
