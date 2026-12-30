package routes

import (
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

const (
	registryCollectionServices = "services"
	registryCollectionStacks   = "stacks"

	registryResponseServersKey = "servers"

	registryBaseKit                   = "basement-kit"
	registryCloudKit                  = "cloud-kit"
	registryFoundationRole            = "foundation"
	registryServicePocketID           = "pocket_id"
	registryServiceTypeAuth           = "auth"
	registryServiceTraefik            = "traefik"
	registryServiceMonitor            = "monitoring"
	registryServiceVault              = "vaultwarden"
	registryServiceImmich             = "immich"
	registryServiceFiles              = "files"
	registryUnknownStatus             = "unknown"
	registryObservedState             = "observed"
	registryManagedState              = "managed"
	registryCustomService             = "custom"
	registryStatusArchived            = "archived"
	registryStatusDeploying           = "deploying"
	registryStatusError               = "error"
	registryStatusMigrating           = "migrating"
	registryStatusPendingVerification = "pending_verification"
	registryStatusRunning             = "running"
	registryStatusStopped             = "stopped"
	registryPlacementScopeStack       = "stack"
	stackKitOutputKey                 = "stackkit_outputs"
	stackKitsInventorySource          = "stackkits-inventory"
	runtimeLeaseIDKey                 = "lease_id"
	runtimeHealthDegraded             = "degraded"
)

// stackKitOutputManagementState pins the StackKit job-output projection to the
// canonical source rule instead of hard-coding "managed" a second time.
var stackKitOutputManagementState = string(serviceregistry.ManagementStateForSource(stackKitOutputKey))

type RegistryRouteStores struct {
	// AllowLocalHomeAssistant permits network probes from a self-hosted executor.
	// Hosted instances need a separately authorized LAN executor instead.
	AllowLocalHomeAssistant bool
	Stacks                  controlplane.StackStore
	Workers                 controlplane.WorkerStore
	Registry                controlplane.RegistryStore
	Jobs                    controlplane.JobStore
	// Servers is the canonical serverregistry read model. The Registry Services
	// BFF sources Node lifecycle, connection, health, and last-heartbeat from it
	// instead of composing runtime state from `nodes` + `workers`.
	Servers  controlplane.ServerRuntimeStore
	Services controlplane.ServiceRuntimeStore
	// Page reads everything the registry read needs in one tenant transaction.
	// It must read the same database as the stores above; nil reads them one
	// by one.
	Page controlplane.RegistryPageReader
	// Wallet resolves token_wallet_item_id on the Home Assistant import.
	Wallet WalletSecretReferences
	// TransferRelayActive indicates whether the HTTPS ciphertext relay is
	// configured for NAT-traversed native application relocations.
	TransferRelayActive bool
	// NativeMoveChannelFenced reports that the StackKits command channel of
	// this installation carries the native move protocol
	// (jobs.NativeMoveCommandChannelSupported). Without it the relocation API
	// refuses every native move, so the registry offers no destination.
	NativeMoveChannelFenced bool
	// CommandChannelUnsupported: see ServiceActionCards.ChannelUnsupported.
	CommandChannelUnsupported bool
}

func RegisterRegistryRoutesWithStores(r *httpx.Router, stores RegistryRouteStores) {
	h := registryRouteHandlers{
		stackStore:    stores.Stacks,
		workerStore:   stores.Workers,
		registryStore: stores.Registry,
		jobStore:      stores.Jobs,
		serverStore:   stores.Servers,
		serviceStore:  stores.Services,
		page:          stores.Page,
		pagePause:     &pageReadPause{},
		serviceProjector: &serviceRuntimeHandlers{
			store: stores.Services, stacks: stores.Stacks, servers: stores.Servers, jobs: stores.Jobs,
			now: func() time.Time { return time.Now().UTC() }, applicationAdmission: jobs.ApplicationAdoptionRelease, projectionAdmission: jobs.CachedApplicationAdoptionRelease,
			updates: appcatalog.NewUpdateChecker(), stackKitRelease: pinnedStackKitRelease(), commandChannelUnsupported: stores.CommandChannelUnsupported,
		},
		allowLocalHomeAssistant: stores.AllowLocalHomeAssistant,
		transferRelayActive:     stores.TransferRelayActive,
		nativeMoveChannelFenced: stores.NativeMoveChannelFenced,
		wallet:                  stores.Wallet,
	}
	r.GET("/api/v1/registry/services", h.services)
	r.POST("/api/v1/registry/services/import", h.importUnmanagedService)
	r.POST("/api/v1/registry/services/home-assistant/probe", h.probeHomeAssistant)
	r.POST("/api/v1/registry/services/home-assistant/import", h.importHomeAssistant)
	r.POST("/api/v1/registry/services/home-assistant/detach", h.detachHomeAssistant)
	r.DELETE("/api/v1/registry/services/{id}", h.deleteService)
}

type registryRouteHandlers struct {
	allowLocalHomeAssistant bool
	transferRelayActive     bool
	nativeMoveChannelFenced bool
	wallet                  WalletSecretReferences
	stackStore              controlplane.StackStore
	workerStore             controlplane.WorkerStore
	registryStore           controlplane.RegistryStore
	jobStore                controlplane.JobStore
	serverStore             controlplane.ServerRuntimeStore
	serviceStore            controlplane.ServiceRuntimeStore
	page                    controlplane.RegistryPageReader
	pagePause               *pageReadPause
	serviceProjector        *serviceRuntimeHandlers
}

type registryPayload struct {
	Catalog  []registryCatalogService `json:"catalog"`
	Stacks   []registryStack          `json:"kit_deployments"`
	Servers  []registryServer         `json:"servers"`
	Services []registryService        `json:"services"`
}

type registryStack struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	Status                 string `json:"status"`
	StackKitFoundation     string `json:"stackkit_foundation"`
	ServerMode             string `json:"server_mode,omitempty"`
	RuntimeLane            string `json:"runtime_lane,omitempty"`
	RuntimeOfferingID      string `json:"runtime_offering_id,omitempty"`
	LeaseProvider          string `json:"lease_provider,omitempty"`
	ProviderRegion         string `json:"provider_region,omitempty"`
	IONOSDatacenter        string `json:"ionos_datacenter,omitempty"`
	ServerProvisioningMode string `json:"server_provisioning_mode,omitempty"`
}

type registryServer struct {
	ID              string `json:"id"`
	KitDeploymentID string `json:"kit_deployment_id"`
	Name            string `json:"name"`
	Hostname        string `json:"hostname"`
	Role            string `json:"role"`
	RoleLabel       string `json:"role_label"`
	WorkerID        string `json:"worker_id,omitempty"`
	LeaseID         string `json:"lease_id,omitempty"`
	Status          string `json:"status,omitempty"`
	HealthState     string `json:"health_state,omitempty"`
	LastSeen        string `json:"last_seen,omitempty"`
	RolloutReady    bool   `json:"rollout_ready"`
	// EnvironmentClass is the canonical server's hosting class (local, cloud or
	// unknown), identical to `environment_class` on /api/v1/servers. A row
	// without a canonical aggregate has no placement evidence and is unknown.
	EnvironmentClass string `json:"environment_class"`
}

type registryService struct {
	AllowedActions    []string                   `json:"allowed_actions"`
	InventoryRevision int64                      `json:"inventory_revision"`
	DesiredState      string                     `json:"desired_state"`
	ObservedState     string                     `json:"observed_state"`
	Version           *serviceVersion            `json:"version"`
	Catalog           *appcatalog.Entry          `json:"catalog"`
	MutationLock      serviceRuntimeMutationLock `json:"mutation_lock"`
	Provenance        map[string]interface{}     `json:"provenance,omitempty"`
	ActionGuard       map[string]any             `json:"action_guard,omitempty"`
	ID                string                     `json:"id,omitempty"`
	Name              string                     `json:"name"`
	DisplayName       string                     `json:"display_name"`
	ApplicationKey    string                     `json:"application_key"`
	ApplicationName   string                     `json:"application_name"`
	Type              string                     `json:"type"`
	Status            string                     `json:"status"`
	HealthState       string                     `json:"health_state,omitempty"`
	ObservedAt        string                     `json:"observed_at,omitempty"`
	ManagementState   string                     `json:"management_state"`
	MigrationStatus   string                     `json:"migration_status,omitempty"`
	PlacementScope    string                     `json:"placement_scope"`
	// Move is present when the Placement Board has native move eligibility
	// metadata for this application (admitted destinations, blocked
	// destinations with reasons, and pre-flight warnings).
	Move *registryServiceMove `json:"move,omitempty"`
	// MoveStatus is the newest unfinished native move that covers this
	// application (APPLICATION-MOVE-UNWIND.md, section 10).
	MoveStatus *registryMoveStatus `json:"move_status,omitempty"`
	// moveRuntimeRef, moveRuntimeAdapter, and moveHostDeviceBound are internal
	// runtime facts used by attachRegistryMoves; never serialized.
	moveRuntimeRef      string
	moveRuntimeAdapter  string
	moveHostDeviceBound bool
	// statusRuntimeRef is the StackKits runtime ref of the application
	// whatever its move eligibility, used by attachRegistryMoveStatuses.
	statusRuntimeRef string
	KitDeploymentID  string `json:"kit_deployment_id"`
	StackName        string `json:"stack_name"`
	ServerID         string `json:"server_id"`
	ServerName       string `json:"server_name"`
	Port             int    `json:"port,omitempty"`
	URL              string `json:"url,omitempty"`
	// EnvironmentClass is the hosting class of the server this service runs on,
	// resolved through the same canonical-server match as `servers`, so a
	// legacy node's services carry their server's class. It is omitted when the
	// service has no server: ADR-039 gives serverless placements no class.
	EnvironmentClass string `json:"environment_class,omitempty"`
}

type registryCatalogService struct {
	IconURL     string   `json:"icon_url"`
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Required    bool     `json:"required"`
	Recommended bool     `json:"recommended"`
	Foundations []string `json:"foundations"`
}

func (h registryRouteHandlers) services(e *httpx.Event) error {
	payload, err := h.registryPayload(e)
	if err != nil {
		return err
	}
	return httpx.ConditionalSuccess(e, payload, nil)
}

func (h registryRouteHandlers) registryPayload(e *httpx.Event) (registryPayload, error) {
	ownerID, err := requireAuth(e)
	if err != nil {
		return registryPayload{}, err
	}
	tenantID, err := requireRegistryRouteTenant(e, ownerID, "homelab.registry.read")
	if err != nil {
		return registryPayload{}, err
	}
	if h.stackStore == nil || h.registryStore == nil {
		return registryPayload{}, httpx.NewInternalServerError("Canonical registry stores are unavailable", nil)
	}
	return h.registryPayloadFromStore(e, tenantID, ownerID)
}

func requireRegistryRouteTenant(e *httpx.Event, ownerID, capability string) (string, error) {
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if err != nil {
		return "", err
	}
	return tenant, checkCreationScope(e, tenant, ownerID)
}
