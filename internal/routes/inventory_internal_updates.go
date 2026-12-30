package routes

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// ---------------------------------------------------------------------------
// GET /api/v1/internal/runtime/updates
// ---------------------------------------------------------------------------
//
// The private Cloud monitoring read of the owner's pending updates, next to
// /runtime/backups and behind the same servicecall boundary and owner-scoped
// collection policy. It is a projection only: the operating-system facts come
// from the security evidence the node's Guard already reports (the same
// guardposture derivation the server read model uses), and the service facts
// from the same version comparison the services view uses. Homelab adds no
// custody and runs nothing on the node to answer it.
//
// What is absent stays absent: an OS fact the evidence does not state is
// omitted, and a service whose version was not compared is counted as
// not_compared, never as up to date.

const (
	runtimeUpdatesOSReported = "reported"
	runtimeUpdatesOSUnknown  = "unknown"
)

var runtimeUpdatesSurface = cloudReadSurface{
	errorPrefix: "homelab.runtime_updates.", unavailableReason: "runtime_updates_unavailable",
	title: "Runtime updates unavailable", body: "Homelab Runtime could not resolve these update facts safely.",
}

type runtimeUpdatesOS struct {
	// State is "reported" when the Guard's current evidence states at least
	// one OS update fact, otherwise "unknown" with a reason code.
	State                  string     `json:"state"`
	ReasonCode             string     `json:"reason_code,omitempty"`
	PendingSecurityUpdates *int       `json:"pending_security_updates,omitempty"`
	RebootRequired         *bool      `json:"reboot_required,omitempty"`
	LastUnattendedRun      *time.Time `json:"last_unattended_run,omitempty"`
}

// runtimeServiceUpdate is one service with a newer version. Source names the
// namespace of current and latest (an image tag or label, or `stackkit` for a
// managed service whose update is its stack's StackKits release), and
// UpdateMode says how it is applied: `stackkit_upgrade` is the service
// `update` action (the governed stack upgrade with automatic rollback),
// `adopt_required` needs the service adopted first, and `own_application` is
// the reviewed tag update of an own application with LatestTag.
//
// For a StackKits-managed application the facts of the verified application
// release feed ride along (D-2026-11-12-06): `application_update` is a newer
// application version independent of a StackKits release (a security fix in
// every setting, else the version kombify recommends most), `bundled` one that
// arrives with a StackKits release. This read only reports the offer, with
// every newer release, its recommendation and its exact digest
// (`newer_versions`; a major version of an application has none): the
// service's `update` action with one of them applies it as one lifecycle job
// (application_update_action.go). `database_upgrade` is a database or cache
// with a newer version its data can move to, applied by the same action
// (database_move.go); SupportedUntil is then the end of support of the running
// line. Installed lists the measured installed version of every service, also
// when no update is pending.
type runtimeServiceUpdate struct {
	ServiceID      string                      `json:"service_id"`
	Name           string                      `json:"name"`
	Current        string                      `json:"current,omitempty"`
	Latest         string                      `json:"latest"`
	LatestTag      string                      `json:"latest_tag,omitempty"`
	Source         string                      `json:"source,omitempty"`
	UpdateMode     string                      `json:"update_mode"`
	UpdateSetting  string                      `json:"update_setting,omitempty"`
	Tested         *bool                       `json:"tested,omitempty"`
	LatestDigest   string                      `json:"latest_digest,omitempty"`
	Recommendation *appreleases.Recommendation `json:"recommendation,omitempty"`
	NewerVersions  []appreleases.Offer         `json:"newer_versions,omitempty"`
	SupportedUntil *time.Time                  `json:"supported_until,omitempty"`
	Advisories     []appreleases.AdvisoryFact  `json:"advisories,omitempty"`
	SecurityFix    *appreleases.SecurityFix    `json:"security_fix,omitempty"`
}

// runtimeServiceInstalled is the measured installed version of one service.
type runtimeServiceInstalled struct {
	ServiceID string `json:"service_id"`
	Name      string `json:"name"`
	Current   string `json:"current"`
	Source    string `json:"source,omitempty"`
}

// runtimeServiceAdvisories is a service whose installed version a known
// advisory affects while no update is offered for it.
type runtimeServiceAdvisories struct {
	ServiceID  string                     `json:"service_id"`
	Name       string                     `json:"name"`
	Current    string                     `json:"current,omitempty"`
	Advisories []appreleases.AdvisoryFact `json:"advisories"`
}

type runtimeServiceUpdates struct {
	// State is "reported" when the server's services were read, or
	// "unknown" with reason_code service_projection_pending when they were
	// withheld because the server's projection is incomplete: the counts and
	// lists are then empty, which says nothing about the server's apps.
	State      string `json:"state"`
	ReasonCode string `json:"reason_code,omitempty"`
	// Compared counts services whose version was compared with a published
	// release; NotCompared counts the rest (no measured version, unsupported
	// registry, check pending or disabled, or application facts not
	// verified).
	Compared    int                    `json:"compared"`
	NotCompared int                    `json:"not_compared"`
	Available   []runtimeServiceUpdate `json:"available"`
	// NotVerified counts managed applications whose release and advisory
	// facts are not verified: they are neither up to date nor free of
	// known vulnerabilities.
	NotVerified int                        `json:"not_verified"`
	Vulnerable  []runtimeServiceAdvisories `json:"vulnerable"`
	// Installed is every service whose installed version was measured,
	// whether or not an update is pending.
	Installed []runtimeServiceInstalled `json:"installed"`
}

type runtimeUpdatesServer struct {
	ServerID string                `json:"server_id"`
	OS       runtimeUpdatesOS      `json:"os"`
	Services runtimeServiceUpdates `json:"services"`
}

type runtimeUpdates struct {
	runtimeMonitoringEnvelope
	Servers []runtimeUpdatesServer `json:"servers"`
}

func (h inventoryHandlers) httpInternalRuntimeUpdates(e *httpx.Event) error {
	return h.serveCloudRead(e, runtimeUpdatesSurface, h.serveRuntimeUpdates)
}

func (h inventoryHandlers) serveRuntimeUpdates(e *httpx.Event, ctx context.Context, scope inventoryScope) {
	response, err := h.runtimeUpdatesFor(ctx, h.ownerReadApplication(), scope)
	if err != nil {
		h.writeCloudReadError(e, runtimeUpdatesSurface, err)
		return
	}
	_ = e.JSON(http.StatusOK, response)
}

// runtimeUpdatesFor is the one update projection the private Cloud read and the
// owner/agent read (GET /api/v1/inventory/updates) serve.
func (h inventoryHandlers) runtimeUpdatesFor(ctx context.Context, app *inventoryApplication, scope inventoryScope) (runtimeUpdates, error) {
	serverScope, err := app.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return runtimeUpdates{}, err
	}
	serviceScope, err := app.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServiceCollection, "")
	if err != nil {
		return runtimeUpdates{}, err
	}
	if err := ctx.Err(); err != nil {
		return runtimeUpdates{}, inventoryStoreError(err)
	}
	var (
		servers         []controlplane.ServerRuntime
		serverErr       error
		services        []controlplane.ServiceRuntime
		withheld        map[string]bool
		serviceErr      error
		views           map[string]guardposture.View
		postureReadable bool
		wg              sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("inventory_server_rows_panic",
					"tenant_id", scope.tenantID,
					"panic", r,
					"stack", string(debug.Stack()),
				)
				serverErr = fmt.Errorf("inventory server rows panic: %v", r)
			}
		}()
		if err := ctx.Err(); err != nil {
			serverErr = err
			return
		}
		servers, serverErr = allInventoryServerRows(ctx, app.read, serverScope)
	}()
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("inventory_service_rows_panic",
					"tenant_id", scope.tenantID,
					"panic", r,
					"stack", string(debug.Stack()),
				)
				serviceErr = fmt.Errorf("inventory service rows panic: %v", r)
			}
		}()
		if err := ctx.Err(); err != nil {
			serviceErr = err
			return
		}
		services, withheld, serviceErr = allInventoryServiceRows(ctx, app.read, serviceScope, "")
	}()
	if h.posture != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("inventory_posture_views_panic",
						"tenant_id", scope.tenantID,
						"panic", r,
						"stack", string(debug.Stack()),
					)
					postureReadable = false
				}
			}()
			if ctx.Err() != nil {
				return
			}
			if read, readErr := h.posture.Views(ctx, scope.tenantID); readErr == nil {
				views, postureReadable = read, true
			}
		}()
	}
	wg.Wait()
	if serverErr != nil {
		return runtimeUpdates{}, inventoryStoreError(serverErr)
	}
	if serviceErr != nil {
		return runtimeUpdates{}, inventoryStoreError(serviceErr)
	}
	versions := &serviceRuntimeHandlers{updates: h.updates, stackKitRelease: sharedPinnedStackKitRelease}

	now := app.now().UTC()
	response := runtimeUpdates{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(now), Servers: make([]runtimeUpdatesServer, 0, len(servers))}
	index := make(map[string]int, len(servers))
	for i := range servers {
		server := servers[i]
		index[server.ID] = len(response.Servers)
		serviceFacts := runtimeServiceUpdates{State: runtimeUpdatesOSReported, Available: []runtimeServiceUpdate{}, Vulnerable: []runtimeServiceAdvisories{}, Installed: []runtimeServiceInstalled{}}
		if withheld[server.ID] {
			// Its services are withheld (projection incomplete): zero counts
			// here mean unknown, not a server without apps.
			serviceFacts.State, serviceFacts.ReasonCode = runtimeUpdatesOSUnknown, "service_projection_pending"
		}
		response.Servers = append(response.Servers, runtimeUpdatesServer{
			ServerID: safeLabel(server.ID, 256),
			OS:       h.runtimeUpdatesOSFrom(server.WorkerID, views, postureReadable),
			Services: serviceFacts,
		})
	}
	services = joinInventoryApplications(services, services)
	ctx = withOwnApplicationNames(ctx, services)
	for _, service := range services {
		position, ok := index[service.ServerID]
		if !ok {
			continue
		}
		summary := &response.Servers[position].Services
		versionService, name := service, safeLabel(service.Name, 256)
		if ownApplicationNameOf(versionService) != "" {
			versionService.ManagementState = string(serviceregistry.ManagementManaged)
			if jobs.OwnApplicationEntryRow(service) {
				name = resolveServiceApplication(service).DisplayName
			}
		}
		version := versions.serviceVersionFor(ctx, versionService, &servers[position], false)
		if version != nil && version.EvidenceStatus == appreleases.EvidenceNotVerified {
			summary.NotVerified++
		}
		if version != nil && len(version.Advisories) > 0 && !version.UpdateAvailable {
			summary.Vulnerable = append(summary.Vulnerable, runtimeServiceAdvisories{
				ServiceID: safeLabel(service.ID, 256), Name: name,
				Current: safeLabel(version.Current, 128), Advisories: version.Advisories,
			})
		}
		// The service's own version, also while a StackKits upgrade is pending
		// (its `available` entry then names the StackKits release).
		if current, source := version.installedApplication(); current != "" {
			summary.Installed = append(summary.Installed, runtimeServiceInstalled{
				ServiceID: safeLabel(service.ID, 256), Name: name,
				Current: safeLabel(current, 128), Source: source,
			})
		}
		if version == nil || version.Latest == "" {
			summary.NotCompared++
			continue
		}
		summary.Compared++
		if version.UpdateAvailable {
			var supportedUntil *time.Time
			if version.Database != nil {
				supportedUntil = version.Database.SupportedUntil
			}
			summary.Available = append(summary.Available, runtimeServiceUpdate{
				ServiceID: safeLabel(service.ID, 256), Name: name,
				Current: safeLabel(version.Current, 128), Latest: safeLabel(version.Latest, 128), LatestTag: safeLabel(version.LatestTag, 128),
				Source: version.Source, UpdateMode: version.UpdateMode, UpdateSetting: version.UpdateSetting,
				Tested: version.Tested, LatestDigest: version.LatestDigest, Recommendation: version.Recommendation, NewerVersions: version.NewerVersions,
				SupportedUntil: supportedUntil,
				Advisories:     version.Advisories, SecurityFix: version.SecurityFix,
			})
		}
	}
	return response, nil
}

// runtimeUpdatesOSFrom projects the OS update facts of the server's Guard.
func (h inventoryHandlers) runtimeUpdatesOSFrom(workerID string, views map[string]guardposture.View, postureReadable bool) runtimeUpdatesOS {
	switch {
	case !postureReadable:
		return runtimeUpdatesOS{State: runtimeUpdatesOSUnknown, ReasonCode: "posture_unavailable"}
	case strings.TrimSpace(workerID) == "":
		return runtimeUpdatesOS{State: runtimeUpdatesOSUnknown, ReasonCode: "no_guard"}
	}
	view, ok := views[strings.TrimSpace(workerID)]
	if !ok {
		view = h.posture.View(nil)
	}
	facts := view.Updates.OS
	if facts.PendingSecurityUpdates == nil && facts.RebootRequired == nil && facts.LastUnattendedRun == nil {
		return runtimeUpdatesOS{State: runtimeUpdatesOSUnknown, ReasonCode: "update_evidence_unavailable"}
	}
	return runtimeUpdatesOS{
		State: runtimeUpdatesOSReported, PendingSecurityUpdates: facts.PendingSecurityUpdates,
		RebootRequired: facts.RebootRequired, LastUnattendedRun: facts.LastUnattendedRun,
	}
}

// allInventoryServerRows pages through the scoped server collection.
func allInventoryServerRows(ctx context.Context, read controlplane.InventoryReadStore, scope controlplane.InventoryReadScope) ([]controlplane.ServerRuntime, error) {
	request := controlplane.InventoryPageRequest{Limit: controlplane.MaxInventoryPageSize}
	result := make([]controlplane.ServerRuntime, 0)
	for {
		page, err := read.ListInventoryServers(ctx, scope, request)
		if err != nil {
			return nil, err
		}
		result = append(result, page.Servers...)
		if page.Next == nil {
			return result, nil
		}
		request.Watermark, request.After = page.Watermark, *page.Next
	}
}

// allInventoryServiceRows pages through the scoped service collection, or the
// services of one server when serverID names it, and
// returns the servers whose services were withheld. A server withheld on any
// page is withheld for the whole traversal: its rows from other pages are
// dropped, so a server that recovers or turns pending between pages is never
// reported with part of its services.
func allInventoryServiceRows(ctx context.Context, read controlplane.InventoryReadStore, scope controlplane.InventoryReadScope, serverID string) ([]controlplane.ServiceRuntime, map[string]bool, error) {
	request := controlplane.InventoryPageRequest{Limit: controlplane.MaxInventoryPageSize}
	rows := make([]controlplane.ServiceRuntime, 0)
	withheld := map[string]bool{}
	for {
		page, err := read.ListInventoryServices(ctx, scope, serverID, request)
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, page.Services...)
		for _, id := range page.ProjectionPendingServerIDs {
			withheld[id] = true
		}
		if page.Next == nil {
			break
		}
		request.Watermark, request.After = page.Watermark, *page.Next
	}
	result := rows[:0]
	for _, row := range rows {
		if !withheld[row.ServerID] {
			result = append(result, row)
		}
	}
	return result, withheld, nil
}
