-- 249_remote_copy_terms.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- The remote copy a paid plan adds to a home's backup (platform-7rni.10.64).
-- One row per home with a finished setup. The terms come from Cloud's plan
-- rights and are read again about every hour, so a home gets its copy when its
-- owner takes a plan and follows the plan afterwards. The columns below hold
-- those terms and what the copies really came to; the slot itself stays in the
-- existing columns. No store credential is ever kept here.
--
--   copy_state         unknown   the terms were never read
--                      none      no plan with a copy, and none is kept
--                      included  the plan includes the copy
--                      paused    the plan is on hold: no new copy, nothing removed
--                      ended     the plan ended: kept readable until kept_until
--   keep_*             how many copies stay in the store
--   include_photos     photo libraries go there too
--   server_key         the home runs on its owner's hardware, so its own key
--                      encrypts the copies and kombify cannot open them
--   terms_checked_at   the last successful read of the terms
--   copy_job_id        the backup job that works on the store or did last
--   copy_running_since that job's copy is still being written
--   first/last_copy_at the backups that reached the store, by the time each was
--                      taken; last_copy_bytes is the size of the newest one
--   copy_failed_at     the newest attempt failed; the next success clears it
--   copy_photos        the last reported copy of each photo library
--   recovery_key       server_key only: whether the key is stored next to the
--                      copies, sealed to the owner's recovery key
ALTER TABLE stack_backup_schedules
    ADD COLUMN IF NOT EXISTS copy_state text NOT NULL DEFAULT 'unknown',
    ADD COLUMN IF NOT EXISTS keep_daily smallint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS keep_weekly smallint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS keep_monthly smallint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS keep_yearly smallint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS include_photos boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS server_key boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS terms_checked_at timestamptz,
    ADD COLUMN IF NOT EXISTS ended_at timestamptz,
    ADD COLUMN IF NOT EXISTS kept_until timestamptz,
    ADD COLUMN IF NOT EXISTS copy_job_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS copy_running_since timestamptz,
    ADD COLUMN IF NOT EXISTS first_copy_at timestamptz,
    ADD COLUMN IF NOT EXISTS last_copy_at timestamptz,
    ADD COLUMN IF NOT EXISTS last_copy_bytes bigint,
    ADD COLUMN IF NOT EXISTS copy_failed_at timestamptz,
    ADD COLUMN IF NOT EXISTS copy_error text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS copy_photos jsonb NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS recovery_key text NOT NULL DEFAULT '';
