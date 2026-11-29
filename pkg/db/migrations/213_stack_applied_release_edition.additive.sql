SET LOCAL lock_timeout = '5s';

ALTER TABLE stack_applied_states
    ADD COLUMN IF NOT EXISTS release_edition_binding jsonb;
