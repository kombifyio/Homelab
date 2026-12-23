package main

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/middleware"
)

type managedRecoveryEligibility interface {
	ManagedRestartEligible(context.Context, string, string, string) (bool, error)
}

// Server Manager is a delegated operator. Neither ownership nor a saved
// membership is a feature grant. In hosted mode Gateway's current owner-bound
// decision must answer positively, as must current membership, Administration and
// the exact server's operate policy. No interactive identity is synthesized.
func managedRecoveryAuthorization(deps routeDeps, policy routes.InventoryPolicy) func(context.Context, string, string, string) error {
	if deps.startup == nil || deps.startup.cfg == nil || !deps.startup.cfg.DeploymentMode.IsValid() {
		return func(context.Context, string, string, string) error { return routes.ErrInventoryAccessDenied }
	}
	hosted := deps.startup.cfg.DeploymentMode.IsSaaS()
	var current cloudEntitlementReader
	var eligibility managedRecoveryEligibility
	if hosted {
		current = newAdministrationEntitlements()
		if deps.log != nil {
			if gateway := bootMaintenanceOriginGateway(deps.log); gateway != nil {
				eligibility = gateway
			}
		}
	}
	return managedRecoveryAuthorizationWithReaders(deps, policy, current, eligibility)
}

func managedRecoveryAuthorizationWithReaders(deps routeDeps, policy routes.InventoryPolicy, current cloudEntitlementReader, eligibility managedRecoveryEligibility) func(context.Context, string, string, string) error {
	hosted := deps.startup.cfg.DeploymentMode.IsSaaS()
	return func(ctx context.Context, tenant, owner, server string) error {
		if policy == nil || tenant == "" || owner == "" || server == "" {
			return routes.ErrInventoryAccessDenied
		}
		if hosted {
			if !(tenant == "usr:"+owner || administrationOrganization.MatchString(tenant)) {
				return routes.ErrInventoryAccessDenied
			}
			if deps.v2 == nil || deps.v2.authStore == nil || current == nil || eligibility == nil {
				return errors.New("managed recovery authorization unavailable")
			}
			membership, err := deps.v2.authStore.GetMembership(ctx, tenant, owner)
			if errors.Is(err, controlplane.ErrNotFound) {
				return routes.ErrInventoryAccessDenied
			}
			if err != nil {
				return err
			}
			if membership == nil || membership.TenantID != tenant || membership.UserID != owner || !strings.EqualFold(membership.Status, "active") {
				return routes.ErrInventoryAccessDenied
			}
			permits := func(keys []string) bool {
				return slices.Contains(keys, routes.InventoryEntitlementOperate) || slices.Contains(keys, routes.InventoryEntitlementAdmin)
			}
			grants, err := current.Current(ctx, owner, tenant)
			if err != nil {
				return err
			}
			if !permits(grants) {
				return routes.ErrInventoryAccessDenied
			}
			// The Administration read is current for this exact active member.
			// Inventory accepts this server-owned context for operate only.
			ctx = middleware.WithMembershipEntitlements(ctx, grants...)
		} else {
			if deps.featureSvc == nil {
				return routes.ErrInventoryAccessDenied
			}
			enabled, err := deps.featureSvc.IsEnabled(ctx, "self_healing", owner)
			if err != nil {
				return err
			}
			if !enabled {
				return routes.ErrInventoryAccessDenied
			}
		}
		decision, err := policy.AuthorizeInventory(ctx, routes.InventoryAuthorization{TenantID: tenant, SubjectID: owner, ResourceType: controlplane.InventoryReadTargetServer, ResourceID: server, Action: routes.InventoryActionOperate})
		if err != nil {
			return err
		}
		scope := decision.ReadScope
		if scope.TenantID() != tenant || (scope.IsOwnerScoped() && scope.OwnerSubjectID() != owner) || !scope.AuthorizesTarget(controlplane.InventoryReadTargetServer, server) {
			return routes.ErrInventoryAccessDenied
		}
		// The short-lived answer is the last check before returning. Later
		// admission and dispatch run this whole function again.
		if hosted {
			enabled, err := eligibility.ManagedRestartEligible(ctx, owner, tenant, server)
			if err != nil {
				var denial *guardreach.GatewayError
				if errors.As(err, &denial) && denial.Status == 403 && denial.ReasonCode == "ril_recovery_owner_denied" {
					return routes.ErrInventoryAccessDenied
				}
				return err
			}
			if !enabled {
				return routes.ErrInventoryAccessDenied
			}
		}
		return nil
	}
}
