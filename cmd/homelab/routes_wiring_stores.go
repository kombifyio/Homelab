package main

import (
	"context"
	"errors"
	"fmt"
	commonauthlocal "github.com/kombifyio/homelab/internal/gocommon/authlocal"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/internal/routes/auth"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/clientpairing"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

func runtimeAuthStore(deps routeDeps) auth.RuntimeStore {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil || deps.startup == nil {
		return auth.RuntimeStore{}
	}
	store := controlplane.NewPostgresStore(deps.v2.db.DB)
	return auth.RuntimeStore{
		Persistence: store, Identities: store,
		TenantID: deps.v2.defaultTenant, InstanceID: deps.startup.identity.ID,
	}
}

func bootstrapCanonicalAuth(ctx context.Context, deps routeDeps) error {
	runtime := runtimeAuthStore(deps)
	if err := runtime.Validate(); err != nil {
		return err
	}
	if err := runtime.Persistence.EnsureAuthInstance(ctx, runtime.TenantID, runtime.InstanceID); err != nil {
		return fmt.Errorf("bind canonical auth instance: %w", err)
	}
	if deps.startup.cfg.DeploymentMode.IsSaaS() {
		return nil
	}
	local, err := newLocalAuthService(deps)
	if err != nil {
		return fmt.Errorf("initialize canonical local auth: %w", err)
	}
	status, err := local.CurrentStatus(ctx)
	if err != nil {
		return fmt.Errorf("read canonical local auth: %w", err)
	}
	if !status.Initialized {
		if _, err := local.Bootstrap(ctx); err != nil {
			return fmt.Errorf("bootstrap canonical local auth: %w", err)
		}
	}
	if status.Claimed {
		subject := "breakglass:" + commonauthlocal.BreakGlassRecordID
		if _, err := runtime.Persistence.GetCloudProfile(ctx, runtime.TenantID, runtime.InstanceID, subject); errors.Is(err, controlplane.ErrNotFound) {
			owner, err := breakglassAuthStore(deps).Get(ctx)
			if err != nil {
				return fmt.Errorf("read claimed canonical owner: %w", err)
			}
			if owner == nil || !owner.Claimed {
				return fmt.Errorf("canonical owner claim changed during profile projection")
			}
			if err := runtime.ProjectLocalOwner(ctx, "", owner.Email); err != nil {
				return fmt.Errorf("project claimed canonical owner: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("read canonical owner profile: %w", err)
		}
	}
	return nil
}

// stackKitCommanderForDeployment keeps command dispatch on the transport the
// enrolled runtime actually polls. Hosted managed runtimes use the authenticated
// HTTPS Guard channel even when the process also exposes a gRPC server for
// other clients. A local Windows controller also uses HTTPS because its Guard
// enrollment is exposed through the private-LAN bridge while gRPC deliberately
// remains loopback-only. Other self-hosted installations retain their mTLS
// gRPC preference when that listener has its certificates. The server is converted to the
// interface only when it exists: a nil *grpcserver.Server in the interface
// would pass every nil check downstream and route commands to no listener.
func stackKitCommanderForDeployment(mode config.DeploymentMode, environment string, https jobs.StackKitCommandSender, grpcSrv *grpcserver.Server) jobs.StackKitCommandSender {
	if stackKitCommandsUseMTLS(mode, environment, grpcSrv) {
		return grpcSrv
	}
	return https
}

// portalSession builds the embedded-SSO session settings from the V2 boot so
// portal-verify can issue the homelab_session cookie the request path needs.
func portalSession(boot *v2Boot, secure bool) auth.PortalSession {
	if boot == nil || boot.session == nil {
		return auth.PortalSession{}
	}
	var authStore controlplane.AuthStore
	if boot.db != nil && boot.db.DB != nil {
		authStore = controlplane.NewPostgresStore(boot.db.DB)
	}
	return auth.PortalSession{
		Manager:    boot.session,
		Browser:    boot.browserSessions,
		CookieName: boot.cookieName,
		Secure:     secure,
		AuthStore:  authStore,
	}
}

func stackControlPlaneStores(boot *v2Boot) stackroutes.ControlPlaneStores {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return stackroutes.ControlPlaneStores{}
	}
	store := controlPlanePostgresStore(boot)
	return stackroutes.ControlPlaneStores{
		Stacks:     store,
		Jobs:       store,
		Wallet:     store,
		Activity:   store,
		Drift:      store,
		Servers:    store,
		Routing:    stackrouting.NewPostgresStore(boot.db.DB),
		Homelabs:   store,
		WizardRuns: store,
		Services:   store,
		Onboarding: store,
		// The creating person's setup_autonomy becomes a new stack's
		// install.bootstrapLevel; existing stacks keep their persisted value.
		SelfDisclosures: store,
	}
}

func controlPlanePostgresStore(boot *v2Boot) *controlplane.PostgresStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlplane.NewPostgresStore(boot.db.DB, controlplane.WithServerEventProjector(boot.serverEventProjector),
		controlplane.WithGuardFailureProjector(boot.guardFailureProjector),
		controlplane.WithApplicationHealth(),
		controlplane.WithFailureTelemetry(boot.failureTelemetry))
}

// walletSecretReferences resolves the Wallet item a request names in place of
// a secret: the kombify Wallet when the deployment reads it, otherwise the
// built-in wallet.
func walletSecretReferences(deps routeDeps) routes.WalletSecretReferences {
	return routes.WalletSecretReferences{Kombify: deps.wallet, Legacy: walletControlPlaneStore(deps.v2)}
}

func walletControlPlaneStore(boot *v2Boot) controlplane.WalletStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

func activityControlPlaneStore(boot *v2Boot) controlplane.ActivityStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

func workerControlPlaneStore(boot *v2Boot) controlplane.WorkerStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

func clientPairingStore(boot *v2Boot) clientpairing.Store {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return clientpairing.NewPostgresStore(boot.db.DB)
}

func registryControlPlaneStore(boot *v2Boot) controlplane.RegistryStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

func registryPageStore(boot *v2Boot) controlplane.RegistryPageReader {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

func servicePageStore(boot *v2Boot) controlplane.ServicePageReader {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

func rilControlPlaneStore(boot *v2Boot) controlplane.RILStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}
