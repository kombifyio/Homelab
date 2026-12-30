-- 263_home_graph_target.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- The Home Assistant installation a home graph is synced to
-- (home-assistant-<32 hex digits>) and the opaque id, at most 256 bytes, of the
-- Homelab service that runs it. Both are set together or NULL together; NULL is
-- a graph without a proven installation. A result or a waiting restore or
-- removal of another installation never applies to this one. Expand only: the
-- store checks format and pair, because a constraint on an existing table is
-- not additive.

-- The first graph revision bound to this target fences late results even
-- after A is replaced by B and later restored. Keep the responding service
-- separately so an empty HA can report its identity before Cloud binds it.
-- adoption_digest is set when Cloud commits an explicitly approved plan.
-- A newer graph revision alone does not acknowledge the result of that plan.

SET LOCAL lock_timeout = '5s';

ALTER TABLE home_graph_state
    ADD COLUMN IF NOT EXISTS installation text,
    ADD COLUMN IF NOT EXISTS service_id text,
    ADD COLUMN IF NOT EXISTS target_revision bigint,
    ADD COLUMN IF NOT EXISTS synced_service_id text,
    ADD COLUMN IF NOT EXISTS adoption_digest text;
