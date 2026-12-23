-- Alone this migration takes 1 table. A database that also still misses 241 to
-- 243 takes all four in one batch, 10 tables.
-- forward-lock-budget: access-exclusive 10
-- A backup slot that admission refused makes no remote copy. These keep that
-- visible instead of advancing last_run_at as if a run had happened; the next
-- admitted slot clears them.
ALTER TABLE stack_backup_schedules ADD COLUMN IF NOT EXISTS remote_copy_denied_at timestamptz;
ALTER TABLE stack_backup_schedules ADD COLUMN IF NOT EXISTS remote_copy_denied_reason text;
