-- 224_journey_d_observations.additive.sql
--
-- Journey D's correlated server read (platform-7rni.6.17.1.3). Homelab must
-- prove its own execution and verification for the fresh paid customer with
-- its own service identity, after Cloud cancels and deletes that customer.
--
-- Two rows per correlation, and nothing else:
--   binding  - what the fresh person's own authenticated request declared:
--              the candidate, the original Cloud run and the two opaque
--              references (h-<24 hex>) Cloud signed for that person and tenant.
--   action   - one terminal governed action card of that person's tenant, as
--              the typed step receipt (homelab.ril-action-step-receipt/v1) plus
--              the sanitized RIL workflow audit of the same card.
--
-- Row security: deliberately none. The table stores no tenant identifier, no
-- personal data and no credential - only opaque references, Homelab's own
-- opaque card/execution/trace identities and the product's public-safe step
-- receipt. It is therefore readable by the machine reader route alone
-- (caller homelab-operations, scope homelab:journey-d-read), which admits one
-- correlation at a time and returns nothing for an index it cannot bind.
-- Everything tenant-scoped (counts, card, workflow run) is read inside the
-- tenant transaction of the person whose references the binding carries.
--
-- Retention: 14 days, the same window Gateway's correlated auth audit keeps.
-- The writer prunes the expired rows of the person it writes for.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE journey_d_observations (
    correlation_id text NOT NULL,
    kind           text NOT NULL CHECK (kind IN ('binding', 'action')),
    candidate_id   text NOT NULL CHECK (candidate_id ~ '^beta-[0-9]{4}-[0-9]{2}-[0-9]{2}\.[1-9][0-9]{0,5}$'),
    -- Cloud's continuation always declares the candidate and correlation; it
    -- declares the Cloud run where it has one to declare, so an empty value is
    -- a binding that claims no Cloud run rather than a missing selector.
    cloud_run_id   text NOT NULL CHECK (cloud_run_id = '' OR cloud_run_id ~ '^[1-9][0-9]{0,19}$'),
    person_ref     text NOT NULL CHECK (person_ref ~ '^h-[a-f0-9]{24}$'),
    tenant_ref     text NOT NULL CHECK (tenant_ref ~ '^h-[a-f0-9]{24}$'),
    observed_at    timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    payload_json   jsonb NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (correlation_id, kind)
);

-- One fresh person and tenant may hold several correlations; the writer looks
-- the binding up by the references it can compute from its own tenant scope.
CREATE INDEX idx_journey_d_observations_identity
    ON journey_d_observations (person_ref, tenant_ref, observed_at DESC);

COMMENT ON TABLE journey_d_observations IS
    'Journey D correlated server read: opaque refs plus the product step receipt, 14-day retention, no tenant data.';
