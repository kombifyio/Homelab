-- 271_retained_read_access.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- Separates personal retained Home Assistant copy downloads from the Owner's
-- 7-day copy-key read access on stack_backup_stores (platform-m09kf.17.6.32,
-- ADR-041). Both stay bound to the store row so every transition ends both,
-- while neither blocks nor invalidates the other.
--
--   retained_read_token_id    active read-only token for a retained HA download
--   retained_read_expires_at  when that token ends at the provider
--   retained_read_claimed_at  in-flight claim and pause fence for retained reads
--   retained_read_binding     hash of the owner and store at issue
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE stack_backup_stores
    ADD COLUMN retained_read_token_id text NOT NULL DEFAULT '',
    ADD COLUMN retained_read_expires_at timestamptz,
    ADD COLUMN retained_read_claimed_at timestamptz,
    ADD COLUMN retained_read_binding text NOT NULL DEFAULT '';
