-- 264_guard_connector.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- The latest observation of the kombify connector's service on a server: its
-- health, whether the server keeps a pairing and whether the program is the
-- signed one, with the time of the report. It holds no account, connection or
-- credential. NULL is a Guard that never reported one; it reads as unknown.

SET LOCAL lock_timeout = '5s';

ALTER TABLE guard_posture_states ADD COLUMN IF NOT EXISTS connector_state jsonb;
