package stacks

import (
	"context"
	"fmt"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// RestoredHomeSetUp starts the set-up of a restored home without a request of
// the Owner, admitted like POST /api/v1/stacks/{id}/deploy: the Wallet right,
// the stored StackSpec, fresh owner access, then the orchestrator.
func RestoredHomeSetUp(mode config.DeploymentMode, orch *orchestrator.Orchestrator) func(ctx context.Context, tenantID, ownerID, stackID string) error {
	return func(ctx context.Context, tenantID, ownerID, stackID string) error {
		stores := currentControlPlaneStores()
		h := crudRouteHandlers{deploymentMode: mode, orch: orch, stackStore: stores.Stacks, jobStore: stores.Jobs,
			walletStore: stores.Wallet, activityStore: stores.Activity, kombifyWallet: currentKombifyWallet()}
		if orch == nil || h.stackStore == nil {
			return fmt.Errorf("the deploy authority is not available")
		}
		stack, err := h.stackStore.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return err
		}
		if stack.OwnerSubjectID != ownerID {
			return controlplane.ErrNotFound
		}
		if h.kombifyWallet != nil {
			if err := h.kombifyWallet.CanCreate(ctx, ownerID); err != nil {
				return err
			}
		}
		if pending, err := controlplane.PendingSettlementOf(stack.Config); err == nil && pending == nil {
			if stack, err = h.ensureStoredStackSpecBootstrapLevel(ctx, stack); err != nil {
				return err
			}
		}
		access, err := h.ownerSpecBootstrapAccessForStoreDeploy(ctx, stack)
		if err != nil {
			return err
		}
		if features.ManagedWikiInstallEnabled(ctx, ownerID, tenantID) {
			ctx = jobs.WithManagedWikiInstallAdmission(ctx, tenantID, ownerID)
		}
		// The orchestrator gives it the key of this restore's next set-up.
		_, err = orch.DeployStackWithOptions(stackID, orchestrator.ProvisionStackOptions{
			RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID, StackName: stack.Name,
			OwnerSpecBootstrap: ownerSpecRuntimeBootstrap(access),
		})
		return err
	}
}
