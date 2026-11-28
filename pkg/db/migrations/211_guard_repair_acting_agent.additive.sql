SET LOCAL lock_timeout = '5s';

ALTER TABLE guard_posture_repairs
    ADD COLUMN IF NOT EXISTS acting_agent_id text;
