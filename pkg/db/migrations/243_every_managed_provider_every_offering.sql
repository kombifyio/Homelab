-- Every managed provider carries every offering.
--
-- The active catalogue gains the Centron Large row and the three Google Cloud
-- rows. Every active row is copied unchanged, so running servers keep their
-- exact execution profile. The adapter pins equal the build that ships this
-- migration.
--
-- Three provider lists admit 'gcp': the capacity reservation, the absence
-- observation and the execution claim guard. The changes only widen: every row
-- an older binary writes stays admitted while revisions overlap.
--
-- Alone this migration takes 2 tables. A database that also still misses 241
-- and 242 takes all three in one batch, 9 tables.
-- forward-lock-budget: access-exclusive 9
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';
SET LOCAL search_path = pg_catalog, public;

ALTER TABLE managed_runtime_capacity_reservations
    DROP CONSTRAINT managed_runtime_capacity_reservations_provider_id_check,
    ADD CONSTRAINT managed_runtime_capacity_reservations_provider_id_check
        CHECK (provider_id IN ('ionos', 'centron', 'gcp'));

ALTER TABLE provider_absence_observations
    DROP CONSTRAINT provider_absence_observations_provider_id_check,
    ADD CONSTRAINT provider_absence_observations_provider_id_check
        CHECK (provider_id IN ('ionos', 'centron', 'gcp', 'proxmox'));

-- Body of migration 206; only the provider list changes.
CREATE OR REPLACE FUNCTION public.managed_runtime_capacity_execution_claim_guard()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    operation_kind text;
    operation_lease_id text;
    operation_schema_version text;
    operation_execution_authority text;
    operation_generation_id text;
    operation_provider_id text;
    operation_profile_provider_id text;
BEGIN
    IF NEW.state IS DISTINCT FROM 'active' THEN
        RETURN NEW;
    END IF;

    SELECT
        operation.operation,
        operation.lease_id,
        operation.command_json->>'schema_version',
        operation.command_json->>'execution_authority',
        operation.command_json #>> '{command,resource_generation_id}',
        operation.command_json #>> '{command,provider_id}',
        operation.command_json #>> '{execution_profile,provider_id}'
    INTO
        operation_kind,
        operation_lease_id,
        operation_schema_version,
        operation_execution_authority,
        operation_generation_id,
        operation_provider_id,
        operation_profile_provider_id
    FROM provider_operations AS operation
    WHERE operation.tenant_id = NEW.tenant_id
      AND operation.operation_id = NEW.operation_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'provider execution claim has no durable operation'
            USING ERRCODE = '55000';
    END IF;
    IF operation_provider_id = 'proxmox' THEN
        IF NOT substrate_guest_custody_valid(NEW.tenant_id, operation_lease_id, operation_generation_id, NEW.operation_id) THEN
            RAISE EXCEPTION 'substrate execution requires exact guest custody' USING ERRCODE='55000';
        END IF;
        RETURN NEW;
    END IF;
    IF operation_kind NOT IN ('provision', 'reconcile') THEN
        RETURN NEW;
    END IF;
    IF operation_schema_version IS NULL
       OR operation_schema_version NOT IN (
            'techstack.provider-control-operation/v1',
            'homelab.provider-control-operation/v1'
       )
       OR operation_execution_authority IS NULL
       OR operation_execution_authority NOT IN (
            'techstack_provider_control',
            'homelab_provider_control'
       )
       OR operation_provider_id NOT IN ('ionos', 'centron', 'gcp')
       OR operation_profile_provider_id IS DISTINCT FROM operation_provider_id THEN
        RAISE EXCEPTION 'provider execution claim is blocked by missing native managed runtime capacity authority'
            USING ERRCODE = '55000';
    END IF;

    PERFORM 1
    FROM managed_runtime_capacity_reservations AS reservation
    WHERE reservation.tenant_id = NEW.tenant_id
      AND reservation.lease_id = operation_lease_id
      AND reservation.resource_generation_id::text = operation_generation_id
      AND reservation.provider_id = operation_provider_id
      AND reservation.reservation_origin IN ('native_admission', 'support_replacement_temporary')
      AND reservation.reservation_mode IN ('limited', 'unlimited')
      AND reservation.policy_source IN (
          'edge_v2_entitlement+signed_budget:cloud.runtime.credits#managed_servers',
          'static_release_manifest:selfhost-oss',
          'support_replacement:ionos_memory_cube_s/v1'
      )
      AND (
          operation_kind <> 'provision'
          OR reservation.operation_id = NEW.operation_id
      );
    IF NOT FOUND THEN
        RAISE EXCEPTION 'provider execution claim is blocked by missing native managed runtime capacity authority'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION public.managed_runtime_capacity_execution_claim_guard() FROM PUBLIC;

INSERT INTO provider_catalog_versions (catalog_version, status)
VALUES ('managed-vps-2026-12-21.1', 'draft');

INSERT INTO provider_catalog_profiles (
    catalog_version, provider_id, adapter_id, credential_mode,
    runtime_profile_id, offering_id, can_pause, stop_effect, can_recreate,
    capability_snapshot, provision_dispatch_mode, adapter_manifest_hash
)
SELECT
    'managed-vps-2026-12-21.1', profile.provider_id, profile.adapter_id,
    profile.credential_mode, profile.runtime_profile_id, profile.offering_id,
    profile.can_pause, profile.stop_effect, profile.can_recreate,
    profile.capability_snapshot, profile.provision_dispatch_mode, profile.adapter_manifest_hash
FROM provider_catalog_profiles AS profile
JOIN provider_catalog_versions AS version USING (catalog_version)
WHERE version.status = 'active';

INSERT INTO provider_catalog_profiles (
    catalog_version, provider_id, adapter_id, credential_mode,
    runtime_profile_id, offering_id, can_pause, stop_effect, can_recreate,
    capability_snapshot, provision_dispatch_mode, adapter_manifest_hash
)
SELECT
    catalog_version, provider_id, adapter_id, credential_mode,
    'centron-ccloud-managed-vps-large', 'monthly-runtime-large',
    can_pause, stop_effect, can_recreate,
    capability_snapshot, provision_dispatch_mode, adapter_manifest_hash
FROM provider_catalog_profiles
WHERE catalog_version = 'managed-vps-2026-12-21.1'
  AND provider_id = 'centron'
  AND offering_id = 'monthly-runtime-premium';

INSERT INTO provider_catalog_profiles (
    catalog_version, provider_id, adapter_id, credential_mode,
    runtime_profile_id, offering_id, can_pause, stop_effect, can_recreate,
    capability_snapshot, provision_dispatch_mode, adapter_manifest_hash
)
SELECT
    'managed-vps-2026-12-21.1', 'gcp', 'gcp-compute-v1', 'managed',
    machine.runtime_profile_id, machine.offering_id,
    -- Compute Engine stops and starts the same instance; its disk, its static
    -- address and its resource generation persist.
    true, 'pause', true,
    jsonb_build_object(
        'regions', jsonb_build_array('europe-west3'),
        'instance_types', jsonb_build_array(machine.instance_type),
        'architectures', jsonb_build_array('amd64'),
        'network', jsonb_build_object(
            'ipv4', true, 'ipv6', false, 'private_network', false, 'floating_ip', false,
            'managed_bootstrap', jsonb_build_object(
                'control_plane_egress', 'https',
                'dns_resolution', true,
                'public_ipv4', true,
                'ssh_ingress_port', 22,
                'host_firewall', 'ssh_only'
            )
        ),
        'storage', jsonb_build_object(
            'volume_types', jsonb_build_array('pd-balanced'),
            'snapshots', false, 'online_resize', false
        )
    ),
    'at_most_once_dispatch_manual_reconcile',
    'sha256:d86a8f383ebe006bd84b53746ad0bed228942d41e160da6a7d5e163f25afd266'
FROM (
    VALUES
        ('gcp-managed-vps-standard', 'monthly-runtime-standard', 'e2-standard-2'),
        ('gcp-managed-vps-premium', 'monthly-runtime-premium', 'e2-custom-4-8192'),
        ('gcp-managed-vps-large', 'monthly-runtime-large', 'e2-custom-8-16384')
) AS machine(runtime_profile_id, offering_id, instance_type);

DO $$
DECLARE
    missing text;
BEGIN
    -- Fail closed when a previously active profile was lost or changed.
    IF EXISTS (
        SELECT provider_id, adapter_id, credential_mode, runtime_profile_id,
               offering_id, can_pause, stop_effect, can_recreate,
               capability_snapshot, provision_dispatch_mode, adapter_manifest_hash
        FROM provider_catalog_profiles
        JOIN provider_catalog_versions AS version USING (catalog_version)
        WHERE version.status = 'active'
        EXCEPT
        SELECT provider_id, adapter_id, credential_mode, runtime_profile_id,
               offering_id, can_pause, stop_effect, can_recreate,
               capability_snapshot, provision_dispatch_mode, adapter_manifest_hash
        FROM provider_catalog_profiles
        WHERE catalog_version = 'managed-vps-2026-12-21.1'
    ) THEN
        RAISE EXCEPTION 'the provider catalogue successor must preserve every active profile exactly';
    END IF;

    SELECT string_agg(provider.provider_id || '/' || offering.offering_id, ', ')
    INTO missing
    FROM (VALUES
        ('ionos', 'ionos-cloudapi-v6', 'sha256:640fcf4852e807ed28fa571bdad0ff2b7a21d74a4be975f2729ca5c6e3aef8ad'),
        ('centron', 'centron-ccloud-v1', 'sha256:60d1f207bb4a9fd8ec1b07c50d5f799dcf09643014343412d3928e282701b1ae'),
        ('gcp', 'gcp-compute-v1', 'sha256:d86a8f383ebe006bd84b53746ad0bed228942d41e160da6a7d5e163f25afd266')
    ) AS provider(provider_id, adapter_id, adapter_manifest_hash)
    CROSS JOIN (VALUES
        ('monthly-runtime-standard'), ('monthly-runtime-premium'), ('monthly-runtime-large')
    ) AS offering(offering_id)
    WHERE (
        SELECT count(*) FROM provider_catalog_profiles AS profile
        WHERE profile.catalog_version = 'managed-vps-2026-12-21.1'
          AND profile.provider_id = provider.provider_id
          AND profile.offering_id = offering.offering_id
          AND profile.adapter_id = provider.adapter_id
          AND profile.adapter_manifest_hash = provider.adapter_manifest_hash
          AND profile.credential_mode = 'managed'
          AND profile.provision_dispatch_mode = 'at_most_once_dispatch_manual_reconcile'
          AND profile.can_pause AND profile.stop_effect = 'pause' AND profile.can_recreate
    ) <> 1;
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'every managed provider must carry every offering exactly once, missing: %', missing;
    END IF;
END;
$$;

UPDATE provider_catalog_versions
SET status = 'retired', retired_at = clock_timestamp()
WHERE status = 'active';

UPDATE provider_catalog_versions
SET status = 'active', activated_at = clock_timestamp()
WHERE catalog_version = 'managed-vps-2026-12-21.1' AND status = 'draft';
