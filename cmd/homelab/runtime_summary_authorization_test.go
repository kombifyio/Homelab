package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/middleware"
)

type testManagedRecoveryEntitlements func(context.Context, string, string) ([]string, error)

func (f testManagedRecoveryEntitlements) Current(ctx context.Context, owner, tenant string) ([]string, error) {
	return f(ctx, owner, tenant)
}

type testManagedRecoveryEligibility func(context.Context, string, string, string) (bool, error)

func (f testManagedRecoveryEligibility) ManagedRestartEligible(ctx context.Context, owner, tenant, server string) (bool, error) {
	return f(ctx, owner, tenant, server)
}

type testManagedRecoveryRelationship func(context.Context, string, string, string) (bool, error)

func (f testManagedRecoveryRelationship) Check(ctx context.Context, subject, relation, object string) (bool, error) {
	return f(ctx, subject, relation, object)
}

func TestHostedManagedRecoveryRequiresCurrentExactAuthorities(t *testing.T) {
	ctx := context.Background()
	store := &stubAuthStore{membership: &controlplane.Membership{TenantID: "usr:owner", UserID: "owner", Status: "active",
		Metadata: map[string]any{"entitlements": []string{routes.InventoryEntitlementRead}}}}
	deps := routeDeps{startup: &startupContext{cfg: &config.Config{DeploymentMode: config.ModeSaaS}}, v2: &v2Boot{authStore: store}}
	scope, err := controlplane.NewTenantInventoryObjectReadScope("usr:owner", controlplane.InventoryReadTargetServer, "node")
	if err != nil {
		t.Fatal(err)
	}
	grant := true
	current := testManagedRecoveryEntitlements(func(_ context.Context, owner, tenant string) ([]string, error) {
		if owner != "owner" || tenant != "usr:owner" {
			t.Fatalf("unexpected entitlement subject %s %s", owner, tenant)
		}
		if !grant {
			return nil, nil
		}
		return []string{routes.InventoryEntitlementOperate}, nil
	})
	eligible := true
	var gateErr error
	gateCalls, policyCalls := 0, 0
	gate := testManagedRecoveryEligibility(func(_ context.Context, owner, tenant, server string) (bool, error) {
		gateCalls++
		if owner != "owner" || tenant != "usr:owner" || server != "node" {
			t.Fatal("wrong eligibility binding")
		}
		return eligible, gateErr
	})
	policy := routes.InventoryPolicyFunc(func(ctx context.Context, a routes.InventoryAuthorization) (routes.InventoryDecision, error) {
		policyCalls++
		grants, source, ok := middleware.AuthorizedEntitlementsFromContext(ctx)
		if !ok || source != middleware.EntitlementSourceMembership || !grants.Has(routes.InventoryEntitlementOperate) ||
			a.SubjectID != "owner" || a.TenantID != "usr:owner" || a.ResourceID != "node" || a.Action != routes.InventoryActionOperate || a.OwnerVerified {
			t.Fatal("current operate grant or server-bound policy missing")
		}
		return routes.InventoryDecision{ReadScope: scope}, nil
	})
	authorize := managedRecoveryAuthorizationWithReaders(deps, policy, current, gate)
	check := func(wantDenied bool) {
		t.Helper()
		err := authorize(ctx, "usr:owner", "owner", "node")
		if wantDenied && !errors.Is(err, routes.ErrInventoryAccessDenied) || !wantDenied && err != nil {
			t.Fatalf("denied=%v, got %v", wantDenied, err)
		}
	}
	check(false)
	eligible = false
	check(true)
	eligible = true
	grant = false
	check(true)
	grant = true
	store.membership.Status = "revoked"
	check(true)
	store.membership.Status = "active"
	gateErr = &guardreach.GatewayError{Status: 403, ReasonCode: "ril_recovery_owner_denied"}
	check(true)
	gateErr = &guardreach.GatewayError{Status: 403, ReasonCode: "ril_service_identity_invalid"}
	if err := authorize(ctx, "usr:owner", "owner", "node"); err == nil || errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatalf("service credential refusal treated as owner denial: %v", err)
	}
	gateErr = &guardreach.GatewayError{Status: 503}
	if err := authorize(ctx, "usr:owner", "owner", "node"); err == nil || errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatalf("unavailable feature answer treated as denial: %v", err)
	}
	gateErr = nil
	scope, err = controlplane.NewTenantInventoryObjectReadScope("usr:owner", controlplane.InventoryReadTargetServer, "other")
	if err != nil {
		t.Fatal(err)
	}
	check(true)
	if gateCalls != 5 || policyCalls != 6 {
		t.Fatalf("expected current eligibility after policy, gate=%d policy=%d", gateCalls, policyCalls)
	}
	allowed := true
	checks := 0
	fga := routes.NewInventoryFGAPolicy(testManagedRecoveryRelationship(func(_ context.Context, subject, relation, object string) (bool, error) {
		checks++
		if subject != "user:owner" || relation != "caller" || !strings.HasPrefix(object, "server:") || !strings.HasSuffix(object, "/node") {
			t.Fatalf("unexpected FGA relationship %s %s %s", subject, relation, object)
		}
		return allowed, nil
	}))
	fgaAuthorize := managedRecoveryAuthorizationWithReaders(deps, fga, current, gate)
	if err := fgaAuthorize(ctx, "usr:owner", "owner", "node"); err != nil {
		t.Fatalf("valid exact-server FGA refused: %v", err)
	}
	allowed = false
	if err := fgaAuthorize(ctx, "usr:owner", "owner", "node"); !errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatalf("revoked FGA accepted: %v", err)
	}
	if checks != 2 {
		t.Fatalf("FGA was not consulted on each attempt: %d", checks)
	}
}

func TestManagedRecoveryBindsOperateToCurrentOwnerAndServer(t *testing.T) {
	ctx := context.Background()
	deps := routeDeps{startup: &startupContext{cfg: &config.Config{DeploymentMode: config.ModeSelfHosted}}}
	svc, err := features.NewService(nil, features.ServiceConfig{Edition: config.EditionSelfHostOSS})
	if err != nil {
		t.Fatal(err)
	}
	deps.featureSvc = svc
	calls := 0
	scope, err := controlplane.NewTenantInventoryObjectReadScope("home", controlplane.InventoryReadTargetServer, "server")
	if err != nil {
		t.Fatal(err)
	}
	policy := routes.InventoryPolicyFunc(func(_ context.Context, a routes.InventoryAuthorization) (routes.InventoryDecision, error) {
		calls++
		if a.TenantID != "home" || a.SubjectID != "owner" || a.ResourceType != controlplane.InventoryReadTargetServer ||
			a.ResourceID != "server" || a.Action != routes.InventoryActionOperate || a.OwnerVerified || a.HouseholdOwnerID != "" {
			t.Fatalf("unexpected operator scope %#v", a)
		}
		return routes.InventoryDecision{ReadScope: scope}, nil
	})
	authorize := managedRecoveryAuthorization(deps, policy)
	if err := authorize(ctx, "home", "owner", "server"); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{"server", "tenant", "owner"} {
		switch changed {
		case "server":
			scope, err = controlplane.NewTenantInventoryObjectReadScope("home", controlplane.InventoryReadTargetServer, "another")
		case "tenant":
			scope, err = controlplane.NewTenantInventoryObjectReadScope("another", controlplane.InventoryReadTargetServer, "server")
		case "owner":
			scope, err = controlplane.NewOwnerInventoryReadScope("home", "another")
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := authorize(ctx, "home", "owner", "server"); !errors.Is(err, routes.ErrInventoryAccessDenied) {
			t.Fatalf("changed %s accepted: %v", changed, err)
		}
	}
	deps.startup.cfg.DeploymentMode = config.ModeSaaS
	deps.featureSvc, err = features.NewService(nil, features.ServiceConfig{Edition: config.EditionSaaSStandalone})
	if err != nil {
		t.Fatal(err)
	}
	if err := managedRecoveryAuthorization(deps, policy)(ctx, "home", "owner", "server"); !errors.Is(err, routes.ErrInventoryAccessDenied) || calls != 4 {
		t.Fatalf("hosted background with a foreign tenant reached operating policy: %v calls=%d", err, calls)
	}
}

func TestRuntimeSummaryAuthorizationUsesOnlyExactActiveMembership(t *testing.T) {
	store := &stubAuthStore{membership: &controlplane.Membership{TenantID: "tenant-1", UserID: "owner", Status: "active", Metadata: map[string]any{"entitlements": []string{routes.InventoryEntitlementRead}}}}
	resolve := runtimeSummaryAuthorizationContext(store)
	ctx, tenant, err := resolve(context.Background(), "tenant-1", "owner")
	if err != nil || tenant != "tenant-1" {
		t.Fatal(err)
	}
	grants, _, ok := middleware.AuthorizedEntitlementsFromContext(ctx)
	if !ok || !grants.Has(routes.InventoryEntitlementRead) {
		t.Fatal("stored read grant missing")
	}
	for _, pair := range [][2]string{{"tenant-2", "owner"}, {"tenant-1", "other"}} {
		if _, _, err := resolve(context.Background(), pair[0], pair[1]); !errors.Is(err, routes.ErrInventoryAccessDenied) {
			t.Fatal("foreign membership accepted")
		}
	}
	store.membership.Status = "revoked"
	if _, _, err := resolve(context.Background(), "tenant-1", "owner"); !errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatal("revoked membership accepted")
	}
	if len(store.calls) != 0 {
		t.Fatal("read path created membership")
	}
}

// Cloud signs "usr:<subject>" for an identity without an organization claim,
// and the browser session resolves the same tenant: the summary reads that
// tenant only, never another membership of the same person (platform-5oo7ft).
func TestRuntimeSummaryPersonalTenantReadsOnlyThePersonalTenant(t *testing.T) {
	store := &stubAuthStore{memberships: []controlplane.Membership{
		{TenantID: "org_home", UserID: "owner", Status: "active", Metadata: map[string]any{"entitlements": []string{routes.InventoryEntitlementRead}}},
		{TenantID: "org_other", UserID: "someone-else", Status: "active"},
	}}
	resolve := runtimeSummaryAuthorizationContext(store)
	if _, tenant, err := resolve(context.Background(), "usr:owner", "owner"); !errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatalf("personal tenant resolved to %q: %v; want denial", tenant, err)
	}
	if _, _, err := resolve(context.Background(), "usr:stranger", "stranger"); !errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatal("identity without membership was admitted")
	}
	if _, _, err := resolve(context.Background(), "org_home", "someone-else"); !errors.Is(err, routes.ErrInventoryAccessDenied) {
		t.Fatal("signed org tenant fell back to another membership")
	}
	store.membership = &controlplane.Membership{TenantID: "usr:owner", UserID: "owner", Status: "active"}
	if _, tenant, err := resolve(context.Background(), "usr:owner", "owner"); err != nil || tenant != "usr:owner" {
		t.Fatalf("personal tenant resolved to %q: %v; want usr:owner", tenant, err)
	}
}
