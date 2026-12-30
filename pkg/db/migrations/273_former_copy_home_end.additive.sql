-- 273_former_copy_home_end.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- ADR-041. Only an actual home removal starts the personal download
-- window. A pending binding is not an end. The store, owner, removal job
-- and advance notice belong to one period of custody. This does not
-- authorize deletion. Existing stores have no inferred history.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE stack_home_restores
    ADD COLUMN copies_home_binding text NOT NULL DEFAULT '',
    ADD COLUMN copies_home_job text NOT NULL DEFAULT '',
    ADD COLUMN copies_home_ended_at timestamptz,
    ADD COLUMN copies_home_notice text NOT NULL DEFAULT '',
    ADD COLUMN copies_home_warned_at timestamptz;
