package main

import (
	"context"
	"fmt"
	"github.com/kombifyio/homelab/internal/layoutadvice"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/discovery"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/remoteguard"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
	"strings"
	"time"
)

func initFeatureService(deps routeDeps) (*features.Service, error) {
	featureStore := featureStateStore(deps)
	return features.NewService(featureStore, features.ServiceConfig{
		Edition: deps.startup.cfg.Edition,
	})
}

// sharedFeatureService returns the one feature service of this boot, creating
// it on first use. It needs a pointer receiver: the service is process-wide
// (it holds the shipped catalog and consent store), so the route
// build and the backup admission must read the same instance from the same
// deps value. A nil result means the service could not start; callers fail
// closed.
func (deps *routeDeps) sharedFeatureService() *features.Service {
	if deps.featureSvc != nil {
		return deps.featureSvc
	}
	featureSvc, err := initFeatureService(*deps)
	if err != nil {
		if deps.log != nil {
			deps.log.Error("feature_routes_init_failed", "error", err)
		}
		return nil
	}
	deps.featureSvc = featureSvc
	return featureSvc
}

// registerWizardRoutes wires the native v2 wizard surfaces: the read-only
// projection preview (package routes) and the persisting wizard-run facade
// (package stacks). The validator stays nil (both fail closed with a precise
// reason) when the pinned-release admission is missing or rejects.
func registerWizardRoutes(router *httpx.Router, deps routeDeps, featureSvc *features.Service, managedLeases jobs.ManagedLeaseManager, managedExpansion *routes.ManagedRuntimeExpansion) {
	stores := stackControlPlaneStores(deps.v2)
	cfg := routes.WizardRouteConfig{
		RemoteSSHTester: routes.NewDiscoveryRemoteSSHAdapter(discovery.New()),
		ServerReach: func(ctx context.Context, tenantID string, credentials remoteguard.Credentials) error {
			origin, pin := serverBridge(deps)
			if origin == "" {
				return nil
			}
			return remoteguard.NewEnroller(remoteguard.Config{HostKeys: discovery.NewHostKeyStore("")}).
				CheckReach(ctx, tenantID, remoteguard.Request{Credentials: credentials, ControlPlaneURL: origin, LANPin: pin})
		},
		ConnectServer: routes.NewRemoteServerConnector(deps.tunnel, trust.RouteStores{Workers: workerControlPlaneStore(deps.v2)}),
		Wallet:        stores.Wallet,
		KombifyWallet: deps.wallet,
		Servers:       stores.Servers,
		Services:      stores.Services,
		Stacks:        stores.Stacks,
	}
	if featureSvc != nil {
		cfg.Features = featureSvc
	}
	addresses := addressEnrollment(deps)
	cfg.KombifyMeAddresses = addresses != nil
	// Without HOMELAB_STACKKIT_SPEC_TEMPLATES the source is nil; leave the
	// interface unset so the wizard answers its precise "templates unavailable".
	if seeds := specv2.NewTemplateSeedSourceFromEnv(); seeds != nil {
		cfg.Seeds = seeds
	}
	var migrator specv2.SpecMigrator
	validator, err := specv2.NewCLIValidatorFromEnv()
	if err != nil {
		fmt.Printf("⚠️  Wizard validator admission failed (previews will 503): %v\n", err)
	} else if validator != nil {
		cfg.Validator = validator
		cfg.Projector = specv2.NewReleaseProjector(validator)
		cfg.ReleaseVersion = validator.ReleaseVersion
		migrator = validator
		stackroutes.ConfigureSpecMigrator(migrator)
	}
	routes.RegisterWizardRoutes(router, cfg)
	multiNodeJoin := newMultiNodeJoinGate()
	layoutAdvice := newLayoutAdvice(deps, stores, cfg.Projector, validator, multiNodeJoin)
	layoutRoutes := routes.LayoutRecommendationRouteConfig{Service: layoutAdvice}
	if featureSvc != nil {
		layoutRoutes.Features = featureSvc
	}
	routes.RegisterLayoutRecommendationRoutes(router, layoutRoutes)

	notificationOutbox := applicationNotices(deps)
	wizardRunConfig := stackroutes.WizardRunRouteConfig{
		AuthRuntime:      runtimeAuthStore(deps),
		Orch:             deps.orch,
		DeploymentMode:   deps.startup.cfg.DeploymentMode,
		Features:         featureSvc,
		Seeds:            cfg.Seeds,
		Projector:        cfg.Projector,
		Validator:        cfg.Validator,
		Migrator:         migrator,
		ReleaseVersion:   cfg.ReleaseVersion,
		ManagedLeases:    managedLeases,
		ManagedExpansion: adaptWizardManagedRuntimeExpansion(managedExpansion),
		ExistingServers: routes.NewWizardExistingServers(routes.StackOperationsRouteStores{
			Stacks: stores.Stacks, Servers: stores.Servers, Workers: workerControlPlaneStore(deps.v2),
		}),
		ExistingHomeAssistant: routes.ExistingHomeAssistant(stores.Servers, stores.Services),
		HomeAddress:           routes.NewWizardHomeAddress(stores.Servers, jobs.NewHomeAddressDispatcher(deps.orch.StackKitCommander())),
		MultiNodeJoin:         multiNodeJoin,
		GuestProvisioner:      wizardCustomerGuestProvisioner(deps, managedLeases),
		NotificationOutbox:    notificationOutbox,
		Trust: trust.RouteStores{
			Stacks:  stores.Stacks,
			Workers: workerControlPlaneStore(deps.v2),
			Jobs:    stores.Jobs,
		},
		Wallet:          stores.Wallet,
		KombifyWallet:   deps.wallet,
		LayoutAdvice:    layoutAdvice,
		LANBridge:       func() (string, string) { return serverBridge(deps) },
		GuardBinaryPins: func() (string, error) { return routes.VerifiedGuardBinaryPins(time.Now().UTC()) },
	}
	if addresses != nil {
		wizardRunConfig.AddressEnrollment = addresses
	}
	stackroutes.RegisterWizardRunRoutes(router, wizardRunConfig)
	// The durable remote_enrollment job type runs through the queue; the
	// executor keeps the wizard's wallet and pairing custody as the single
	// credential path for both the HTTP and the queue lane.
	if deps.orch != nil {
		deps.orch.ConfigureRemoteEnrollment(stackroutes.NewRemoteEnrollmentExecutor(wizardRunConfig))
	}

	// The onboarding journey rides along here because it reads the same
	// wizard-era facts (Homelab intent, StackKit Deployments, Nodes, services) and answers
	// the same entitlement question as the create path.
	stackroutes.RegisterOnboardingRoutes(router, stackroutes.OnboardingRouteConfig{
		DeploymentMode:  deps.startup.cfg.DeploymentMode,
		Features:        featureSvc,
		DefaultTenantID: defaultTenantForOnboarding(deps.v2),
	})
}

// newLayoutAdvice builds the layout recommendation service: the Unifier's
// Layout Planner over the canonical servers, verified by the pinned StackKits
// feasibility operation and recorded on the RIL action-card authority. It is
// nil without the Postgres control plane, and the routes then answer 503.
// newMultiNodeJoinGate reads multi-node join from the released kit metadata
// the catalog routes read. Without it no enrolled server joins a deployment.
func newMultiNodeJoinGate() layoutadvice.MultiNodeJoin {
	loader, err := unifier.NewStackKitLoader()
	if err != nil || loader == nil {
		fmt.Printf("⚠️  Joining enrolled servers disabled: %v\n", err)
		return nil
	}
	return loader
}

func newLayoutAdvice(deps routeDeps, stores stackroutes.ControlPlaneStores, projector specv2.Projector, validator *specv2.CLIValidator, multiNodeJoin layoutadvice.MultiNodeJoin) *layoutadvice.Service {
	servers := serverRuntimeControlPlaneStore(deps.v2)
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil || stores.Stacks == nil || servers == nil {
		return nil
	}
	workers, err := routes.NewLayoutWorkerInventory(workerControlPlaneStore(deps.v2))
	if err != nil {
		fmt.Printf("⚠️  Layout recommendations disabled: %v\n", err)
		return nil
	}
	service := &layoutadvice.Service{
		Stacks: stores.Stacks, Servers: servers, Workers: workers,
		Catalog: stackkitrelease.ResolveUseCaseCatalog, Projector: projector,
		Records: actions.NewPostgresAuthority(deps.v2.db.DB), Jobs: stores.Jobs,
		MultiNodeJoin: multiNodeJoin,
	}
	if validator != nil {
		service.Checker = validator
	}
	return service
}

func adaptWizardManagedRuntimeExpansion(expansion *routes.ManagedRuntimeExpansion) stackroutes.WizardManagedRuntimeExpansion {
	if expansion == nil {
		return nil
	}
	return stackroutes.WizardManagedRuntimeExpansionFunc(func(e *httpx.Event, request stackroutes.WizardManagedRuntimeExpansionRequest) (*stackroutes.WizardManagedRuntimeExpansionResult, error) {
		result, err := expansion.Execute(e, routes.ManagedRuntimeExpansionRequest{
			StackID: request.StackID, IdempotencyKey: request.IdempotencyKey,
			RuntimeSlotKey: request.RuntimeSlotKey, NodeRole: request.NodeRole,
			RuntimeOfferingID: request.RuntimeOfferingID, ProviderID: request.ProviderID,
			ProviderRegion: request.ProviderRegion, IONOSDatacenter: request.IONOSDatacenter,
			StackKit: request.StackKit, Services: append([]string(nil), request.Services...),
		})
		if result == nil {
			return nil, err
		}
		return &stackroutes.WizardManagedRuntimeExpansionResult{
			StackID: result.KitDeploymentID, JobID: result.JobID,
			RuntimeSlotKey: result.RuntimeSlotKey, RuntimeSlotID: result.RuntimeSlotID,
			LeaseID: result.LeaseID, RuntimeServerID: result.RuntimeServerID,
			ResourceGenerationID: result.ResourceGenerationID, OperationID: result.OperationID,
			ProviderID: result.ProviderID, ProviderRegion: result.ProviderRegion,
			IONOSDatacenter: result.IONOSDatacenter, NodeRole: result.NodeRole,
			RuntimeOfferingID: result.RuntimeOfferingID, EnrollmentStatus: result.EnrollmentStatus,
			RuntimePhase: result.RuntimePhase, IdempotentReplay: result.IdempotentReplay,
			Message: result.Message, Warnings: append([]string(nil), result.Warnings...),
		}, err
	})
}

func defaultTenantForOnboarding(boot *v2Boot) string {
	if boot == nil {
		return ""
	}
	return strings.TrimSpace(boot.defaultTenant)
}
