-- kombify:contract objects=public.home_assistant_owner_bindings
-- No running writer needs native access on observed rows (platform-m09kf.17.1.10).
-- Keep enrollment history and managed attachments. Operator files, owner
-- wallets and the separate local-read grants are outside this table.
SET LOCAL lock_timeout = '5s';

-- FORCE RLS also applies to the migration role. Only this transaction can
-- use the temporary policy. The constraint and the cleanup commit together.
CREATE POLICY clear_observed_access ON public.home_assistant_owner_bindings
    FOR ALL TO CURRENT_USER
    USING (management_scope = 'observed')
    WITH CHECK (management_scope = 'observed');

UPDATE public.home_assistant_owner_bindings
SET token_enc = NULL, endpoint = NULL, lease_id = NULL,
    configure_granted = false, settings_json = '{}'::jsonb
WHERE management_scope = 'observed'
  AND (token_enc IS NOT NULL OR endpoint IS NOT NULL OR lease_id IS NOT NULL
       OR configure_granted OR settings_json <> '{}'::jsonb);

DROP POLICY clear_observed_access ON public.home_assistant_owner_bindings;

ALTER TABLE public.home_assistant_owner_bindings
    ADD CONSTRAINT observed_binding_has_no_native_access
    CHECK (management_scope <> 'observed' OR (
        token_enc IS NULL AND endpoint IS NULL AND lease_id IS NULL
        AND NOT configure_granted AND settings_json = '{}'::jsonb
    ));
