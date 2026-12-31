-- 276_guard_key_continuity.additive.sql
-- forward-lock-budget: access-exclusive 2
-- A routine renewal of the Guard key keeps the server's pairing at Connect, an
-- emergency replacement never does. key_reset counts the replacements in the
-- same transaction that changes the key; the reach row carries it, the first
-- binding generation of the current pairing (0: not known yet) with a mark that
-- its beginning was seen, the enrollment Connect confirmed last
-- ("pairing.reset"; "~pairing.reset#send": sent, not confirmed) and the enrollment whose
-- beginning Connect still has to be told.
SET LOCAL lock_timeout = '5s';

ALTER TABLE worker_identities
    ADD COLUMN IF NOT EXISTS key_reset bigint NOT NULL DEFAULT 0;

ALTER TABLE guard_reach_states
    ADD COLUMN IF NOT EXISTS key_reset bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS paired_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS pairing_seen boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS connect_enrollment text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS connect_break text NOT NULL DEFAULT '';
