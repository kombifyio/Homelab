package main

import (
	"context"
	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/internal/substrateprovision"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"os"
)

func registerLocalHomeAssistantMigrations(router *httpx.Router, cfg *config.Config, deps routeDeps, manager jobs.ManagedLeaseManager, stacks controlplane.StackStore) {
	routeConfig := routes.HomeAssistantMigrationRoutes{}
	path := os.Getenv("HOMELAB_HOME_ASSISTANT_BINDINGS_FILE")
	if path != "" {
		if !cfg.DeploymentMode.IsSelfHosted() || deps.v2 == nil || deps.v2.db == nil {
			panic("Home Assistant native migration requires a local executor and durable database")
		}
		bindings, tenants, err := homeassistant.LoadLocalBindings(context.Background(), deps.v2.db.DB, path)
		if err != nil {
			panic("Home Assistant local binding initialization failed: " + err.Error())
		}
		admission, ok := manager.(substrateprovision.Admission)
		if !ok {
			panic("Home Assistant migration requires native customer substrate admission")
		}
		service := substrateprovision.New(deps.v2.db.DB, admission)
		for _, binding := range bindings {
			if runtime, ok := binding.Runtime.(*homeassistant.ProxmoxMigrationRuntime); ok {
				runtime.Provisioner = &homeAssistantSubstrateProvisioner{db: deps.v2.db.DB, service: service, request: binding.ProvisionRequest}
			}
		}
		if err := homeassistant.RegisterBindings(deps.workflowEngine, bindings); err != nil {
			panic(err)
		}
		routeConfig = routes.HomeAssistantMigrationRoutes{Engine: deps.workflowEngine, Bindings: bindings, Tenants: tenants, Services: routes.NewHomeAssistantLockReader(deps.v2.db.DB)}
	}
	routes.RegisterHomeAssistantMigrationRoutes(router, routeConfig)
	if deps.homeAssistantMoves != nil {
		*deps.homeAssistantMoves = routeConfig
	}
	enrollments := deps.homeAssistantEnrollments
	if enrollments == nil {
		enrollments = bootHomeAssistantEnrollments(cfg, deps)
	}
	hostedCopies := homeAssistantHostedCopyReader(cfg, deps)
	operations := routes.HomeAssistantOperationRoutes{
		Recovery:        routeConfig.Bindings,
		RecoveryTenants: routeConfig.Tenants,
		Enrollments:     enrollments,
		HostedCopies:    hostedCopies,
	}
	if enrollments != nil && len(enrollments.Files) > 0 {
		operations.Bindings = enrollments.Files
	}
	if len(operations.Bindings) > 0 || operations.HostedCopies != nil {
		if provider := homeCopyProvider(); provider != nil {
			operations.CopyReads = provider
		}
	}
	routes.RegisterHomeAssistantOperationRoutes(router, operations)
	routes.RegisterHomeAssistantEnrollmentRoutes(router, enrollments, walletSecretReferences(deps))
	routes.RegisterHomeAssistantConnectionRoutes(router, enrollments, hostedCopies, stacks, registryControlPlaneStore(deps.v2), operations.CopyReads != nil)
}

func homeAssistantHostedCopyReader(cfg *config.Config, deps routeDeps) *homeassistant.HostedCopyReader {
	if !cfg.DeploymentMode.IsSelfHosted() || deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		return nil
	}
	reader, err := homeassistant.NewHostedCopyReader(deps.v2.db.DB, auth.GetEncryptor())
	if err != nil {
		return nil
	}
	return reader
}

func bootHomeAssistantEnrollments(cfg *config.Config, deps routeDeps) *homeassistant.EnrollmentStore {
	store := homeAssistantEnrollmentStore(cfg, deps)
	if ownerPath := os.Getenv("HOMELAB_HOME_ASSISTANT_OWNERS_FILE"); ownerPath != "" {
		if !cfg.DeploymentMode.IsSelfHosted() || deps.v2 == nil || deps.v2.db == nil {
			panic("Home Assistant lifecycle requires local execution and durable custody")
		}
		owners, err := homeassistant.LoadLocalOwnerBindings(context.Background(), deps.v2.db.DB, ownerPath)
		if err != nil {
			panic("Home Assistant lifecycle initialization failed: " + err.Error())
		}
		if store != nil {
			store.Managed = routes.ManagedHomeAssistants(controlPlanePostgresStore(deps.v2))
			store.BindFiles(owners)
		}
	}
	return store
}

func homeAssistantEnrollmentStore(cfg *config.Config, deps routeDeps) *homeassistant.EnrollmentStore {
	if !cfg.DeploymentMode.IsSelfHosted() || deps.v2 == nil || deps.v2.db == nil {
		return nil
	}
	store := &homeassistant.EnrollmentStore{DB: deps.v2.db.DB, Encryptor: auth.GetEncryptor()}
	store.VerifyFreshEndpoint = store.VerifyNativeGuestEndpoint
	return store
}

func localHomeAssistantOperations(cfg *config.Config, deps routeDeps, fallback routes.WorkerStackKitOperations) routes.WorkerStackKitOperations {
	store := deps.homeAssistantEnrollments
	if store == nil {
		store = bootHomeAssistantEnrollments(cfg, deps)
	}
	path := os.Getenv("HOMELAB_HOME_ASSISTANT_OWNERS_FILE")
	if path == "" && store == nil {
		return fallback
	}
	if !cfg.DeploymentMode.IsSelfHosted() || deps.v2 == nil || deps.v2.db == nil {
		panic("Home Assistant API owner requires local execution and durable custody")
	}
	var bindings []homeassistant.OwnerBinding
	if store != nil && len(store.Files) > 0 {
		bindings = store.Files
	}
	return &homeassistant.OwnerOperations{Bindings: bindings, Fallback: fallback, Enrollments: store}
}
