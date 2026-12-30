-- 269_former_copy_release.additive.sql
-- forward-lock-budget: access-exclusive 1
--
-- When the Home Assistant copies in a store that ends may be deleted
-- (D-2026-12-29-03, platform-m09kf.17.6.29). Without a release they stay.
--
--   copies_release_token       the access the store had when the release was made; a
--                              store that is set up again has another one
--   copies_release_owner_hash  of the home and the person whose account is erased; it
--                              names nobody
--   copies_erasure_request     the confirmed order that erases the account
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE stack_home_restores
    ADD COLUMN copies_release_token text NOT NULL DEFAULT '',
    ADD COLUMN copies_release_owner_hash text NOT NULL DEFAULT '',
    ADD COLUMN copies_erasure_request text NOT NULL DEFAULT '';
