package routes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardfacts"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/guardpower"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

type ServerRuntimeRouteConfig struct {
	Store           controlplane.ServerRuntimeStore
	PortInventory   portinventory.ReadAuthority
	Detacher        controlplane.SelfOwnedServerDetacher
	Policy          InventoryPolicy
	AgentDisconnect func(string) error
	// TerminalRelay is ended for a detached server's Guard; nil has none.
	TerminalRelay *terminalrelay.Hub
	Now           func() time.Time
	// WalletWithdraw tells the owner's kombify Wallet that a detached server
	// is gone, so the Wallet stops delivering to its node and marks the items
	// it held for rotation. Nil (no Wallet) leaves the detach answer without
	// a wallet_withdrawal member.
	WalletWithdraw ServerWalletWithdrawer
	// Maintenance registers POST /api/v1/servers/{serverId}/actions when set.
	Maintenance *ServerMaintenanceRouteConfig
	// Reach adds the kombify Guard reach state to the server read model. Nil in
	// editions without a Cloud connection; the field is then absent.
	Reach ServerReachReader
	// Posture adds the kombify Guard security, recovery and update posture to
	// the server read model and serves the security routes. Nil in editions
	// without posture; the fields are then absent.
	Posture ServerPosture
	// Workers adds the Guard's reported capabilities (identity binding, durable
	// operations, isolation and update posture, credential generation) to the
	// server read model. Nil leaves the section absent.
	Workers ServerWorkerReader
	// RoundTrips adds the persisted authenticated command/result round trip
	// that the Connected readiness fact requires. Nil leaves every server
	// without it, so none reads as Connected.
	RoundTrips ServerRoundTripReader
	// CurrentMTLSIdentity returns the client certificate serial of the
	// worker's current mTLS session, empty without one. An mTLS round trip is
	// verified only under the certificate that is connected now.
	CurrentMTLSIdentity func(tenantID, workerID string) string
	// CurrentMTLSCapabilities distinguishes a present transport with no ABI
	// grant from an absent transport. HTTPS reports are considered only absent it.
	CurrentMTLSCapabilities func(controlplane.ServerRuntime) ([]string, bool)
	// PostureEntitlements gates the repair routes; nil is the fail-closed hosted
	// gate.
	PostureEntitlements EntitlementGate
	// Network serves the owner's home network move routes
	// (GET /servers/{id}/network and POST /servers/{id}/network/rebind). Nil
	// leaves them unregistered.
	Network *ServerNetworkRouteConfig
	// HostOperations serves the owner's host inspection and action routes
	// under /api/v1/servers/{serverId}/host/. Nil leaves them unregistered.
	HostOperations *ServerHostOperationsRouteConfig
	// Drives serves GET and POST /api/v1/servers/{serverId}/drives. Nil leaves
	// them unregistered.
	Drives *ServerDriveRouteConfig
	// HomeAddress serves GET and POST /api/v1/servers/{serverId}/home-address.
	// Nil leaves them unregistered.
	HomeAddress *ServerHomeAddressRouteConfig
	// HomeReach serves GET and POST /api/v1/servers/{serverId}/home-reach.
	// Nil leaves them unregistered.
	HomeReach *ServerHomeReachRouteConfig
	// BindingRepair registers POST /api/v1/servers/{serverId}/binding-repair
	// and advertises re_pair. Nil leaves both absent.
	BindingRepair BindingRepairMinter
	// Home serves the StackKits home a server reports and registers
	// POST /api/v1/servers/{serverId}/home. Nil leaves both absent.
	Home *ServerHomeRouteConfig
	// RestorePoints serves GET and POST /api/v1/servers/{serverId}/restore-point
	// and adds the newest restore point to the maintenance impact. Nil leaves
	// the routes unregistered and the impact's restore point unknown.
	RestorePoints *ServerRestorePointRouteConfig
	// RestoreDrills serves GET and POST /api/v1/servers/{serverId}/restore-drill.
	// Nil leaves the routes unregistered.
	RestoreDrills *ServerRestoreDrillRouteConfig
	// LastChanges serves GET /api/v1/servers/{serverId}/last-change and
	// POST /api/v1/servers/{serverId}/last-change/undo. nil leaves both
	// unregistered.
	LastChanges *ServerLastChangeRouteConfig
	// Restores serves GET and POST /api/v1/servers/{serverId}/restore and
	// POST /api/v1/servers/{serverId}/restore/undo. nil leaves them unregistered.
	Restores *ServerRestoreRouteConfig
}

// ServerWalletWithdrawer withdraws a detached server's node from the owner's
// kombify Wallet by the server's Agent id. Repeating it is harmless.
type ServerWalletWithdrawer interface {
	HostWithdraw(ctx context.Context, owner, agentID string) (kombifywallet.HostWithdrawal, error)
}

// serverWalletWithdrawalTimeout bounds the Wallet call after a detach that
// has already committed; the detach never waits longer for it.
const serverWalletWithdrawalTimeout = 10 * time.Second

// selfOwnedServerDetachResponse is the detach receipt and, with a Wallet,
// what the Wallet recorded for the server.
type selfOwnedServerDetachResponse struct {
	*controlplane.SelfOwnedServerDetachReceipt
	WalletWithdrawal *serverWalletWithdrawal `json:"wallet_withdrawal,omitempty"`
}

// serverWalletWithdrawal reports the Wallet bookkeeping of a detach: state
// "recorded" with the item counts, or "failed" with the Wallet's reason. A
// failure leaves the detach in place; repeating the detach retries it.
type serverWalletWithdrawal struct {
	State             string `json:"state"`
	TargetsRemoved    int    `json:"targets_removed"`
	ItemsNeedRotation int    `json:"items_need_rotation"`
	ReasonCode        string `json:"reason_code,omitempty"`
	Retryable         bool   `json:"retryable,omitempty"`
}

// ServerReachReader reads the persisted kombify Guard reach rows of a tenant.
type ServerReachReader interface {
	ListByTenant(ctx context.Context, tenantID string) ([]guardreach.Row, error)
}

type serverRuntimeHandlers struct {
	store           controlplane.ServerRuntimeStore
	ports           portinventory.ReadAuthority
	detacher        controlplane.SelfOwnedServerDetacher
	policy          InventoryPolicy
	agentDisconnect func(string) error
	terminalRelay   *terminalrelay.Hub
	now             func() time.Time
	maintenance     *serverMaintenanceHandlers
	reach           ServerReachReader
	walletWithdraw  ServerWalletWithdrawer

	posture                 ServerPosture
	postureEntitlements     EntitlementGate
	workers                 ServerWorkerReader
	roundTrips              ServerRoundTripReader
	currentMTLSIdentity     func(tenantID, workerID string) string
	currentMTLSCapabilities func(controlplane.ServerRuntime) ([]string, bool)
	network                 *ServerNetworkRouteConfig
	hostOps                 *serverHostOperationsHandlers
	drives                  *ServerDriveRouteConfig
	// driveReads keeps the last state each server reported of its drives.
	driveReads  *readcoalesce.Group[serverDriveState]
	homeAddress *ServerHomeAddressRouteConfig
	homeReach   *ServerHomeReachRouteConfig
	// availabilityReader and availabilityConfirmer back the node availability
	// routes. They are the canonical server store itself; a store that cannot
	// serve a windowed transition read or the confirmation write leaves the
	// routes unregistered.
	availabilityReader    serverTransitionWindowReader
	availabilityConfirmer controlplane.ServerAvailabilityConfirmer
	eventStore            controlplane.ServerEventStore
	// maintenanceWindows writes the owner's maintenance window; offsite tells
	// which servers hold a finished remote copy. Both are the canonical
	// server store itself and optional.
	maintenanceWindows controlplane.ServerMaintenanceWindowWriter
	offsite            controlplane.OffsiteBackupServerReader
	// bindingRepair mints the one-time install command that pairs this server
	// again. Nil leaves the route unregistered and re_pair unadvertised.
	bindingRepair BindingRepairMinter
	// appliedStates backs GET /api/v1/servers/{serverId}/applied-state. It is
	// the canonical server store itself; a store without the applied-state
	// record leaves the route unregistered.
	appliedStates controlplane.AppliedStateReader
	// home backs the home projection and its confirmation route.
	home *ServerHomeRouteConfig
	// restorePoints backs the restore point routes and the restore point of
	// the maintenance impact.
	restorePoints *ServerRestorePointRouteConfig
	// restoreDrills backs the restore drill routes.
	restoreDrills *ServerRestoreDrillRouteConfig
	// lastChanges backs reading and undoing the last change.
	lastChanges *ServerLastChangeRouteConfig
	// restores backs restoring a server and undoing that.
	restores *ServerRestoreRouteConfig
}

type serverRuntimeResponse struct {
	ID              string `json:"id"`
	NodeID          string `json:"node_id"`
	KitDeploymentID string `json:"kit_deployment_id,omitempty"`
	Name            string `json:"name"`
	// DisplayName is the owner-chosen name when one is set; Name already
	// reports it, so clients can tell a rename apart from a projected name.
	DisplayName string `json:"display_name,omitempty"`
	// WorkerID is the bound Guard agent identity. It is additive on this
	// response and exists because the canonical read model is now the UI's only
	// server source (kombify-Techstack-nzy1.7): the pairing flow has to be able
	// to tell "a Guard agent is bound to this aggregate" apart from "a server
	// row exists" without consulting a secondary Registry projection.
	WorkerID          string                       `json:"worker_id,omitempty"`
	NodeRole          string                       `json:"node_role,omitempty"`
	Lifecycle         serverRuntimeLifecycle       `json:"lifecycle"`
	Connection        serverRuntimeConnection      `json:"connection"`
	Health            serverRuntimeHealth          `json:"health"`
	Channels          []controlplane.ServerChannel `json:"channels"`
	InventoryRevision int64                        `json:"inventory_revision"`
	Provider          serverRuntimeProvider        `json:"provider"`
	// EnvironmentClass and Offering are the canonical hosting classification.
	// Managed VPS remains cloud/managed_vps; provider-native managed workloads
	// do not appear in this server response at all.
	EnvironmentClass  string                      `json:"environment_class"`
	Offering          string                      `json:"offering,omitempty"`
	ProviderID        string                      `json:"provider_id,omitempty"`
	ProviderTargetRef string                      `json:"provider_target_ref,omitempty"`
	AvailabilityOwner string                      `json:"availability_owner,omitempty"`
	OperationsOwner   string                      `json:"operations_owner,omitempty"`
	TargetEvidence    serverRuntimeTargetEvidence `json:"target_evidence"`
	LastOutcome       *outcome.Decision           `json:"last_outcome,omitempty"`
	MutationsAllowed  bool                        `json:"mutations_allowed"`
	// PublicAddressReady reports that the runtime record carries a globally
	// routable public IPv4 another node can dial; the address itself is not
	// served.
	PublicAddressReady bool `json:"public_address_ready"`
	// AllowedActions is the node-scoped capability contract: exactly the
	// operations this server's own state admits, each backed by an endpoint that
	// exists. StackActions is the separate StackKit-deployment scope. They are
	// never merged - a node operation and a kit operation have different blast
	// radius, different authority and different failure modes.
	AllowedActions []string `json:"allowed_actions"`
	StackActions   []string `json:"stack_actions"`
	// Maintenance is the owner's maintenance window of this machine. Inside an
	// active window the machine's absence is planned: it counts as planned time
	// in availability and raises no unreachable notification or runtime alert.
	Maintenance serverRuntimeMaintenance `json:"maintenance"`
	// OffsiteBackup is true once a finished copy of the home's backup lies in
	// the store of its owner's plan and can still be read. It is absent when
	// the store cannot say. No server holds another server's backup copy.
	OffsiteBackup *bool `json:"offsite_backup,omitempty"`
	// Reach is the persisted kombify Guard reach state: whether kombify.me
	// answers for this server and whether Connect lists it. It is never derived
	// client-side, and it never blocks or changes Guard enrollment.
	Reach *guardreach.View `json:"reach,omitempty"`
	// Security, Recovery and Updates are the persisted kombify Guard posture.
	// Nothing in them is derived from the heartbeat: a connected, healthy server
	// without fresh evidence is unknown, and a snapshot's age never says that a
	// restore works.
	Security *serverSecurity        `json:"security,omitempty"`
	Recovery *guardposture.Recovery `json:"recovery,omitempty"`
	Updates  *guardposture.Updates  `json:"updates,omitempty"`
	// Power is the persisted UPS-aware power protection of this Guard. A Guard
	// without UPS protection reports no section, never "protected".
	Power *guardpower.View `json:"power,omitempty"`
	// Connector is the persisted state of the kombify connector's service. A
	// missing, failed or old observation is unknown, never off.
	Connector *guardposture.ConnectorView `json:"connector,omitempty"`
	// Capabilities are the Guard facts the control plane persisted for this
	// server's worker; see serverRuntimeCapabilities.
	Capabilities *serverRuntimeCapabilities `json:"capabilities,omitempty"`
	// GuardReadiness is the canonical 7-fact Guard readiness assessment
	// evaluated by the backend from persisted evidence (GUARD-RELIABILITY-SECURITY-TARGET.md §5.1).
	GuardReadiness *guardfacts.Assessment `json:"guard_readiness,omitempty"`
	// Home is the StackKits home the owner installed on this server
	// themselves; see serverHome.
	Home      *serverHome `json:"home,omitempty"`
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// serverRuntimeMaintenance is the maintenance window read model. StartsAt,
// EndsAt and Reason are present only while Active.
type serverRuntimeMaintenance struct {
	Active   bool       `json:"active"`
	StartsAt *time.Time `json:"starts_at,omitempty"`
	EndsAt   *time.Time `json:"ends_at,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

func serverMaintenanceView(server controlplane.ServerRuntime, now time.Time) serverRuntimeMaintenance {
	window, active := controlplane.ServerMaintenanceWindowOf(server, now)
	if !active {
		return serverRuntimeMaintenance{}
	}
	starts, ends := window.StartsAt, window.EndsAt
	return serverRuntimeMaintenance{Active: true, StartsAt: &starts, EndsAt: &ends, Reason: window.Reason}
}

type serverRuntimeLifecycle struct {
	State        string     `json:"state"`
	DesiredState string     `json:"desired_state"`
	EndedAt      *time.Time `json:"ended_at,omitempty"`
}

type serverRuntimeConnection struct {
	State            string     `json:"state"`
	ReasonCode       string     `json:"reason_code,omitempty"`
	ChangedAt        time.Time  `json:"changed_at"`
	LastHeartbeatAt  *time.Time `json:"last_heartbeat_at,omitempty"`
	StalenessSeconds *int64     `json:"staleness_seconds,omitempty"`
}

type serverRuntimeHealth struct {
	State      string     `json:"state"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	// ReasonCode is application_down when the server itself is healthy and one
	// of its applications is not. Such a server still takes connections and
	// rollouts.
	ReasonCode string `json:"reason_code,omitempty"`
}

type serverRuntimeProvider struct {
	LeaseID string `json:"lease_id,omitempty"`
	Ref     string `json:"ref,omitempty"`
}

// serverRuntimeTargetEvidence describes the freshness of the classification
// evidence only. "recorded" is not an availability or SLA assertion.
type serverRuntimeTargetEvidence struct {
	Ref        string                       `json:"ref,omitempty"`
	ObservedAt *time.Time                   `json:"observed_at,omitempty"`
	Freshness  serverRuntimeTargetFreshness `json:"freshness"`
}

type serverRuntimeTargetFreshness struct {
	State      string `json:"state"`
	AgeSeconds *int64 `json:"age_seconds,omitempty"`
}

// ServerMaintenanceRoutes exposes only the canonical maintenance leaves that
// MCP can invoke with its already verified request context.
type ServerMaintenanceRoutes struct {
	Action httpx.HandlerFunc
	Impact httpx.HandlerFunc
}

// RegisterServerRuntimeRoutes returns disabled maintenance leaves as nil.
func RegisterServerRuntimeRoutes(r *httpx.Router, cfg ServerRuntimeRouteConfig) ServerMaintenanceRoutes {
	if cfg.Store == nil {
		panic("RegisterServerRuntimeRoutes: server runtime store required")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	_, reachControl := cfg.Reach.(ServerReachControl)
	if (cfg.Detacher != nil || cfg.Maintenance != nil || cfg.Posture != nil || reachControl || cfg.Network != nil || cfg.HostOperations != nil || cfg.Drives != nil || cfg.HomeAddress != nil || cfg.HomeReach != nil || cfg.RestorePoints != nil || cfg.RestoreDrills != nil || cfg.LastChanges != nil || cfg.Restores != nil || cfg.Home != nil) && cfg.Policy == nil {
		panic("RegisterServerRuntimeRoutes: inventory policy required for server detach, maintenance, security repair and reach")
	}
	h := serverRuntimeHandlers{
		store: cfg.Store, ports: cfg.PortInventory, detacher: cfg.Detacher, policy: cfg.Policy,
		agentDisconnect: cfg.AgentDisconnect, terminalRelay: cfg.TerminalRelay, now: cfg.Now, maintenance: newServerMaintenanceHandlers(cfg.Maintenance),
		reach: cfg.Reach, posture: cfg.Posture, postureEntitlements: cfg.PostureEntitlements, workers: cfg.Workers,
		roundTrips:              cfg.RoundTrips,
		currentMTLSIdentity:     cfg.CurrentMTLSIdentity,
		network:                 cfg.Network,
		hostOps:                 newServerHostOperationsHandlers(cfg.HostOperations),
		currentMTLSCapabilities: cfg.CurrentMTLSCapabilities,
		walletWithdraw:          cfg.WalletWithdraw,
		bindingRepair:           cfg.BindingRepair,
		drives:                  cfg.Drives,
		driveReads:              newServerDriveReads(),
		homeAddress:             cfg.HomeAddress,
		homeReach:               cfg.HomeReach,
		home:                    cfg.Home,
		restorePoints:           cfg.RestorePoints,
		restoreDrills:           cfg.RestoreDrills,
		lastChanges:             cfg.LastChanges,
		restores:                cfg.Restores,
	}
	r.GET("/api/v1/servers", h.list)
	r.GET("/api/v1/servers/{serverId}", h.get)
	r.GET("/api/v1/servers/{serverId}/ports", h.portInventory)
	r.GET("/api/v1/servers/{serverId}/transitions", h.transitions)
	r.GET("/api/v1/servers/{serverId}/agent-actions", h.agentActionsRead)
	r.PUT("/api/v1/servers/{serverId}/agent-actions", h.agentActionsSet)
	r.GET("/api/v1/servers/{serverId}/execution-node-role", h.executionNodeRoleRead)
	r.PUT("/api/v1/servers/{serverId}/execution-node-role", h.executionNodeRoleSet)
	h.availabilityReader, _ = cfg.Store.(serverTransitionWindowReader)
	h.appliedStates, _ = cfg.Store.(controlplane.AppliedStateReader)
	if h.appliedStates != nil {
		r.GET("/api/v1/servers/{serverId}/applied-state", h.appliedState)
	}
	h.availabilityConfirmer, _ = cfg.Store.(controlplane.ServerAvailabilityConfirmer)
	h.eventStore, _ = cfg.Store.(controlplane.ServerEventStore)
	h.maintenanceWindows, _ = cfg.Store.(controlplane.ServerMaintenanceWindowWriter)
	h.offsite, _ = cfg.Store.(controlplane.OffsiteBackupServerReader)
	if h.eventStore != nil {
		r.PUT("/api/v1/servers/{serverId}/location", h.locationSet)
	}
	if h.maintenanceWindows != nil {
		r.PUT("/api/v1/servers/{serverId}/maintenance-window", h.maintenanceWindowSet)
		r.DELETE("/api/v1/servers/{serverId}/maintenance-window", h.maintenanceWindowEnd)
	}
	if h.availabilityReader != nil {
		r.GET("/api/v1/servers/{serverId}/availability", h.availabilityRead)
		if h.availabilityConfirmer != nil {
			r.PUT("/api/v1/servers/{serverId}/availability", h.availabilityConfirm)
		}
	}
	if cfg.Detacher != nil {
		r.POST("/api/v1/servers/{serverId}/detach", h.detach)
	}
	if h.bindingRepair != nil {
		r.POST("/api/v1/servers/{serverId}/binding-repair", h.bindingRepairPair)
	}
	if h.home != nil {
		r.POST("/api/v1/servers/{serverId}/home", h.confirmHome)
	}
	if h.drives != nil {
		r.GET("/api/v1/servers/{serverId}/drives", h.serverDrives)
		r.POST("/api/v1/servers/{serverId}/drives", h.serverDriveAction)
	}
	if h.restorePoints != nil {
		r.GET("/api/v1/servers/{serverId}/restore-point", h.restorePointRead)
		r.POST("/api/v1/servers/{serverId}/restore-point", h.restorePointCreate)
	}
	if h.restoreDrills != nil {
		r.GET("/api/v1/servers/{serverId}/restore-drill", h.restoreDrillRead)
		r.POST("/api/v1/servers/{serverId}/restore-drill", h.restoreDrillRun)
	}
	if h.lastChanges != nil {
		r.GET("/api/v1/servers/{serverId}/last-change", h.lastChangeRead)
		r.POST("/api/v1/servers/{serverId}/last-change/undo", h.lastChangeUndo)
	}
	if h.restores != nil {
		r.GET("/api/v1/servers/{serverId}/restore", h.serverRestoreRead)
		r.POST("/api/v1/servers/{serverId}/restore", h.serverRestoreRun)
		r.POST("/api/v1/servers/{serverId}/restore/undo", h.serverRestoreUndo)
	}
	if h.homeAddress != nil {
		r.GET("/api/v1/servers/{serverId}/home-address", h.serverHomeAddress)
		r.POST("/api/v1/servers/{serverId}/home-address", h.serverHomeAddressAction)
	}
	if h.homeReach != nil {
		r.GET("/api/v1/servers/{serverId}/home-reach", h.serverHomeReach)
		r.POST("/api/v1/servers/{serverId}/home-reach", h.serverHomeReachChange)
	}
	if _, ok := h.reach.(ServerReachControl); ok {
		r.PUT("/api/v1/servers/{serverId}/reach", h.reachSetPublic)
	}
	if _, ok := h.reach.(ServerPaperworkSignInControl); ok {
		r.PUT("/api/v1/servers/{serverId}/reach/paperwork-sign-in", h.reachSetPaperworkSignIn)
	}
	if _, ok := h.reach.(ServerAgentLinkControl); ok {
		r.POST("/api/v1/servers/{serverId}/reach/agent-link/confirmation", h.reachRequestAgentLink)
		r.POST("/api/v1/servers/{serverId}/reach/agent-link/look", h.reachLookAtAgentLink)
	}
	if h.network != nil && h.network.Workers != nil {
		r.GET("/api/v1/servers/{serverId}/network", h.networkRead)
		r.POST("/api/v1/servers/{serverId}/network/rebind", h.networkRebind)
	}
	if h.hostOps != nil {
		r.GET("/api/v1/servers/{serverId}/host/processes", h.hostProcesses)
		r.GET("/api/v1/servers/{serverId}/host/containers", h.hostContainers)
		r.GET("/api/v1/servers/{serverId}/host/unit-journal", h.hostUnitJournal)
		r.POST("/api/v1/servers/{serverId}/host/container-actions", h.hostContainerAction)
		r.POST("/api/v1/servers/{serverId}/host/systemd-actions", h.hostSystemdAction)
		r.POST("/api/v1/servers/{serverId}/host/action-undos", h.hostActionUndo)
	}
	if h.posture != nil {
		r.POST("/api/v1/servers/{serverId}/security/verify", h.postureVerify)
		r.GET("/api/v1/servers/{serverId}/security/findings", h.postureFindings)
		r.GET("/api/v1/servers/{serverId}/security/repairs", h.postureRepairs)
		r.POST("/api/v1/servers/{serverId}/security/repairs", h.postureRequestRepair)
		r.GET("/api/v1/servers/{serverId}/security/auto-repair", h.postureAutoRepair)
		r.PUT("/api/v1/servers/{serverId}/security/auto-repair", h.postureSetAutoRepair)
	}
	if h.maintenance != nil {
		r.GET("/api/v1/servers/{serverId}/maintenance-impact", h.maintenanceImpact)
		r.POST("/api/v1/servers/{serverId}/actions", h.maintenanceAction)
		r.GET("/api/v1/servers/{serverId}/actions/{jobId}", h.maintenanceJob)
		r.POST("/api/v1/servers/{serverId}/actions/{jobId}/cancel", h.cancelMaintenanceJob)
		return ServerMaintenanceRoutes{Action: h.maintenanceAction, Impact: h.maintenanceImpact}
	}
	return ServerMaintenanceRoutes{}
}

type selfOwnedServerDetachBody struct {
	ConfirmServerID string `json:"confirm_server_id"`
}

func (h serverRuntimeHandlers) detach(e *httpx.Event) error {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.servers.detach")
	if tenantErr != nil {
		return tenantErr
	}
	serverID := strings.TrimSpace(e.Request.PathValue("serverId"))
	if serverID == "" {
		return httpx.BadRequest(e, "Server ID is required", nil)
	}
	// The owner in person may always take their own server out again: the store
	// below refuses anyone but the recorded owner. The operate entitlement is
	// part of the paid plans only, so a Free owner could connect a server and
	// never disconnect it. An agent, a delegated token or a tool key still needs it.
	if !middleware.OwnerInPerson(e.Request.Context()) {
		if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.store, inventoryScope{tenantID: tenantID, ownerID: ownerID}, serverID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
	}
	var body selfOwnedServerDetachBody
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		return httpx.BadRequest(e, "Exact server detach confirmation is required", nil)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return httpx.BadRequest(e, "Server detach request must contain one JSON object", nil)
	}
	receipt, err := h.detacher.DetachSelfOwnedServer(e.Request.Context(), controlplane.SelfOwnedServerDetachRequest{
		TenantID: tenantID, OwnerSubjectID: ownerID,
		ServerID: serverID, ConfirmServerID: body.ConfirmServerID,
	})
	switch {
	case errors.Is(err, controlplane.ErrNotFound):
		return httpx.NotFound(e, "Server not found")
	case errors.Is(err, controlplane.ErrServerDetachConfirmation):
		return httpx.BadRequest(e, "Exact server detach confirmation is required", nil)
	case errors.Is(err, controlplane.ErrServerDetachUnsupported):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Only customer-operated BYO servers can be detached", nil)
	case errors.Is(err, controlplane.ErrServerAgentCustody):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The exact server Agent is unavailable", nil)
	case err != nil:
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server detach is unavailable", nil)
	default:
		if receipt.AgentID == "" {
			// A planned server never had an agent: nothing to disconnect.
			return httpx.Success(e, http.StatusOK, selfOwnedServerDetachResponse{SelfOwnedServerDetachReceipt: receipt})
		}
		if h.agentDisconnect != nil {
			_ = h.agentDisconnect(receipt.AgentID)
		}
		// Detach ends the Guard's terminal relay and its sessions.
		h.terminalRelay.DisconnectWorker(tenantID, receipt.AgentID)
		return httpx.Success(e, http.StatusOK, selfOwnedServerDetachResponse{
			SelfOwnedServerDetachReceipt: receipt,
			WalletWithdrawal:             h.withdrawFromWallet(e.Request.Context(), ownerID, receipt.AgentID),
		})
	}
}

// withdrawFromWallet runs after the detach committed, also on a replay, so a
// failed earlier attempt is retried by detaching again.
//
// The Wallet owner is the server's recorded owner: DetachSelfOwnedServer
// refuses anyone but the server's OwnerSubjectID, so ownerID is that owner,
// not merely whoever is signed in. Homelab does not record which Wallet
// owner each delivery to the server was made for (deliveries use the stack
// owner); a delivery made from another owner's Wallet, such as a stack owned
// by someone else in the tenant, is not withdrawn here, and that owner
// withdraws the server in their own Wallet.
func (h serverRuntimeHandlers) withdrawFromWallet(ctx context.Context, ownerID, agentID string) *serverWalletWithdrawal {
	if h.walletWithdraw == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverWalletWithdrawalTimeout)
	defer cancel()
	withdrawn, err := h.walletWithdraw.HostWithdraw(ctx, ownerID, agentID)
	if err != nil {
		failed := &serverWalletWithdrawal{State: "failed", ReasonCode: "wallet_unavailable", Retryable: true}
		if denial, ok := kombifywallet.AsDenial(err); ok {
			failed.ReasonCode, failed.Retryable = denial.Reason, denial.Retryable
		}
		return failed
	}
	return &serverWalletWithdrawal{State: "recorded", TargetsRemoved: withdrawn.TargetsRemoved, ItemsNeedRotation: withdrawn.NeedsRotation}
}

// list returns the caller's own servers. The store read is tenant-scoped, and a
// tenant can hold several unrelated owners, so the owner filter below is the
// isolation boundary and applies to every caller. An operator role does not
// widen it here: the customer inventory surface has no admin mode, and
// cross-owner inspection belongs to an explicit operator surface with its own
// audit trail.
func (h serverRuntimeHandlers) list(e *httpx.Event) error {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.servers.list")
	if tenantErr != nil {
		return tenantErr
	}
	kitDeploymentID := strings.TrimSpace(e.Request.URL.Query().Get("kit_deployment_id"))
	rows, err := h.store.ListServerRuntimesByTenant(e.Request.Context(), tenantID, "")
	if err != nil {
		httpx.RecordDependencyFailure(e, "servers.list.runtimes", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	reach := h.reachByWorker(e.Request.Context(), tenantID)
	postureViews := h.postureViews(e.Request.Context(), tenantID)
	capabilities := h.capabilitiesByWorker(e.Request.Context(), tenantID)
	offsite := h.offsiteStacks(e.Request.Context(), tenantID)
	stackOf := h.listedStacks(e.Request.Context(), tenantID)
	names := ownServerNames(rows, ownerID)
	items := make([]serverRuntimeResponse, 0, len(rows))
	for _, row := range rows {
		if !serverRuntimeOwnedBy(row, ownerID) || controlplane.ServerHiddenFromCurrentInventory(row) {
			continue
		}
		if kitDeploymentID != "" && row.StackID != kitDeploymentID {
			continue
		}
		item := h.response(row)
		item.Name = names[row.ID]
		item.Reach = reach[strings.TrimSpace(row.WorkerID)]
		h.applyPosture(&item, row.WorkerID, postureViews)
		item.Capabilities = capabilities[strings.TrimSpace(row.WorkerID)]
		applyOffsiteBackup(&item, row, offsite)
		h.applyStackKitActions(e.Request.Context(), &item, row)
		h.applyBindingRepair(&item)
		h.applyHome(e, &item, row, stackOf)
		h.applyGuardReadiness(&item, row, stackOf)
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return serverRuntimeDisplayPriority(items[i]) < serverRuntimeDisplayPriority(items[j])
	})
	validator := make([]serverRuntimeResponse, len(items))
	for i, item := range items {
		validator[i] = item.withoutElapsedCounters()
	}
	return httpx.ConditionalSuccess(e, items, validator)
}

// withoutElapsedCounters clears the two fields that are only the clock minus a
// timestamp the response also carries (`connection.last_heartbeat_at` and
// `target_evidence.observed_at`). They are served as-is but excluded from the
// response validator: they change every second, so hashing them would make a
// conditional read of an unchanged server never match. Every state they feed
// (stale and offline demotion, freshness state) stays in the validator.
func (r serverRuntimeResponse) withoutElapsedCounters() serverRuntimeResponse {
	r.Connection.StalenessSeconds = nil
	r.TargetEvidence.Freshness.AgeSeconds = nil
	if r.GuardReadiness != nil {
		copyAssessment := *r.GuardReadiness
		copyAssessment.EvaluatedAt = time.Time{}
		r.GuardReadiness = &copyAssessment
	}
	return r
}

func serverRuntimeDisplayPriority(server serverRuntimeResponse) int {
	lifecycle := strings.ToLower(strings.TrimSpace(server.Lifecycle.State))
	connection := strings.ToLower(strings.TrimSpace(server.Connection.State))
	health := strings.ToLower(strings.TrimSpace(server.Health.State))
	switch {
	case lifecycle == string(serverregistry.LifecycleActive) && connection == string(serverregistry.ConnectionConnected) && health == string(serverregistry.HealthHealthy):
		return 0
	case lifecycle == string(serverregistry.LifecycleActive) && connection == string(serverregistry.ConnectionConnected):
		return 1
	case lifecycle == string(serverregistry.LifecycleActive):
		return 2
	case lifecycle == string(serverregistry.LifecycleEnrolling) || lifecycle == string(serverregistry.LifecycleProvisioning) || lifecycle == string(serverregistry.LifecyclePlanned):
		return 3
	case lifecycle == string(serverregistry.LifecycleFailed):
		return 4
	case lifecycle == string(serverregistry.LifecycleDecommissioning):
		return 5
	default:
		return 6
	}
}

// serverRuntimeOwnedBy is the single owner predicate for this surface. It is
// fail-closed: a row without a recorded owner belongs to nobody and is never
// served, so an unbackfilled row cannot become tenant-wide readable.
func serverRuntimeOwnedBy(server controlplane.ServerRuntime, ownerID string) bool {
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return false
	}
	return strings.TrimSpace(server.OwnerSubjectID) == ownerID
}

func (h serverRuntimeHandlers) get(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.read")
	if err != nil || server == nil {
		return err
	}
	item := h.response(*server)
	item.Reach = h.reachByWorker(e.Request.Context(), server.TenantID)[strings.TrimSpace(server.WorkerID)]
	h.applyPosture(&item, server.WorkerID, h.postureViews(e.Request.Context(), server.TenantID))
	item.Capabilities = h.capabilitiesForWorker(e.Request.Context(), server.TenantID, server.WorkerID)
	applyOffsiteBackup(&item, *server, h.offsiteStacks(e.Request.Context(), server.TenantID))
	h.applyStackKitActions(e.Request.Context(), &item, *server)
	h.applyBindingRepair(&item)
	stackReader := h.stackReader(e.Request.Context(), server.TenantID)
	h.applyHome(e, &item, *server, stackReader)
	h.applyGuardReadiness(&item, *server, stackReader)
	return httpx.ConditionalSuccess(e, item, item.withoutElapsedCounters())
}

// offsiteStacks reads the servers holding a finished remote copy once. A
// failed read leaves offsite_backup absent instead of failing the inventory.
func (h serverRuntimeHandlers) offsiteStacks(ctx context.Context, tenantID string) map[string]bool {
	if h.offsite == nil {
		return nil
	}
	servers, err := h.offsite.OffsiteBackupServerIDs(ctx, tenantID)
	if err != nil {
		return nil
	}
	return servers
}

func applyOffsiteBackup(item *serverRuntimeResponse, server controlplane.ServerRuntime, servers map[string]bool) {
	if servers == nil {
		return
	}
	bound := servers[strings.TrimSpace(server.ID)]
	item.OffsiteBackup = &bound
}

// reachByWorker reads the tenant's reach rows once. A read failure leaves the
// reach section absent instead of failing the inventory, which never depends
// on reach.
func (h serverRuntimeHandlers) reachByWorker(ctx context.Context, tenantID string) map[string]*guardreach.View {
	if h.reach == nil {
		return nil
	}
	rows, err := h.reach.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil
	}
	out := make(map[string]*guardreach.View, len(rows))
	for _, row := range rows {
		view := guardreach.ViewOf(row)
		out[row.WorkerID] = &view
	}
	return out
}

func (h serverRuntimeHandlers) portInventory(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.read")
	if err != nil || server == nil {
		return err
	}
	if h.ports == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Port inventory is unavailable", nil)
	}
	result, err := h.ports.ReadCurrent(e.Request.Context(), portinventory.InventoryRequest{
		TenantID: server.TenantID, ServerID: server.ID, OwnerSubjectID: server.OwnerSubjectID,
	}, h.now().UTC())
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Port inventory is unavailable", nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, result)
}

func (h serverRuntimeHandlers) transitions(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.transitions")
	if err != nil || server == nil {
		return err
	}
	rows, err := h.store.ListServerTransitions(e.Request.Context(), server.TenantID, server.ID, 100)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server history is unavailable", nil)
	}
	return httpx.Success(e, http.StatusOK, rows)
}

func (h serverRuntimeHandlers) ownedServer(e *httpx.Event, capability string) (*controlplane.ServerRuntime, error) {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return nil, httpx.Unauthorized(e, "Authentication required")
	}
	serverID := strings.TrimSpace(e.Request.PathValue("serverId"))
	if serverID == "" {
		return nil, httpx.BadRequest(e, "Server ID is required", nil)
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if tenantErr != nil {
		return nil, tenantErr
	}
	server, err := h.store.GetServerRuntime(e.Request.Context(), tenantID, serverID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "servers.get.runtime", err)
		return nil, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	if !serverRuntimeOwnedBy(*server, ownerID) {
		return nil, httpx.NotFound(e, "Server not found")
	}
	return server, nil
}

// response returns the persisted observed state. The registry sweeper stays
// the writer of durable demotions (heartbeat freshness becomes connection and
// health writes through ApplyServerEvent). Between sweeps the response applies
// the same demotion the heartbeat age already earns, so the documented 90 s
// stale and 5 min offline windows hold exactly at the API instead of lagging by
// the sweep interval. The overlay only demotes, never promotes, and never
// writes; a fresh Guard heartbeat is still the only way back to connected.
func (h serverRuntimeHandlers) response(server controlplane.ServerRuntime) serverRuntimeResponse {
	now := h.now().UTC()
	connection, health := server.ConnectionState, server.HealthState
	if demotedConnection, demotedHealth, reason, due := serverregistry.EffectiveDemotion(now, server); due {
		connection, health = string(demotedConnection), string(demotedHealth)
		// Derived actions below read the same effective state.
		server.ConnectionState, server.HealthState, server.ReasonCode = connection, health, reason
	}
	// A detached or retiring server is no longer served by its Guard: its
	// credential and host identity are revoked in the detach transaction. The
	// control plane may not write Guard observation state, so the owner-facing
	// read derives it: such a server never reads as Connected (finding Q-9).
	switch serverregistry.LifecycleState(strings.TrimSpace(server.LifecycleState)) {
	case serverregistry.LifecycleDecommissioning, serverregistry.LifecycleDecommissioned:
		switch serverregistry.ConnectionState(strings.TrimSpace(server.ConnectionState)) {
		case serverregistry.ConnectionRevoked, serverregistry.ConnectionOffline:
		default:
			connection = string(serverregistry.ConnectionRevoked)
			server.ConnectionState = connection
		}
	}
	shownHealth, healthReason := server.ShownHealth()
	health = string(shownHealth)
	var staleness *int64
	if server.LastHeartbeatAt != nil {
		seconds := int64(now.Sub(server.LastHeartbeatAt.UTC()).Seconds())
		if seconds < 0 {
			seconds = 0
		}
		staleness = &seconds
	}
	target := servedRuntimeTarget(server)
	targetFreshness := serverRuntimeTargetFreshness{State: "unknown"}
	if target.EvidenceRef != "" && target.ObservedAt != nil {
		seconds := int64(now.Sub(target.ObservedAt.UTC()).Seconds())
		if seconds < 0 {
			seconds = 0
		}
		targetFreshness = serverRuntimeTargetFreshness{State: "recorded", AgeSeconds: &seconds}
	}
	return serverRuntimeResponse{
		ID: server.ID, NodeID: server.ID, KitDeploymentID: server.StackID,
		Name: serverRuntimeDisplayName(server, target), DisplayName: strings.TrimSpace(server.DisplayName), WorkerID: server.WorkerID,
		NodeRole:   stringFromAnyMap(server.Metadata, "server_node_role"),
		Lifecycle:  serverRuntimeLifecycle{State: server.LifecycleState, DesiredState: server.DesiredState, EndedAt: server.DecommissionedAt},
		Connection: serverRuntimeConnection{State: connection, ReasonCode: server.ReasonCode, ChangedAt: server.ConnectionChangedAt, LastHeartbeatAt: server.LastHeartbeatAt, StalenessSeconds: staleness},
		Health:     serverRuntimeHealth{State: health, ObservedAt: server.LastHeartbeatAt, ReasonCode: healthReason},
		Channels:   server.Channels, InventoryRevision: server.InventoryRevision,
		Provider:         serverRuntimeProvider{LeaseID: server.LeaseID, Ref: server.ProviderRef},
		EnvironmentClass: string(target.EnvironmentClass), Offering: string(target.Offering),
		ProviderID: target.ProviderID, ProviderTargetRef: target.ProviderTargetRef,
		AvailabilityOwner: string(target.AvailabilityOwner), OperationsOwner: string(target.OperationsOwner),
		TargetEvidence: serverRuntimeTargetEvidence{
			Ref: target.EvidenceRef, ObservedAt: target.ObservedAt, Freshness: targetFreshness,
		},
		LastOutcome:      outcome.Clone(server.LastOutcome),
		MutationsAllowed: serverregistry.MutationsAllowed(connection) && server.LifecycleState == string(serverregistry.LifecycleActive),
		AllowedActions:   h.allowedNodeActions(server),
		StackActions:     serverStackActions(server),
		CreatedAt:        server.CreatedAt, UpdatedAt: server.UpdatedAt,
		PublicAddressReady: publicAddressReady(server.Metadata),
		Maintenance:        serverMaintenanceView(server, now),
	}
}

func publicAddressReady(metadata map[string]any) bool {
	_, ok := jobs.ServerPublicIPv4(metadata)
	return ok
}

// servedRuntimeTarget is the hosting classification every read surface serves
// for one canonical server: the persisted target, or the fail-closed unknown
// target when no placement evidence was recorded (ADR-039).
func servedRuntimeTarget(server controlplane.ServerRuntime) serverregistry.RuntimeTarget {
	target := serverregistry.NormalizeRuntimeTarget(server.RuntimeTarget)
	if !serverregistry.RuntimeTargetIntentPresent(target) {
		return serverregistry.UnknownRuntimeTarget()
	}
	return target
}

func (h serverRuntimeHandlers) allowedNodeActions(server controlplane.ServerRuntime) []string {
	actions := append(serverNodeActions(server, h.detacher != nil), h.maintenance.advertisedActions(server)...)
	sort.Strings(actions)
	return actions
}
