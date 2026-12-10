-- 225_journey_d_guard_admission.additive.sql
--
-- Journey D's fresh-tenant Guard admission reader (platform-7rni.6.17.1.4).
-- The paid journey registers a new person and organization each run, so no
-- standing shared Guard can execute it. Homelab must therefore keep its own
-- record of the Guard that tenant executed through - the managed runtime
-- admission behind the server the run used, the Guard serving it, the native
-- decisions it took and the release the server observed - and return it after
-- Cloud cancels and deletes that customer.
--
-- One row per correlation, and nothing else. The row holds no tenant
-- identifier, no personal data and no credential: only the opaque references
-- Cloud signed (h-<24 hex>), Homelab's own opaque lease/Guard/server
-- references and closed state names. Row security is deliberately absent for
-- the same reason as journey_d_observations (migration 224): there is no
-- tenant-scoped row to protect. Every tenant-scoped read (lease, runtime
-- server, action cards) happens inside the person's own tenant transaction
-- before the row is written.
--
-- Retention: 14 days, the same window the correlated server read and Gateway's
-- correlated auth audit keep. The writer prunes expired rows on every write.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

CREATE TABLE journey_d_guard_admissions (
    correlation_id text PRIMARY KEY,
    candidate_id   text NOT NULL CHECK (candidate_id ~ '^beta-[0-9]{4}-[0-9]{2}-[0-9]{2}\.[1-9][0-9]{0,5}$'),
    -- Cloud's continuation declares the candidate and correlation; it declares
    -- the Cloud run where it has one to declare, so an empty value is a binding
    -- that claims no Cloud run rather than a missing selector.
    cloud_run_id   text NOT NULL CHECK (cloud_run_id = '' OR cloud_run_id ~ '^[1-9][0-9]{0,19}$'),
    person_ref     text NOT NULL CHECK (person_ref ~ '^h-[a-f0-9]{24}$'),
    tenant_ref     text NOT NULL CHECK (tenant_ref ~ '^h-[a-f0-9]{24}$'),
    observed_at    timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    payload_json   jsonb NOT NULL
);

-- One fresh person and tenant may hold several correlations; the writer looks
-- the binding up by the references it can compute from its own tenant scope.
CREATE INDEX idx_journey_d_guard_admissions_identity
    ON journey_d_guard_admissions (person_ref, tenant_ref, observed_at DESC);

COMMENT ON TABLE journey_d_guard_admissions IS
    'Journey D fresh-tenant Guard admission: opaque refs plus closed admission facts, 14-day retention, no tenant data.';
