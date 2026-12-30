-- 262_home_graph_remove_areas.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- Home Assistant area ids the owner asked to remove, kept like restore until
-- one home graph sync ran with them. Expand only: the previous revision
-- inserts with the default and selects its own column list.

SET LOCAL lock_timeout = '5s';

ALTER TABLE home_graph_state
    ADD COLUMN IF NOT EXISTS remove_areas jsonb NOT NULL DEFAULT '[]'::jsonb;
