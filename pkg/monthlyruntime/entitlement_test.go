package monthlyruntime

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

type monthlyRuntimeActionEntitlementLease struct {
	LeaseAuthority
	record vmleases.LeaseInventoryRecord
}

func (lease monthlyRuntimeActionEntitlementLease) GetInventory(context.Context, string, vmlease.LeaseID) (*vmleases.LeaseInventoryRecord, error) {
	return &lease.record, nil
}

func (lease monthlyRuntimeActionEntitlementLease) ListInventoryByTenant(context.Context, string) ([]vmleases.LeaseInventoryRecord, error) {
	return []vmleases.LeaseInventoryRecord{lease.record}, nil
}

type monthlyRuntimeActionReconciler struct{ DurableReconciliationEnqueuer }

func (monthlyRuntimeActionReconciler) DurableReconciliationReady() bool { return true }

type monthlyRuntimeActionEntitlementPower struct {
	PowerController
	request PowerRequest
}

func (power *monthlyRuntimeActionEntitlementPower) RequestPower(_ context.Context, request PowerRequest) (PowerOperation, error) {
	power.request = request
	return PowerOperation{Status: "succeeded", DesiredPowerState: request.State}, nil
}

func TestManagedRuntimeLeaseExitDoesNotDependOnEntitlement(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "production")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "")
	checkError := errors.New("entitlement authority unavailable")
	for _, testcase := range []struct {
		name        string
		action      serverruntime.RuntimeAction
		active      bool
		legacy      bool
		otherUser   bool
		entitlement error
		wantError   error
		wantStop    bool
	}{
		{name: "lapsed lease and unreadable entitlement", action: serverruntime.RuntimeActionStop, entitlement: checkError, wantStop: true},
		{name: "active lease and denied entitlement", action: serverruntime.RuntimeActionStop, active: true, wantStop: true},
		{name: "start still needs entitlement", action: serverruntime.RuntimeActionStart, active: true, entitlement: checkError, wantError: checkError},
		{name: "start still needs active lease", action: serverruntime.RuntimeActionStart, wantError: ErrExecutionAuthorityInactive},
		{name: "other user cannot stop", action: serverruntime.RuntimeActionStop, otherUser: true, wantError: ErrForbidden},
		{name: "non-native lease cannot stop", action: serverruntime.RuntimeActionStop, legacy: true, wantError: ErrExecutionAuthorityInactive},
		{name: "lapsed lease can enter decommission", action: serverruntime.RuntimeActionDecommission, entitlement: checkError},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			now := time.Now()
			lease := monthlyRuntimeActionEntitlementLease{record: vmleases.LeaseInventoryRecord{
				AuthorityState: vmleases.LeaseAuthorityStateNativeInactive, ExecutionAuthority: vmleases.LeaseExecutionAuthorityHomelabProviderControl,
				Lease: vmlease.Lease{
					ID: "lease-exit-test", Subject: vmlease.Subject{ID: "owner", Kind: vmlease.SubjectUser, OrgID: "tenant"},
					Resource: vmlease.ResourceRef{ProviderID: ProviderCentron}, DesiredState: vmlease.DesiredStateRunning,
					ValidUntil: now.Add(-time.Hour),
					Metadata: map[string]string{
						MetadataKeyRuntimeLane: serverruntime.RuntimeLaneMonthly, MetadataKeyRuntimeOfferingID: string(serverruntime.RuntimeOfferingStandard),
						"runtime_enrollment_status": enrollmentStatusEnrolled,
					},
				},
			}}
			if testcase.active {
				lease.record.AuthorityState = vmleases.LeaseAuthorityStateNativeActive
				lease.record.Lease.ValidUntil = now.Add(time.Hour)
			} else {
				delete(lease.record.Lease.Metadata, "runtime_enrollment_status")
			}
			if testcase.legacy {
				lease.record.ExecutionAuthority = vmleases.LeaseExecutionAuthorityLegacySimulate
				lease.record.AuthorityState = vmleases.LeaseAuthorityStateLegacyQuarantined
			}
			userID := "owner"
			if testcase.otherUser {
				userID = "other"
			}
			checker := &managedRuntimeEntitlementChecker{err: testcase.entitlement}
			power := &monthlyRuntimeActionEntitlementPower{}
			service := &Service{Leases: lease, Runtime: &NativeRuntimeClient{}, Features: checker, Power: power}
			request := ActionRequest{Action: testcase.action, TenantID: "tenant", UserID: userID, LeaseID: lease.record.Lease.ID}
			if testcase.action == serverruntime.RuntimeActionDecommission {
				_, authorized, _, err := service.loadAuthorizedActionLease(context.Background(), request)
				if err != nil {
					t.Fatal(err)
				}
				if err := service.ensureActionFeatures(context.Background(), request, *authorized); err != nil || checker.calls != 0 {
					t.Fatalf("decommission: err=%v entitlement calls=%d", err, checker.calls)
				}
				return
			}
			prepared, err := service.prepareAction(context.Background(), request)
			if !errors.Is(err, testcase.wantError) {
				t.Fatalf("prepareAction error = %v, want %v", err, testcase.wantError)
			}
			if testcase.legacy {
				// An account erasure cannot tear this lease down either. Its log
				// line needs a reason that names no lease.
				service.Reconcile = monthlyRuntimeActionReconciler{}
				_, err := service.DecommissionErasedSubjectLeases(context.Background(), "tenant", "owner", "service:erasure", "00000000-0000-4000-8000-000000000001")
				var refusal *ErasureLeaseRefusal
				if !errors.As(err, &refusal) || refusal.RefusalReason() != "execution_authority_legacy" || !errors.Is(err, ErrExecutionAuthorityInactive) {
					t.Fatalf("erasure refusal = %v", err)
				}
			}
			if !testcase.wantStop {
				return
			}
			response, handled, err := service.day2Action(context.Background(), request, prepared)
			if err != nil || !handled || power.request.State != PowerStateStopped || power.request.OwnerID != "owner" || checker.calls != 0 {
				t.Fatalf("stop: response=%+v handled=%t err=%v power=%+v entitlement calls=%d", response, handled, err, power.request, checker.calls)
			}
			if !testcase.active && response.LeaseState != "expired" {
				t.Fatalf("lapsed lease state = %q, want expired", response.LeaseState)
			}
		})
	}
}

type managedRuntimeEntitlementChecker struct {
	enabled bool
	err     error
	calls   int
}

func (c *managedRuntimeEntitlementChecker) IsEnabled(context.Context, string, string) (bool, error) {
	c.calls++
	return c.enabled, c.err
}

// Billing is a registered sensitive boundary: every cost-bearing managed
// provider entry point must share these fail-closed outcomes.
func TestEvaluateManagedRuntimeEntitlement(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "production")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "")

	checkErr := errors.New("feature service unavailable")
	adminContext := identity.NewContext(context.Background(), &identity.Identity{
		UserID: "admin-1", Roles: []string{"global_admin"},
	})
	tests := []struct {
		name       string
		ctx        context.Context
		providerID string
		checker    *managedRuntimeEntitlementChecker
		wantDenied bool
		wantReason string
		wantNoCall bool
	}{
		{name: "allowed", ctx: context.Background(), providerID: ProviderIONOS, checker: &managedRuntimeEntitlementChecker{enabled: true}},
		{name: "missing checker", ctx: context.Background(), providerID: ProviderCentron, wantDenied: true, wantReason: EntitlementReasonCheckerUnavailable},
		{name: "checker error", ctx: context.Background(), providerID: ProviderCentron, checker: &managedRuntimeEntitlementChecker{err: checkErr}, wantDenied: true, wantReason: EntitlementReasonFeatureCheckFailed},
		{name: "disabled", ctx: context.Background(), providerID: ProviderCentron, checker: &managedRuntimeEntitlementChecker{}, wantDenied: true, wantReason: EntitlementReasonFeatureDisabled},
		{name: "unknown provider", ctx: context.Background(), providerID: "personal-ionos", checker: &managedRuntimeEntitlementChecker{enabled: true}, wantDenied: true, wantReason: EntitlementReasonProviderUnsupported, wantNoCall: true},
		{name: "noncanonical provider", ctx: context.Background(), providerID: "IONOS", checker: &managedRuntimeEntitlementChecker{enabled: true}, wantDenied: true, wantReason: EntitlementReasonProviderUnsupported, wantNoCall: true},
		{name: "platform role without subscription", ctx: adminContext, providerID: ProviderCentron, checker: &managedRuntimeEntitlementChecker{}, wantDenied: true, wantReason: EntitlementReasonFeatureDisabled},
		{name: "platform role with subscription", ctx: adminContext, providerID: ProviderIONOS, checker: &managedRuntimeEntitlementChecker{enabled: true}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var checker FeatureChecker
			if test.checker != nil {
				checker = test.checker
			}
			decision := EvaluateManagedRuntimeEntitlement(test.ctx, checker, "owner-1", test.providerID)
			if decision.Denied != test.wantDenied || decision.ReasonCode != test.wantReason {
				t.Fatalf("decision = %+v", decision)
			}
			if test.wantNoCall && test.checker != nil && test.checker.calls != 0 {
				t.Fatalf("feature checker was called before the policy decision: %d", test.checker.calls)
			}
			if test.providerID == "personal-ionos" {
				details := decision.Details()
				requiredFeatures, _ := details["required_features"].([]string)
				if details["provider_id"] != "personal-ionos" {
					t.Fatalf("unsupported-provider details = %+v", details)
				}
				for _, featureKey := range requiredFeatures {
					t.Errorf("unsupported provider advertised entitlement %q", featureKey)
				}
			}
		})
	}

	t.Setenv("HOMELAB_ENV", "development")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "true")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "true")
	if decision := EvaluateManagedRuntimeEntitlement(context.Background(), nil, "owner-1", ProviderCentron); decision.Denied {
		t.Fatalf("explicit local E2E path denied: %+v", decision)
	}
}

// A managed lease renews only on a committed projection that grants every key
// a managed server requires (platform-2xnsxf); anything less never renews.
func TestEvaluateManagedRuntimeRenewal(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "local")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "true")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "true")

	granted := []string{"homelab.ril.read", FeatureHomelabManagedRuntime, FeatureHomelabManagedRuntimeCloudKit}
	tests := []struct {
		name        string
		providerID  string
		granted     []string
		wantDenied  bool
		wantReason  string
		wantMissing []string
	}{
		{name: "ionos entitled", providerID: ProviderIONOS, granted: granted},
		{name: "centron entitled", providerID: ProviderCentron, granted: granted},
		{name: "google cloud entitled", providerID: ProviderGCP, granted: granted},
		{name: "base key missing", providerID: ProviderIONOS, granted: []string{FeatureHomelabManagedRuntimeCloudKit}, wantDenied: true, wantReason: EntitlementReasonFeatureDisabled, wantMissing: []string{FeatureHomelabManagedRuntime}},
		{name: "empty projection even under the local E2E exception", providerID: ProviderIONOS, wantDenied: true, wantReason: EntitlementReasonFeatureDisabled, wantMissing: []string{FeatureHomelabManagedRuntime, FeatureHomelabManagedRuntimeCloudKit}},
		{name: "unknown provider", providerID: "personal-ionos", granted: granted, wantDenied: true, wantReason: EntitlementReasonProviderUnsupported},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decision := EvaluateManagedRuntimeRenewal(test.providerID, test.granted)
			if decision.Denied != test.wantDenied || decision.ReasonCode != test.wantReason {
				t.Fatalf("decision = %+v", decision)
			}
			if len(decision.MissingFeatures) != len(test.wantMissing) {
				t.Fatalf("missing = %v, want %v", decision.MissingFeatures, test.wantMissing)
			}
			for i, key := range test.wantMissing {
				if decision.MissingFeatures[i] != key {
					t.Fatalf("missing = %v, want %v", decision.MissingFeatures, test.wantMissing)
				}
			}
		})
	}
}

func TestEvaluateManagedRuntimeOfferingEntitlement(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "production")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "")

	proCtx := middleware.WithSignedEntitlements(
		context.Background(),
		FeatureHomelabManagedRuntime,
		FeatureHomelabManagedRuntimeCloudKit,
		"cloud.runtime.credits.pro",
	)
	aynCtx := middleware.WithSignedEntitlements(
		context.Background(),
		FeatureHomelabManagedRuntime,
		FeatureHomelabManagedRuntimeCloudKit,
		EntitlementKeyAllYouNeedCredits,
	)

	// 1. SaaS without signed AYN credit denies premium/large fail-closed, allows standard.
	if d := EvaluateManagedRuntimeOfferingEntitlement(proCtx, "saas", ProviderIONOS, "monthly-runtime-standard"); d.Denied {
		t.Fatalf("pro standard offering denied unexpectedly: %+v", d)
	}
	for _, offering := range []string{"monthly-runtime-premium", "monthly-runtime-large"} {
		d := EvaluateManagedRuntimeOfferingEntitlement(proCtx, "saas", ProviderIONOS, offering)
		if !d.Denied || d.ReasonCode != EntitlementReasonOfferingTierRequired || d.RefusalClass != EntitlementRefusalClassEntitlement {
			t.Fatalf("pro user must fail closed on %s: %+v", offering, d)
		}
		if d.Details()["refusal_class"] != EntitlementRefusalClassEntitlement {
			t.Fatalf("decision.Details() must include refusal_class=%q: %+v", EntitlementRefusalClassEntitlement, d.Details())
		}
		if d := EvaluateManagedRuntimeOfferingEntitlement(context.Background(), "saas", ProviderIONOS, offering); !d.Denied || d.ReasonCode != EntitlementReasonOfferingTierRequired {
			t.Fatalf("unverified context must fail closed on %s: %+v", offering, d)
		}
		if d := EvaluateManagedRuntimeOfferingEntitlement(aynCtx, "saas", ProviderIONOS, offering); d.Denied {
			t.Fatalf("ayn context must allow %s: %+v", offering, d)
		}
	}

	// 2. A plan buys a size, never a provider: every provider answers alike.
	for _, provider := range DefaultProviderOrder("") {
		if d := EvaluateManagedRuntimeOfferingEntitlement(proCtx, "saas", provider, "monthly-runtime-standard"); d.Denied {
			t.Fatalf("%s standard must be open to every plan with a server: %+v", provider, d)
		}
		if d := EvaluateManagedRuntimeOfferingEntitlement(proCtx, "saas", provider, "monthly-runtime-large"); !d.Denied || d.ReasonCode != EntitlementReasonOfferingTierRequired {
			t.Fatalf("%s large must need All You Need: %+v", provider, d)
		}
		if d := EvaluateManagedRuntimeOfferingEntitlement(aynCtx, "saas", provider, "monthly-runtime-large"); d.Denied {
			t.Fatalf("%s large must be open to All You Need: %+v", provider, d)
		}
	}

	// 3. AllowedOfferingsForRequest filters to standard for Pro and all provider-supported offerings for AYN.
	if got := AllowedOfferingsForRequest(proCtx, "saas", ProviderIONOS); !slices.Equal(got, []string{"monthly-runtime-standard"}) {
		t.Fatalf("pro allowed offerings = %v, want [monthly-runtime-standard]", got)
	}
	if got := AllowedOfferingsForRequest(aynCtx, "saas", ProviderIONOS); !slices.Equal(got, []string{"monthly-runtime-standard", "monthly-runtime-premium", "monthly-runtime-large"}) {
		t.Fatalf("ayn allowed ionos offerings = %v", got)
	}
	if got := AllowedOfferingsForRequest(aynCtx, "saas", ProviderCentron); !slices.Equal(got, []string{"monthly-runtime-standard", "monthly-runtime-premium", "monthly-runtime-large"}) {
		t.Fatalf("ayn allowed centron offerings = %v", got)
	}

	// 4. Empty or unknown deployment lane MUST fail closed even with signed AYN
	// or Standard offering, and DeploymentLaneFromMode maps zero-value mode to empty.
	if got := DeploymentLaneFromMode(config.DeploymentMode("")); got != "" {
		t.Fatalf("empty DeploymentMode must yield empty lane, got %q", got)
	}
	if got := DeploymentLaneFromMode(config.DeploymentMode("staging")); got != "" {
		t.Fatalf("unknown DeploymentMode must yield empty lane, got %q", got)
	}
	if got := DeploymentLaneFromMode(config.ModeSaaS); got != DeploymentLaneSaaS {
		t.Fatalf("ModeSaaS must yield saas lane, got %q", got)
	}
	if got := DeploymentLaneFromMode(config.ModeSelfHosted); got != DeploymentLaneSelfHosted {
		t.Fatalf("ModeSelfHosted must yield self-hosted lane, got %q", got)
	}
	for _, badLane := range []DeploymentLane{"", "unknown", DeploymentLaneFromMode(config.DeploymentMode(""))} {
		for _, offering := range []string{"monthly-runtime-standard", "monthly-runtime-premium", "monthly-runtime-large"} {
			d := EvaluateManagedRuntimeOfferingEntitlement(aynCtx, badLane, ProviderIONOS, offering)
			if !d.Denied || d.ReasonCode != EntitlementReasonDeploymentModeUnknown || d.RefusalClass != EntitlementRefusalClassEntitlement {
				t.Fatalf("lane %q must fail closed on %s: %+v", badLane, offering, d)
			}
		}
		if got := AllowedOfferingsForRequest(aynCtx, badLane, ProviderIONOS); len(got) != 0 {
			t.Fatalf("lane %q with provider must yield empty allowed offerings, got %v", badLane, got)
		}
		if got := AllowedOfferingsForRequest(aynCtx, badLane, ""); len(got) != 0 {
			t.Fatalf("lane %q without provider must yield empty allowed offerings, got %v", badLane, got)
		}
	}

	// 5. self-hosted lane and LocalManagedRuntimeE2EAllowed bypass tier restriction.
	if d := EvaluateManagedRuntimeOfferingEntitlement(context.Background(), "self-hosted", ProviderIONOS, "monthly-runtime-large"); d.Denied {
		t.Fatalf("self-hosted must remain open: %+v", d)
	}
	t.Setenv("HOMELAB_ENV", "local")
	t.Setenv("HOMELAB_ALLOW_LOCAL_SIMULATION_GATE", "true")
	t.Setenv("HOMELAB_ALLOW_LOCAL_MANAGED_RUNTIME_E2E", "true")
	if d := EvaluateManagedRuntimeOfferingEntitlement(context.Background(), "saas", ProviderIONOS, "monthly-runtime-large"); d.Denied {
		t.Fatalf("local E2E must remain open: %+v", d)
	}
	if d := EvaluateManagedRuntimeOfferingEntitlement(aynCtx, "", ProviderIONOS, "monthly-runtime-standard"); !d.Denied || d.ReasonCode != EntitlementReasonDeploymentModeUnknown {
		t.Fatalf("empty lane must still fail closed even when local E2E env is set: %+v", d)
	}
	unknownDecision := EvaluateManagedRuntimeOfferingEntitlement(aynCtx, "", ProviderIONOS, "monthly-runtime-standard")
	if len(unknownDecision.RequiredFeatures) == 0 {
		t.Fatalf("expected RequiredFeatures on deployment_mode_unknown decision, got %+v", unknownDecision)
	}
	originalFirst := RequiredFeatureKeys()[0]
	unknownDecision.RequiredFeatures[0] = "mutated"
	if RequiredFeatureKeys()[0] != originalFirst {
		t.Fatal("deployment_mode_unknown decision must clone RequiredFeatures instead of aliasing provider keys")
	}
}

func TestIONOSStandardPhotoMemoryFlagRemainsClosedByDefault(t *testing.T) {
	t.Setenv("HOMELAB_ENV", "production")
	decision := EvaluateManagedRuntimeEntitlement(context.Background(), &managedRuntimeEntitlementChecker{enabled: true}, "owner-1", ProviderIONOS)
	if decision.Denied {
		t.Fatalf("standard entitlement denied unexpectedly: %+v", decision)
	}
	svc, err := features.NewService(nil, features.ServiceConfig{})
	if err != nil {
		t.Fatalf("features.NewService: %v", err)
	}
	if flag, ok := svc.GetDefinition("ionos_standard_photo_memory"); !ok || flag.DefaultValue {
		t.Fatalf("ionos_standard_photo_memory flag = %+v (ok=%v), want DefaultValue=false", flag, ok)
	}
	pkg, err := PackageForProvider(ProviderIONOS, string(serverruntime.RuntimeOfferingStandard))
	if err != nil {
		t.Fatalf("PackageForProvider(ionos, standard): %v", err)
	}
	if pkg.DisplaySKU() != "Basic Cube S" {
		t.Fatalf("unexpected standard SKU %q, want Basic Cube S", pkg.DisplaySKU())
	}
}

func TestRunExpiryAuthorityRejectsAnotherTenantOrDeadline(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	lease := vmlease.Lease{Subject: vmlease.Subject{OrgID: "tenant", ID: "owner", Kind: vmlease.SubjectUser}, ValidUntil: now.Add(-time.Minute), Metadata: map[string]string{vmlease.MetadataRunID: "jd-test-run"}}
	admission := governedAdmission{admittedAt: now, ownerSubjectID: "owner", reason: GovernedReasonRunExpired, evidence: "managed_run_expires_at:" + lease.ValidUntil.Format(time.RFC3339)}
	request := ActionRequest{Action: serverruntime.RuntimeActionDecommission}
	if err := admission.authorize(lease, request, "other-tenant"); !errors.Is(err, ErrGovernedOwnerMismatch) {
		t.Fatalf("foreign tenant: %v", err)
	}
	foreign := admission
	foreign.ownerSubjectID = "other-owner"
	if err := foreign.authorize(lease, request, "tenant"); !errors.Is(err, ErrGovernedOwnerMismatch) {
		t.Fatalf("foreign owner: %v", err)
	}
	stale := admission
	stale.evidence = "managed_run_expires_at:" + now.Add(-time.Hour).Format(time.RFC3339)
	if err := stale.authorize(lease, request, "tenant"); !errors.Is(err, ErrGovernedRequestInvalid) {
		t.Fatalf("different deadline: %v", err)
	}
	if err := admission.authorize(lease, request, "tenant"); err != nil {
		t.Fatalf("exact expired run: %v", err)
	}
	lease.ValidUntil = now.Add(time.Hour)
	admission.evidence = "managed_run_expires_at:" + lease.ValidUntil.Format(time.RFC3339)
	if err := admission.authorize(lease, request, "tenant"); !errors.Is(err, ErrGovernedRequestInvalid) {
		t.Fatalf("future deadline: %v", err)
	}
}

type runExpiryInventory struct {
	LeaseAuthority
	leases    []vmlease.Lease
	attempted []vmlease.LeaseID
	failure   error
}

func (s *runExpiryInventory) ListByTenant(context.Context, string) ([]vmlease.Lease, error) {
	return s.leases, nil
}
func (s *runExpiryInventory) GetInventory(_ context.Context, _ string, id vmlease.LeaseID) (*vmleases.LeaseInventoryRecord, error) {
	s.attempted = append(s.attempted, id)
	return nil, s.failure
}

type runExpiryDirectory struct{}

func (runExpiryDirectory) ListBillingHoldTenants(_ context.Context, after string, _ int) ([]string, error) {
	if after != "" {
		return nil, nil
	}
	return []string{"tenant"}, nil
}

type runExpiryReconciler struct{ ReconciliationEnqueuer }

func (runExpiryReconciler) DurableReconciliationReady() bool { return true }

type runExpiryCleanup struct{}

func (runExpiryCleanup) ReadManagedRuntimeCleanup(_ context.Context, _ string, id vmlease.LeaseID) (*CleanupReadbackFacts, error) {
	if id != "cleaned" {
		return &CleanupReadbackFacts{}, nil
	}
	return &CleanupReadbackFacts{ServerBound: true, ServerTerminal: true, ProviderOperationFound: true, ProviderOperationTerminal: true, AbsenceEvidenceRef: "provider-evidence://cleaned", CapacityReleased: true}, nil
}
func TestRunExpirySelectsOnlyExpiredOwnedRunsAndRetriesFailures(t *testing.T) {
	now := time.Now()
	makeLease := func(id vmlease.LeaseID) vmlease.Lease {
		return vmlease.Lease{ID: id, Subject: vmlease.Subject{OrgID: "tenant", ID: "owner", Kind: vmlease.SubjectUser}, ValidUntil: now.Add(-time.Hour), Metadata: map[string]string{vmlease.MetadataRunID: "jd-expiry-test", MetadataKeyRuntimeLane: serverruntime.RuntimeLaneMonthly}}
	}
	expired, future, standing, substrate, cleaned, second := makeLease("expired"), makeLease("future"), makeLease("standing"), makeLease("substrate"), makeLease("cleaned"), makeLease("second")
	future.ValidUntil = now.Add(time.Hour)
	delete(standing.Metadata, vmlease.MetadataRunID)
	substrate.CustodyClass = vmlease.CustodyCustomerSubstrate
	sentinel := errors.New("durable admission unavailable")
	inventory := &runExpiryInventory{leases: []vmlease.Lease{future, standing, substrate, cleaned, expired, second}, failure: sentinel}
	svc := &Service{Leases: inventory, Reconcile: runExpiryReconciler{}, BillingHoldTenants: runExpiryDirectory{}, CleanupReadback: runExpiryCleanup{}, ObserveRunCleanup: func(context.Context, ManagedRunCleanup) error { return nil }}
	for pass := 0; pass < 2; pass++ {
		inventory.attempted = nil
		if err := svc.SweepExpiredRuns(context.Background()); !errors.Is(err, sentinel) {
			t.Fatalf("pass %d error: %v", pass, err)
		}
		if !slices.Equal(inventory.attempted, []vmlease.LeaseID{"expired", "second"}) {
			t.Fatalf("pass %d teardown targets: %v", pass, inventory.attempted)
		}
	}
}

func TestRunCleanupRetentionFailurePreservesLifecycleAndRetries(t *testing.T) {
	attempts := 0
	svc := &Service{CleanupReadback: runExpiryCleanup{}, ObserveRunCleanup: func(context.Context, ManagedRunCleanup) error {
		attempts++
		if attempts == 1 {
			return errors.New("journal unavailable")
		}
		return nil
	}}
	lease := vmlease.Lease{ID: "cleaned", DesiredState: vmlease.DesiredStateArchived, Metadata: map[string]string{vmlease.MetadataRunID: "jd-retention-test"}}
	for attempt := 1; attempt <= 2; attempt++ {
		readback, err := svc.cleanupStatusForRecord(context.Background(), "tenant", lease)
		if err != nil || !readback.Lease.ObservedTerminal || !readback.ProviderOperation.CapacityReleased {
			t.Fatalf("attempt %d lifecycle facts: %+v error=%v", attempt, readback, err)
		}
		if readback.RunEvidenceRetained != (attempt == 2) {
			t.Fatalf("attempt %d retention=%v", attempt, readback.RunEvidenceRetained)
		}
	}
}
