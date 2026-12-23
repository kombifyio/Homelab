package stacks

import (
	"context"
	"fmt"
	"sync"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/specv2"
)

var specMigratorBinding struct {
	mu       sync.RWMutex
	migrator specv2.SpecMigrator
}

// ConfigureSpecMigrator binds the pinned StackKits CLI migrator used by
// control-plane stack routes for server-side v2-to-v2 bootstrap-level cutover.
func ConfigureSpecMigrator(migrator specv2.SpecMigrator) {
	specMigratorBinding.mu.Lock()
	defer specMigratorBinding.mu.Unlock()
	specMigratorBinding.migrator = migrator
}

func currentSpecMigrator() specv2.SpecMigrator {
	specMigratorBinding.mu.RLock()
	defer specMigratorBinding.mu.RUnlock()
	return specMigratorBinding.migrator
}

// ensureStoredStackSpecBootstrapLevel runs the governed pinned-CLI cutover on a
// pre-cutover stored stack_spec_v2 document and persists the validated canonical
// spec via CompareAndSwapStackConfig. Already-current specs are a fast no-op.
func (h crudRouteHandlers) ensureStoredStackSpecBootstrapLevel(ctx context.Context, stack *controlplane.Stack) (*controlplane.Stack, error) {
	if stack == nil || len(stack.Config) == 0 {
		return stack, nil
	}
	stored, ok := stackSpecMapFromValue(stack.Config[stackConfigKeySpecV2])
	needsBootstrap := ok && specv2.NeedsBootstrapLevelMigration(stored)
	needsAdminConsole := ok && specv2.NeedsAdminConsolePoliciesMigration(stored)
	if !ok || (!needsBootstrap && !needsAdminConsole) {
		return stack, nil
	}
	migrator := h.specMigrator
	if migrator == nil {
		migrator = currentSpecMigrator()
	}
	if migrator == nil {
		return nil, fmt.Errorf("StackKits spec migration authority is unavailable")
	}
	currentSpec := stored
	if needsBootstrap {
		result, err := migrator.MigrateBootstrapLevel(ctx, currentSpec)
		if err != nil {
			return nil, err
		}
		currentSpec = result.CanonicalSpec
	}
	if specv2.NeedsAdminConsolePoliciesMigration(currentSpec) {
		result, err := migrator.MigrateAdminConsolePolicies(ctx, currentSpec)
		if err != nil {
			return nil, err
		}
		currentSpec = result.CanonicalSpec
	}
	nextConfig := cloneMapForMutation(stack.Config)
	nextConfig[stackConfigKeySpecV2] = cloneMapForMutation(currentSpec)
	if h.stackStore == nil {
		updated := *stack
		updated.Config = nextConfig
		return &updated, nil
	}
	updated, err := h.stackStore.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID:          stack.TenantID,
		StackID:           stack.ID,
		ExpectedUpdatedAt: stack.UpdatedAt,
		Config:            nextConfig,
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}
