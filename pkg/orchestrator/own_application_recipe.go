package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/apprecipe"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// keepOwnApplicationRecipe keeps the recipe of an own application that a
// server created and that answered there, for the whole tenant.
func (o *Orchestrator) keepOwnApplicationRecipe(ctx context.Context, req jobs.StackKitLifecycleRequest, stackKitsVersion string) error {
	store, ok := o.cfg.StackStore.(controlplane.OwnApplicationRecipeStore)
	if !ok || req.OwnApplication == nil {
		return errors.New("orchestrator: no store for own application recipes")
	}
	now := time.Now().UTC()
	recipe, err := apprecipe.Prove([]byte(req.OwnApplication.Document), stackKitsVersion, now)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(recipe)
	if err != nil {
		return err
	}
	return store.PutOwnApplicationRecipe(ctx, controlplane.OwnApplicationRecipe{
		TenantID: req.TenantID, Key: recipe.Key, OwnerSubjectID: req.OwnerID, Recipe: raw, ProvenAt: now,
	})
}
