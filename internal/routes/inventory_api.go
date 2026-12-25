package routes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/kombifyio/homelab/api/toolmanifest"
	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"github.com/kombifyio/stackkits/contracts/runtimeinventory"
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
	Policy         InventoryPolicy
	Now            func() time.Time
	Version        string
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
	repairs  *actions.PostgresAuthority
	read     controlplane.InventoryReadStore
	renamer  controlplane.InventoryServerRenamer
	homelabs controlplane.HomelabStore
	ports    portinventory.ReadAuthority
	policy   InventoryPolicy
	now      func() time.Time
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
			ports: cfg.PortInventory, policy: cfg.Policy, now: cfg.Now,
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

func (h inventoryHandlers) httpServerSummary(e *httpx.Event) error {
	if err := rejectInventorySummaryScopeOverrides(e); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	action := InventoryActionRead
	if e.Request.URL.Path == "/v1/ril/servers/summary" {
		action = InventoryActionRILRead
	}
	result, err := h.app.serverSummary(e.Request.Context(), scope, action)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, max-age=60")
	return httpx.Success(e, http.StatusOK, result)
}

func serveToolManifest(e *httpx.Event) error {
	e.Response.Header().Set("Content-Type", "application/json; charset=utf-8")
	e.Response.Header().Set("Cache-Control", "public, max-age=300")
	return e.Blob(http.StatusOK, "application/json; charset=utf-8", toolmanifest.Raw)
}

func (h inventoryHandlers) httpListServers(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, map[string]bool{inventoryCursorField: true, inventoryLimitField: true}); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	// The fresh person's own Journey D read declares the correlation the
	// product's signed reader later binds its step receipts to.
	RecordJourneyDBinding(e.Request.Context(), h.journey, e.Request.Header, scope.tenantID, scope.ownerID)
	page, err := inventoryPageFromQuery(e.Request.URL.Query())
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	// The public RIL roster is the named companion of /v1/ril/servers/summary:
	// a principal that may read the RIL availability view (homelab.ril.read)
	// must also be able to name its own servers. Gating it on the broader
	// inventory-read entitlement left RIL-only principals with a count they
	// could not resolve to a server, so the Companion could never act.
	action := InventoryActionRead
	if e.Request.URL.Path == "/v1/ril/servers" {
		action = InventoryActionRILRead
	}
	result, err := h.app.listServersAs(e.Request.Context(), scope, page, action)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpServerHealth(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	result, err := h.app.serverHealth(e.Request.Context(), scope, e.Request.PathValue("serverId"))
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpServerPorts(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	result, err := h.app.serverPorts(e.Request.Context(), scope, e.Request.PathValue("serverId"))
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpListServices(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, map[string]bool{inventoryServerIDField: true, inventoryCursorField: true, inventoryLimitField: true}); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	page, err := inventoryPageFromQuery(e.Request.URL.Query())
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	result, err := h.app.listServices(e.Request.Context(), scope, e.Request.URL.Query().Get(inventoryServerIDField), page)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h inventoryHandlers) httpServerAccessContext(e *httpx.Event) error {
	if err := rejectInventoryScopeOverrides(e, nil); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	serverID := e.Request.PathValue("serverId")
	result, err := h.app.serverAccessContext(e.Request.Context(), h.app.verifyServerOwner(e.Request.Context(), scope, serverID), serverID)
	if err != nil {
		return writeInventoryHTTPError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func inventoryScopeFromEvent(e *httpx.Event) (inventoryScope, error) {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return inventoryScope{}, &inventoryError{status: http.StatusUnauthorized, reasonCode: "authentication_required", message: "Authentication required"}
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.inventory.read")
	if tenantErr != nil || strings.TrimSpace(tenantID) == "" {
		return inventoryScope{}, &inventoryError{status: http.StatusForbidden, reasonCode: "tenant_context_missing", message: "Tenant context required"}
	}
	scope := inventoryScope{tenantID: strings.TrimSpace(tenantID), ownerID: strings.TrimSpace(ownerID)}
	if tenantguard.Active() {
		if household := householdOwnerFromEvent(e); household != "" && household != scope.ownerID {
			if !validHouseholdOwnerSubject(household) {
				return inventoryScope{}, &inventoryError{status: http.StatusBadRequest, reasonCode: "household_owner_invalid", message: "Household owner is invalid"}
			}
			scope.householdOwnerID = household
			scope.tenantID = householdOwnerTenantID(household)
		}
	}
	return scope, nil
}

// authorizeInventoryServerOperate is the shared fail-closed operate gate for
// server-scoped mutations that sit outside the inventory read API.
func authorizeInventoryServerOperate(ctx context.Context, policy InventoryPolicy, scope inventoryScope, serverID string) error {
	if policy == nil {
		return &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_policy_unavailable", message: "Inventory policy unavailable"}
	}
	_, err := (&inventoryApplication{policy: policy}).authorize(ctx, scope, InventoryActionOperate, controlplane.InventoryReadTargetServer, serverID)
	return err
}

// authorizeOwnerServerOperate is the operate gate for the server's own owner:
// when the owner-scoped store read confirms the authenticated subject owns the
// server in the tenant, the policy authorizes without a per-server relationship
// grant. Anyone else, including a household member naming an owner, takes the
// policy's grant path unchanged, and a server that is not the caller's is
// denied by that path.
func authorizeOwnerServerOperate(ctx context.Context, policy InventoryPolicy, servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}, scope inventoryScope, serverID string) error {
	if servers != nil && scope.householdOwnerID == "" {
		server, err := servers.GetServerRuntime(ctx, scope.tenantID, strings.TrimSpace(serverID))
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			if errors.Is(err, tenantdb.ErrContextMismatch) {
				return inventoryStoreError(err)
			}
			// An unread owner is neither a denial nor a missing plan.
			return &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_store_unavailable", message: "Inventory unavailable", cause: err}
		}
		if server != nil && serverRuntimeOwnedBy(*server, scope.ownerID) {
			scope.ownerVerified = true
		}
	}
	return authorizeInventoryServerOperate(ctx, policy, scope, serverID)
}

// authorizeOwnerServerWithoutPlan is the gate for what a server's own owner
// does without a plan: the backup, with its drives and the home they belong to
// (workspace D-2026-12-21-17), a security update, and undoing or closing a
// change. The owner in person needs nothing but the server. Everyone else,
// above all an agent, a delegated token or a tool key, and the shared demo
// account take the operate gate.
func authorizeOwnerServerWithoutPlan(ctx context.Context, policy InventoryPolicy, servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}, scope inventoryScope, serverID string) error {
	if servers != nil && scope.householdOwnerID == "" && (middleware.OwnerInPerson(ctx) || middleware.JobWithoutPlan(ctx)) && !preenrollment.AgentCall(ctx) &&
		!demoguard.IsDemoSubject(scope.tenantID, scope.ownerID) {
		if server, err := servers.GetServerRuntime(ctx, scope.tenantID, strings.TrimSpace(serverID)); err == nil && server != nil && serverRuntimeOwnedBy(*server, scope.ownerID) {
			return nil
		}
	}
	return authorizeOwnerServerOperate(ctx, policy, servers, scope, serverID)
}

func rejectInventoryScopeOverrides(e *httpx.Event, allowed map[string]bool) error {
	for key := range e.Request.URL.Query() {
		if allowed != nil && allowed[key] {
			continue
		}
		return &inventoryError{status: http.StatusBadRequest, reasonCode: "unsupported_query_parameter", message: "Unsupported inventory query parameter"}
	}
	return nil
}

func rejectInventorySummaryScopeOverrides(e *httpx.Event) error {
	for key, values := range e.Request.URL.Query() {
		if key != "tenant" || len(values) != 1 || strings.TrimSpace(values[0]) == "" {
			return &inventoryError{status: http.StatusBadRequest, reasonCode: "unsupported_query_parameter", message: "Unsupported inventory query parameter"}
		}
		if values[0] != requestExplicitTenantID(e) {
			return &inventoryError{status: http.StatusForbidden, reasonCode: "tenant_scope_mismatch", message: "Tenant scope does not match authenticated context"}
		}
	}
	return nil
}

func writeInventoryHTTPError(e *httpx.Event, err error) error {
	var inventoryErr *inventoryError
	if errors.As(err, &inventoryErr) && inventoryErr.cause != nil && inventoryErr.status >= http.StatusInternalServerError {
		// The answer is a deliberately generic "unavailable"; keep the cause the
		// store or the policy returned next to it.
		httpx.RecordDependencyFailure(e, "inventory."+inventoryErr.reasonCode, inventoryErr.cause)
	}
	if !errors.As(err, &inventoryErr) {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Inventory unavailable", map[string]any{inventoryReasonCodeField: "inventory_unavailable"})
	}
	if inventoryErr.reasonCode == "tenant_context_missing" {
		// Full FEATURE-ENTITLEMENT-UX envelope; keeps reason_code stable.
		return tenantguard.Denial("homelab.inventory.read")
	}
	if errors.Is(err, tenantguard.ErrPlanRequired) || errors.Is(err, tenantguard.ErrOwnerDecides) {
		return tenantguard.ExecutionRefusal(err)
	}
	details := map[string]any{inventoryReasonCodeField: inventoryErr.reasonCode}
	if inventoryErr.reasonCode == "tenant_context_mismatch" {
		details["retryable"] = false
	}
	switch inventoryErr.status {
	case http.StatusUnauthorized:
		return httpx.Error(e, inventoryErr.status, ksapi.ErrCodeUnauthorized, inventoryErr.message, details)
	case http.StatusForbidden:
		return httpx.Error(e, inventoryErr.status, ksapi.ErrCodeForbidden, inventoryErr.message, details)
	case http.StatusNotFound:
		return httpx.Error(e, inventoryErr.status, ksapi.ErrCodeNotFound, inventoryErr.message, details)
	case http.StatusBadRequest:
		return httpx.Error(e, inventoryErr.status, ksapi.ErrCodeBadRequest, inventoryErr.message, details)
	case http.StatusServiceUnavailable:
		return httpx.Error(e, inventoryErr.status, ksapi.ErrCodeInternal, "Inventory unavailable", details)
	default:
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Inventory unavailable", details)
	}
}

func (a *inventoryApplication) listServers(ctx context.Context, scope inventoryScope, options inventoryPageOptions) (inventoryServerList, error) {
	return a.listServersAs(ctx, scope, options, InventoryActionRead)
}

func (a *inventoryApplication) listServersAs(ctx context.Context, scope inventoryScope, options inventoryPageOptions, action InventoryAction) (inventoryServerList, error) {
	readScope, err := a.authorize(ctx, scope, action, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return inventoryServerList{}, err
	}
	cursorScope := inventoryCursorScopeKey(readScope, "")
	request, err := inventoryPageRequest("servers", cursorScope, options)
	if err != nil {
		return inventoryServerList{}, err
	}
	page, err := a.read.ListInventoryServers(ctx, readScope, request)
	if err != nil {
		return inventoryServerList{}, inventoryStoreError(err)
	}
	now := a.now().UTC()
	servers := make([]inventoryServer, 0, len(page.Servers))
	qualifiers := make([]string, 0, len(page.Servers))
	reads := newInventoryRowReads(a.read)
	for _, row := range page.Servers {
		rowScope, scopeErr := readScope.RestrictToServer(row.ID)
		if scopeErr != nil {
			return inventoryServerList{}, inventoryStoreError(scopeErr)
		}
		var stack *controlplane.Stack
		if strings.TrimSpace(row.StackID) != "" {
			stack, err = reads.stack(ctx, rowScope, row.StackID)
			if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
				return inventoryServerList{}, inventoryStoreError(err)
			}
		}
		servers = append(servers, a.projectServer(row, stack, now))
		target := servedRuntimeTarget(row)
		qualifiers = append(qualifiers, serverregistry.DisplayQualifier(target.ProviderID, string(target.Offering), row.ID))
	}
	// Same disambiguation as /api/v1/servers: two servers named alike (a
	// cloned hostname) stay distinguishable for agents, e.g. "· hostinger".
	names := make([]string, len(servers))
	for i := range servers {
		names[i] = servers[i].Name
	}
	for i, name := range qualifyCollidingServerNames(names, qualifiers) {
		servers[i].Name = safeLabel(name, 256)
	}
	freshness, revision := aggregateServerFreshness(servers)
	return inventoryServerList{
		ObservedAt: now, Freshness: freshness, InventoryRevision: revision,
		CollectionCursor: encodeInventoryCursor("servers", cursorScope, page.Watermark, nil, ""),
		NextCursor:       encodeInventoryNextCursor("servers", cursorScope, page.Watermark, page.Next, ""), PageSize: len(servers), Servers: servers,
	}, nil
}

func (a *inventoryApplication) serverSummary(ctx context.Context, scope inventoryScope, action InventoryAction) (inventoryServerSummary, error) {
	readScope, err := a.authorize(ctx, scope, action, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return inventoryServerSummary{}, err
	}
	counter, ok := a.read.(controlplane.InventoryServerCounter)
	if !ok {
		return inventoryServerSummary{}, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_summary_unavailable", message: "Inventory summary unavailable"}
	}
	count, err := counter.CountInventoryServers(ctx, readScope)
	if err != nil {
		return inventoryServerSummary{}, inventoryStoreError(err)
	}
	return inventoryServerSummary{Count: count, HasServers: count > 0, ObservedAt: a.now().UTC()}, nil
}

func (a *inventoryApplication) serverHealth(ctx context.Context, scope inventoryScope, serverID string) (inventoryServerHealth, error) {
	serverID = strings.TrimSpace(serverID)
	readScope, err := a.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServer, serverID)
	if err != nil {
		return inventoryServerHealth{}, err
	}
	server, err := a.authorizedServer(ctx, readScope, serverID)
	if err != nil {
		return inventoryServerHealth{}, err
	}
	projected := a.projectServer(*server, nil, a.now().UTC())
	return inventoryServerHealth{ServerID: projected.ID, ObservedAt: projected.ObservedAt, Freshness: projected.Freshness, InventoryRevision: projected.InventoryRevision, Connection: projected.Connection, Health: projected.Health, Metrics: projected.Metrics}, nil
}

func (a *inventoryApplication) serverPorts(ctx context.Context, scope inventoryScope, serverID string) (portinventory.Inventory, error) {
	if a.ports == nil {
		return portinventory.Inventory{}, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "port_inventory_unavailable", message: "Port inventory is unavailable"}
	}
	readScope, err := a.authorize(ctx, scope, InventoryActionRead, "server", serverID)
	if err != nil {
		return portinventory.Inventory{}, err
	}
	server, err := a.authorizedServer(ctx, readScope, serverID)
	if err != nil {
		return portinventory.Inventory{}, err
	}
	result, err := a.ports.ReadCurrent(ctx, portinventory.InventoryRequest{
		TenantID: scope.tenantID, ServerID: serverID, OwnerSubjectID: server.OwnerSubjectID,
	}, a.now())
	if errors.Is(err, sql.ErrNoRows) {
		return portinventory.Inventory{}, inventoryNotFound("server_not_found", "Server not found")
	}
	if err != nil {
		return portinventory.Inventory{}, inventoryStoreError(err)
	}
	return result, nil
}

func (a *inventoryApplication) listServices(ctx context.Context, scope inventoryScope, serverID string, options inventoryPageOptions) (inventoryServiceList, error) {
	list, _, err := a.listServicesWithheld(ctx, scope, serverID, options)
	return list, err
}

// listServicesWithheld is listServices plus the servers whose services the
// collection withheld because their projection is incomplete (sorted, empty
// when none): their apps are unknown, not absent.
func (a *inventoryApplication) listServicesWithheld(ctx context.Context, scope inventoryScope, serverID string, options inventoryPageOptions) (inventoryServiceList, []string, error) {
	list, _, withheld, err := a.listServiceSourcesWithheld(ctx, scope, serverID, options)
	return list, withheld, err
}

// inventoryServiceRow is the persisted row and server one projected
// inventory service was read from, for a read model that adds facts of its
// own beside the sanitized projection (the runtime summary's service card).
type inventoryServiceRow struct {
	row    controlplane.ServiceRuntime
	server *controlplane.ServerRuntime
}

// listServiceSourcesWithheld is listServicesWithheld that also returns, in
// the same order as the listed services, the row and server each was read
// from.
func (a *inventoryApplication) listServiceSourcesWithheld(ctx context.Context, scope inventoryScope, serverID string, options inventoryPageOptions) (inventoryServiceList, []inventoryServiceRow, []string, error) {
	serverID = strings.TrimSpace(serverID)
	resourceType, resourceID := controlplane.InventoryReadTargetServiceCollection, ""
	if serverID != "" {
		resourceType, resourceID = controlplane.InventoryReadTargetServer, serverID
	}
	readScope, err := a.authorize(ctx, scope, InventoryActionRead, resourceType, resourceID)
	if err != nil {
		return inventoryServiceList{}, nil, nil, err
	}
	if serverID != "" {
		if _, serverErr := a.authorizedServer(ctx, readScope, serverID); serverErr != nil {
			return inventoryServiceList{}, nil, nil, serverErr
		}
	}
	cursorScope := inventoryCursorScopeKey(readScope, serverID)
	request, err := inventoryPageRequest("services", cursorScope, options)
	if err != nil {
		return inventoryServiceList{}, nil, nil, err
	}
	page, err := a.read.ListInventoryServices(ctx, readScope, serverID, request)
	if err != nil {
		return inventoryServiceList{}, nil, nil, inventoryStoreError(err)
	}
	// A continuation is only consistent while the withheld servers are the
	// ones its traversal started with: a server that recovered or became
	// pending in between would come back skipped or split. The client then
	// starts again without a cursor.
	withheld := inventoryWithheldFingerprint(page.ProjectionPendingServerIDs)
	if strings.TrimSpace(options.Cursor) != "" {
		if started, decodeErr := decodeInventoryCursor("services", cursorScope, options.Cursor); decodeErr != nil || started.Withheld != withheld {
			return inventoryServiceList{}, nil, nil, inventoryValidationError("inventory_changed_restart", "Inventory changed while paging; start again without a cursor")
		}
	}
	rows, err := a.listedServiceRows(ctx, readScope, serverID, request, page)
	if err != nil {
		return inventoryServiceList{}, nil, nil, inventoryStoreError(err)
	}
	now := a.now().UTC()
	services := make([]inventoryService, 0, len(rows))
	sources := make([]inventoryServiceRow, 0, len(rows))
	reads := newInventoryRowReads(a.read)
	projectCtx := a.withScopedStackRows(ctx, readScope)
	for _, row := range rows {
		rowScope, scopeErr := readScope.RestrictToServer(row.ServerID)
		if scopeErr != nil {
			return inventoryServiceList{}, nil, nil, inventoryStoreError(scopeErr)
		}
		server, serverErr := reads.server(ctx, rowScope, row.ServerID)
		if errors.Is(serverErr, controlplane.ErrNotFound) {
			continue
		}
		if serverErr != nil {
			return inventoryServiceList{}, nil, nil, inventoryStoreError(serverErr)
		}
		services = append(services, a.projectService(projectCtx, row, server, now))
		sources = append(sources, inventoryServiceRow{row: row, server: server})
	}
	if a.repairs != nil && scope.householdOwnerID == "" && len(sources) > 0 {
		// A repair belongs to the row it was measured on, before an address was
		// joined into it.
		observations := make([]actions.ServiceObservation, 0, len(page.Services))
		for _, row := range page.Services {
			rowScope, scopeErr := readScope.RestrictToServer(row.ServerID)
			if scopeErr != nil {
				return inventoryServiceList{}, nil, nil, inventoryStoreError(scopeErr)
			}
			if server, serverErr := reads.server(ctx, rowScope, row.ServerID); serverErr == nil {
				observations = append(observations, actions.ServiceObservation{Server: server, Service: row})
			}
		}
		repairs, err := a.repairs.ListServiceRepairs(ctx, scope.tenantID, scope.ownerID, observations, now)
		if err != nil {
			return inventoryServiceList{}, nil, nil, inventoryStoreError(err)
		}
		for i, src := range sources {
			fact, ok := repairs[src.row.ID]
			if !ok {
				fact, ok = repairs[stringFromAnyMap(src.row.Metadata, serviceAddressID)]
			}
			if ok {
				services[i].RepairResult = &fact
			}
		}
	}
	freshness, revision := aggregateServiceFreshness(services)
	freshness = withheldServiceFreshness(freshness, page.ProjectionPendingServerIDs)
	return inventoryServiceList{ServiceList: runtimeinventory.ServiceList{
		ObservedAt: now, Freshness: freshness, InventoryRevision: revision,
		CollectionCursor: encodeInventoryCursor("services", cursorScope, page.Watermark, nil, withheld),
		NextCursor:       encodeInventoryNextCursor("services", cursorScope, page.Watermark, page.Next, withheld), PageSize: len(services)}, Services: services,
	}, sources, append([]string{}, page.ProjectionPendingServerIDs...), nil
}

// listedServiceRows are the rows of one page with each application once. A page
// that is the whole collection answers for itself.
func (a *inventoryApplication) listedServiceRows(ctx context.Context, readScope controlplane.InventoryReadScope, serverID string, request controlplane.InventoryPageRequest, page controlplane.InventoryServicePage) ([]controlplane.ServiceRuntime, error) {
	all := page.Services
	if page.Next != nil || !request.After.IsZero() {
		if !slices.ContainsFunc(page.Services, func(row controlplane.ServiceRuntime) bool {
			return row.Source == serviceregistry.SourceStackKitsInventory
		}) {
			return page.Services, nil
		}
		var err error
		if all, _, err = allInventoryServiceRows(ctx, a.read, readScope, serverID); err != nil {
			return nil, err
		}
	}
	return joinInventoryApplications(page.Services, all), nil
}

// verifyServerOwner marks the scope as the server's owner when an owner-scoped
// store read finds the server. Only the REST routes call it: MCP and agent
// callers keep the policy's per-server grant.
func (a *inventoryApplication) verifyServerOwner(ctx context.Context, scope inventoryScope, serverID string) inventoryScope {
	serverID = strings.TrimSpace(serverID)
	if scope.householdOwnerID != "" || a.read == nil {
		return scope
	}
	ownerScope, err := controlplane.NewOwnerInventoryReadScope(scope.tenantID, scope.ownerID)
	if err != nil {
		return scope
	}
	restricted, err := ownerScope.RestrictToServer(serverID)
	if err != nil {
		return scope
	}
	if owned, err := a.read.GetInventoryServer(ctx, restricted, serverID); err == nil && owned != nil {
		scope.ownerVerified = true
	}
	return scope
}

func (a *inventoryApplication) serverAccessContext(ctx context.Context, scope inventoryScope, serverID string) (inventoryServerAccessContext, error) {
	serverID = strings.TrimSpace(serverID)
	readScope, err := a.authorize(ctx, scope, InventoryActionOperate, controlplane.InventoryReadTargetServer, serverID)
	if err != nil {
		return inventoryServerAccessContext{}, err
	}
	server, err := a.authorizedServer(ctx, readScope, serverID)
	if err != nil {
		return inventoryServerAccessContext{}, err
	}
	now := a.now().UTC()
	projected := a.projectServer(*server, nil, now)
	services, err := a.allServicesForServer(ctx, readScope, server.ID, now)
	if err != nil {
		return inventoryServerAccessContext{}, err
	}
	links := make([]inventoryAccessServiceLink, 0)
	for _, service := range services {
		for _, link := range service.Links {
			links = append(links, inventoryAccessServiceLink{ServiceID: service.ID, ServiceName: service.Name, URL: link.URL, Mode: link.Mode, Health: service.Health.State})
		}
	}
	channels := sanitizedInventoryChannels(server.Channels)
	availability := inventoryAvailability{State: "available"}
	if projected.Freshness.State != inventoryFresh {
		availability = inventoryAvailability{State: inventoryUnavailable, ReasonCode: projected.Freshness.ReasonCode}
	} else if projected.Connection.State != string(serverregistry.ConnectionConnected) && projected.Connection.State != string(serverregistry.ConnectionDegraded) {
		availability = inventoryAvailability{State: inventoryUnavailable, ReasonCode: "server_connection_" + safeReasonToken(projected.Connection.State)}
	} else if !hasInventoryAddress(projected.Addresses) && len(links) == 0 {
		availability = inventoryAvailability{State: inventoryUnavailable, ReasonCode: "no_registered_access"}
	}
	return inventoryServerAccessContext{ServerID: projected.ID, ObservedAt: projected.ObservedAt, Freshness: projected.Freshness, InventoryRevision: projected.InventoryRevision, Availability: availability, Connection: projected.Connection, Addresses: projected.Addresses, Channels: channels, ServiceLinks: links}, nil
}

// allServiceSources is listServiceSourcesWithheld over every page. A new server
// reports the system units of its host before its first app, over fifty on some
// images, so the first page of a home can hold no app at all.
func (a *inventoryApplication) allServiceSources(ctx context.Context, scope inventoryScope) (inventoryServiceList, []inventoryServiceRow, []string, error) {
	options := inventoryPageOptions{Limit: controlplane.MaxInventoryPageSize}
	list, sources, withheld, err := a.listServiceSourcesWithheld(ctx, scope, "", options)
	for err == nil && list.NextCursor != "" {
		var next inventoryServiceList
		var rows []inventoryServiceRow
		options.Cursor = list.NextCursor
		next, rows, withheld, err = a.listServiceSourcesWithheld(ctx, scope, "", options)
		list.Services, sources = append(list.Services, next.Services...), append(sources, rows...)
		list.NextCursor, list.PageSize = next.NextCursor, len(list.Services)
	}
	if err != nil {
		return inventoryServiceList{}, nil, nil, err
	}
	list.Freshness, list.InventoryRevision = aggregateServiceFreshness(list.Services)
	list.Freshness = withheldServiceFreshness(list.Freshness, withheld)
	return list, sources, withheld, nil
}

func (a *inventoryApplication) allServicesForServer(ctx context.Context, readScope controlplane.InventoryReadScope, serverID string, now time.Time) ([]inventoryService, error) {
	rows, _, err := allInventoryServiceRows(ctx, a.read, readScope, serverID)
	if err != nil {
		return nil, inventoryStoreError(err)
	}
	result := make([]inventoryService, 0, len(rows))
	reads := newInventoryRowReads(a.read)
	projectCtx := a.withScopedStackRows(ctx, readScope)
	for _, row := range joinInventoryApplications(rows, rows) {
		rowScope, scopeErr := readScope.RestrictToServer(row.ServerID)
		if scopeErr != nil {
			return nil, inventoryStoreError(scopeErr)
		}
		server, serverErr := reads.server(ctx, rowScope, row.ServerID)
		if serverErr != nil {
			return nil, inventoryStoreError(serverErr)
		}
		result = append(result, a.projectService(projectCtx, row, server, now))
	}
	return result, nil
}

// inventoryRowReads memoizes the per-row server and stack reads of one
// collection request. A page lists many services of the same server (and many
// servers of the same stack); each used to repeat the identical read in its
// own tenant snapshot transaction. The key is the exact scope and id of the
// read, so a hit answers what an identical read answers, including
// ErrNotFound. The projections only read the shared rows.
type inventoryRowReads struct {
	read    controlplane.InventoryReadStore
	servers inventoryRowCache[controlplane.ServerRuntime]
	stacks  inventoryRowCache[controlplane.Stack]
}

type inventoryRowCache[T any] map[inventoryRowReadKey]inventoryRowRead[T]

type inventoryRowReadKey struct {
	scope controlplane.InventoryReadScope
	id    string
}

type inventoryRowRead[T any] struct {
	row *T
	err error
}

func newInventoryRowReads(read controlplane.InventoryReadStore) *inventoryRowReads {
	return &inventoryRowReads{read: read, servers: inventoryRowCache[controlplane.ServerRuntime]{}, stacks: inventoryRowCache[controlplane.Stack]{}}
}

func (c inventoryRowCache[T]) get(key inventoryRowReadKey, load func() (*T, error)) (*T, error) {
	if cached, ok := c[key]; ok {
		return cached.row, cached.err
	}
	row, err := load()
	c[key] = inventoryRowRead[T]{row: row, err: err}
	return row, err
}

func (r *inventoryRowReads) server(ctx context.Context, scope controlplane.InventoryReadScope, serverID string) (*controlplane.ServerRuntime, error) {
	return r.servers.get(inventoryRowReadKey{scope: scope, id: serverID}, func() (*controlplane.ServerRuntime, error) {
		return r.read.GetInventoryServer(ctx, scope, serverID)
	})
}

func (r *inventoryRowReads) stack(ctx context.Context, scope controlplane.InventoryReadScope, stackID string) (*controlplane.Stack, error) {
	return r.stacks.get(inventoryRowReadKey{scope: scope, id: stackID}, func() (*controlplane.Stack, error) {
		return r.read.GetInventoryStack(ctx, scope, stackID)
	})
}

func (a *inventoryApplication) authorizedServer(ctx context.Context, readScope controlplane.InventoryReadScope, serverID string) (*controlplane.ServerRuntime, error) {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return nil, inventoryValidationError("server_id_required", "Server ID is required")
	}
	server, err := a.read.GetInventoryServer(ctx, readScope, serverID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, inventoryNotFound("server_not_found", "Server not found")
	}
	if err != nil {
		return nil, inventoryStoreError(err)
	}
	return server, nil
}

func (a *inventoryApplication) authorize(ctx context.Context, scope inventoryScope, action InventoryAction, resourceType, resourceID string) (controlplane.InventoryReadScope, error) {
	resourceID = strings.TrimSpace(resourceID)
	decision, err := a.policy.AuthorizeInventory(ctx, InventoryAuthorization{
		TenantID: scope.tenantID, SubjectID: scope.ownerID, HouseholdOwnerID: scope.householdOwnerID,
		ResourceType: resourceType, ResourceID: resourceID, Action: action,
		OwnerVerified: scope.ownerVerified,
	})
	rowOwner := strings.TrimSpace(scope.ownerID)
	if scope.householdOwnerID != "" {
		rowOwner = scope.householdOwnerID
	}
	principalScopeMatches := decision.ReadScope.TenantID() == strings.TrimSpace(scope.tenantID) &&
		(!decision.ReadScope.IsOwnerScoped() || decision.ReadScope.OwnerSubjectID() == rowOwner) &&
		(scope.householdOwnerID == "" || decision.ReadScope.IsOwnerScoped())
	if err == nil && principalScopeMatches && decision.ReadScope.AuthorizesTarget(resourceType, resourceID) {
		return decision.ReadScope, nil
	}
	// A decision that does not cover the session's own principal is the
	// malformed/forged-decision guard and must stay fail-closed below, not be
	// softened into a recoverable session condition.
	if err == nil {
		err = errInventoryPolicyUnavailable
	}
	if errors.Is(err, tenantguard.ErrPlanRequired) {
		return controlplane.InventoryReadScope{}, &inventoryError{
			status: http.StatusForbidden, reasonCode: tenantguard.ReasonPlanRequired, message: "This needs a kombify plan",
			sessionTenantID: scope.tenantID, cause: err,
		}
	}
	if errors.Is(err, ErrInventoryAccessDenied) && scope.householdOwnerID != "" && action != InventoryActionRead {
		return controlplane.InventoryReadScope{}, &inventoryError{
			status: http.StatusForbidden, reasonCode: tenantguard.ReasonOwnerDecides, message: tenantguard.ErrOwnerDecides.Error(),
			sessionTenantID: scope.tenantID, cause: fmt.Errorf("%w: %w", err, tenantguard.ErrOwnerDecides),
		}
	}
	if errors.Is(err, ErrInventoryAccessDenied) {
		// The principal simply holds no grant. This used to be reported as a
		// dead session whenever the read carried no resource id, which cleared
		// the session cookie and told the user to sign in again — a loop that
		// cannot terminate, because signing in never creates an authorization
		// grant (live 2026-09-18: a fresh login was ended by its own first
		// request). A missing grant is a plain denial.
		return controlplane.InventoryReadScope{}, &inventoryError{
			status: http.StatusForbidden, reasonCode: "inventory_access_denied", message: "Inventory access denied",
			sessionTenantID: scope.tenantID,
			cause:           err,
		}
	}
	return controlplane.InventoryReadScope{}, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_policy_unavailable", message: "Inventory policy unavailable", cause: err}
}

func (a *inventoryApplication) projectServer(server controlplane.ServerRuntime, stack *controlplane.Stack, now time.Time) inventoryServer {
	base := (serverRuntimeHandlers{now: func() time.Time { return now }}).response(server)
	freshness := inventoryFreshnessAt(now, server.LastHeartbeatAt)
	connectionReason := safeReasonToken(server.ConnectionReasonCode)
	if connectionReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityGuard {
		connectionReason = safeReasonToken(server.ReasonCode)
	}
	if freshness.State != inventoryFresh {
		connectionReason = freshness.ReasonCode
	}
	healthReason := safeReasonToken(server.HealthReasonCode)
	if healthReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityGuard {
		healthReason = safeReasonToken(server.ReasonCode)
	}
	if base.Health.ReasonCode != "" {
		healthReason = base.Health.ReasonCode
	}
	if base.Health.State == string(serverregistry.HealthUnknown) {
		healthReason = firstNonEmptyString(freshness.ReasonCode, connectionReason, "health_unknown")
	}
	metadata := safeAnyMap(server.Metadata)
	host := safeAnyMap(metadata["host"])
	deployment := safeAnyMap(metadata["deployment"])
	addresses := inventoryAddressesFromMetadata(metadata, host)
	stackKit := inventoryStackKit{
		Name:    safeLabel(firstNonEmptyString(stringFromAnyMap(metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit"), stackString(stack, "stackkit_catalog_ref"), stackString(stack, "stackkit_foundation"), stackString(stack, "stackkit")), 96),
		Version: safeLabel(firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_version"), stringFromAnyMap(deployment, "stackkit_version")), 96),
		Variant: safeLabel(firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_mode"), stringFromAnyMap(deployment, "stackkit_mode")), 64),
	}
	lifecycleReason := safeReasonToken(server.LifecycleReasonCode)
	if lifecycleReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityControlPlane {
		lifecycleReason = safeReasonToken(server.ReasonCode)
	}
	lifecycle := inventoryLifecycleProjection{
		State: safeState(server.LifecycleState, monitoringStatusUnknown), ReasonCode: lifecycleReason,
		ChangedAt: inventoryDimensionChangedAt(server.LifecycleChangedAt),
	}
	if lifecycle.ChangedAt == nil && server.DecommissionedAt != nil && lifecycle.State == string(serverregistry.LifecycleDecommissioned) {
		changedAt := server.DecommissionedAt.UTC()
		lifecycle.ChangedAt = &changedAt
	}
	desiredReason := safeReasonToken(server.DesiredReasonCode)
	if desiredReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityControlPlane {
		desiredReason = safeReasonToken(server.ReasonCode)
	}
	desired := inventoryDesiredProjection{
		State: canonicalInventoryDesiredState(server.DesiredState), ReasonCode: desiredReason,
		ChangedAt: inventoryDimensionChangedAt(server.DesiredChangedAt),
	}
	lease := inventoryLeaseProjection{State: string(vmleases.LeaseAuthorityStateUnbound)}
	if strings.TrimSpace(server.LeaseID) != "" {
		lease.ID = safeLabel(server.LeaseID, 256)
		lease.State = safeState(stringFromAnyMap(metadata, "lease_state"), "bound")
		if lifecycle.State == string(serverregistry.LifecycleDecommissioned) {
			lease.State = "released" // the server is gone, whatever its last report said
		}
	}
	cleanup := inventoryCleanupFromServer(server, metadata)
	return inventoryServer{
		ID: safeLabel(server.ID, 256), StackID: safeLabel(server.StackID, 256), Name: safeLabel(base.Name, 256),
		ObservedAt: server.LastHeartbeatAt, Freshness: freshness, InventoryRevision: maxInt64(server.InventoryRevision, 0), Addresses: addresses,
		Platform: inventoryPlatform{OS: safeLabel(firstNonEmptyString(stringFromAnyMap(host, "os"), stringFromAnyMap(metadata, "os")), 96), OSVersion: safeLabel(firstNonEmptyString(stringFromAnyMap(host, "os_version"), stringFromAnyMap(metadata, "os_version")), 128), Arch: safeLabel(firstNonEmptyString(stringFromAnyMap(host, "arch"), stringFromAnyMap(metadata, "arch")), 64)},
		StackKit: stackKit, Provider: safeProviderLabel(firstNonEmptyString(base.ProviderID, stringFromAnyMap(metadata, "provider_id"), stringFromAnyMap(metadata, "provider"))),
		Lifecycle: lifecycle, Desired: desired, Lease: lease, Cleanup: cleanup,
		Connection: inventoryObservedState{State: safeState(base.Connection.State, monitoringStatusUnknown), ReasonCode: connectionReason, ChangedAt: inventoryDimensionChangedAt(server.ConnectionChangedAt), ObservedAt: server.LastHeartbeatAt},
		Health:     inventoryObservedState{State: safeState(base.Health.State, monitoringStatusUnknown), ReasonCode: healthReason, ChangedAt: inventoryDimensionChangedAt(server.HealthChangedAt), ObservedAt: server.LastHeartbeatAt},
		Metrics:    inventoryMetricsFromHost(host, freshness),
	}
}

// inventoryMetricsFromHost projects the heartbeat host figures with the same
// derivation the stack-operations view uses, so list_servers and
// get_stack_operations never disagree. A figure outside the freshness window is
// reported as stale without its value rather than as a current reading.
func inventoryMetricsFromHost(host map[string]any, freshness inventoryFreshness) inventoryResourceMetrics {
	qualify := func(metric stackMetricValue) inventoryResourceMetric {
		if freshness.State != inventoryFresh {
			if metric.Status == "ok" {
				return inventoryResourceMetric{Status: inventoryStale, Unit: metric.Unit}
			}
			return inventoryResourceMetric{Status: monitoringStatusUnknown, Unit: metric.Unit}
		}
		return inventoryResourceMetric{Status: metric.Status, Value: metric.Value, Unit: metric.Unit}
	}
	return inventoryResourceMetrics{
		CPUPercent:    qualify(metricFromAnyMaps("%", []string{"cpu_percent"}, host)),
		MemoryPercent: qualify(metricPercentFromInventory(host, nil, []string{"memory_percent"}, "memory_used_bytes", "memory_total_bytes")),
		DiskPercent:   qualify(metricPercentFromInventory(host, nil, []string{"disk_percent"}, "disk_used_bytes", "disk_total_bytes")),
		UptimeSeconds: qualify(metricFromAnyMaps("s", []string{"uptime_seconds"}, host)),
	}
}

func inventoryDimensionChangedAt(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	changedAt := value.UTC()
	return &changedAt
}

func canonicalInventoryDesiredState(value string) string {
	switch safeState(value, monitoringStatusUnknown) {
	case string(serverregistry.LifecycleActive), string(serverregistry.DesiredRunning):
		return string(serverregistry.DesiredRunning)
	case string(serverregistry.DesiredStopped):
		return string(serverregistry.DesiredStopped)
	case string(serverregistry.DesiredAbsent), string(serverregistry.LifecycleDecommissioned):
		return string(serverregistry.DesiredAbsent)
	default:
		return monitoringStatusUnknown
	}
}

func inventoryCleanupFromServer(server controlplane.ServerRuntime, metadata map[string]any) inventoryCleanupProjection {
	state := safeState(stringFromAnyMap(metadata, "cleanup_state"), "not_requested")
	verified, _ := metadata["provider_absence_verified"].(bool)
	cleanupComplete, _ := metadata["cleanup_complete"].(bool)
	verifiedAt := inventoryMetadataTime(metadata, "provider_absence_verified_at")
	switch state {
	case "delete_accepted", "absence_pending", "cleanup_required", inventoryCleanupStateFailed, inventoryCleanupStateUnverified:
		verified = false
	case inventoryCleanupStateAbsent:
		// A lifecycle tombstone is not provider absence evidence. Terminal
		// absence is exposed only when the provider-control projection carries
		// both definitive evidence time and complete cleanup-graph custody.
		if !verified || !cleanupComplete || verifiedAt == nil {
			state = inventoryCleanupStateUnverified
			verified = false
		}
	case "not_requested":
		if server.DecommissionedAt != nil || safeState(server.LifecycleState, "") == "decommissioned" {
			state = inventoryCleanupStateUnverified
		}
	default:
		state, verified = inventoryCleanupStateUnverified, false
	}
	result := inventoryCleanupProjection{State: state, ProviderAbsenceVerified: verified}
	if state == inventoryCleanupStateAbsent && verified {
		result.VerifiedAt = verifiedAt
	}
	return result
}

func inventoryMetadataTime(metadata map[string]any, key string) *time.Time {
	raw := strings.TrimSpace(stringFromAnyMap(metadata, key))
	if raw == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || parsed.IsZero() {
		return nil
	}
	parsed = parsed.UTC()
	return &parsed
}

// withScopedStackRows lets the projection of one row see the other services of
// its stack the reader may see, which a page need not carry: a database's
// update depends on the application it belongs to. Nothing is read until a row
// asks.
func (a *inventoryApplication) withScopedStackRows(ctx context.Context, scope controlplane.InventoryReadScope) context.Context {
	all := sync.OnceValues(func() ([]controlplane.ServiceRuntime, error) {
		rows, _, err := allInventoryServiceRows(ctx, a.read, scope, "")
		return rows, err
	})
	return withStackedResolver(ctx, &stackedResolver{rows: func(_ context.Context, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
		rows, err := all()
		if err != nil {
			return nil, err
		}
		stack := make([]controlplane.ServiceRuntime, 0, len(rows))
		for i := range rows {
			if rows[i].TenantID == tenantID && rows[i].StackID == stackID {
				stack = append(stack, rows[i])
			}
		}
		return stack, nil
	}})
}

func (a *inventoryApplication) projectService(ctx context.Context, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, now time.Time) inventoryService {
	projector := serviceRuntimeHandlers{now: func() time.Time { return now }}
	base := projector.responseWithAdmission(ctx, service, server, projector.readAdmission())
	freshness := inventoryFreshnessAt(now, service.ObservedAt)
	if strings.HasPrefix(base.Health.ReasonCode, "server_connection_") {
		freshness.State, freshness.ReasonCode = inventoryUnavailable, safeReasonToken(base.Health.ReasonCode)
	}
	// Access links are an operate surface, not a read model: they stay
	// fail-closed on stale service evidence even though the persisted service
	// state itself is returned honestly (the inventory Freshness projection
	// labels the evidence age explicitly).
	links := make([]inventoryServiceLink, 0, 1)
	if freshness.State == inventoryFresh {
		if rawURL := stringFromAnyMap(base.Access, serviceAccessURLKey); rawURL != "" {
			if sanitized, ok := sanitizedInventoryServiceURL(rawURL); ok {
				links = append(links, inventoryServiceLink{URL: sanitized, Mode: safeState(stringFromAnyMap(base.Access, serviceAccessModeKey), serviceAccessUnavailable)})
			}
		}
	}
	revision := int64(0)
	if server != nil {
		revision = maxInt64(server.InventoryRevision, 0)
	}
	reason := safeReasonToken(base.Health.ReasonCode)
	if freshness.State != inventoryFresh && freshness.ReasonCode != "" && base.Health.State == monitoringStatusUnknown {
		reason = freshness.ReasonCode
	} else if reason == "" && base.Health.State == monitoringStatusUnknown {
		reason = firstNonEmptyString(freshness.ReasonCode, "health_unknown")
	}
	return inventoryService{Service: runtimeinventory.Service{
		ID: safeLabel(service.ID, 256), StackID: safeLabel(service.StackID, 256), ServerID: safeLabel(service.ServerID, 256), Key: safeLabel(service.ServiceKey, 128), Name: safeLabel(firstNonEmptyString(service.Name, service.ServiceKey, service.ID), 256),
		DesiredState:  safeState(base.DesiredState, monitoringStatusUnknown),
		ObservedState: safeState(base.ObservedState, monitoringStatusUnknown), ObservedAt: service.ObservedAt, Freshness: freshness, InventoryRevision: revision,
		Health:   inventoryObservedState{State: safeState(base.Health.State, monitoringStatusUnknown), ReasonCode: reason, ObservedAt: service.ObservedAt},
		StackKit: inventoryStackKit{Version: safeLabel(service.StackKitVersion, 96)}, Links: links,
		AllowedActions: append([]string(nil), base.AllowedActions...), EvidenceRef: safeEvidenceRef(base.EvidenceRef), Source: safeLabel(service.Source, 96),
		// Read straight from the persisted aggregate dimension. Nothing here
		// re-derives ownership from source, status, or service type.
		ManagementState: base.ManagementState,
	}, AddressServiceID: safeLabel(stringFromAnyMap(service.Metadata, serviceAddressID), 256)}
}

func safeEvidenceRef(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 512 || (!strings.HasPrefix(value, "stackkit-evidence://") && value != "") {
		return ""
	}
	return value
}

func sanitizedInventoryServiceURL(raw string) (string, bool) {
	parsed, ok := parseServiceURL(raw)
	if !ok {
		return "", false
	}
	// Access URLs are read projections, not bearer-token transport. Query and
	// fragment material can contain signed tokens or one-time secrets.
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String(), true
}

func inventoryFreshnessAt(now time.Time, observedAt *time.Time) inventoryFreshness {
	staleAfter := int64(runtimehealth.FreshHeartbeatWindow.Seconds())
	if observedAt == nil {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "observation_unavailable"}
	}
	age := now.Sub(observedAt.UTC())
	if age < -30*time.Second {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "observation_time_invalid"}
	}
	if age < 0 {
		age = 0
	}
	ageSeconds := int64(age.Seconds())
	if age > runtimehealth.FreshHeartbeatWindow {
		return inventoryFreshness{State: inventoryStale, AgeSeconds: &ageSeconds, StaleAfterSeconds: staleAfter, ReasonCode: "observation_stale"}
	}
	return inventoryFreshness{State: inventoryFresh, AgeSeconds: &ageSeconds, StaleAfterSeconds: staleAfter}
}

func aggregateServerFreshness(items []inventoryServer) (inventoryFreshness, int64) {
	states := make([]inventoryFreshness, 0, len(items))
	revision := int64(0)
	for _, item := range items {
		states = append(states, item.Freshness)
		revision = maxInt64(revision, item.InventoryRevision)
	}
	return aggregateFreshness(states), revision
}

func aggregateServiceFreshness(items []inventoryService) (inventoryFreshness, int64) {
	states := make([]inventoryFreshness, 0, len(items))
	revision := int64(0)
	for _, item := range items {
		states = append(states, item.Freshness)
		revision = maxInt64(revision, item.InventoryRevision)
	}
	return aggregateFreshness(states), revision
}

// withheldServiceFreshness marks a service collection from which the services
// of a server with an incomplete projection were withheld: the list is never
// reported fresh, and service_projection_pending names the cause. The other
// servers' services stay readable; a read filtered to that server answers
// 503 inventory_projection_pending.
func withheldServiceFreshness(freshness inventoryFreshness, withheld []string) inventoryFreshness {
	if len(withheld) == 0 {
		return freshness
	}
	if freshness.State == inventoryFresh {
		freshness.State = inventoryStale
	}
	freshness.ReasonCode = "service_projection_pending"
	return freshness
}

func aggregateFreshness(states []inventoryFreshness) inventoryFreshness {
	staleAfter := int64(runtimehealth.FreshHeartbeatWindow.Seconds())
	if len(states) == 0 {
		return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "no_inventory"}
	}
	result := inventoryFreshness{State: inventoryFresh, StaleAfterSeconds: staleAfter}
	for _, state := range states {
		if state.State == inventoryUnavailable {
			return inventoryFreshness{State: inventoryUnavailable, StaleAfterSeconds: staleAfter, ReasonCode: "inventory_observation_unavailable"}
		}
		if state.State == inventoryStale {
			result.State, result.ReasonCode = inventoryStale, "inventory_observation_stale"
		}
	}
	return result
}

func inventoryAddressesFromMetadata(metadata, host map[string]any) inventoryAddresses {
	result := inventoryAddresses{PublicIPs: []string{}, PrivateIPs: []string{}, LocalIPs: []string{}, Domains: []string{}}
	result.PublicIPs = appendSafeIP(result.PublicIPs, firstNonEmptyString(stringFromAnyMap(host, "public_ip"), stringFromAnyMap(metadata, "public_ip")), false)
	result.PrivateIPs = appendSafeIP(result.PrivateIPs, firstNonEmptyString(stringFromAnyMap(host, "private_ip"), stringFromAnyMap(metadata, "private_ip")), true)
	result.LocalIPs = appendSafeIP(result.LocalIPs, firstNonEmptyString(stringFromAnyMap(host, "local_ip"), stringFromAnyMap(metadata, "local_ip")), true)
	for _, raw := range []string{stringFromAnyMap(metadata, "domain"), stringFromAnyMap(host, "domain")} {
		result.Domains = appendSafeDomain(result.Domains, raw)
	}
	for _, endpoint := range safeMapSlice(metadata["endpoints"]) {
		result.Domains = appendSafeDomain(result.Domains, firstNonEmptyString(stringFromAnyMap(endpoint, "url"), stringFromAnyMap(endpoint, "address")))
	}
	sort.Strings(result.PublicIPs)
	sort.Strings(result.PrivateIPs)
	sort.Strings(result.LocalIPs)
	sort.Strings(result.Domains)
	return result
}

func appendSafeIP(values []string, raw string, allowPrivate bool) []string {
	if isFederationLinkAddress(raw) {
		return values
	}
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalMulticast() || (!allowPrivate && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast())) {
		return values
	}
	value := ip.String()
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func appendSafeDomain(values []string, raw string) []string {
	value := normalizeInventoryDomain(raw)
	if !validInventoryDomain(value) {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func normalizeInventoryDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if parsed, err := url.Parse(raw); err == nil && parsed.Hostname() != "" {
		raw = parsed.Hostname()
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
}

func validInventoryDomain(value string) bool {
	if net.ParseIP(value) != nil || len(value) == 0 || len(value) > 253 || strings.ContainsAny(value, "@/\\ ") {
		return false
	}
	for _, label := range strings.Split(value, ".") {
		if !validInventoryDomainLabel(label) {
			return false
		}
	}
	return true
}

func validInventoryDomainLabel(label string) bool {
	if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return false
	}
	for _, r := range label {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func sanitizedInventoryChannels(channels []controlplane.ServerChannel) []inventoryChannel {
	result := make([]inventoryChannel, 0, len(channels))
	for _, channel := range channels {
		kind := safeLabel(channel.Type, 64)
		if kind == "" {
			continue
		}
		result = append(result, inventoryChannel{Type: kind, Role: safeLabel(channel.Role, 32), State: safeState(channel.State, monitoringStatusUnknown), ObservedAt: channel.ObservedAt})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Type+result[i].Role < result[j].Type+result[j].Role })
	return result
}

func hasInventoryAddress(addresses inventoryAddresses) bool {
	return len(addresses.PublicIPs)+len(addresses.PrivateIPs)+len(addresses.LocalIPs)+len(addresses.Domains) > 0
}

func safeAnyMap(value any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	if result, ok := value.(map[string]any); ok {
		return result
	}
	if result, ok := mapFromJSONAny(value); ok {
		return result
	}
	return map[string]any{}
}

func safeMapSlice(value any) []map[string]any {
	switch typed := value.(type) {
	case []map[string]any:
		return typed
	case []any:
		result := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if row := safeAnyMap(item); len(row) > 0 {
				result = append(result, row)
			}
		}
		return result
	default:
		return nil
	}
}

func stackString(stack *controlplane.Stack, key string) string {
	if stack == nil {
		return ""
	}
	return firstNonEmptyString(stringFromAnyMap(stack.RuntimeSummary, key), stringFromAnyMap(stack.Config, key))
}

func safeProviderLabel(value string) string {
	value = strings.ToLower(safeLabel(value, 64))
	if strings.Contains(value, "secret") || strings.Contains(value, "token") || strings.Contains(value, "credential") {
		return ""
	}
	for _, r := range value {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._:-", r) {
			return ""
		}
	}
	return value
}

func safeReasonToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) > 96 {
		value = value[:96]
	}
	for _, r := range value {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return ""
		}
	}
	return value
}

func safeState(value, fallback string) string {
	if value = safeReasonToken(value); value != "" {
		return value
	}
	return fallback
}

func safeLabel(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

func inventoryNotFound(reason, message string) *inventoryError {
	return &inventoryError{status: http.StatusNotFound, reasonCode: reason, message: message}
}

func inventoryStoreError(err error) *inventoryError {
	if errors.Is(err, tenantdb.ErrContextMismatch) {
		// The Edge-signed database context names another subject or
		// organization than the tenant this read asks for: a refusal of the
		// caller's reach, never a 5xx store outage.
		return &inventoryError{
			status:     http.StatusForbidden,
			reasonCode: "tenant_context_mismatch",
			message:    "This request cannot reach the named tenant",
			cause:      err,
		}
	}
	if errors.Is(err, controlplane.ErrInventoryProjectionPending) {
		return &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_projection_pending", message: "Inventory projection is still reconciling", cause: err}
	}
	return &inventoryError{status: http.StatusInternalServerError, reasonCode: "inventory_store_unavailable", message: "Inventory unavailable", cause: err}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
