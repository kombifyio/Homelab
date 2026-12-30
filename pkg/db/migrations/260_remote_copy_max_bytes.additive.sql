-- 260_remote_copy_max_bytes.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- Fixed remote-copy storage cap (bytes) from Cloud's plan terms
-- (D-2026-12-25-02, platform-7rni.10.102.5): Pro includes photos and videos up
-- to 200 GB at the Beta introductory price and 500 GB at the regular price.
-- NULL means no fixed byte cap (retention-limited).
SET LOCAL lock_timeout = '5s';

ALTER TABLE stack_backup_schedules
    ADD COLUMN IF NOT EXISTS remote_copy_max_bytes bigint;
