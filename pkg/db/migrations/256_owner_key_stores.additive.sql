-- 256_owner_key_stores.additive.sql
--
-- What a home still needs to know about the stores of its copies once their key
-- changed hands (platform-7rni.10.67, D-2026-12-22-14 condition 3).
--
-- stack_home_restores, one former store per row:
--   store_owner_key  kombify cannot open it: only the Owner's recovery key can.
--                    Such a store does not end with a change of the key; it is
--                    also the one of a server that has lost its key.
--   store_given_up   empty it even if the home has no other copy: the plan, the
--                    home or the account ended, or another store took over.
--                    Without it the sweep keeps a store past its date until the
--                    home's present one holds a complete copy.
--   store_copied     false when no finished copy in it was ever recorded; copy_at
--                    and home_record_at then say nothing.
--
-- stack_backup_stores, the one read access an Owner has to the copies only they
-- can open. Its secret is never stored; the provider ends it at the date too.
--   own_access_token_id, own_access_expires_at   the access that works now
--   own_access_claimed_at                        when the last one was asked for
SET LOCAL lock_timeout = '5s';

ALTER TABLE stack_home_restores
    ADD COLUMN store_owner_key boolean NOT NULL DEFAULT false,
    ADD COLUMN store_given_up boolean NOT NULL DEFAULT false,
    ADD COLUMN store_copied boolean NOT NULL DEFAULT true;

ALTER TABLE stack_backup_stores
    ADD COLUMN own_access_token_id text NOT NULL DEFAULT '',
    ADD COLUMN own_access_expires_at timestamptz,
    ADD COLUMN own_access_claimed_at timestamptz;
