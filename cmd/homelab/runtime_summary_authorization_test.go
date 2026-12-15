package main

import (
	"context"
	"errors"
	"testing"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/middleware"
)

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
		t.Fatalf("hosted background without signed feature permission reached operating policy: %v calls=%d", err, calls)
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
