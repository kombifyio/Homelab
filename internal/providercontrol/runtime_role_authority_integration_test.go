package providercontrol

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
)

func TestNativeAdmissionIntegrationRestrictedRoleUsesOnlyBoundedTenantDiscovery(t *testing.T) {
	adminDatabase := openNativeAdmissionIntegrationDB(t)
	seedNativeAdmissionCredentialHandle(t, adminDatabase)
	runtimeDatabase := openRestrictedNativeAdmissionRuntimeDB(t, adminDatabase)

	var runtimeRole, schemaName string
	if err := runtimeDatabase.QueryRowContext(t.Context(), `SELECT current_user, current_schema()`).Scan(
		&runtimeRole,
		&schemaName,
	); err != nil {
		t.Fatalf("load restricted runtime identity: %v", err)
	}
	quotedRole := pgx.Identifier{runtimeRole}.Sanitize()
	quotedSchema := pgx.Identifier{schemaName}.Sanitize()
	for _, function := range []string{
		"provider_control_list_runnable_tenants(text,integer)",
		"provider_control_runtime_authority()",
	} {
		// #nosec G202 -- schema/role identifiers are read from the isolated test
		// connections and quoted; function signatures are fixed constants.
		statement := "GRANT EXECUTE ON FUNCTION " + quotedSchema + "." + function + " TO " + quotedRole
		if _, err := adminDatabase.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("grant bounded runtime function %s: %v", function, err)
		}
	}

	profiles, err := NewPostgresCatalogExecutionProfileResolver(runtimeDatabase)
	if err != nil {
		t.Fatalf("create restricted catalog resolver: %v", err)
	}
	admission, _ := newNativeAdmissionIntegrationServiceWithResolver(
		t,
		runtimeDatabase,
		profiles,
		staticAdmissionCapacityPolicy{grant: ownerLimitedCapacityGrant("owner-1", 100)},
	)
	request := nativeProvisionAdmissionFixture()
	request.Lease.Subject.ID = request.TenantID
	request.Lease.Metadata = map[string]string{runtimeOfferingMetadataKey: "monthly-runtime-standard"}
	if _, err := admission.AdmitProvision(t.Context(), request); err != nil {
		t.Fatalf("restricted native admission: %v", err)
	}

	ledger, err := NewPostgresLedger(runtimeDatabase, nil)
	if err != nil {
		t.Fatalf("NewPostgresLedger: %v", err)
	}
	page, err := ledger.ListRunnableTenants(t.Context(), "", 10)
	if err != nil {
		t.Fatalf("bounded tenant discovery: %v", err)
	}
	if len(page.TenantIDs) != 1 || page.TenantIDs[0] != request.TenantID || page.NextCursor != "" {
		t.Fatalf("bounded tenant page = %#v, want only %q", page, request.TenantID)
	}
	if _, err := runtimeDatabase.ExecContext(t.Context(), `
		SELECT tenant_id
		FROM provider_control_list_runnable_tenants('', NULL)
	`); err == nil {
		t.Fatal("NULL runnable-tenant limit bypassed the hard bound")
	}

	var rawOperationCount int
	if err := runtimeDatabase.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM provider_operations`).Scan(&rawOperationCount); err != nil {
		t.Fatalf("raw FORCE-RLS operation read: %v", err)
	}
	if rawOperationCount != 0 {
		t.Fatalf("unscoped runtime role saw %d raw provider operations", rawOperationCount)
	}
	if _, err := runtimeDatabase.ExecContext(t.Context(), `
		INSERT INTO provider_control_runnable_tenants (tenant_id, runnable_operation_count)
		VALUES ('injected-tenant', 1)
	`); err == nil {
		t.Fatal("runtime role injected a raw runnable-tenant directory row")
	}
	if _, err := runtimeDatabase.QueryContext(t.Context(), `
		SELECT tenant_id
		FROM provider_incident_list_tenant_ids()
	`); err == nil {
		t.Fatal("runtime role executed provider incident tenant enumerator")
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("runtime incident tenant enumerator error = %v, want SQLSTATE 42501", err)
		}
	}

	for _, function := range []struct {
		name    string
		allowed bool
	}{
		{name: fmt.Sprintf("%s.provider_control_list_runnable_tenants(text,integer)", quotedSchema), allowed: true},
		{name: fmt.Sprintf("%s.provider_control_runtime_authority()", quotedSchema), allowed: true},
		{name: fmt.Sprintf("%s.provider_incident_list_tenant_ids()", quotedSchema), allowed: false},
		{name: fmt.Sprintf("%s.provider_execution_immutable_update()", quotedSchema), allowed: false},
		{name: fmt.Sprintf("%s.provider_execution_claim_credential_guard()", quotedSchema), allowed: false},
	} {
		var allowed bool
		if err := runtimeDatabase.QueryRowContext(t.Context(), `
			SELECT pg_catalog.has_function_privilege(current_user, $1, 'EXECUTE')
		`, function.name).Scan(&allowed); err != nil {
			t.Fatalf("inspect function privilege %s: %v", function.name, err)
		}
		if allowed != function.allowed {
			t.Fatalf("function %s executable = %v, want %v", function.name, allowed, function.allowed)
		}
	}
}

type perOwnerLimitedCapacityPolicy struct {
	limit int
}

func (p perOwnerLimitedCapacityPolicy) ResolveCapacity(_ context.Context, req CapacityPolicyRequest) (CapacityGrant, error) {
	return ownerLimitedCapacityGrant(req.OwnerSubjectID, p.limit), nil
}

func TestNativeAdmissionIntegrationDailyCreateExceptions(t *testing.T) {
	named := func(tenantID, ownerID string, limit int) []ManagedDailyCreateException {
		return []ManagedDailyCreateException{{TenantID: tenantID, OwnerSubjectID: ownerID, DailyCreateLimit: limit}}
	}
	noRamp := func(exceptions []ManagedDailyCreateException) AbuseGuardrails {
		guardrails := DefaultAbuseGuardrails()
		guardrails.NewAccountRampWindow = 0
		guardrails.DailyCreateExceptions = exceptions
		return guardrails
	}
	withRamp := DefaultAbuseGuardrails()
	withRamp.DailyCreateExceptions = named("tenant-1", "owner-1", 2)
	killSwitch := noRamp(named("tenant-1", "owner-1", 2))
	killSwitch.CreateDisabled = true

	for _, tc := range []struct {
		name       string
		guardrails AbuseGuardrails
		admitted   int
		guardrail  string
		limit      int
	}{
		{"named account admits up to its limit", noRamp(named("tenant-1", "owner-1", 2)), 2, abuseGuardrailDaily, 2},
		{"other owner in the same tenant is named", noRamp(named("tenant-1", "owner-2", 4)), 1, abuseGuardrailDaily, 1},
		{"same owner subject in another tenant is named", noRamp(named("tenant-2", "owner-1", 4)), 1, abuseGuardrailDaily, 1},
		{"empty configuration", noRamp(nil), 1, abuseGuardrailDaily, 1},
		{"kill switch denies the named account", killSwitch, 0, abuseGuardrailKillSwitch, 0},
		{"new-account ramp still applies to the named account", withRamp, 1, abuseGuardrailNewAccount, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adminDatabase := openNativeAdmissionIntegrationDB(t)
			seedNativeAdmissionCredentialHandle(t, adminDatabase)
			runtimeDatabase := openRestrictedNativeAdmissionRuntimeDB(t, adminDatabase)
			profiles, err := NewPostgresCatalogExecutionProfileResolver(runtimeDatabase)
			if err != nil {
				t.Fatalf("create restricted catalog resolver: %v", err)
			}
			admission, _ := newNativeAdmissionIntegrationServiceWithResolver(
				t, runtimeDatabase, profiles, perOwnerLimitedCapacityPolicy{limit: 100},
			)
			if admission.guardrails, err = tc.guardrails.normalize(); err != nil {
				t.Fatalf("normalize guardrails: %v", err)
			}
			request := func(slot string) NativeProvisionAdmissionRequest {
				req := nativeProvisionAdmissionFixture()
				req.Lease.Subject.ID = req.TenantID
				req.Lease.Metadata = map[string]string{runtimeOfferingMetadataKey: "monthly-runtime-standard"}
				if slot != "" {
					req.RuntimeSlotKey = slot
					req.RuntimeSlotID = DeriveManagedRuntimeSlotID(req.TenantID, req.Server.StackID, slot)
					req.RuntimeServerID = "server-" + slot
					req.Lease.ID = vmlease.LeaseID("lease-" + slot)
					req.IdempotencyKey = "idem-" + slot
					req.DesiredSpecRef = "desired-spec://homelab/leases/lease-" + slot + "/revisions/1"
					req.Server.Name = "native-runtime-" + slot
				}
				return req
			}
			slots := []string{"", "secondary", "third", "fourth", "fifth"}
			for index := 0; index < tc.admitted; index++ {
				if _, err := admission.AdmitProvision(t.Context(), request(slots[index])); err != nil {
					t.Fatalf("admission %d: %v", index+1, err)
				}
				// The exact idempotency replay neither counts nor is denied.
				if _, err := admission.AdmitProvision(t.Context(), request(slots[index])); err != nil {
					t.Fatalf("replay of admission %d: %v", index+1, err)
				}
			}
			_, err = admission.AdmitProvision(t.Context(), request(slots[tc.admitted]))
			var denial *ManagedRuntimeAbuseGuardrailError
			if !errors.As(err, &denial) || denial.Guardrail != tc.guardrail || denial.Limit != tc.limit {
				t.Fatalf("admission %d = %v (%#v); want %s denial with limit %d", tc.admitted+1, err, denial, tc.guardrail, tc.limit)
			}
			if tc.admitted > 0 {
				if _, err := admission.AdmitProvision(t.Context(), request(slots[0])); err != nil {
					t.Fatalf("replay after the denial: %v", err)
				}
			}
		})
	}
}
