package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// RecordManagedProvider is recordManagedProvider for an order that Homelab
// places outside a set-up job.
func (o *Orchestrator) RecordManagedProvider(ctx context.Context, tenantID, stackID, provider string) error {
	return o.recordManagedProvider(ctx, tenantID, stackID, provider)
}

// CanChangeManagedProvider says whether recordManagedProvider would take
// another provider for this home.
func (o *Orchestrator) CanChangeManagedProvider(ctx context.Context, tenantID, stackID string) (bool, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return false, fmt.Errorf("canonical stack store is required")
	}
	current, err := store.GetStack(ctx, tenantID, stackID)
	if err != nil {
		return false, fmt.Errorf("read the home that changes its provider: %w", err)
	}
	_, named := jobs.RetargetManagedProvider(current.Config, "")
	return named && !importedStackDocument(current.Config), nil
}

// importedStackDocument: it is stored byte for byte and names its provider.
func importedStackDocument(config map[string]interface{}) bool {
	raw, _ := config["user_config_raw"].(string)
	return strings.TrimSpace(raw) != ""
}

// recordManagedProvider stores the provider that took over a home's order, so a
// resumed job and every later action read the provider the server runs at. It
// refuses a home that is being removed, that was changed away from a managed
// server, or whose document must stay as it was imported.
func (o *Orchestrator) recordManagedProvider(ctx context.Context, tenantID, stackID, provider string) error {
	store := o.effectiveStackStore()
	if store == nil {
		return fmt.Errorf("canonical stack store is required")
	}
	for attempt := 0; ; attempt++ {
		current, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return fmt.Errorf("read the home that changes its provider: %w", err)
		}
		if current.DeletedAt != nil || strings.EqualFold(strings.TrimSpace(current.Status), "stopping") {
			return fmt.Errorf("the home is being removed")
		}
		if importedStackDocument(current.Config) {
			return fmt.Errorf("the home was imported with its provider")
		}
		config, named := jobs.RetargetManagedProvider(current.Config, provider)
		if !named {
			return fmt.Errorf("the home names no managed provider any more")
		}
		if reflect.DeepEqual(config, current.Config) {
			return nil
		}
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: current.UpdatedAt, Config: config,
		})
		if err == nil || !errors.Is(err, controlplane.ErrConflict) || attempt == 2 {
			return err
		}
	}
}
