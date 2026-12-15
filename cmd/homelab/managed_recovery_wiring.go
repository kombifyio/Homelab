package main

import (
	"context"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

// Server Manager is a delegated operator. Neither ownership nor a saved
// membership is a feature grant. In hosted mode the existing signed feature
// gate must answer positively, as must current membership, Administration and
// the exact server's operate policy. No interactive identity is synthesized.
func managedRecoveryAuthorization(deps routeDeps, policy routes.InventoryPolicy) func(context.Context, string, string, string) error {
	if deps.startup == nil || deps.startup.cfg == nil || !deps.startup.cfg.DeploymentMode.IsValid() {
		return func(context.Context, string, string, string) error { return routes.ErrInventoryAccessDenied }
	}
	hosted := deps.startup.cfg.DeploymentMode.IsSaaS()
	var current cloudEntitlementReader
	if hosted {
		current = newAdministrationEntitlements()
	}
	return func(ctx context.Context, tenant, owner, server string) error {
		if deps.featureSvc == nil || policy == nil || tenant == "" || owner == "" || server == "" {
			return routes.ErrInventoryAccessDenied
		}
		enabled, err := deps.featureSvc.IsEnabled(ctx, "self_healing", owner)
		if err != nil {
			return err
		}
		if !enabled {
			return routes.ErrInventoryAccessDenied
		}
		if hosted {
			if deps.v2 == nil || deps.v2.authStore == nil || current == nil || !(tenant == "usr:"+owner || administrationOrganization.MatchString(tenant)) {
				return routes.ErrInventoryAccessDenied
			}
			membership, err := deps.v2.authStore.GetMembership(ctx, tenant, owner)
			if err != nil {
				return err
			}
			if membership == nil || membership.TenantID != tenant || membership.UserID != owner || !strings.EqualFold(membership.Status, "active") {
				return routes.ErrInventoryAccessDenied
			}
			permits := func(keys []string) bool {
				return slices.Contains(keys, routes.InventoryEntitlementOperate) || slices.Contains(keys, routes.InventoryEntitlementAdmin)
			}
			if !permits(stringSliceFromAny(membership.Metadata["entitlements"])) {
				return routes.ErrInventoryAccessDenied
			}
			grants, err := current.Current(ctx, owner, tenant)
			if err != nil {
				return err
			}
			if !permits(grants) {
				return routes.ErrInventoryAccessDenied
			}
			ctx = contextWithMembershipAuthorization(ctx, membership)
		}
		decision, err := policy.AuthorizeInventory(ctx, routes.InventoryAuthorization{TenantID: tenant, SubjectID: owner, ResourceType: controlplane.InventoryReadTargetServer, ResourceID: server, Action: routes.InventoryActionOperate})
		if err != nil {
			return err
		}
		scope := decision.ReadScope
		if scope.TenantID() != tenant || (scope.IsOwnerScoped() && scope.OwnerSubjectID() != owner) || !scope.AuthorizesTarget(controlplane.InventoryReadTargetServer, server) {
			return routes.ErrInventoryAccessDenied
		}
		return nil
	}
}
