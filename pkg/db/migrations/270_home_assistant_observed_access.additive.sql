-- 270 marks the first rollout in which every writer of an observed
-- installation uses a scoped local read. A running revision with 269
-- can still write the former attachment, so only contract 270 clears it.
-- forward-lock-budget: access-exclusive 1
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

COMMENT ON COLUMN public.home_assistant_owner_bindings.token_enc IS
    'Encrypted access for managed Home Assistant only. Observed installations use a separate owner-approved local read.';
