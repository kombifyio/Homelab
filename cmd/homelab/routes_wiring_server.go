package main

import (
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
	"net/url"
	"strings"
)

type serverRuntimeControlPlaneAuthority interface {
	controlplane.ServerRuntimeStore
	controlplane.SelfOwnedServerDetacher
	controlplane.ServerMaintenanceStore
	controlplane.ServerEventStore
}

// hostOperationsRouteConfig wires the Guard host operation routes. Without a
// typed command channel it returns nil and the routes stay unregistered.
func hostOperationsRouteConfig(deps routeDeps, workers controlplane.WorkerStore, stacks controlplane.StackStore, actionCards *routes.ServiceActionCards) *routes.ServerHostOperationsRouteConfig {
	dispatcher := jobs.NewHostOperationsDispatcher(deps.orch.StackKitCommander())
	if dispatcher == nil || workers == nil {
		return nil
	}
	return &routes.ServerHostOperationsRouteConfig{
		Dispatcher: dispatcher, Workers: workers,
		Entitlements:                routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS()),
		ControlPlaneMachineIDDigest: servermaintenance.LocalMachineIDDigest(""),
		ActionCards:                 actionCards, Stacks: stacks,
	}
}

// restorePointRouteConfig wires the restore point of a server. A part that is
// missing leaves the read on unknown and the operation refused.
func restorePointRouteConfig(deps routeDeps, stacks controlplane.StackStore, actionCards *routes.ServiceActionCards) *routes.ServerRestorePointRouteConfig {
	cfg := &routes.ServerRestorePointRouteConfig{ActionCards: actionCards, Stacks: stacks}
	if deps.guardPosture != nil {
		cfg.Posture = deps.guardPosture
	}
	return cfg
}

// restoreDrillRouteConfig wires the restore test of a server on request: the one
// Homelab repeats by itself. An installation that cannot run it answers so.
func restoreDrillRouteConfig(deps routeDeps, actionCards *routes.ServiceActionCards) *routes.ServerRestoreDrillRouteConfig {
	cfg := &routes.ServerRestoreDrillRouteConfig{ActionCards: actionCards}
	if deps.restoreChecks != nil {
		cfg.Drills = deps.restoreChecks
	}
	return cfg
}

// lastChangeRouteConfig wires undoing the last change of a server. An
// installation that cannot run a rollback answers so.
func lastChangeRouteConfig(deps routeDeps, actionCards *routes.ServiceActionCards) *routes.ServerLastChangeRouteConfig {
	cfg := &routes.ServerLastChangeRouteConfig{ActionCards: actionCards}
	if deps.orch.CanUndoChanges() {
		cfg.Changes = deps.orch
	}
	return cfg
}

// serverRestoreRouteConfig wires restoring a server from its newest backup and
// undoing that. An installation that cannot do it answers so.
func serverRestoreRouteConfig(deps routeDeps, actionCards *routes.ServiceActionCards) *routes.ServerRestoreRouteConfig {
	cfg := &routes.ServerRestoreRouteConfig{ActionCards: actionCards}
	if features := deps.sharedFeatureService(); features != nil {
		cfg.Features = features
	}
	if deps.orch.CanRestoreServers() {
		cfg.Restores = deps.orch
	}
	return cfg
}

// homeReachRouteConfig wires the switch of a running home between "only at home"
// and its own address. Without a typed command channel it returns nil and the
// routes stay unregistered.
func homeReachRouteConfig(deps routeDeps, workers controlplane.WorkerStore, stores stackroutes.ControlPlaneStores) *routes.ServerHomeReachRouteConfig {
	dispatcher := jobs.NewHomeAddressDispatcher(deps.orch.StackKitCommander())
	if dispatcher == nil || workers == nil || stores.Stacks == nil {
		return nil
	}
	cfg := &routes.ServerHomeReachRouteConfig{Changes: deps.orch, Workers: workers, Stacks: stores.Stacks, Routing: stores.Routing}
	if addresses := addressEnrollment(deps); addresses != nil {
		cfg.Enrollment, cfg.CanSave = addresses, deps.wallet.CanCreate
	} else if !kombifyme.InstallZoneRegistrationAvailable() {
		cfg.Address = dispatcher
	}
	return cfg
}

// homeAddressRouteConfig wires the routes of a home's own kombify.me address.
// Without a typed command channel it returns nil and the routes stay
// unregistered.
func homeAddressRouteConfig(deps routeDeps, workers controlplane.WorkerStore, stacks routes.DriveStackReader) *routes.ServerHomeAddressRouteConfig {
	dispatcher := jobs.NewHomeAddressDispatcher(deps.orch.StackKitCommander())
	if dispatcher == nil || workers == nil {
		return nil
	}
	return &routes.ServerHomeAddressRouteConfig{
		Steps:              dispatcher,
		Workers:            workers,
		Stacks:             stacks,
		PendingHomeOnly:    deps.orch.SwitchPendingHomeAddressToHomeOnly,
		RecordPendingEmail: deps.orch.RecordPendingHomeAddressEmail,
	}
}

func driveRouteConfig(deps routeDeps, workers controlplane.WorkerStore, stacks routes.DriveStackReader, jobStore jobs.MediaFolderJobs) *routes.ServerDriveRouteConfig {
	dispatcher := jobs.NewDriveOperationsDispatcher(deps.orch.StackKitCommander())
	if dispatcher == nil || workers == nil {
		return nil
	}
	return &routes.ServerDriveRouteConfig{Dispatcher: dispatcher, Workers: workers, Stacks: stacks, Jobs: jobStore}
}

func serverRuntimeControlPlaneStore(boot *v2Boot) serverRuntimeControlPlaneAuthority {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

// serverAgentCapabilities reports what a server's agent advertised. An mTLS
// agent registers its capabilities with the gRPC server; an HTTPS agent
// restates host maintenance support with every heartbeat, which lands in the
// server metadata. The hub still refuses a host command at dispatch when the
// polling agent does not advertise the capability.
func serverAgentCapabilities(boot *grpcBoot) func(controlplane.ServerRuntime) []string {
	return func(server controlplane.ServerRuntime) []string {
		var capabilities []string
		if boot != nil && boot.server != nil {
			if agent, ok := boot.server.GetAgent(server.WorkerID); ok && agent != nil {
				capabilities = append(capabilities, agent.Capabilities...)
			}
		}
		if capable, _ := server.Metadata[servermaintenance.MetadataHostMaintenance].(bool); capable {
			capabilities = append(capabilities, servermaintenance.AgentCapability)
		}
		return capabilities
	}
}

func currentMTLSStackKitCapabilities(boot *grpcBoot) func(controlplane.ServerRuntime) ([]string, bool) {
	return func(server controlplane.ServerRuntime) ([]string, bool) {
		if boot == nil || boot.server == nil {
			return nil, false
		}
		agent, present := boot.server.GetAgent(server.WorkerID)
		if !present || agent == nil {
			return nil, false
		}
		// A current transport with an incompatible identity or empty ABI may
		// not fall back to a previous HTTPS observation.
		if agent.ID != server.WorkerID || agent.Tenant != server.TenantID {
			return nil, true
		}
		return append([]string(nil), agent.Capabilities...), true
	}
}

// currentMTLSIdentity is the certificate serial of the worker's current mTLS
// session in its tenant, empty without one.
func currentMTLSIdentity(boot *grpcBoot) func(tenantID, workerID string) string {
	return func(tenantID, workerID string) string {
		if boot == nil || boot.server == nil {
			return ""
		}
		agent, present := boot.server.GetAgent(workerID)
		if !present || agent == nil || agent.ID != workerID || agent.Tenant != tenantID {
			return ""
		}
		return agent.CertSerial
	}
}

func serviceRuntimeControlPlaneStore(boot *v2Boot) controlplane.ServiceRuntimeStore {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	return controlPlanePostgresStore(boot)
}

// agentActionGate composes the owner's switch for changes by agents over the
// canonical stores. Without a database it can read no switch and refuses.
func agentActionGate(boot *v2Boot) (*routes.AgentActionGate, error) {
	store := controlPlanePostgresStore(boot)
	if store == nil {
		return routes.NewAgentActionGate(nil, nil, nil)
	}
	return routes.NewAgentActionGate(store, store, actions.NewPostgresAuthority(boot.db.DB))
}

// publicOriginHost is the bare host of this deployment's public origin, which
// is what a probed device is asked to reach. A device that can reach everything
// except us is still a device that cannot enroll.
func publicOriginHost() string {
	origin := strings.TrimSpace(config.PublicOriginFromEnv())
	if origin == "" {
		return ""
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Hostname()
}
