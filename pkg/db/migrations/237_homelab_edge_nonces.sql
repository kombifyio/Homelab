SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';

-- Edge admission precedes tenant resolution. Only the opaque key-id/nonce
-- pair and its expiry are stored, never an identity or the signed request.
CREATE TABLE public.homelab_edge_nonces (
    nonce_key text PRIMARY KEY,
    expires_at timestamptz NOT NULL
);
CREATE INDEX homelab_edge_nonces_expiry ON public.homelab_edge_nonces (expires_at);

ALTER TABLE public.homelab_edge_nonces ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.homelab_edge_nonces FORCE ROW LEVEL SECURITY;
-- Both hosted logins must match the migration capability inventory.
-- Only the HTTP login passes the policies. Native installs may lack both.
DO $$ BEGIN
    IF to_regrole('techstack_application') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE (expires_at), DELETE ON public.homelab_edge_nonces TO techstack_application;
    END IF;
    IF to_regrole('techstack_runtime_system') IS NOT NULL THEN
        GRANT SELECT, INSERT, UPDATE (expires_at), DELETE ON public.homelab_edge_nonces TO techstack_runtime_system;
    END IF;
END $$;

CREATE POLICY nonce_read ON public.homelab_edge_nonces FOR SELECT
    USING (session_user = 'techstack_application');
CREATE POLICY nonce_claim ON public.homelab_edge_nonces FOR INSERT
    WITH CHECK (session_user = 'techstack_application' AND expires_at > statement_timestamp());
CREATE POLICY nonce_reclaim ON public.homelab_edge_nonces FOR UPDATE
    USING (session_user = 'techstack_application' AND expires_at <= statement_timestamp())
    WITH CHECK (session_user = 'techstack_application' AND expires_at > statement_timestamp());
CREATE POLICY nonce_purge ON public.homelab_edge_nonces FOR DELETE
    USING (session_user = 'techstack_application' AND expires_at <= statement_timestamp());
