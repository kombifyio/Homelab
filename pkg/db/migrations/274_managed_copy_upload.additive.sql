-- 274_managed_copy_upload.additive.sql
-- forward-lock-budget: access-exclusive 1
-- A managed Home Assistant upload can outlive its caller. A key change
-- must see an admitted write even before the provider can list it.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE stack_backup_stores
    ADD COLUMN copies_write_until timestamptz;
