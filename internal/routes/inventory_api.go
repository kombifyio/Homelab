package routes

import (
	"context"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/stackkits/contracts/runtimeinventory"
	"time"
)

const (
	inventoryCleanupStateAbsent     = "absent"
	inventoryCleanupStateFailed     = "failed"
	inventoryCleanupStateUnverified = "unverified"
	inventoryFresh                  = "fresh"
	inventoryReasonCodeField        = "reason_code"
	inventoryServerIDField          = "server_id"
	inventoryStale                  = "stale"
	inventoryUnavailable            = "unavailable"
)

type InventoryRouteConfig struct {
	ReadStore controlplane.InventoryReadStore
	// TerminalFacts is the server-level application terminal fact the
	// runtime summary's service cards read (design 9.2); nil reads every
	// application terminal as not connected.
	TerminalFacts *ServerTerminalFacts
	// JourneyJournal records the Journey D correlation a fresh paid person's
	// own request declares, so the product's reader signs its own execution and
	// verification after Cloud deleted that customer. Nil records nothing.
	JourneyJournal *journal.Store
	PortInventory  portinventory.ReadAuthority
	// CommandChannelUnsupported: see ServiceActionCards.ChannelUnsupported.
	CommandChannelUnsupported bool
	Policy                    InventoryPolicy
	Now                       func() time.Time
	Version                   string
	// Stored authorization resolved only after verifying the Cloud OBO signature.
	// RuntimeSummaryContext authorizes the signed Cloud principal and returns
	// the tenant whose inventory it may read (the signed one, or for the
	// personal tenant the subject's preferred membership).
	RuntimeSummaryContext func(context.Context, string, string) (context.Context, string, error)
	// ManagedServersHeld backs the private Cloud budget-usage read. Nil makes
	// that route answer 503 rather than report an unknown count as zero.
	ManagedServersHeld          ManagedServersHeldFunc
	CreateProtection            func(context.Context, string, string, string) (providercontrol.CreateProtection, error)
	CreateProtectionForOffering func(context.Context, string, string, string, string) (providercontrol.CreateProtection, error)
	// Posture joins the Guard-observed backup freshness into the private Cloud
	// backup read. Nil leaves each server's backup state unknown with reason
	// posture_unavailable; it never reports a missing source as a good one.
	Posture ServerPosture
	// HomesHavePlans: every home here belongs to an account with a plan, so a
	// home whose plan nobody has read yet is not known to be protected.
	HomesHavePlans bool
	// UpdateChecker answers the service version comparisons of the private
	// Cloud updates read; nil uses the public-registry checker, the same
	// default as the services view.
	UpdateChecker *appcatalog.UpdateChecker
	// Alerts, Domains and DriveHealth back the private Cloud reads of active
	// alerts, domain and certificate expiry and drive health. Nil makes that
	// read answer 503, never an empty list. The security findings read uses
	// Posture.
	Alerts      *monitoring.AlertEngine
	Domains     *stackrouting.DomainMonitor
	DriveHealth *monitoring.DriveHealthService
	// Homelabs backs the rename_homelab MCP tool; nil keeps it fail-closed (503).
	Homelabs          controlplane.HomelabStore
	WizardRuns        controlplane.WizardRunStore
	Jobs              controlplane.JobStore
	OwnerStackSpecs   controlplane.OwnerStackSpecReader
	MaintenanceOrigin MaintenanceOriginConfig
	// MaintenanceAction is the canonical leaf returned by RegisterServerRuntimeRoutes.
	// Nil leaves the maintenance MCP operation unavailable.
	MaintenanceAction httpx.HandlerFunc
	MaintenanceImpact httpx.HandlerFunc
	// Wiki configures the source document's report route (platform-m09kf.5.11);
	// an empty origin or space keeps POST /api/v1/wiki/report fail-closed.
	Wiki           WikiSourceConfig
	WikiCards      WikiCardReader
	ServiceRepairs *actions.PostgresAuthority
	// AgentActions refuses MCP changes on a server whose owner turned agent
	// changes off. Nil refuses every MCP change.
	AgentActions *AgentActionGate
}

type inventoryHandlers struct {
	app                         *inventoryApplication
	agentActions                *AgentActionGate
	terminalFacts               *ServerTerminalFacts
	version                     string
	runtimeSummaryContext       func(context.Context, string, string) (context.Context, string, error)
	managedServersHeld          ManagedServersHeldFunc
	createProtection            func(context.Context, string, string, string) (providercontrol.CreateProtection, error)
	createProtectionForOffering func(context.Context, string, string, string, string) (providercontrol.CreateProtection, error)
	posture                     ServerPosture
	homesHavePlans              bool
	updates                     *appcatalog.UpdateChecker
	alerts                      *monitoring.AlertEngine
	domains                     *stackrouting.DomainMonitor
	driveHealth                 *monitoring.DriveHealthService
	maintenanceOrigin           MaintenanceOriginConfig
	maintenanceAction           httpx.HandlerFunc
	maintenanceImpact           httpx.HandlerFunc
	wizardRuns                  controlplane.WizardRunStore
	jobs                        controlplane.JobStore
	ownerStackSpecs             controlplane.OwnerStackSpecReader
	wiki                        WikiReporter
	journey                     *journal.Store
}

type inventoryApplication struct {
	repairs                   *actions.PostgresAuthority
	read                      controlplane.InventoryReadStore
	renamer                   controlplane.InventoryServerRenamer
	homelabs                  controlplane.HomelabStore
	ports                     portinventory.ReadAuthority
	policy                    InventoryPolicy
	now                       func() time.Time
	commandChannelUnsupported bool
}

type inventoryScope struct {
	tenantID string
	ownerID  string
	// householdOwnerID is set only when a household member names the owner
	// whose homelab they act on. tenantID is then that owner's personal
	// tenant and ownerID stays the authenticated member; the policy must
	// confirm the member's FGA grant before any owner row is readable.
	householdOwnerID string
	// ownerVerified marks that a server-side owner-scoped read confirmed the
	// authenticated subject owns the named server (see authorizeOwnerServerOperate).
	ownerVerified bool
}

type inventoryError struct {
	status          int
	reasonCode      string
	message         string
	cause           error
	sessionTenantID string
}

func (e *inventoryError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return e.message
}

// Unwrap keeps the cause visible to the routes that receive this refusal
// through the orchestrator (tenantguard.ExecutionRefusal).
func (e *inventoryError) Unwrap() error { return e.cause }

type inventoryFreshness = runtimeinventory.Freshness

type inventoryAddresses = runtimeinventory.Addresses

type inventoryPlatform = runtimeinventory.Platform

type inventoryStackKit = runtimeinventory.StackKit

type inventoryObservedState = runtimeinventory.ObservedState

type inventoryResourceMetric = runtimeinventory.ResourceMetric

type inventoryResourceMetrics = runtimeinventory.ResourceMetrics

type inventoryLifecycleProjection = runtimeinventory.LifecycleProjection

type inventoryDesiredProjection = runtimeinventory.DesiredProjection

type inventoryLeaseProjection = runtimeinventory.LeaseProjection

type inventoryCleanupProjection = runtimeinventory.CleanupProjection

type inventoryServer = runtimeinventory.Server

type inventoryServerList = runtimeinventory.ServerList

type inventoryServerSummary struct {
	Count      int64     `json:"count"`
	HasServers bool      `json:"has_servers"`
	ObservedAt time.Time `json:"observed_at"`
}

type inventoryServerHealth = runtimeinventory.ServerHealth

type inventoryServiceLink = runtimeinventory.ServiceLink

// Keep the neutral inventory contract independent of Homelab-only RIL.
type inventoryService struct {
	runtimeinventory.Service
	RepairResult *actions.ServiceRepair `json:"repair_result,omitempty"`
	// AddressServiceID is the ID under which the address of this application was
	// listed before it was joined into its container (joinApplicationAddress).
	// Clients follow it when they kept the application under that ID.
	AddressServiceID string `json:"address_service_id,omitempty"`
}

type inventoryServiceList struct {
	runtimeinventory.ServiceList
	Services []inventoryService `json:"services"`
}

type inventoryChannel = runtimeinventory.Channel

type inventoryAccessServiceLink = runtimeinventory.AccessServiceLink

type inventoryAvailability = runtimeinventory.Availability

type inventoryServerAccessContext = runtimeinventory.ServerAccessContext

func RegisterInventoryRoutes(r *httpx.Router, cfg InventoryRouteConfig) WikiReporter {
	if cfg.ReadStore == nil {
		panic("RegisterInventoryRoutes: authorization-scoped inventory read store required")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Policy == nil {
		cfg.Policy = denyInventoryPolicy{}
	}
	if cfg.UpdateChecker == nil {
		cfg.UpdateChecker = appcatalog.NewUpdateChecker()
	}
	// The rename write is optional on the read store; without it the route
	// stays registered and fails closed (503).
	renamer, _ := cfg.ReadStore.(controlplane.InventoryServerRenamer)
	h := inventoryHandlers{
		app: &inventoryApplication{
			repairs: cfg.ServiceRepairs, read: cfg.ReadStore, renamer: renamer, homelabs: cfg.Homelabs,
			ports: cfg.PortInventory, policy: cfg.Policy, now: cfg.Now, commandChannelUnsupported: cfg.CommandChannelUnsupported,
		},
		version:                     cfg.Version,
		runtimeSummaryContext:       cfg.RuntimeSummaryContext,
		terminalFacts:               cfg.TerminalFacts,
		agentActions:                cfg.AgentActions,
		managedServersHeld:          cfg.ManagedServersHeld,
		createProtection:            cfg.CreateProtection,
		createProtectionForOffering: cfg.CreateProtectionForOffering,
		posture:                     cfg.Posture,
		homesHavePlans:              cfg.HomesHavePlans,
		updates:                     cfg.UpdateChecker,
		alerts:                      cfg.Alerts,
		domains:                     cfg.Domains,
		driveHealth:                 cfg.DriveHealth,
		maintenanceOrigin:           cfg.MaintenanceOrigin,
		maintenanceAction:           cfg.MaintenanceAction,
		maintenanceImpact:           cfg.MaintenanceImpact,
		wizardRuns:                  cfg.WizardRuns,
		jobs:                        cfg.Jobs,
		ownerStackSpecs:             cfg.OwnerStackSpecs,
		journey:                     cfg.JourneyJournal,
	}
	h.wiki = newWikiReporter(cfg.Wiki, h.app, cfg.Posture, cfg.WikiCards)
	r.GET("/api/v1/inventory/servers", h.httpListServers)
	// Public RIL is a compatibility view over the canonical inventory read
	// model. It must never enrich observations from live transport state.
	r.GET("/v1/ril/servers", h.httpListServers)
	r.GET("/api/v1/servers/summary", h.httpServerSummary)
	r.GET("/v1/ril/servers/summary", h.httpServerSummary)
	r.PATCH("/api/v1/inventory/servers/{serverId}", h.httpRenameServer)
	r.GET("/api/v1/inventory/servers/{serverId}/health", h.httpServerHealth)
	r.GET("/api/v1/inventory/servers/{serverId}/ports", h.httpServerPorts)
	r.GET("/api/v1/inventory/services", h.httpListServices)
	r.GET("/api/v1/inventory/backups", h.httpInventoryBackups)
	r.GET("/api/v1/inventory/updates", h.httpInventoryUpdates)
	// Owner monitoring reads of the Companion Monitoring page; see
	// monitor_owner.go.
	r.GET("/api/v1/monitor/history", h.httpMonitorHistory)
	r.GET("/api/v1/monitor/events", h.httpMonitorEvents)
	r.GET("/api/v1/monitor/backups", h.httpMonitorBackups)
	r.GET("/api/v1/inventory/servers/{serverId}/access-context", h.httpServerAccessContext)
	// Owner-scoped source document and its report to the person's Wiki
	// (platform-m09kf.5.11); see inventory_wiki.go.
	r.GET(wikiSourcesPath, h.httpWikiSources)
	r.POST(wikiReportPath, h.httpWikiReport)
	r.GET("/api/v1/tool-manifest.json", serveToolManifest)
	// Private Cloud servicecall read for the dashboard Overview (servers +
	// services of the on_behalf_of owner); see inventory_internal_summary.go.
	r.GET("/api/v1/internal/runtime/summary", h.httpInternalRuntimeSummary)
	r.GET("/internal/v1/runtime/creation-pauses", h.httpInternalCreateProtection)
	r.GET("/api/v1/runtime/creation-pauses", h.httpCreateProtection)
	// Private Cloud monitoring reads next to the summary, behind the same
	// servicecall guard and owner-scoped authorization; see
	// inventory_internal_monitoring.go.
	r.GET("/api/v1/internal/runtime/history", h.httpInternalRuntimeHistory)
	r.GET("/api/v1/internal/runtime/events", h.httpInternalRuntimeEvents)
	r.GET("/api/v1/internal/runtime/ports", h.httpInternalRuntimePorts)
	r.GET("/api/v1/internal/runtime/backups", h.httpInternalRuntimeBackups)
	r.GET("/api/v1/internal/runtime/updates", h.httpInternalRuntimeUpdates)
	// Private Cloud reads of active alerts, domain observations, drive health
	// and open Guard security findings; see inventory_internal_observations.go.
	r.GET("/api/v1/internal/runtime/alerts", h.httpInternalRuntimeAlerts)
	r.GET("/api/v1/internal/runtime/domains", h.httpInternalRuntimeDomains)
	r.GET("/api/v1/internal/runtime/drive-health", h.httpInternalRuntimeDriveHealth)
	r.GET("/api/v1/internal/runtime/security", h.httpInternalRuntimeSecurity)
	// Private Cloud servicecall read for the budget panel (managed servers
	// held by the on_behalf_of owner); see inventory_internal_usage.go.
	r.GET("/api/v1/internal/usage/budgets", h.httpInternalUsageBudgets)
	registerInventoryMCPRoutes(r, h)
	return h.wiki
}
