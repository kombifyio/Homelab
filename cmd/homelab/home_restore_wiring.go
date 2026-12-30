package main

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/internal/homerestore"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	storageauth "github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// composeHomeRestore returns nil on an installation that keeps no copies for
// its homes or cannot tell an Owner about an opening.
func composeHomeRestore(deps routeDeps) *homerestore.Service {
	store := controlPlanePostgresStore(deps.v2)
	provider := homeCopyProvider()
	if store == nil || provider == nil || deps.monitor == nil || deps.monitor.notifyOutbox == nil {
		return nil
	}
	// As with a revocation through Connect, an open terminal on the old server
	// ends with its access.
	guards := relayRevokingAccess{access: store, relay: deps.terminalRelay}
	service, err := homerestore.New(deps.v2.db.DB, storageauth.GetEncryptor(), provider, deps.monitor.notifyOutbox, guards)
	if err != nil {
		if deps.log != nil {
			deps.log.Warn("home_restore_unavailable", "error", err)
		}
		return nil
	}
	return service
}

func homeCopyProvider() *backupstore.Client {
	config, err := backupstore.FromEnv()
	if err != nil {
		return nil
	}
	provider, err := backupstore.NewClient(config)
	if err != nil {
		return nil
	}
	return provider
}

// homeRestoreRelease names the StackKits release the next deploy of a home uses.
func homeRestoreRelease(ctx context.Context, tenantID, stackID string, fresh bool) (string, error) {
	read := jobs.CachedTargetStackKitReleaseForStack
	if fresh {
		read = jobs.TargetStackKitReleaseForStack
	}
	release, err := read(ctx, tenantID, stackID)
	if err != nil {
		return "", err
	}
	if release == nil {
		return "", errors.New("no StackKits release is configured")
	}
	return release.Receipt().Version, nil
}

// homeRestoreOrders orders the new server through the admission that every
// managed server goes through.
func homeRestoreOrders(deps routeDeps, actions jobs.RuntimeActions) homerestore.Orders {
	return homerestore.Orders{
		Actions:        actions,
		RecordProvider: deps.orch.RecordManagedProvider,
		Movable:        deps.orch.CanChangeManagedProvider,
		PlanState:      homeRestorePlanState(deps.startup.cfg.DeploymentMode.IsSaaS()),
		SetUp:          stackroutes.RestoredHomeSetUp(deps.startup.cfg.DeploymentMode, deps.orch),
	}
}

// homeRestorePlanState reads the terms of the remote copy: they tell a paused
// plan from an ended one, and Cloud answers them only when it is certain. It is
// nil on an installation without Cloud plans.
func homeRestorePlanState(saas bool) func(ctx context.Context, tenantID, ownerID string) (string, error) {
	if !saas {
		return nil
	}
	reader, err := newManagedAppBudgetReader()
	return func(ctx context.Context, tenantID, ownerID string) (string, error) {
		if err != nil {
			return "", err
		}
		terms, err := reader.remoteCopyTerms(ctx, tenantID, ownerID)
		if err != nil {
			return "", err
		}
		switch terms.State {
		case backupjobs.PlanIncluded:
			return "", nil
		case backupjobs.PlanPaused:
			return homerestore.ReasonSubscriptionPaused, nil
		case backupjobs.PlanNone:
			return homerestore.ReasonSubscriptionEnded, nil
		default:
			return "", errors.New("cloud answered with an unknown state of the plan")
		}
	}
}

// homeRestoreAuthority keeps a missing service an absent authority.
func homeRestoreAuthority(service *homerestore.Service) jobs.HomeRestoreAuthority {
	if service == nil {
		return nil
	}
	return service
}

// supportReplacementCopies keeps a missing service an absent part of the move,
// which then does not start.
func supportReplacementCopies(service *homerestore.Service) jobs.SupportReplacementCopies {
	if service == nil {
		return nil
	}
	return service
}
